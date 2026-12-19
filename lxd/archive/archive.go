package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/subprocess"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
)

type nullWriteCloser struct {
	*bytes.Buffer
}

// Close closes the null IO writer.
func (nwc *nullWriteCloser) Close() error {
	return nil
}

// archiveProcess prepares a helper and returns the cleanup for its temporary profile.
func archiveProcess(s *state.State, cmd string, args []string, allowedCmds []string, inputPath string, outputPath string, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.WriteCloser) (*subprocess.Process, func(), error) {
	var cmdPaths []string
	for _, name := range append(allowedCmds, cmd) {
		path, err := exec.LookPath(name)
		if err != nil {
			return nil, nil, err
		}

		cmdPaths = append(cmdPaths, path)
	}

	name, cleanup, err := apparmor.ArchiveLoad(s.OS, inputPath, outputPath, cmdPaths)
	if err != nil {
		return nil, nil, err
	}

	if name != "" {
		args = append([]string{"-p", name, "--", cmd}, args...)
		cmd = "aa-exec"
	}

	p := subprocess.NewProcessWithFds(cmd, args, stdin, stdout, stderr)
	p.SetEnv(shared.CleanTarEnv(os.Environ()))
	return p, cleanup, nil
}

// ExtractWithFds runs an archive helper with access to its input and output.
func ExtractWithFds(s *state.State, cmd string, args []string, allowedCmds []string, inputPath string, stdin io.ReadCloser, output *os.File) error {
	var buffer bytes.Buffer
	p, cleanup, err := archiveProcess(s, cmd, args, allowedCmds, inputPath, output.Name(), stdin, output, &nullWriteCloser{&buffer})
	if err != nil {
		return fmt.Errorf("Failed preparing archive helper: %w", err)
	}

	defer cleanup()

	err = p.Start(context.TODO())
	if err != nil {
		return fmt.Errorf("Failed starting extract: Failed running %s: %w", cmd, err)
	}

	_, err = p.Wait(context.Background())
	if err != nil {
		// When the target runs out of space, tar reports a failure for every remaining file which
		// can produce megabytes of output, so drain it and only keep the cause.
		if bytes.Contains(buffer.Bytes(), []byte("No space left on device")) {
			buffer.Reset()
			buffer.WriteString("No space left on device")
		}

		return shared.NewRunError(cmd, args, err, nil, &buffer)
	}

	return nil
}

// DecompressFile runs a decompression helper on inputPath and writes its output to output, failing once more
// than limit bytes were written. A negative limit means no limit.
func DecompressFile(s *state.State, cmd string, args []string, inputPath string, output io.Writer, limit int64) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}

	defer func() { _ = reader.Close() }()

	var buffer bytes.Buffer
	p, cleanup, err := archiveProcess(s, cmd, args, nil, inputPath, "", nil, writer, &nullWriteCloser{&buffer})
	if err != nil {
		_ = writer.Close()
		return fmt.Errorf("Failed preparing archive helper: %w", err)
	}

	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Close this end of the pipe once the process holds it, so reading stops when the process exits.
	err = p.Start(ctx)
	_ = writer.Close()
	if err != nil {
		return fmt.Errorf("Failed starting decompression: Failed running %s: %w", cmd, err)
	}

	_, copyErr := io.Copy(shared.NewQuotaWriter(output, limit), reader)
	if copyErr != nil {
		cancel()
	}

	_, err = p.Wait(context.Background())
	if copyErr != nil {
		return fmt.Errorf("Failed writing decompressed data: %w", copyErr)
	}

	if err != nil {
		return shared.NewRunError(cmd, args, err, nil, &buffer)
	}

	return nil
}

// CompressedTarReader rewinds r and returns a tar reader and its cleanup function.
// A non-empty inputPath is passed to unpackers that require a named input file.
func CompressedTarReader(s *state.State, ctx context.Context, r io.ReadSeeker, unpacker []string, inputPath string) (*tar.Reader, context.CancelFunc, error) {
	_, err := r.Seek(0, io.SeekStart)
	if err != nil {
		return nil, nil, err
	}

	if len(unpacker) == 0 {
		return tar.NewReader(r), func() {}, nil
	}

	ctx, cancel := context.WithCancel(ctx)
	reader, finish, err := unpackerStream(s, ctx, unpacker, inputPath, io.NopCloser(r))
	if err != nil {
		cancel()
		return nil, nil, err
	}

	return tar.NewReader(reader), sync.OnceFunc(func() {
		cancel()
		_ = finish()
	}), nil
}

// unpackerStream starts a confined unpacker. After consuming its output, call finish
// to close the pipe, collect the exit status and unload the profile. Cancel ctx
// first if the consumer stops early.
func unpackerStream(s *state.State, ctx context.Context, unpacker []string, inputPath string, stdin io.ReadCloser) (*os.File, func() error, error) {
	args := unpacker[1:]
	if inputPath != "" {
		args = append(args, inputPath)
		stdin = nil
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = writer.Close() }()

	p, cleanup, err := archiveProcess(s, unpacker[0], args, nil, inputPath, "", stdin, writer, nil)
	if err != nil {
		_ = reader.Close()
		return nil, nil, err
	}

	err = p.Start(ctx)
	if err != nil {
		_ = reader.Close()
		cleanup()
		return nil, nil, fmt.Errorf("Failed starting %s: %w", unpacker[0], err)
	}

	return reader, func() error {
		defer cleanup()
		_ = reader.Close()
		_, err := p.Wait(context.Background())
		if err != nil {
			return fmt.Errorf("Failed running %s: %w", unpacker[0], err)
		}

		return nil
	}, nil
}

var (
	unsquashfsVersionCache sync.Map
	sqfs2tarVersionCache   sync.Map
)

// parseLeadingVersion parses up to three dot-separated numeric version components from token.
func parseLeadingVersion(token string) (major int, minor int, patch int, ok bool) {
	parts := strings.SplitN(token, ".", 3)
	if len(parts) < 2 {
		return 0, 0, 0, false
	}

	trimDigits := func(s string) string {
		for i, r := range s {
			if r < '0' || r > '9' {
				return s[:i]
			}
		}

		return s
	}

	var err error
	major, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, 0, false
	}

	minor, err = strconv.Atoi(trimDigits(parts[1]))
	if err != nil {
		return 0, 0, 0, false
	}

	if len(parts) == 3 {
		patchStr := trimDigits(parts[2])
		if patchStr != "" {
			patch, err = strconv.Atoi(patchStr)
			if err != nil {
				return 0, 0, 0, false
			}
		}
	}

	return major, minor, patch, true
}

// unsquashfsSupportsXattrsExclude reports whether an installed unsquashfs supports -xattrs-exclude (4.6+).
// Older unsquashfs releases print the version and exit with status 1.
func unsquashfsSupportsXattrsExclude() (bool, error) {
	binPath, err := exec.LookPath("unsquashfs")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return false, nil
		}

		return false, err
	}

	cached, ok := unsquashfsVersionCache.Load(binPath)
	if ok {
		supported, valid := cached.(bool)
		if valid {
			return supported, nil
		}
	}

	cmd := exec.Command(binPath, "-version")
	cmd.Env = shared.CleanTarEnv(os.Environ())
	out, err := cmd.CombinedOutput()

	_, rest, found := strings.Cut(string(out), "unsquashfs version ")
	if found {
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			major, minor, _, parsed := parseLeadingVersion(fields[0])
			if parsed {
				supported := major > 4 || (major == 4 && minor >= 6)
				unsquashfsVersionCache.Store(binPath, supported)
				return supported, nil
			}
		}
	}

	if err != nil {
		return false, fmt.Errorf("Failed getting unsquashfs version: %w", err)
	}

	return false, errors.New("Invalid unsquashfs version output")
}

// sqfs2tarSupportsXattrs reports whether sqfs2tar is new enough (1.0.2+) to decode out-of-line xattrs.
func sqfs2tarSupportsXattrs() (bool, error) {
	binPath, err := exec.LookPath("sqfs2tar")
	if err != nil {
		return false, err
	}

	cached, ok := sqfs2tarVersionCache.Load(binPath)
	if ok {
		supported, valid := cached.(bool)
		if valid {
			return supported, nil
		}
	}

	cmd := exec.Command(binPath, "--version")
	cmd.Env = shared.CleanTarEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("Failed getting sqfs2tar version: %w", err)
	}

	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "sqfs2tar" {
			continue
		}

		major, minor, patch, parsed := parseLeadingVersion(fields[len(fields)-1])
		if parsed {
			supported := major > 1 || (major == 1 && (minor > 0 || patch >= 2))
			sqfs2tarVersionCache.Store(binPath, supported)
			return supported, nil
		}
	}

	return false, errors.New("Invalid sqfs2tar version output")
}

// extractSquashfs uses unsquashfs directly when -xattrs-exclude is available (4.6+).
// Otherwise it streams the SquashFS image through sqfs2tar into GNU tar so device entries
// and security.selinux labels are excluded while preserving other supported xattrs.
func extractSquashfs(s *state.State, file string, outputDir *os.File, target unpackTarget) error {
	useUnsquashfs, err := unsquashfsSupportsXattrsExclude()
	if err != nil {
		return err
	}

	if useUnsquashfs {
		args := []string{"-f", "-d", outputDir.Name(), "-n", "-xattrs-exclude", `^security\.selinux$`}

		// Exclude /dev. The arguments below cover both split and unified images,
		// including dotfiles (unsquashfs globbing uses FNM_PERIOD).
		if target != rawVolume {
			args = append(args, "-ex", "dev/*", "dev/.*")
			if target == imageVolume {
				args = append(args, "rootfs/dev/*", "rootfs/dev/.*")
			}

			args = append(args, ";")
		}

		// Limit unsquashfs chunk size to 10% of memory and up to 256MiB (default).
		// When running on a low memory system, also disable multi-processing.
		mem, err := shared.DeviceTotalMemory()
		mem = mem / 1024 / 1024 / 10
		if err == nil && mem < 256 {
			memString := strconv.FormatInt(mem, 10)
			args = append(args, "-da", memString, "-fr", memString, "-p", "1")
		}

		args = append(args, file)
		return ExtractWithFds(s, "unsquashfs", args, nil, file, nil, outputDir)
	}

	unpacker := []string{"sqfs2tar", "--no-skip"}
	supportsXattrs, err := sqfs2tarSupportsXattrs()
	if err != nil {
		return err
	}

	if !supportsXattrs {
		// squashfs-tools-ng before 1.0.2 cannot decode out-of-line xattr values.
		unpacker = append(unpacker, "--no-xattr")
	}

	unpacker = append(unpacker, "--root-becomes", ".")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reader, finish, err := unpackerStream(s, ctx, unpacker, file, nil)
	if err != nil {
		return err
	}

	args := tarExtractArgs(outputDir.Name(), target, []string{"-xf"})
	extractErr := ExtractWithFds(s, "tar", args, nil, "", reader, outputDir)
	if extractErr != nil {
		cancel()
	}

	streamErr := finish()
	if extractErr != nil {
		return extractErr
	}

	return streamErr
}

// CommonTarExtractArgs returns the base GNU tar arguments shared across image,
// raw tarball, and backup extractions into targetDir.
func CommonTarExtractArgs(targetDir string) []string {
	return []string{
		"--restrict",
		"--force-local",
		"--no-selinux",
		"--numeric-owner",
		"--xattrs-include=*",
		"--xattrs-exclude=security.selinux",
		"-C", targetDir,
	}
}

type unpackTarget int

const (
	rawVolume unpackTarget = iota
	imageVolume
	imageRootfs
)

func tarExtractArgs(targetDir string, target unpackTarget, extractArgs []string) []string {
	args := []string{}
	if target != rawVolume {
		// Exclude /dev.
		args = append(args,
			"--anchored",
			"--wildcards",
			"--exclude=dev/*",
			"--exclude=/dev/*",
			"--exclude=./dev/*",
		)
	}

	if target == imageVolume {
		args = append(args,
			"--exclude=rootfs/dev/*",
			"--exclude=/rootfs/dev/*",
			"--exclude=./rootfs/dev/*",
		)
	}

	args = append(args, CommonTarExtractArgs(targetDir)...)
	if target == imageVolume {
		args = append(args, "--no-overwrite-dir")
	}

	args = append(args, extractArgs...)
	args = append(args, "-")

	return args
}

// doUnpack unpacks the specified file to the given path.
// For image volumes and root filesystems, /dev is excluded:
//   - Security scanning will fail if device nodes are present, else static device nodes can reference host devices.
//   - Standard devices are mounted under /dev (see https://canonical.com/lxd/docs/latest/reference/standard_devices/).
//     No other devices are allowed, unless added via `unix-{char,block}` devices in instance or profile configuration.
//   - Images from the built-in "ubuntu" image registry contain device nodes (only under /dev), so these files must be
//     excluded to be compatible and pass security scans (this also simplifies the resulting filesystem).
func doUnpack(s *state.State, file string, path string, blockBackend bool, target unpackTarget, tracker *ioprogress.ProgressTracker) error {
	extractArgs, extension, unpacker, err := shared.DetectCompression(file)
	if err != nil {
		return err
	}

	outputDir, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("Error opening directory: %w", err)
	}

	defer func() { _ = outputDir.Close() }()

	var allowedCmds []string
	switch {
	case strings.HasPrefix(extension, ".tar"):
		f, openErr := os.Open(file)
		if openErr != nil {
			return openErr
		}

		defer func() { _ = f.Close() }()

		var reader io.ReadCloser = f
		if tracker != nil {
			fsinfo, err := f.Stat()
			if err != nil {
				return err
			}

			tracker.Length = fsinfo.Size()
			reader = &ioprogress.ProgressReader{ReadCloser: f, Tracker: tracker}
		}

		// Allow supplementary commands for the unpacker to use.
		if len(unpacker) > 0 {
			allowedCmds = append(allowedCmds, unpacker[0])
		}

		args := tarExtractArgs(path, target, extractArgs)
		err = ExtractWithFds(s, "tar", args, allowedCmds, file, reader, outputDir)
	case strings.HasPrefix(extension, ".squashfs"):
		err = extractSquashfs(s, file, outputDir, target)
	default:
		return fmt.Errorf("Unsupported image format: %s", extension)
	}

	if err != nil {
		// Check if we ran out of space
		fs := unix.Statfs_t{}

		err1 := unix.Statfs(path, &fs)
		if err1 != nil {
			return err1
		}

		// Check if we're running out of space
		if int64(fs.Bfree) < 10 {
			if blockBackend {
				return errors.New("Cannot unpack image, run out of disk space (consider increasing your pool's volume.size)")
			}

			return errors.New("Cannot unpack image, run out of disk space")
		}

		logger.Warn("Unpack failed", logger.Ctx{"file": file, "allowedCmds": allowedCmds, "extension": extension, "path": path, "err": err})
		return fmt.Errorf("Unpack failed: %w", err)
	}

	if target != rawVolume {
		err = cleanImageDevDirs(path, target)
		if err != nil {
			return err
		}
	}

	// Scan the received tree for any malicious files.
	err = filesystem.SecurityScan(path, target == imageVolume)
	if err != nil {
		return err
	}

	return nil
}

// cleanImageDevDirs removes any entries extracted under dev/ or rootfs/dev/ in an unpacked image
// and rejects a non-directory entry at either location. GNU tar evaluates --exclude patterns before
// normalizing member names, so non-canonical paths such as "././dev/foo" can bypass --anchored
// --exclude rules while still landing inside dev/.
func cleanImageDevDirs(path string, target unpackTarget) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}

	defer func() { _ = root.Close() }()

	err = cleanDevDirInRoot(root, "dev", "dev")
	if err != nil {
		return err
	}

	if target == imageRootfs {
		return nil
	}

	rootfsInfo, err := root.Lstat("rootfs")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if !rootfsInfo.IsDir() {
		return nil
	}

	rootfsRoot, err := root.OpenRoot("rootfs")
	if err != nil {
		return fmt.Errorf("Failed opening image rootfs directory: %w", err)
	}

	defer func() { _ = rootfsRoot.Close() }()

	return cleanDevDirInRoot(rootfsRoot, "dev", "rootfs/dev")
}

func cleanDevDirInRoot(parent *os.Root, name string, displayPath string) error {
	info, err := parent.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	if !info.IsDir() {
		return fmt.Errorf("Image %q entry is not a directory", displayPath)
	}

	devRoot, err := parent.OpenRoot(name)
	if err != nil {
		return fmt.Errorf("Failed opening image %q directory: %w", displayPath, err)
	}

	defer func() { _ = devRoot.Close() }()

	dirFile, err := devRoot.Open(".")
	if err != nil {
		return err
	}

	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return err
	}

	for _, entry := range entries {
		err = devRoot.RemoveAll(entry.Name())
		if err != nil {
			return fmt.Errorf("Failed removing image %q entry %q: %w", displayPath, entry.Name(), err)
		}
	}

	return nil
}

// UnpackImage extracts image from archive.
func UnpackImage(s *state.State, file string, path string, blockBackend bool, tracker *ioprogress.ProgressTracker) error {
	return doUnpack(s, file, path, blockBackend, imageVolume, tracker)
}

// UnpackImageRootfs extracts a split image's guest filesystem, including its root metadata.
func UnpackImageRootfs(s *state.State, file string, path string, blockBackend bool, tracker *ioprogress.ProgressTracker) error {
	return doUnpack(s, file, path, blockBackend, imageRootfs, tracker)
}

// UnpackRaw extracts all content from archive.
func UnpackRaw(s *state.State, file string, path string, blockBackend bool, tracker *ioprogress.ProgressTracker) error {
	return doUnpack(s, file, path, blockBackend, rawVolume, tracker)
}
