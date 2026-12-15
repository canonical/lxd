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

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/apparmor"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/subprocess"
	"github.com/canonical/lxd/lxd/sys"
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
func archiveProcess(sysOS *sys.OS, cmd string, args []string, allowedCmds []string, inputPath string, outputPath string, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.WriteCloser) (*subprocess.Process, func(), error) {
	var cmdPaths []string
	for _, name := range append(allowedCmds, cmd) {
		path, err := exec.LookPath(name)
		if err != nil {
			return nil, nil, err
		}

		cmdPaths = append(cmdPaths, path)
	}

	name, cleanup, err := apparmor.ArchiveLoad(sysOS, inputPath, outputPath, cmdPaths)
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
func ExtractWithFds(sysOS *sys.OS, cmd string, args []string, allowedCmds []string, inputPath string, stdin io.ReadCloser, output *os.File) error {
	var buffer bytes.Buffer
	p, cleanup, err := archiveProcess(sysOS, cmd, args, allowedCmds, inputPath, output.Name(), stdin, output, &nullWriteCloser{&buffer})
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

// CompressedTarReader returns a tar reader from the supplied (optionally compressed) tarball stream.
// The unpacker arguments are those returned by DetectCompressionFile().
// The returned cancelFunc should be called when finished with reader to clean up any resources used.
// This can be done before reading to the end of the tarball if desired.
func CompressedTarReader(ctx context.Context, r io.ReadSeeker, unpacker []string, sysOS *sys.OS, _ string) (*tar.Reader, context.CancelFunc, error) {
	ctx, cancelFunc := context.WithCancel(ctx)

	_, err := r.Seek(0, io.SeekStart)
	if err != nil {
		return nil, cancelFunc, err
	}

	var tr *tar.Reader

	if len(unpacker) > 0 {
		cmdPath, err := exec.LookPath(unpacker[0])
		if err != nil {
			return nil, cancelFunc, fmt.Errorf("Failed to start unpack: Failed to find executable: %w", err)
		}

		profileName, cleanup, err := apparmor.ArchiveLoad(sysOS, "", "", []string{cmdPath})
		if err != nil {
			return nil, cancelFunc, fmt.Errorf("Failed to start unpack: Failed to load profile: %w", err)
		}

		pipeReader, pipeWriter := io.Pipe()
		p := subprocess.NewProcessWithFds(unpacker[0], unpacker[1:], io.NopCloser(r), pipeWriter, nil)
		p.SetEnv(shared.CleanTarEnv(os.Environ()))
		if profileName != "" {
			p.SetApparmor(profileName)
		}
		err = p.Start(ctx)
		if err != nil {
			cleanup()
			return nil, cancelFunc, fmt.Errorf("Failed to start unpack: Failed running: %s: %w", unpacker[0], err)
		}

		ctxCancelFunc := cancelFunc

		// Now that unpacker process has started, wrap context cancel function with one that waits for
		// the unpacker process to complete.
		cancelFunc = func() {
			ctxCancelFunc()
			_ = pipeWriter.Close()
			_, _ = p.Wait(ctx)
			cleanup()
		}

		tr = tar.NewReader(pipeReader)
	} else {
		tr = tar.NewReader(r)
	}

	return tr, cancelFunc, nil
}

// CommonTarExtractArgs returns the base GNU tar arguments shared across image
// and backup extractions into targetDir.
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
	imageVolume unpackTarget = iota
	imageRootfs
)

func tarExtractArgs(targetDir string, target unpackTarget, extractArgs []string) []string {
	args := []string{}
	// Exclude /dev.
	args = append(args,
		"--anchored",
		"--wildcards",
		"--exclude=dev/*",
		"--exclude=/dev/*",
		"--exclude=./dev/*",
	)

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

// unsquashfsVersion reads the version without opening the image. Older
// unsquashfs releases print the version but return a nonzero exit status.
func unsquashfsVersion() (int, int, error) {
	out, err := exec.Command("unsquashfs", "-version").CombinedOutput()
	var major, minor int
	_, parseErr := fmt.Sscanf(string(out), "unsquashfs version %d.%d", &major, &minor)
	if parseErr != nil {
		if err != nil {
			return 0, 0, fmt.Errorf("Failed getting unsquashfs version: %w", err)
		}
		return 0, 0, fmt.Errorf("Invalid unsquashfs version: %w", parseErr)
	}

	return major, minor, nil
}

// doUnpack unpacks the specified file to the given path.
// For image volumes and root filesystems, /dev is excluded:
//   - Security scanning will fail if device nodes are present, else static device nodes can reference host devices.
//   - Standard devices are mounted under /dev (see https://canonical.com/lxd/docs/latest/reference/standard_devices/).
//     No other devices are allowed, unless added via `unix-{char,block}` devices in instance or profile configuration.
//   - Images from the built-in "ubuntu" image registry contain device nodes (only under /dev), so these files must be
//     excluded to be compatible and pass security scans (this also simplifies the resulting filesystem).
func doUnpack(sysOS *sys.OS, file string, path string, blockBackend bool, target unpackTarget, tracker *ioprogress.ProgressTracker) error {
	extractArgs, extension, unpacker, err := shared.DetectCompression(file)
	if err != nil {
		return err
	}

	command := ""
	args := []string{}
	var allowedCmds []string
	var reader io.ReadCloser
	if strings.HasPrefix(extension, ".tar") {
		command = "tar"
		args = tarExtractArgs(path, target, extractArgs)

		f, err := os.Open(file)
		if err != nil {
			return err
		}

		defer func() { _ = f.Close() }()

		reader = f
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
	} else if strings.HasPrefix(extension, ".squashfs") {
		// unsquashfs does not support reading from stdin,
		// so ProgressTracker is not possible.
		command = "unsquashfs"
		major, minor, err := unsquashfsVersion()
		if err != nil {
			return err
		}

		args = append(args, "-f", "-d", path, "-n")
		if major > 4 || (major == 4 && minor >= 6) {
			args = append(args, "-xattrs-exclude", `^security\.selinux$`)
		} else {
			args = append(args, "-user-xattrs")
		}

		// Exclude /dev. The arguments below cover both split and unified images,
		// including dotfiles (unsquashfs globbing uses FNM_PERIOD).
		args = append(args, "-ex", "dev/*", "dev/.*")
		if target == imageVolume {
			args = append(args, "rootfs/dev/*", "rootfs/dev/.*")
		}

		args = append(args, ";")

		// Limit unsquashfs chunk size to 10% of memory and up to 256MiB (default)
		// When running on a low memory system, also disable multi-processing
		mem, err := shared.DeviceTotalMemory()
		mem = mem / 1024 / 1024 / 10
		if err == nil && mem < 256 {
			memString := strconv.FormatInt(mem, 10)
			args = append(args, "-da", memString, "-fr", memString, "-p", "1")
		}

		args = append(args, file)
	} else {
		return fmt.Errorf("Unsupported image format: %s", extension)
	}

	outputDir, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("Error opening directory: %w", err)
	}

	defer func() { _ = outputDir.Close() }()

	err = ExtractWithFds(sysOS, command, args, allowedCmds, file, reader, outputDir)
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

	err = cleanImageDevDirs(path, target)
	if err != nil {
		return err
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

// Unpack extracts image from archive.
func Unpack(file string, path string, blockBackend bool, sysOS *sys.OS, tracker *ioprogress.ProgressTracker) error {
	return doUnpack(sysOS, file, path, blockBackend, imageVolume, tracker)
}

// UnpackImageRootfs extracts a split image's guest filesystem, including its root metadata.
func UnpackImageRootfs(sysOS *sys.OS, file string, path string, blockBackend bool, tracker *ioprogress.ProgressTracker) error {
	return doUnpack(sysOS, file, path, blockBackend, imageRootfs, tracker)
}
