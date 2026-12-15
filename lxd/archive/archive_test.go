package archive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/sys"
)

func TestTarExtractArgs(t *testing.T) {
	dstDir := filepath.Join(t.TempDir(), "dst")

	rootfsArgs := tarExtractArgs(dstDir, imageRootfs, []string{"-xf"})
	for _, want := range []string{
		"--restrict",
		"--force-local",
		"--no-selinux",
		"--numeric-owner",
		"--xattrs-include=*",
		"--xattrs-exclude=security.selinux",
		"-C",
		dstDir,
		"-xf",
		"-",
	} {
		assert.Contains(t, rootfsArgs, want)
	}

	assert.NotContains(t, rootfsArgs, "--no-overwrite-dir")
	assert.NotContains(t, rootfsArgs, "--exclude=rootfs/dev/*")
	assert.Contains(t, rootfsArgs, "--exclude=dev/*")

	imgArgs := tarExtractArgs(dstDir, imageVolume, []string{"--gzip", "-xf"})
	for _, want := range []string{
		"--anchored",
		"--wildcards",
		"--exclude=dev/*",
		"--exclude=rootfs/dev/*",
		"--no-overwrite-dir",
	} {
		assert.Contains(t, imgArgs, want)
	}
}

// A converter can emit a complete tar stream and still report an input error.
func TestExtractSquashfsChecksConverterExit(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unsquashfs"), []byte("#!/bin/sh\necho unsquashfs version 4.4\nexit 1\n"), 0755))
	path := filepath.Join(dir, "sqfs2tar")
	err := os.WriteFile(path, []byte("#!/bin/sh\ncat \"$5\"\nexit 17\n"), 0755)
	require.NoError(t, err)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Two zero blocks form an empty tar archive that GNU tar accepts.
	input := filepath.Join(dir, "input")
	require.NoError(t, os.WriteFile(input, make([]byte, 1024), 0600))
	output, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = output.Close() }()

	err = extractSquashfs(&sys.OS{}, input, output, imageRootfs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sqfs2tar")
	assert.Contains(t, err.Error(), "exit status 17")
}
