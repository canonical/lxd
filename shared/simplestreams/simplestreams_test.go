package simplestreams

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCachedDownloadBoundsCacheSize(t *testing.T) {
	oldMax := cacheMaxSize
	cacheMaxSize = 3 * 4096
	t.Cleanup(func() {
		cacheMaxSize = oldMax
	})

	payload := bytes.Repeat([]byte("a"), 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	cacheRoot := t.TempDir()

	// Unrelated files in the shared cache root must not be touched by pruning.
	unrelated := filepath.Join(cacheRoot, "instance_types.yaml")
	require.NoError(t, os.WriteFile(unrelated, []byte("keep"), 0o600))

	remoteDir := func(name string) string {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
		return filepath.Join(cacheRoot, hash)
	}

	baseTime := time.Now().Add(-10 * time.Minute)
	remotes := []string{"remote-1", "remote-2", "remote-3", "remote-4", "remote-5"}
	for i, name := range remotes {
		client := NewClient(srv.URL, *srv.Client(), "test")
		dir := remoteDir(name)
		client.SetCache(dir, time.Hour)

		body, err := client.cachedDownload("streams/v1/index.json")
		require.NoError(t, err)
		assert.Equal(t, payload, body)

		// Set deterministic increasing mtimes so eviction order is well-defined.
		mt := baseTime.Add(time.Duration(i) * time.Minute)
		require.NoError(t, os.Chtimes(filepath.Join(dir, "index.json"), mt, mt))
	}

	// Oldest two remotes should have been evicted along with their empty directories.
	for _, evicted := range remotes[:2] {
		_, err := os.Stat(remoteDir(evicted))
		assert.ErrorIs(t, err, os.ErrNotExist, "expected evicted remote dir %s to be removed", evicted)
	}

	// Newest three remotes (3 * 4096 == cacheMaxSize) should remain cached.
	for _, kept := range remotes[2:] {
		_, err := os.Stat(filepath.Join(remoteDir(kept), "index.json"))
		assert.NoError(t, err, "expected recent remote %s to remain cached", kept)
	}

	// Unrelated file in the shared cache root must still exist.
	got, err := os.ReadFile(unrelated)
	require.NoError(t, err)
	assert.Equal(t, []byte("keep"), got)
}

func TestCachedDownloadSkipsOversizedFile(t *testing.T) {
	oldMax := cacheMaxSize
	cacheMaxSize = 2 * 4096
	t.Cleanup(func() {
		cacheMaxSize = oldMax
	})

	// A payload larger than cacheMaxSize must fail during download (bounded by MaxBytesReader).
	tooLarge := bytes.Repeat([]byte("b"), 3*4096)
	srvTooLarge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tooLarge)
	}))
	defer srvTooLarge.Close()

	cacheRoot := t.TempDir()
	dir := filepath.Join(cacheRoot, fmt.Sprintf("%x", sha256.Sum256([]byte("oversized-remote"))))

	client := NewClient(srvTooLarge.URL, *srvTooLarge.Client(), "test")
	client.SetCache(dir+"/", time.Hour)

	_, err := client.cachedDownload("streams/v1/index.json")
	assert.Error(t, err)
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// A payload of exactly cacheMaxSize passes download, but its block-rounded size exceeds cacheMaxSize so it is not cached.
	exactCap := bytes.Repeat([]byte("c"), int(cacheMaxSize))
	srvExact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(exactCap)
	}))
	defer srvExact.Close()

	clientExact := NewClient(srvExact.URL, *srvExact.Client(), "test")
	clientExact.SetCache(dir, time.Hour)

	body, err := clientExact.cachedDownload("streams/v1/index.json")
	require.NoError(t, err)
	assert.Equal(t, exactCap, body)
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCacheValidationAndEmptyDirPruning(t *testing.T) {
	cacheRoot := t.TempDir()
	emptyHashDir := filepath.Join(cacheRoot, fmt.Sprintf("%x", sha256.Sum256([]byte("empty-remote"))))
	require.NoError(t, os.Mkdir(emptyHashDir, 0o755))

	activeDir := filepath.Join(cacheRoot, fmt.Sprintf("%x", sha256.Sum256([]byte("active-remote"))))
	client := NewClient("http://example.invalid", *http.DefaultClient, "test")
	// Trailing slash must be cleaned so pruneCache targets cacheRoot, not activeDir.
	client.SetCache(activeDir+"/", time.Hour)

	// Invalid file names must be ignored by writeCache and readCache.
	for _, bad := range []string{"", ".", "..", "../escape", "sub/file"} {
		client.writeCache(bad, []byte("bad"))
		body, _ := client.readCache(bad)
		assert.Nil(t, body)
	}

	_, err := os.Stat(activeDir)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// Writing a valid file prunes empty 64-hex remote directories.
	client.writeCache("index.json", []byte("ok"))
	_, err = os.Stat(emptyHashDir)
	assert.ErrorIs(t, err, os.ErrNotExist)

	body, expired := client.readCache("index.json")
	assert.Equal(t, []byte("ok"), body)
	assert.False(t, expired)
}
