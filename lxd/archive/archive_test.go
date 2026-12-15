package archive

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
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
