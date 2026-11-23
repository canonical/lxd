//go:build linux && cgo
// +build linux,cgo

package instancewriter

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/osroot"
)

func TestWriteFileInRoot(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, volDir, hostDir string)
		relPaths []string
		wantErr  string
		checkTar func(t *testing.T, entries map[string]tarEntry)
	}{
		{
			name: "dir symlink to absolute host path escapes root",
			setup: func(t *testing.T, volDir, hostDir string) {
				require.NoError(t, os.WriteFile(filepath.Join(hostDir, "secret"), []byte("HOST SECRET"), 0644))
				require.NoError(t, os.Symlink(hostDir, filepath.Join(volDir, "sub")))
			},
			relPaths: []string{"sub/secret"},
			wantErr:  "path escapes from parent",
		},
		{
			name: "dir symlink to relative parent host path escapes root",
			setup: func(t *testing.T, volDir, hostDir string) {
				require.NoError(t, os.WriteFile(filepath.Join(hostDir, "secret"), []byte("HOST SECRET"), 0644))
				require.NoError(t, os.Symlink(filepath.Join("..", filepath.Base(hostDir)), filepath.Join(volDir, "sub")))
			},
			relPaths: []string{"sub/secret"},
			wantErr:  "path escapes from parent",
		},
		{
			name: "normal tree with nested file, hardlink and symlink",
			setup: func(t *testing.T, volDir, _ string) {
				require.NoError(t, os.MkdirAll(filepath.Join(volDir, "dir"), 0755))
				orig := filepath.Join(volDir, "dir", "a.txt")
				require.NoError(t, os.WriteFile(orig, []byte("hello"), 0644))
				require.NoError(t, os.Link(orig, filepath.Join(volDir, "dir", "b.txt")))
				require.NoError(t, os.Symlink("/etc/hosts", filepath.Join(volDir, "link")))
			},
			checkTar: func(t *testing.T, entries map[string]tarEntry) {
				require.Contains(t, entries, "dir/a.txt")
				require.Equal(t, []byte("hello"), entries["dir/a.txt"].data)
				require.Contains(t, entries, "dir/b.txt")
				require.Equal(t, byte(tar.TypeLink), entries["dir/b.txt"].hdr.Typeflag)
				require.Equal(t, "dir/a.txt", entries["dir/b.txt"].hdr.Linkname)
				require.Contains(t, entries, "link")
				require.Equal(t, byte(tar.TypeSymlink), entries["link"].hdr.Typeflag)
				require.Equal(t, "/etc/hosts", entries["link"].hdr.Linkname)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			volDir := filepath.Join(base, "vol")
			hostDir := filepath.Join(base, "host")
			require.NoError(t, os.MkdirAll(volDir, 0755))
			require.NoError(t, os.MkdirAll(hostDir, 0755))

			tt.setup(t, volDir, hostDir)

			root, err := osroot.OpenRoot(volDir)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()

			var buf bytes.Buffer
			tw := NewInstanceTarWriter(&buf, nil)

			var writeErr error
			if len(tt.relPaths) > 0 {
				for _, rel := range tt.relPaths {
					writeErr = tw.WriteFileInRoot(rel, root, rel, true)
					if writeErr != nil {
						break
					}
				}
			} else {
				writeErr = filepath.Walk(volDir, func(p string, _ os.FileInfo, err error) error {
					if err != nil {
						return err
					}

					relPath, err := filepath.Rel(volDir, p)
					if err != nil {
						return err
					}

					name := strings.TrimPrefix(strings.TrimPrefix(p, volDir), "/")
					if name == "" {
						name = "."
					}

					return tw.WriteFileInRoot(name, root, relPath, true)
				})
			}

			_ = tw.Close()

			if tt.wantErr != "" {
				require.Error(t, writeErr)
				require.Contains(t, writeErr.Error(), tt.wantErr)
				return
			}

			require.NoError(t, writeErr)
			if tt.checkTar != nil {
				tt.checkTar(t, readTarEntries(t, &buf))
			}
		})
	}
}

type tarEntry struct {
	hdr  *tar.Header
	data []byte
}

func readTarEntries(t *testing.T, r io.Reader) map[string]tarEntry {
	t.Helper()

	entries := map[string]tarEntry{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}

		data, err := io.ReadAll(tr)
		if err != nil {
			break
		}

		entries[hdr.Name] = tarEntry{hdr: hdr, data: data}
	}

	return entries
}
