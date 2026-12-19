//go:build !agent

package filesystem

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/canonical/lxd/lxd/instance/drivers/edk2"
)

// rootWrapper wraps an [os.Root] to implement [fs.FS] for use in [fs.WalkDir] in [SecurityScan].
type rootWrapper struct {
	root *os.Root
}

// Open implements [fs.FS] for the [rootWrapper].
func (r *rootWrapper) Open(name string) (fs.File, error) {
	return r.root.Open(name)
}

// isDeviceNode is extracted into a helper and passed into security scan to allow unit tests without sudo.
// Overlay whiteout files (character devices with device number 0:0) are not considered device nodes.
func isDeviceNode(info fs.FileInfo) bool {
	if info.Mode()&fs.ModeDevice == 0 {
		return false
	}

	if info.Mode()&fs.ModeCharDevice != 0 {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok && stat.Rdev == 0 {
			return false
		}
	}

	return true
}

// SecurityScan walks the filesystem tree under root and returns an error if any entry is a block or character device node.
// Overlay whiteout files (character devices with device number 0:0) are not considered device nodes.
// Symlinks are not followed. If the filesystem is an unpacked image, metadata files are checked for regularity.
func SecurityScan(root string, isImage bool) error {
	return securityScan(root, isImage, isDeviceNode)
}

func securityScan(root string, isImage bool, isDeviceNode func(info fs.FileInfo) bool) error {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}

	defer rt.Close()

	if isImage {
		err := checkMetadataFilesAreRegular(rt)
		if err != nil {
			return err
		}
	}

	w := &rootWrapper{root: rt}

	return fs.WalkDir(w, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("Failed scanning %q: %w", path, err)
		}

		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("Failed getting file info for %q: %w", path, err)
		}

		if isDeviceNode(info) {
			relPath, err := filepath.Rel(root, path)
			if err != nil {
				relPath = path
			}

			return fmt.Errorf("Untrusted file tree contains device node %q", relPath)
		}

		return nil
	})
}

// RemoveDeviceNodes walks the filesystem tree under root and removes any block or character device nodes.
// Overlay whiteout files (character devices with device number 0:0) are not removed.
// Symlinks are not followed. Errors scanning or removing an entry do not stop the removal of the others, and are
// returned together. Returns the paths (relative to root) of the removed device nodes.
func RemoveDeviceNodes(root string) ([]string, error) {
	return removeDeviceNodes(root, isDeviceNode)
}

func removeDeviceNodes(root string, isDeviceNode func(info fs.FileInfo) bool) ([]string, error) {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}

	defer rt.Close()

	var errs []error
	var deviceNodes []string
	_ = fs.WalkDir(&rootWrapper{root: rt}, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, fmt.Errorf("Failed scanning %q: %w", path, err))
			return nil
		}

		info, err := d.Info()
		if err != nil {
			errs = append(errs, fmt.Errorf("Failed getting file info for %q: %w", path, err))
			return nil
		}

		if isDeviceNode(info) {
			deviceNodes = append(deviceNodes, path)
		}

		return nil
	})

	// Remove after walking so that the tree is not modified during the walk.
	removed := make([]string, 0, len(deviceNodes))
	for _, path := range deviceNodes {
		err := rt.Remove(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("Failed removing device node %q: %w", path, err))
			continue
		}

		removed = append(removed, path)
	}

	return removed, errors.Join(errs...)
}

// checkMetadataFilesAreRegular verifies that the metadata files inside root are regular files and not symlinks.
// Missing files are allowed.
func checkMetadataFilesAreRegular(root *os.Root) error {
	// Some metadata files (e.g. backup.yaml) are not present right after unpack.
	// Therefore accept if they are missing.
	for _, name := range []string{"metadata.yaml", "backup.yaml", "root.img"} {
		info, err := root.Lstat(name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}

			return err
		}

		if !info.Mode().IsRegular() {
			return fmt.Errorf("Metadata file %q is not a regular file", name)
		}
	}

	return nil
}

// CheckMetadataFilesAreRegular verifies that the metadata files inside root are regular files and not symlinks.
// Missing files are allowed.
func CheckMetadataFilesAreRegular(root string) error {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}

	defer rt.Close()

	return checkMetadataFilesAreRegular(rt)
}

// CheckInstanceMetadata inspects the instance's metadata area (everything outside the guest rootfs) for
// entries other than directories, single-link regular files or (for VMs) a qemu.nvram symlink to a
// known EDK2 firmware vars file. When remove is true, disallowed entries are unlinked so they are
// neutralized even if the caller cannot cleanly revert. Relative paths of disallowed entries are
// returned.
// The volume is accessed through an os.Root with paths relative to instPath, so an over-long
// absolute path cannot get in the way and nothing outside the volume is touched. An entry that
// cannot be inspected or removed is reported in the returned error, but does not stop the others
// from being checked and removed.
func CheckInstanceMetadata(instPath string, isVM bool, remove bool) ([]string, error) {
	root, err := os.OpenRoot(instPath)
	if err != nil {
		return nil, err
	}

	defer func() { _ = root.Close() }()

	var disallowed []string
	var errs []error

	var walk func(dir string)
	walk = func(dir string) {
		f, err := root.Open(dir)
		if err != nil {
			errs = append(errs, err)
			return
		}

		// Go through whatever could be listed, even on error.
		entries, err := f.ReadDir(-1)
		_ = f.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("Failed listing %q: %w", dir, err))
		}

		for _, entry := range entries {
			relPath := filepath.Join(dir, entry.Name())

			info, err := root.Lstat(relPath)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			// Keep directories, but do not descend into the guest's own root filesystem.
			if info.IsDir() {
				if relPath != "rootfs" {
					walk(relPath)
				}

				continue
			}

			// Keep regular files only if they have no extra hard links (fail closed if Stat_t is unavailable).
			if info.Mode().IsRegular() {
				stat, ok := info.Sys().(*syscall.Stat_t)
				if ok && stat.Nlink <= 1 {
					continue
				}
			}

			// Keep the NVRAM symlink LXD maintains for VMs, provided it targets a known firmware vars file.
			if isVM && info.Mode()&fs.ModeSymlink != 0 && relPath == "qemu.nvram" {
				target, err := root.Readlink(relPath)
				if err == nil && edk2.IsFirmwareVarsCandidate(target) {
					continue
				}
			}

			disallowed = append(disallowed, relPath)

			if remove {
				err = root.Remove(relPath)
				if err != nil {
					errs = append(errs, err)
				}
			}
		}
	}

	walk(".")

	return disallowed, errors.Join(errs...)
}

// SanitizeReceivedVolume restores root ownership and 0100 permissions on instance volume
// mount paths, removes any volume-root LXC config file, scans the received tree for
// device nodes and irregular metadata files, and strips disallowed instance metadata entries
// after an rsync receive.
func SanitizeReceivedVolume(volMountPath string, isInstance bool, isVM bool) error {
	return sanitizeReceivedVolume(volMountPath, isInstance, isVM, 0, 0, 0o100, isDeviceNode)
}

func sanitizeReceivedVolume(volMountPath string, isInstance bool, isVM bool, uid int, gid int, instancePerm os.FileMode, isDeviceNode func(info fs.FileInfo) bool) error {
	if isInstance {
		// Restore root ownership and restrictive mode on the instance volume directory in case the
		// sender's "." entry altered them before snapshots or final mount permissions are applied.
		err := os.Chown(volMountPath, uid, gid)
		if err != nil {
			return fmt.Errorf("Failed restoring ownership of volume mount path %q: %w", volMountPath, err)
		}

		err = os.Chmod(volMountPath, instancePerm)
		if err != nil {
			return fmt.Errorf("Failed restoring permissions of volume mount path %q: %w", volMountPath, err)
		}

		err = RemoveLXCConfigFile(volMountPath)
		if err != nil {
			return err
		}
	}

	err := securityScan(volMountPath, isInstance, isDeviceNode)
	if err != nil {
		return err
	}

	if isInstance {
		disallowed, err := CheckInstanceMetadata(volMountPath, isVM, true)
		if len(disallowed) > 0 {
			err = errors.Join(fmt.Errorf("Instance metadata contained disallowed entries: %v", disallowed), err)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// isValidCRIUParentSymlink reports whether path (at relPath inside imagesDir) is a CRIU incremental
// pre-dump "parent" symlink ("<dumpDir>/parent" -> "../<prevDumpDir>") targeting a sibling dump directory.
func isValidCRIUParentSymlink(imagesDir string, path string, relPath string) bool {
	dir, base := filepath.Split(relPath)
	dir = strings.TrimSuffix(dir, string(filepath.Separator))
	if base != "parent" || dir == "" || strings.Contains(dir, string(filepath.Separator)) {
		return false
	}

	target, err := os.Readlink(path)
	if err != nil {
		return false
	}

	prevDir, ok := strings.CutPrefix(target, "../")
	if !ok || prevDir == "" || prevDir == "." || prevDir == ".." || prevDir == dir || strings.Contains(prevDir, "/") {
		return false
	}

	prevInfo, err := os.Lstat(filepath.Join(imagesDir, prevDir))
	if err != nil {
		return false
	}

	return prevInfo.IsDir()
}

// SanitizeReceivedCRIUDir restores root ownership and 0700 permissions on a received CRIU state
// directory and rejects disallowed entries (device nodes, special files, multi-link files, and
// symlinks other than a dump subdirectory's relative "parent" link to a sibling dump directory)
// after an rsync receive.
func SanitizeReceivedCRIUDir(imagesDir string) error {
	return sanitizeReceivedCRIUDir(imagesDir, 0, 0, 0o700)
}

func sanitizeReceivedCRIUDir(imagesDir string, uid int, gid int, dirPerm os.FileMode) error {
	err := os.Chown(imagesDir, uid, gid)
	if err != nil {
		return fmt.Errorf("Failed restoring ownership of CRIU state directory %q: %w", imagesDir, err)
	}

	err = os.Chmod(imagesDir, dirPerm)
	if err != nil {
		return fmt.Errorf("Failed restoring permissions of CRIU state directory %q: %w", imagesDir, err)
	}

	var disallowed []string

	err = filepath.WalkDir(imagesDir, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		info, err := os.Lstat(path)
		if err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		if info.Mode().IsRegular() {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if ok && stat.Nlink <= 1 {
				return nil
			}
		}

		relPath, err := filepath.Rel(imagesDir, path)
		if err != nil {
			return err
		}

		if info.Mode()&fs.ModeSymlink != 0 && isValidCRIUParentSymlink(imagesDir, path, relPath) {
			return nil
		}

		err = os.Remove(path)
		if err != nil {
			return err
		}

		disallowed = append(disallowed, relPath)

		return nil
	})
	if err != nil {
		return err
	}

	if len(disallowed) > 0 {
		return fmt.Errorf("CRIU state directory contained disallowed entries: %v", disallowed)
	}

	return nil
}
