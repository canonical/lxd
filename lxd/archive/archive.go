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

// ExtractWithFds runs extractor process under specific AppArmor profile.
// The allowedCmds argument specifies commands which are allowed to run by AppArmor.
// The cmd argument is automatically added to allowedCmds slice.
func ExtractWithFds(s *state.State, cmd string, args []string, allowedCmds []string, inputPath string, stdin io.ReadCloser, output *os.File) error {
	outputPath := output.Name()

	allowedCmds = append(allowedCmds, cmd)
	allowedCmdPaths := []string{}
	for _, c := range allowedCmds {
		cmdPath, err := exec.LookPath(c)
		if err != nil {
			return fmt.Errorf("Failed starting extract: Failed finding executable: %w", err)
		}

		allowedCmdPaths = append(allowedCmdPaths, cmdPath)
	}

	profileName, cleanup, err := apparmor.ArchiveLoad(s.OS, inputPath, outputPath, allowedCmdPaths)
	if err != nil {
		return fmt.Errorf("Failed starting extract: Failed loading profile: %w", err)
	}

	defer cleanup()

	var buffer bytes.Buffer
	p := subprocess.NewProcessWithFds(cmd, args, stdin, output, &nullWriteCloser{&buffer})
	p.SetEnv(shared.CleanTarEnv(os.Environ()))
	if profileName != "" {
		p.SetApparmor(profileName)
	}

	err = p.Start(context.TODO())
	if err != nil {
		return fmt.Errorf("Failed starting extract: Failed running: tar: %w", err)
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
func CompressedTarReader(s *state.State, ctx context.Context, r io.ReadSeeker, unpacker []string, _ string) (*tar.Reader, context.CancelFunc, error) {
	ctx, cancelFunc := context.WithCancel(ctx)

	_, err := r.Seek(0, io.SeekStart)
	if err != nil {
		return nil, cancelFunc, err
	}

	var tr *tar.Reader

	if len(unpacker) > 0 {
		cmdPath, err := exec.LookPath(unpacker[0])
		if err != nil {
			return nil, cancelFunc, fmt.Errorf("Failed starting unpack: Failed finding executable: %w", err)
		}

		// The unpacker reads from an io.NopCloser pipe and writes to pipeWriter, so it needs no host path rules.
		profileName, cleanupProfile, err := apparmor.ArchiveLoad(s.OS, "", "", []string{cmdPath})
		if err != nil {
			return nil, cancelFunc, fmt.Errorf("Failed starting unpack: Failed loading profile: %w", err)
		}

		pipeReader, pipeWriter := io.Pipe()
		p := subprocess.NewProcessWithFds(unpacker[0], unpacker[1:], io.NopCloser(r), pipeWriter, nil)
		p.SetEnv(shared.CleanTarEnv(os.Environ()))
		if profileName != "" {
			p.SetApparmor(profileName)
		}

		err = p.Start(ctx)
		if err != nil {
			cleanupProfile()
			return nil, cancelFunc, fmt.Errorf("Failed starting unpack: Failed running: %s: %w", unpacker[0], err)
		}

		ctxCancelFunc := cancelFunc

		// Now that unpacker process has started, wrap context cancel function with one that waits for
		// the unpacker process to complete.
		cancelFunc = func() {
			ctxCancelFunc()
			_ = pipeWriter.Close()
			_, _ = p.Wait(ctx)
			cleanupProfile()
		}

		tr = tar.NewReader(pipeReader)
	} else {
		tr = tar.NewReader(r)
	}

	return tr, cancelFunc, nil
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
func doUnpack(s *state.State, file string, path string, blockBackend bool, target unpackTarget, progressHandler ioprogress.ProgressHandler) error {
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
		if progressHandler != nil {
			fsinfo, err := f.Stat()
			if err != nil {
				return err
			}

			reader = ioprogress.NewProgressReader(f, ioprogress.WithLength(fsinfo.Size()), ioprogress.WithProgressHandler(progressHandler))
		}

		// Allow supplementary commands for the unpacker to use.
		if len(unpacker) > 0 {
			allowedCmds = append(allowedCmds, unpacker[0])
		}
	} else if strings.HasPrefix(extension, ".squashfs") {
		// unsquashfs does not support reading from stdin,
		// so ProgressTracker is not possible.
		command = "unsquashfs"
		args = append(args, "-f", "-d", path, "-n", "-xattrs-exclude", `^security\.selinux$`)

		// Exclude /dev. The arguments below cover both split and unified images,
		// including dotfiles (unsquashfs globbing uses FNM_PERIOD).
		if target != rawVolume {
			args = append(args, "-ex", "dev/*", "dev/.*")
			if target == imageVolume {
				args = append(args, "rootfs/dev/*", "rootfs/dev/.*")
			}

			args = append(args, ";")
		}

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

	err = ExtractWithFds(s, command, args, allowedCmds, file, reader, outputDir)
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
func UnpackImage(s *state.State, file string, path string, blockBackend bool, progressHandler ioprogress.ProgressHandler) error {
	return doUnpack(s, file, path, blockBackend, imageVolume, progressHandler)
}

// UnpackImageRootfs extracts a split image's guest filesystem, including its root metadata.
func UnpackImageRootfs(s *state.State, file string, path string, blockBackend bool, progressHandler ioprogress.ProgressHandler) error {
	return doUnpack(s, file, path, blockBackend, imageRootfs, progressHandler)
}

// UnpackRaw extracts all content from archive.
func UnpackRaw(s *state.State, file string, path string, blockBackend bool, progressHandler ioprogress.ProgressHandler) error {
	return doUnpack(s, file, path, blockBackend, rawVolume, progressHandler)
}
