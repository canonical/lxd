package archive

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTarExtractArgs(t *testing.T) {
	dstDir := filepath.Join(t.TempDir(), "dst")

	rawArgs := tarExtractArgs(dstDir, false, []string{"-xf"})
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
		assert.Contains(t, rawArgs, want)
	}

	assert.NotContains(t, rawArgs, "--exclude=dev/*")
	assert.NotContains(t, rawArgs, "--no-overwrite-dir")

	imgArgs := tarExtractArgs(dstDir, true, []string{"--gzip", "-xf"})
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
