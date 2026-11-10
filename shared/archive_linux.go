package shared

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/osroot"
)

// Unpack extracts image from archive.
// /dev is excluded:
//   - Security scanning of the unpacked tree (performed by the caller) will fail if device nodes are present, else
//     static device nodes can reference host devices.
//   - Standard devices are mounted under /dev by LXD. No other devices are allowed, unless added via
//     `unix-{char,block}` devices in instance or profile configuration.
//   - Images from the built-in "ubuntu" image registry contain device nodes (only under /dev), so these files must be
//     excluded to be compatible and pass security scans (this also simplifies the resulting filesystem).
func Unpack(file string, path string, blockBackend bool, runningInUserns bool, tracker *ioprogress.ProgressTracker) error {
	extractArgs, extension, _, err := DetectCompression(file)
	if err != nil {
		return err
	}

	command := ""
	args := []string{}
	clearDev := false
	var reader io.Reader
	if strings.HasPrefix(extension, ".tar") {
		command = "tar"

		// Exclude /dev.
		args = append(args, "--anchored")
		args = append(args, "--wildcards")
		args = append(args, "--exclude=dev/*")
		args = append(args, "--exclude=/dev/*")
		args = append(args, "--exclude=./dev/*")
		args = append(args, "--exclude=rootfs/dev/*")
		args = append(args, "--exclude=/rootfs/dev/*")
		args = append(args, "--exclude=./rootfs/dev/*")

		args = append(args, "--restrict", "--force-local")
		args = append(args, "-C", path, "--numeric-owner", "--xattrs-include=*")
		args = append(args, extractArgs...)
		args = append(args, "-")

		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()

		reader = f

		// Attach the ProgressTracker if supplied.
		if tracker != nil {
			fsinfo, err := f.Stat()
			if err != nil {
				return err
			}

			tracker.Length = fsinfo.Size()
			reader = &ioprogress.ProgressReader{
				ReadCloser: f,
				Tracker:    tracker,
			}
		}
	} else if strings.HasPrefix(extension, ".squashfs") {
		// unsquashfs does not support reading from stdin,
		// so ProgressTracker is not possible.
		command = "unsquashfs"
		args = append(args, "-f", "-d", path, "-n")

		// Exclude /dev. The arguments below cover both split and unified images.
		// Older versions of unsquashfs do not support exclusion, so /dev is cleared after unpacking instead.
		if unsquashfsSupportsExcludeList() {
			args = append(args, "-ex", "dev/*", "rootfs/dev/*", ";")
		} else {
			clearDev = true
		}

		// Limit unsquashfs chunk size to 10% of memory and up to 256MB (default)
		// When running on a low memory system, also disable multi-processing
		mem, err := DeviceTotalMemory()
		mem = mem / 1024 / 1024 / 10
		if err == nil && mem < 256 {
			args = append(args, "-da", fmt.Sprintf("%d", mem), "-fr", fmt.Sprintf("%d", mem), "-p", "1")
		}

		args = append(args, file)
	} else {
		return fmt.Errorf("Unsupported image format: %s", extension)
	}

	err = RunCommandWithFds(reader, nil, command, args...)
	if err != nil {
		// We can't create char/block devices in unpriv containers so ignore related errors.
		if runningInUserns && command == "unsquashfs" {
			runError, ok := err.(RunError)
			if !ok || runError.Stderr == "" {
				return err
			}

			// Confirm that all errors are related to character or block devices.
			found := false
			for _, line := range strings.Split(runError.Stderr, "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}

				if !strings.Contains(line, "failed to create block device") {
					continue
				}

				if !strings.Contains(line, "failed to create character device") {
					continue
				}

				// We found an actual error.
				found = true
			}

			if !found {
				// All good, assume everything unpacked.
				if clearDev {
					return unpackClearDev(path)
				}

				return nil
			}
		}

		// Check if we ran out of space
		fs := unix.Statfs_t{}

		err1 := unix.Statfs(path, &fs)
		if err1 != nil {
			return err1
		}

		// Check if we're running out of space
		if int64(fs.Bfree) < 10 {
			if blockBackend {
				return fmt.Errorf("Unable to unpack image, run out of disk space (consider increasing your pool's volume.size)")
			} else {
				return fmt.Errorf("Unable to unpack image, run out of disk space")
			}
		}

		logger.Debugf("Unpacking failed")
		logger.Debugf(err.Error())
		return fmt.Errorf("Unpack failed, %s.", err)
	}

	if clearDev {
		return unpackClearDev(path)
	}

	return nil
}

// unsquashfsSupportsExcludeList returns true if unsquashfs supports the -ex[clude-list] option (added in 4.6).
func unsquashfsSupportsExcludeList() bool {
	// The output is of the form "unsquashfs version 4.6.1 (2023/03/25)".
	out, _ := exec.Command("unsquashfs", "-version").CombinedOutput()
	fields := strings.Fields(string(out))
	for i := 0; i < len(fields)-1; i++ {
		if fields[i] != "version" {
			continue
		}

		parts := strings.SplitN(fields[i+1], ".", 3)
		if len(parts) < 2 {
			return false
		}

		major, err := strconv.Atoi(parts[0])
		if err != nil {
			return false
		}

		minor, err := strconv.Atoi(strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
		if err != nil {
			return false
		}

		return major > 4 || (major == 4 && minor >= 6)
	}

	return false
}

// unpackClearDev removes the contents of the dev and rootfs/dev directories inside the unpacked tree at
// unpackPath. This is equivalent to excluding them from the unpack, which covers both split and unified images.
func unpackClearDev(unpackPath string) error {
	root, err := osroot.OpenRoot(unpackPath)
	if err != nil {
		return err
	}

	defer func() { _ = root.Close() }()

	for _, dir := range []string{"dev", "rootfs/dev"} {
		info, err := root.Lstat(dir)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, unix.ENOTDIR) {
				continue
			}

			return err
		}

		if !info.IsDir() {
			continue
		}

		f, err := root.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}

		names, err := f.Readdirnames(-1)
		_ = f.Close()
		if err != nil {
			return err
		}

		for _, name := range names {
			err = root.RemoveAll(path.Join(dir, name))
			if err != nil {
				return err
			}
		}
	}

	return nil
}
