package archive

import (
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
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
)

// archiveProcess prepares a helper and returns the cleanup for its temporary profile.
func archiveProcess(ctx context.Context, sysOS *sys.OS, cmd string, args []string, allowedCmds []string, inputPath string, outputPath string, stdin io.Reader, stdout io.Writer, stderr io.Writer) (*exec.Cmd, func(), error) {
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

	p := exec.CommandContext(ctx, cmd, args...)
	p.Stdin = stdin
	p.Stdout = stdout
	p.Stderr = stderr
	p.Env = shared.CleanTarEnv(os.Environ())
	return p, cleanup, nil
}

// ExtractWithFds runs an archive helper with access to its input and output.
func ExtractWithFds(sysOS *sys.OS, cmd string, args []string, allowedCmds []string, inputPath string, stdin io.ReadCloser, output *os.File) error {
	var buffer bytes.Buffer
	p, cleanup, err := archiveProcess(context.Background(), sysOS, cmd, args, allowedCmds, inputPath, output.Name(), stdin, output, &buffer)
	if err != nil {
		return fmt.Errorf("Failed preparing archive helper: %w", err)
	}

	defer cleanup()

	err = p.Start()
	if err != nil {
		return fmt.Errorf("Failed starting extract: Failed running %s: %w", cmd, err)
	}

	err = p.Wait()
	if err != nil {
		// When the target runs out of space, tar reports a failure for every remaining file which
		// can produce megabytes of output, so drain it and only keep the cause.
		if bytes.Contains(buffer.Bytes(), []byte("No space left on device")) {
			buffer.Reset()
			buffer.WriteString("No space left on device")
		}

		return fmt.Errorf("Failed running %s: %w (%s)", cmd, err, buffer.String())
	}

	return nil
}

// unpackerStream starts a confined unpacker. After consuming its output, call finish
// to close the pipe, collect the exit status and unload the profile. Cancel ctx
// first if the consumer stops early.
func unpackerStream(sysOS *sys.OS, ctx context.Context, unpacker []string, inputPath string, stdin io.ReadCloser) (*os.File, func() error, error) {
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

	p, cleanup, err := archiveProcess(ctx, sysOS, unpacker[0], args, nil, inputPath, "", stdin, writer, nil)
	if err != nil {
		_ = reader.Close()
		return nil, nil, err
	}

	err = p.Start()
	if err != nil {
		_ = reader.Close()
		cleanup()
		return nil, nil, fmt.Errorf("Failed starting %s: %w", unpacker[0], err)
	}

	return reader, func() error {
		defer cleanup()
		_ = reader.Close()
		err := p.Wait()
		if err != nil {
			return fmt.Errorf("Failed running %s: %w", unpacker[0], err)
		}

		return nil
	}, nil
}

// extractSquashfs uses native path exclusions when available. On core20,
// sqfs2tar reads the image and GNU tar excludes device entries before writing.
func extractSquashfs(sysOS *sys.OS, file string, outputDir *os.File, target unpackTarget) error {
	major, minor, err := unsquashfsVersion()
	if err != nil {
		return err
	}

	if major > 4 || (major == 4 && minor >= 5) {
		args := []string{"-f", "-d", outputDir.Name(), "-n"}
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
		return ExtractWithFds(sysOS, "unsquashfs", args, nil, file, nil, outputDir)
	}

	// Include the guest root inode. The bundled sqfs2tar cannot decode all
	// out-of-line xattr values, so omit xattrs before producing the tar stream.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reader, finish, err := unpackerStream(sysOS, ctx, []string{"sqfs2tar", "--no-skip", "--no-xattr", "--root-becomes", "."}, file, nil)
	if err != nil {
		return err
	}

	args := tarExtractArgs(outputDir.Name(), target, []string{"-xf"})
	extractErr := ExtractWithFds(sysOS, "tar", args, nil, "", reader, outputDir)
	if extractErr != nil {
		cancel()
	}

	streamErr := finish()
	if extractErr != nil {
		return extractErr
	}

	return streamErr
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
		err = ExtractWithFds(sysOS, "tar", args, allowedCmds, file, reader, outputDir)
	case strings.HasPrefix(extension, ".squashfs"):
		err = extractSquashfs(sysOS, file, outputDir, target)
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

		logger.Warnf("Unpack failed for %q: %v", file, err)
		return fmt.Errorf("Unpack failed: %w", err)
	}

	// Scan the received tree for any malicious files.
	err = filesystem.SecurityScan(path, target == imageVolume)
	if err != nil {
		return err
	}

	return nil
}

// UnpackImage extracts image from archive.
func UnpackImage(sysOS *sys.OS, file string, path string, blockBackend bool, tracker *ioprogress.ProgressTracker) error {
	return doUnpack(sysOS, file, path, blockBackend, imageVolume, tracker)
}
