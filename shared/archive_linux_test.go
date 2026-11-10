package shared

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func archiveTestWriteFile(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0755)
	require.NoError(t, err)

	err = os.WriteFile(path, []byte("test"), 0644)
	require.NoError(t, err)
}

func TestUnpackClearDev(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()

	archiveTestWriteFile(t, filepath.Join(dir, "dev", "a"))
	archiveTestWriteFile(t, filepath.Join(dir, "rootfs", "dev", "b", "c"))
	archiveTestWriteFile(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
	archiveTestWriteFile(t, filepath.Join(dir, "rootfs", "usr", "dev", "d"))
	archiveTestWriteFile(t, filepath.Join(outside, "e"))

	err := unpackClearDev(dir)
	require.NoError(t, err)

	for _, dev := range []string{"dev", "rootfs/dev"} {
		entries, err := os.ReadDir(filepath.Join(dir, dev))
		require.NoError(t, err)
		require.Empty(t, entries)
	}

	require.FileExists(t, filepath.Join(dir, "rootfs", "etc", "hostname"))
	require.FileExists(t, filepath.Join(dir, "rootfs", "usr", "dev", "d"))

	// A symlinked dev directory is not followed.
	err = os.RemoveAll(filepath.Join(dir, "dev"))
	require.NoError(t, err)

	err = os.Symlink(outside, filepath.Join(dir, "dev"))
	require.NoError(t, err)

	err = unpackClearDev(dir)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(outside, "e"))

	// Missing dev directories are ignored.
	err = unpackClearDev(t.TempDir())
	require.NoError(t, err)
}

func TestUnpackSquashfsExcludesDev(t *testing.T) {
	_, err := exec.LookPath("mksquashfs")
	if err != nil {
		t.Skip("mksquashfs is not available")
	}

	_, err = exec.LookPath("unsquashfs")
	if err != nil {
		t.Skip("unsquashfs is not available")
	}

	src := t.TempDir()
	archiveTestWriteFile(t, filepath.Join(src, "metadata.yaml"))
	archiveTestWriteFile(t, filepath.Join(src, "rootfs", "dev", "a"))
	archiveTestWriteFile(t, filepath.Join(src, "rootfs", "etc", "hostname"))

	image := filepath.Join(t.TempDir(), "image.squashfs")
	_, err = RunCommand("mksquashfs", src, image, "-noappend", "-quiet")
	require.NoError(t, err)

	dst := t.TempDir()
	err = Unpack(image, dst, false, false, nil)
	require.NoError(t, err)

	require.FileExists(t, filepath.Join(dst, "metadata.yaml"))
	require.FileExists(t, filepath.Join(dst, "rootfs", "etc", "hostname"))
	require.NoFileExists(t, filepath.Join(dst, "rootfs", "dev", "a"))
}
