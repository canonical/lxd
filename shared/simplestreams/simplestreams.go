package simplestreams

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/osarch"
)

// cacheMaxSize is the disk space that the on-disk caches of all remotes may use together.
var cacheMaxSize int64 = 128 * 1024 * 1024

// cacheLock coordinates reads and writes to the on-disk cache.
var cacheLock sync.RWMutex

var urlDefaultOS = map[string]string{
	"https://cloud-images.ubuntu.com": "ubuntu",
}

// DownloadableFile represents a file with its URL, hash and size.
type DownloadableFile struct {
	Path   string
	Sha256 string
	Size   int64
}

// NewClient returns a simplestreams client for the provided stream URL.
func NewClient(url string, httpClient http.Client, useragent string) *SimpleStreams {
	return &SimpleStreams{
		http:           &httpClient,
		url:            url,
		cachedProducts: map[string]*Products{},
		useragent:      useragent,
	}
}

// SimpleStreams represents a simplestream client.
type SimpleStreams struct {
	http      *http.Client
	url       string
	useragent string

	cachedStream   *Stream
	cachedProducts map[string]*Products
	cachedImages   []api.Image
	cachedAliases  []extendedAlias

	cachePath   string
	cacheExpiry time.Duration
}

// SetCache configures the on-disk cache (path is the remote's own directory within the shared cache directory).
func (s *SimpleStreams) SetCache(path string, expiry time.Duration) {
	if path != "" {
		path = filepath.Clean(path)
	}

	s.cachePath = path
	s.cacheExpiry = expiry
}

func validCacheFileName(fileName string) bool {
	return filepath.IsLocal(fileName) && !strings.ContainsAny(fileName, "/\\")
}

func (s *SimpleStreams) readCache(path string) ([]byte, bool) {
	if s.cachePath == "" || !validCacheFileName(path) {
		return nil, false
	}

	cacheLock.RLock()
	defer cacheLock.RUnlock()

	cacheName := filepath.Join(s.cachePath, path)
	if !shared.PathExists(cacheName) {
		return nil, false
	}

	fi, err := os.Stat(cacheName)
	if err != nil {
		return nil, false
	}

	body, err := os.ReadFile(cacheName)
	if err != nil {
		return nil, false
	}

	expired := time.Since(fi.ModTime()) > s.cacheExpiry

	return body, expired
}

// writeCache stores a file in the on-disk cache, evicting the oldest files of all remotes to make room.
func (s *SimpleStreams) writeCache(fileName string, body []byte) {
	if s.cachePath == "" || !validCacheFileName(fileName) {
		return
	}

	cacheLock.Lock()
	defer cacheLock.Unlock()

	cacheName := filepath.Join(s.cachePath, fileName)
	_ = os.Remove(cacheName)

	// Don't cache what can never fit.
	size := cacheFileSize(int64(len(body)))
	if size > cacheMaxSize {
		_ = os.Remove(s.cachePath)
		return
	}

	pruneCache(filepath.Dir(s.cachePath), cacheMaxSize-size)

	err := os.Mkdir(s.cachePath, 0o755)
	if err != nil && !os.IsExist(err) {
		return
	}

	tmpFile, err := os.CreateTemp(s.cachePath, ".tmp-*")
	if err != nil {
		_ = os.Remove(s.cachePath)
		return
	}

	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		_ = os.Remove(s.cachePath)
	}

	_, err = tmpFile.Write(body)
	if err != nil {
		cleanupTmp()
		return
	}

	err = tmpFile.Chmod(0o644)
	if err != nil {
		cleanupTmp()
		return
	}

	err = tmpFile.Close()
	if err != nil {
		_ = os.Remove(tmpPath)
		_ = os.Remove(s.cachePath)
		return
	}

	err = os.Rename(tmpPath, cacheName)
	if err != nil {
		_ = os.Remove(tmpPath)
		_ = os.Remove(s.cachePath)
		return
	}
}

// cacheFileSize returns the disk space accounted to a cached file (whole blocks so that small files are bounded too).
func cacheFileSize(size int64) int64 {
	return (size/4096 + 1) * 4096
}

// pruneCache removes empty per-remote directories and evicts the oldest cached files of all remotes until those left use at most maxSize.
func pruneCache(path string, maxSize int64) {
	hexDirPattern := strings.Repeat("[0-9a-f]", 64)

	// Remove any empty per-remote directories left behind.
	dirs, err := fs.Glob(os.DirFS(path), hexDirPattern)
	if err == nil {
		for _, dir := range dirs {
			_ = os.Remove(filepath.Join(path, dir))
		}
	}

	// Only consider the per-remote directories (SHA-256 of the URL).
	names, err := fs.Glob(os.DirFS(path), hexDirPattern+"/*")
	if err != nil {
		return
	}

	var total int64

	files := make(map[string]fs.FileInfo, len(names))
	for _, name := range names {
		fi, err := os.Lstat(filepath.Join(path, name))
		if err != nil {
			continue
		}

		files[name] = fi
		total += cacheFileSize(fi.Size())
	}

	// Oldest first.
	oldest := slices.SortedFunc(maps.Keys(files), func(a string, b string) int {
		return files[a].ModTime().Compare(files[b].ModTime())
	})

	for _, name := range oldest {
		if total <= maxSize {
			return
		}

		err := os.Remove(filepath.Join(path, name))
		if err != nil {
			continue
		}

		total -= cacheFileSize(files[name].Size())

		// Drop the remote's directory with its last file.
		_ = os.Remove(filepath.Join(path, filepath.Dir(name)))
	}
}

func (s *SimpleStreams) cachedDownload(path string) ([]byte, error) {
	fields := strings.Split(path, "/")
	fileName := fields[len(fields)-1]

	// Attempt to get from the cache
	cachedBody, expired := s.readCache(fileName)
	if cachedBody != nil && !expired {
		return cachedBody, nil
	}

	// Download from the source
	uri, err := shared.JoinUrls(s.url, path)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("GET", uri, nil)
	if err != nil {
		return nil, err
	}

	if s.useragent != "" {
		req.Header.Set("User-Agent", s.useragent)
	}

	r, err := s.http.Do(req)
	if err != nil {
		// On local connectivity error, return from cache anyway
		if cachedBody != nil {
			return cachedBody, nil
		}

		return nil, err
	}

	defer func() { _ = r.Body.Close() }()

	if r.StatusCode != http.StatusOK {
		// On local connectivity error, return from cache anyway
		if cachedBody != nil {
			return cachedBody, nil
		}

		return nil, fmt.Errorf("Unable to fetch %s: %s", uri, r.Status)
	}

	body, err := io.ReadAll(shared.MaxBytesReader(r.Body, cacheMaxSize))
	if err != nil {
		return nil, err
	}

	if len(body) == 0 {
		return nil, fmt.Errorf("No content in download from %q", uri)
	}

	// Attempt to store in cache
	if s.cachePath != "" {
		s.writeCache(fileName, body)
	}

	return body, nil
}

func (s *SimpleStreams) parseStream() (*Stream, error) {
	if s.cachedStream != nil {
		return s.cachedStream, nil
	}

	path := "streams/v1/index.json"
	body, err := s.cachedDownload(path)
	if err != nil {
		return nil, err
	}

	pathURL, _ := shared.JoinUrls(s.url, path)

	// Parse the idnex
	stream := Stream{}
	err = json.Unmarshal(body, &stream)
	if err != nil {
		return nil, fmt.Errorf("Failed decoding stream JSON from %q: %w", pathURL, err)
	}

	s.cachedStream = &stream

	return &stream, nil
}

func (s *SimpleStreams) parseProducts(path string) (*Products, error) {
	if s.cachedProducts[path] != nil {
		return s.cachedProducts[path], nil
	}

	body, err := s.cachedDownload(path)
	if err != nil {
		return nil, err
	}

	// Parse the idnex
	products := Products{}
	err = json.Unmarshal(body, &products)
	if err != nil {
		return nil, fmt.Errorf("Failed decoding products JSON from %q: %w", path, err)
	}

	s.cachedProducts[path] = &products

	return &products, nil
}

type extendedAlias struct {
	Name         string
	Alias        *api.ImageAliasesEntry
	Type         string
	Architecture string
}

func (s *SimpleStreams) applyAliases(images []api.Image) ([]api.Image, []extendedAlias, error) {
	aliasesList := []extendedAlias{}

	type aliasKey struct {
		name         string
		imageType    string
		architecture string
	}

	seen := map[aliasKey]struct{}{}

	// Sort the images so we tag the preferred ones
	sort.Sort(sortedImages(images))

	// Look for the default OS
	defaultOS := ""
	for k, v := range urlDefaultOS {
		if strings.HasPrefix(s.url, k) {
			defaultOS = v
			break
		}
	}

	addAlias := func(imageType string, architecture string, name string, fingerprint string) *api.ImageAlias {
		if defaultOS != "" {
			name = strings.TrimPrefix(name, fmt.Sprintf("%s/", defaultOS))
		}

		key := aliasKey{name: name, imageType: imageType, architecture: architecture}
		_, ok := seen[key]
		if ok {
			return nil
		}

		seen[key] = struct{}{}

		alias := api.ImageAliasesEntry{}
		alias.Name = name
		alias.Target = fingerprint
		alias.Type = imageType

		entry := extendedAlias{
			Name:         name,
			Type:         imageType,
			Alias:        &alias,
			Architecture: architecture,
		}

		aliasesList = append(aliasesList, entry)

		return &api.ImageAlias{Name: name}
	}

	architectureName, _ := osarch.ArchitectureGetLocal()

	newImages := []api.Image{}
	for _, image := range images {
		if image.Aliases != nil {
			// Build a new list of aliases from the provided ones
			aliases := image.Aliases
			image.Aliases = nil

			for _, entry := range aliases {
				// Short
				alias := addAlias(image.Type, image.Architecture, entry.Name, image.Fingerprint)
				if alias != nil && architectureName == image.Architecture {
					image.Aliases = append(image.Aliases, *alias)
				}

				// Medium
				alias = addAlias(image.Type, image.Architecture, fmt.Sprintf("%s/%s", entry.Name, image.Properties["architecture"]), image.Fingerprint)
				if alias != nil {
					image.Aliases = append(image.Aliases, *alias)
				}
			}
		}

		newImages = append(newImages, image)
	}

	return newImages, aliasesList, nil
}

func (s *SimpleStreams) getImages() ([]api.Image, []extendedAlias, error) {
	if s.cachedImages != nil && s.cachedAliases != nil {
		return s.cachedImages, s.cachedAliases, nil
	}

	images := []api.Image{}

	// Load the stream data
	stream, err := s.parseStream()
	if err != nil {
		return nil, nil, fmt.Errorf("Failed parsing stream: %w", err)
	}

	// Iterate through the various indices
	for _, entry := range stream.Index {
		// We only care about images
		if entry.DataType != "image-downloads" {
			continue
		}

		// No point downloading an empty image list
		if len(entry.Products) == 0 {
			continue
		}

		products, err := s.parseProducts(entry.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed parsing products: %w", err)
		}

		streamImages, _ := products.ToLXD()
		images = append(images, streamImages...)
	}

	// Setup the aliases
	images, aliases, err := s.applyAliases(images)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed applying aliases: %w", err)
	}

	s.cachedImages = images
	s.cachedAliases = aliases

	return images, aliases, nil
}

// GetFiles returns a map of files for the provided image fingerprint.
func (s *SimpleStreams) GetFiles(fingerprint string) (map[string]DownloadableFile, error) {
	// Load the main stream
	stream, err := s.parseStream()
	if err != nil {
		return nil, err
	}

	// Iterate through the various indices
	for _, entry := range stream.Index {
		// We only care about images
		if entry.DataType != "image-downloads" {
			continue
		}

		// No point downloading an empty image list
		if len(entry.Products) == 0 {
			continue
		}

		products, err := s.parseProducts(entry.Path)
		if err != nil {
			return nil, err
		}

		images, downloads := products.ToLXD()

		for _, image := range images {
			if strings.HasPrefix(image.Fingerprint, fingerprint) {
				files := map[string]DownloadableFile{}

				for _, path := range downloads[image.Fingerprint] {
					if len(path) < 4 {
						return nil, fmt.Errorf("Invalid path content: %q", path)
					}

					size, err := strconv.ParseInt(path[3], 10, 64)
					if err != nil {
						return nil, err
					}

					files[path[2]] = DownloadableFile{
						Path:   path[0],
						Sha256: path[1],
						Size:   size}
				}

				return files, nil
			}
		}
	}

	return nil, fmt.Errorf("Couldn't find the requested image for fingerprint %q", fingerprint)
}

// ListAliases returns a list of image aliases for the provided image fingerprint.
func (s *SimpleStreams) ListAliases() ([]api.ImageAliasesEntry, error) {
	_, aliasesList, err := s.getImages()
	if err != nil {
		return nil, err
	}

	// Sort the list ahead of dedup
	sort.Sort(sortedAliases(aliasesList))

	type aliasKey struct {
		name      string
		imageType string
	}

	seen := map[aliasKey]struct{}{}

	aliases := []api.ImageAliasesEntry{}
	for _, entry := range aliasesList {
		key := aliasKey{name: entry.Name, imageType: entry.Type}
		_, ok := seen[key]
		if ok {
			continue
		}

		seen[key] = struct{}{}

		aliases = append(aliases, *entry.Alias)
	}

	return aliases, nil
}

// ListImages returns a list of LXD images.
func (s *SimpleStreams) ListImages() ([]api.Image, error) {
	images, _, err := s.getImages()
	return images, err
}

// GetAlias returns a LXD ImageAliasesEntry for the provided alias name.
func (s *SimpleStreams) GetAlias(imageType string, name string) (*api.ImageAliasesEntry, error) {
	_, aliasesList, err := s.getImages()
	if err != nil {
		return nil, err
	}

	// Sort the list ahead of dedup
	sort.Sort(sortedAliases(aliasesList))

	var match *api.ImageAliasesEntry
	for _, entry := range aliasesList {
		if entry.Name != name {
			continue
		}

		if entry.Type != imageType && imageType != "" {
			continue
		}

		if match != nil {
			if match.Type != entry.Type {
				return nil, fmt.Errorf("More than one match for alias '%s'", name)
			}

			continue
		}

		match = entry.Alias
	}

	if match == nil {
		return nil, fmt.Errorf("Alias '%s' doesn't exist", name)
	}

	return match, nil
}

// GetAliasArchitectures returns a map of architecture / alias entries for an alias.
func (s *SimpleStreams) GetAliasArchitectures(imageType string, name string) (map[string]*api.ImageAliasesEntry, error) {
	aliases := map[string]*api.ImageAliasesEntry{}

	_, aliasesList, err := s.getImages()
	if err != nil {
		return nil, err
	}

	for _, entry := range aliasesList {
		if entry.Name != name {
			continue
		}

		if entry.Type != imageType && imageType != "" {
			continue
		}

		if aliases[entry.Architecture] != nil {
			return nil, fmt.Errorf("More than one match for alias '%s'", name)
		}

		aliases[entry.Architecture] = entry.Alias
	}

	if len(aliases) == 0 {
		return nil, fmt.Errorf("Alias '%s' doesn't exist", name)
	}

	return aliases, nil
}

// GetImage returns a LXD image for the provided image fingerprint.
func (s *SimpleStreams) GetImage(fingerprint string) (*api.Image, error) {
	images, _, err := s.getImages()
	if err != nil {
		return nil, err
	}

	matches := []api.Image{}

	for _, image := range images {
		if strings.HasPrefix(image.Fingerprint, fingerprint) {
			matches = append(matches, image)
		}
	}

	if len(matches) == 0 {
		return nil, fmt.Errorf("The requested image couldn't be found for fingerprint %q", fingerprint)
	} else if len(matches) > 1 {
		return nil, fmt.Errorf("More than one match for the provided partial fingerprint %q", fingerprint)
	}

	return &matches[0], nil
}
