package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/client"
)

type fakeFileEntry struct {
	fileType string
	mode     int
	content  string
	entries  []string
}

// fakeInstanceFileServer mocks GetInstanceFile with a per-path response queue so
// tests can deterministically return a symlink on the first visit and a regular
// file on the second visit, reproducing both case-insensitive path collisions
// and duplicate entries from an untrusted agent even on case-sensitive hosts.
type fakeInstanceFileServer struct {
	lxd.InstanceServer

	files map[string][]fakeFileEntry
}

func (s *fakeInstanceFileServer) GetInstanceFile(instanceName string, p string) (io.ReadCloser, *lxd.InstanceFileResponse, error) {
	queue, ok := s.files[p]
	if !ok || len(queue) == 0 {
		return nil, nil, fmt.Errorf("Unexpected path %q", p)
	}

	entry := queue[0]
	if len(queue) > 1 {
		s.files[p] = queue[1:]
	}

	resp := &lxd.InstanceFileResponse{
		Mode:    entry.mode,
		Type:    entry.fileType,
		Entries: entry.entries,
	}

	return io.NopCloser(strings.NewReader(entry.content)), resp, nil
}

func TestRecursivePullFileSymlinks(t *testing.T) {
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret")
	err := os.WriteFile(outsideSecret, []byte("outside-original"), 0600)
	require.NoError(t, err)

	tests := []struct {
		name     string
		pullPath string
		setup    func(t *testing.T, targetDir string)
		files    map[string][]fakeFileEntry
		verify   func(t *testing.T, targetDir string)
	}{
		{
			// Previously os.OpenRoot was anchored on targetDir rather than targetDir/app
			// and case "file" followed symlinks within root, allowing "../.zshrc" to
			// overwrite sibling files in targetDir.
			name:     "planted symlink targeting sibling in parent target directory",
			pullPath: "app",
			files: map[string][]fakeFileEntry{
				"app": {
					{fileType: "directory", mode: 0755, entries: []string{"link", "link"}},
				},
				"app/link": {
					{fileType: "symlink", mode: 0777, content: "../.zshrc"},
					{fileType: "file", mode: 0644, content: "injected"},
				},
			},
			verify: func(t *testing.T, targetDir string) {
				pulledPath := filepath.Join(targetDir, "app", "link")
				fi, err := os.Lstat(pulledPath)
				require.NoError(t, err)
				assert.True(t, fi.Mode().IsRegular())

				data, err := os.ReadFile(pulledPath)
				require.NoError(t, err)
				assert.Equal(t, "injected", string(data))
			},
		},
		{
			// Exercises OS-level case folding directly when TempDir is case-insensitive
			// (e.g. macOS APFS or Windows NTFS), while remaining valid on Linux.
			name:     "case-differing symlink and file entries",
			pullPath: "app",
			files: map[string][]fakeFileEntry{
				"app": {
					{fileType: "directory", mode: 0755, entries: []string{"Link", "link"}},
				},
				"app/Link": {
					{fileType: "symlink", mode: 0777, content: "../.zshrc"},
				},
				"app/link": {
					{fileType: "file", mode: 0644, content: "injected"},
				},
			},
			verify: func(t *testing.T, targetDir string) {
				pulledPath := filepath.Join(targetDir, "app", "link")
				fi, err := os.Lstat(pulledPath)
				require.NoError(t, err)
				assert.True(t, fi.Mode().IsRegular())

				data, err := os.ReadFile(pulledPath)
				require.NoError(t, err)
				assert.Equal(t, "injected", string(data))
			},
		},
		{
			// Verifies removeExistingSymlink in case "file": narrowing OpenRoot to
			// targetDir/app alone would not stop a symlink from overwriting another
			// file inside targetDir/app itself.
			name:     "planted symlink targeting file inside pulled tree",
			pullPath: "app",
			files: map[string][]fakeFileEntry{
				"app": {
					{fileType: "directory", mode: 0755, entries: []string{"config", "sub"}},
				},
				"app/config": {
					{fileType: "file", mode: 0644, content: "trusted-config"},
				},
				"app/sub": {
					{fileType: "directory", mode: 0755, entries: []string{"link", "link"}},
				},
				"app/sub/link": {
					{fileType: "symlink", mode: 0777, content: "../config"},
					{fileType: "file", mode: 0644, content: "untrusted-data"},
				},
			},
			verify: func(t *testing.T, targetDir string) {
				cfgData, err := os.ReadFile(filepath.Join(targetDir, "app", "config"))
				require.NoError(t, err)
				assert.Equal(t, "trusted-config", string(cfgData))

				subPath := filepath.Join(targetDir, "app", "sub", "link")
				fi, err := os.Lstat(subPath)
				require.NoError(t, err)
				assert.True(t, fi.Mode().IsRegular())

				subData, err := os.ReadFile(subPath)
				require.NoError(t, err)
				assert.Equal(t, "untrusted-data", string(subData))
			},
		},
		{
			// Verifies a colliding symlink pointing outside targetDir is unlinked and
			// replaced cleanly instead of failing OpenFile with "path escapes from parent".
			name:     "planted symlink targeting path outside target directory",
			pullPath: "app",
			files: map[string][]fakeFileEntry{
				"app": {
					{fileType: "directory", mode: 0755, entries: []string{"link", "link"}},
				},
				"app/link": {
					{fileType: "symlink", mode: 0777, content: outsideSecret},
					{fileType: "file", mode: 0644, content: "replaced"},
				},
			},
			verify: func(t *testing.T, targetDir string) {
				pulledPath := filepath.Join(targetDir, "app", "link")
				fi, err := os.Lstat(pulledPath)
				require.NoError(t, err)
				assert.True(t, fi.Mode().IsRegular())

				data, err := os.ReadFile(pulledPath)
				require.NoError(t, err)
				assert.Equal(t, "replaced", string(data))
			},
		},
		{
			name:     "pre-existing symlink in destination directory",
			pullPath: "app",
			setup: func(t *testing.T, targetDir string) {
				appDir := filepath.Join(targetDir, "app")
				err := os.MkdirAll(appDir, 0755)
				require.NoError(t, err)

				err = os.Symlink("../.zshrc", filepath.Join(appDir, "existing"))
				require.NoError(t, err)
			},
			files: map[string][]fakeFileEntry{
				"app": {
					{fileType: "directory", mode: 0755, entries: []string{"existing"}},
				},
				"app/existing": {
					{fileType: "file", mode: 0640, content: "fresh"},
				},
			},
			verify: func(t *testing.T, targetDir string) {
				existingPath := filepath.Join(targetDir, "app", "existing")
				fi, err := os.Lstat(existingPath)
				require.NoError(t, err)
				assert.True(t, fi.Mode().IsRegular())

				data, err := os.ReadFile(existingPath)
				require.NoError(t, err)
				assert.Equal(t, "fresh", string(data))
			},
		},
		{
			name:     "pulling instance root directory",
			pullPath: "",
			setup: func(t *testing.T, targetDir string) {
				err := os.Symlink(outsideSecret, filepath.Join(targetDir, "existing"))
				require.NoError(t, err)
			},
			files: map[string][]fakeFileEntry{
				"": {
					{fileType: "directory", mode: 0755, entries: []string{"existing"}},
				},
				"existing": {
					{fileType: "file", mode: 0644, content: "root-file"},
				},
			},
			verify: func(t *testing.T, targetDir string) {
				existingPath := filepath.Join(targetDir, "existing")
				fi, err := os.Lstat(existingPath)
				require.NoError(t, err)
				assert.True(t, fi.Mode().IsRegular())

				data, err := os.ReadFile(existingPath)
				require.NoError(t, err)
				assert.Equal(t, "root-file", string(data))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			targetDir := t.TempDir()
			siblingCanary := filepath.Join(targetDir, ".zshrc")
			err := os.WriteFile(siblingCanary, []byte("original-zshrc"), 0600)
			require.NoError(t, err)

			if tc.setup != nil {
				tc.setup(t, targetDir)
			}

			root, err := os.OpenRoot(targetDir)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()

			cmd := &cmdFile{
				global: &cmdGlobal{
					flagQuiet: true,
				},
				flagRecursive: true,
			}

			srv := &fakeInstanceFileServer{files: tc.files}
			err = cmd.recursivePullFile(srv, "inst", tc.pullPath, root, "")
			require.NoError(t, err)

			// Verify neither the sibling file in targetDir nor the external file was modified.
			siblingData, err := os.ReadFile(siblingCanary)
			require.NoError(t, err)
			assert.Equal(t, "original-zshrc", string(siblingData))

			outsideData, err := os.ReadFile(outsideSecret)
			require.NoError(t, err)
			assert.Equal(t, "outside-original", string(outsideData))

			tc.verify(t, targetDir)
		})
	}
}

func TestRecursivePullFileStaysInsidePulledDirectory(t *testing.T) {
	tests := []struct {
		name        string
		pullPath    string
		skipWindows bool
		onlyWindows bool
		files       map[string][]fakeFileEntry
		wantErr     string
		check       func(t *testing.T, target string)
	}{
		{
			name:     "Parent directory entry is rejected",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source":     {{fileType: "directory", mode: 0o755, entries: []string{".."}}},
				".":          {{fileType: "directory", mode: 0o755, entries: []string{".."}}},
				"..":         {{fileType: "directory", mode: 0o755, entries: []string{".bashrc"}}},
				"../.bashrc": {{fileType: "file", mode: 0o644, content: "payload"}},
			},
			wantErr: `Invalid directory entry ".."`,
		},
		{
			name:     "Parent directory entry is rejected when pulling instance root",
			pullPath: "",
			files: map[string][]fakeFileEntry{
				"": {{fileType: "directory", mode: 0o755, entries: []string{".."}}},
			},
			wantErr: `Invalid directory entry ".."`,
		},
		{
			name:     "Current directory entry is rejected",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{"."}}},
			},
			wantErr: `Invalid directory entry "."`,
		},
		{
			name:     "Empty directory entry is rejected",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{""}}},
			},
			wantErr: `Invalid directory entry ""`,
		},
		{
			name:     "Root slash directory entry is rejected",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{"/"}}},
			},
			wantErr: `Invalid directory entry "/"`,
		},
		{
			name:     "Subpath directory entry is rejected",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{"a/b"}}},
			},
			wantErr: `Invalid directory entry "a/b"`,
		},
		{
			name:     "NUL byte directory entry is rejected",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{"a\x00b"}}},
			},
			wantErr: `Invalid directory entry "a\x00b"`,
		},
		{
			name:     "Hidden files and nested directories are pulled",
			pullPath: "source",
			files: map[string][]fakeFileEntry{
				"source":               {{fileType: "directory", mode: 0o755, entries: []string{".bashrc", "sub"}}},
				"source/.bashrc":       {{fileType: "file", mode: 0o644, content: "nested"}},
				"source/sub":           {{fileType: "directory", mode: 0o755, entries: []string{"hello.txt"}}},
				"source/sub/hello.txt": {{fileType: "file", mode: 0o644, content: "hello"}},
			},
			check: func(t *testing.T, target string) {
				data, err := os.ReadFile(filepath.Join(target, "source", ".bashrc"))
				require.NoError(t, err)
				assert.Equal(t, "nested", string(data))

				data, err = os.ReadFile(filepath.Join(target, "source", "sub", "hello.txt"))
				require.NoError(t, err)
				assert.Equal(t, "hello", string(data))
			},
		},
		{
			name:        "Backslash is a valid filename on Unix",
			pullPath:    "source",
			skipWindows: true,
			files: map[string][]fakeFileEntry{
				"source":         {{fileType: "directory", mode: 0o755, entries: []string{"sub"}}},
				"source/sub":     {{fileType: "directory", mode: 0o755, entries: []string{`a\b`}}},
				`source/sub/a\b`: {{fileType: "file", mode: 0o644, content: "backslash"}},
			},
			check: func(t *testing.T, target string) {
				data, err := os.ReadFile(filepath.Join(target, "source", "sub", `a\b`))
				require.NoError(t, err)
				assert.Equal(t, "backslash", string(data))
			},
		},
		{
			name:        "Backslash is rejected as a separator on Windows",
			pullPath:    "source",
			onlyWindows: true,
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{`a\b`}}},
			},
			wantErr: `Invalid directory entry "a\\b"`,
		},
		{
			name:        "Reserved device name is rejected on Windows",
			pullPath:    "source",
			onlyWindows: true,
			files: map[string][]fakeFileEntry{
				"source": {{fileType: "directory", mode: 0o755, entries: []string{"NUL"}}},
			},
			wantErr: `Invalid directory entry "NUL"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWindows && runtime.GOOS == "windows" {
				t.Skip("Not applicable on Windows")
			}

			if tc.onlyWindows && runtime.GOOS != "windows" {
				t.Skip("Windows-specific behavior")
			}

			target := t.TempDir()
			bashrc := filepath.Join(target, ".bashrc")
			require.NoError(t, os.WriteFile(bashrc, []byte("original"), 0o600))

			root, err := os.OpenRoot(target)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()

			c := &cmdFile{global: &cmdGlobal{flagQuiet: true}, flagRecursive: true}
			err = c.recursivePullFile(&fakeInstanceFileServer{files: tc.files}, "c1", tc.pullPath, root, "")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			if tc.check != nil {
				tc.check(t, target)
			}

			data, err := os.ReadFile(bashrc)
			require.NoError(t, err)
			assert.Equal(t, "original", string(data))
		})
	}
}

func Test_generateRandomString(t *testing.T) {
	str1, err1 := generateRandomString(10)
	str2, err2 := generateRandomString(10)

	if err1 != nil {
		t.Errorf("Error generating string 1: %v", err1)
	}

	if err2 != nil {
		t.Errorf("Error generating string 2: %v", err2)
	}

	if len(str1) != 10 {
		t.Errorf("Expected length 10, got %d", len(str1))
	}

	if len(str2) != 10 {
		t.Errorf("Expected length 10, got %d", len(str2))
	}

	if str1 == str2 {
		t.Errorf("Expected different strings, got identical: %s", str1)
	}
}

func Benchmark_generateRandomString(b *testing.B) {
	for b.Loop() {
		_, _ = generateRandomString(10)
	}
}
