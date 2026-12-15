package archive

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/sys"
)

func TestTarExtractArgs(t *testing.T) {
	dstDir := filepath.Join(t.TempDir(), "dst")

	rawArgs := tarExtractArgs(dstDir, rawVolume, []string{"-xf"})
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

	rootfsArgs := tarExtractArgs(dstDir, imageRootfs, []string{"-xf"})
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

func TestCleanImageDevDirs(t *testing.T) {
	t.Run("empties dev and rootfs/dev while preserving directories", func(t *testing.T) {
		imgDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(imgDir, "dev", "pts"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(imgDir, "rootfs", "dev", "shm"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(imgDir, "rootfs", "etc"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(imgDir, "dev", "sneaky"), []byte("x"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(imgDir, "dev", ".hidden"), []byte("x"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(imgDir, "rootfs", "dev", "sneaky-rootfs"), []byte("x"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(imgDir, "rootfs", "etc", "hostname"), []byte("c1\n"), 0o644))

		require.NoError(t, cleanImageDevDirs(imgDir, imageVolume))

		assert.DirExists(t, filepath.Join(imgDir, "dev"))
		assert.DirExists(t, filepath.Join(imgDir, "rootfs", "dev"))
		assert.NoFileExists(t, filepath.Join(imgDir, "dev", "sneaky"))
		assert.NoFileExists(t, filepath.Join(imgDir, "dev", ".hidden"))
		assert.NoDirExists(t, filepath.Join(imgDir, "dev", "pts"))
		assert.NoFileExists(t, filepath.Join(imgDir, "rootfs", "dev", "sneaky-rootfs"))
		assert.NoDirExists(t, filepath.Join(imgDir, "rootfs", "dev", "shm"))
		assert.FileExists(t, filepath.Join(imgDir, "rootfs", "etc", "hostname"))
	})

	t.Run("missing dev and rootfs are allowed", func(t *testing.T) {
		require.NoError(t, cleanImageDevDirs(t.TempDir(), imageVolume))
	})

	t.Run("rejects symlink at dev or rootfs/dev without following target", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "keep")
		require.NoError(t, os.WriteFile(outsideFile, []byte("untouched"), 0o644))

		badDevDir := t.TempDir()
		require.NoError(t, os.Symlink(outsideDir, filepath.Join(badDevDir, "dev")))
		err := cleanImageDevDirs(badDevDir, imageVolume)
		assert.ErrorContains(t, err, `Image "dev" entry is not a directory`)
		assert.FileExists(t, outsideFile)

		badRootfsDevDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(badRootfsDevDir, "rootfs"), 0o755))
		require.NoError(t, os.Symlink(outsideDir, filepath.Join(badRootfsDevDir, "rootfs", "dev")))
		require.NoError(t, cleanImageDevDirs(badRootfsDevDir, imageRootfs))
		err = cleanImageDevDirs(badRootfsDevDir, imageVolume)
		assert.ErrorContains(t, err, `Image "rootfs/dev" entry is not a directory`)
		assert.FileExists(t, outsideFile)
	})
}

// A converter can emit a complete tar stream and still report an input error.
func TestExtractSquashfsChecksConverterExit(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unsquashfs"), []byte("#!/bin/sh\necho 'unsquashfs version 4.5 (2021/07/22)'\nexit 1\n"), 0o755))
	sqfsScript := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo 'sqfs2tar (squashfs-tools-ng) 1.3.2'\n  exit 0\nfi\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"--no-xattr\" ]; then\n    echo 'unexpected --no-xattr' >&2\n    exit 99\n  fi\ndone\ncat \"$4\"\nexit 17\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sqfs2tar"), []byte(sqfsScript), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Two zero blocks form an empty tar archive that GNU tar accepts.
	input := filepath.Join(dir, "input")
	require.NoError(t, os.WriteFile(input, make([]byte, 1024), 0o600))
	output, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = output.Close() }()

	err = extractSquashfs(&state.State{OS: &sys.OS{}}, input, output, imageRootfs)
	assert.ErrorContains(t, err, "sqfs2tar")
	assert.ErrorContains(t, err, "17")
}

func TestExtractSquashfsLegacySqfs2tarOmitsXattrs(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unsquashfs"), []byte("#!/bin/sh\necho 'unsquashfs version 4.4 (2019/08/29)'\nexit 1\n"), 0o755))
	sqfsScript := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo 'sqfs2tar (squashfs-tools-ng) 0.8'\n  exit 0\nfi\nif [ \"$2\" != \"--no-xattr\" ]; then\n  echo \"expected --no-xattr, got: $*\" >&2\n  exit 98\nfi\ncat \"$5\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sqfs2tar"), []byte(sqfsScript), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	input := filepath.Join(dir, "input")
	require.NoError(t, os.WriteFile(input, make([]byte, 1024), 0o600))
	output, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = output.Close() }()

	require.NoError(t, extractSquashfs(&state.State{OS: &sys.OS{}}, input, output, imageRootfs))
}

func TestDecompressFile(t *testing.T) {
	s := &state.State{OS: &sys.OS{}}
	input := filepath.Join(t.TempDir(), "input")
	require.NoError(t, os.WriteFile(input, []byte("0123456789"), 0o600))

	tests := []struct {
		name      string
		cmd       string
		args      []string
		limit     int64
		expectOut string
		expectErr bool
	}{
		{"No limit", "cat", []string{input}, -1, "0123456789", false},
		{"Within the limit", "cat", []string{input}, 10, "0123456789", false},
		{"Over the limit", "cat", []string{input}, 9, "", true},
		{"Endless output", "yes", nil, 1024 * 1024, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			err := DecompressFile(s, tt.cmd, tt.args, input, &output, tt.limit)
			if tt.expectErr {
				require.Error(t, err)
				assert.LessOrEqual(t, int64(output.Len()), tt.limit)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectOut, output.String())
		})
	}
}
