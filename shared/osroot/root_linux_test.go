package osroot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setup returns a root directory containing:
//
//	dir/file          "inside"
//	dir/sub/
//	link-in      -> dir/file
//	link-dir     -> dir
//	link-up      -> ../outside
//	link-abs     -> <outside>/secret
//	link-dangle  -> dir/new
//	link-loop    -> link-loop
//
// and a sibling "outside" directory holding "secret".
func setup(t *testing.T) (string, string) {
	t.Helper()

	base := t.TempDir()
	rootDir := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")

	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, "dir", "sub"), 0755))
	require.NoError(t, os.MkdirAll(outside, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "dir", "file"), []byte("inside"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0644))

	links := map[string]string{
		"link-in":     "dir/file",
		"link-dir":    "dir",
		"link-up":     "../outside",
		"link-abs":    filepath.Join(outside, "secret"),
		"link-dangle": "dir/new",
		"link-loop":   "link-loop",
	}

	for name, target := range links {
		require.NoError(t, os.Symlink(target, filepath.Join(rootDir, name)))
	}

	return rootDir, outside
}

func openRoot(t *testing.T, dir string) *Root {
	t.Helper()

	root, err := OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return root
}

func requireEscape(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "path escapes from parent")
}

func TestOpenConfinement(t *testing.T) {
	rootDir, _ := setup(t)
	root := openRoot(t, rootDir)

	tests := []struct {
		name    string
		path    string
		want    string
		escapes bool
	}{
		{name: "Plain file", path: "dir/file", want: "inside"},
		{name: "Dot dot inside root", path: "dir/sub/../file", want: "inside"},
		{name: "Symlink inside root", path: "link-in", want: "inside"},
		{name: "Symlinked directory inside root", path: "link-dir/file", want: "inside"},
		{name: "Dot dot out of root", path: "../outside/secret", escapes: true},
		{name: "Dot dot out of root after descending", path: "dir/../../outside/secret", escapes: true},
		{name: "Absolute path", path: "/etc/passwd", escapes: true},
		{name: "Relative symlink out of root", path: "link-up/secret", escapes: true},
		{name: "Absolute symlink", path: "link-abs", escapes: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := root.Open(tt.path)
			if tt.escapes {
				requireEscape(t, err)
				assert.True(t, strings.HasPrefix(err.Error(), "openat "+tt.path+": "), err.Error())
				return
			}

			require.NoError(t, err)
			defer func() { _ = f.Close() }()

			buf := make([]byte, 64)
			n, _ := f.Read(buf)
			assert.Equal(t, tt.want, string(buf[:n]))
		})
	}
}

func TestOpenFileFlags(t *testing.T) {
	rootDir, outside := setup(t)
	root := openRoot(t, rootDir)

	// Creating through a dangling symlink creates its target inside the root.
	f, err := root.OpenFile("link-dangle", os.O_WRONLY|os.O_CREATE, 0600)
	require.NoError(t, err)
	_ = f.Close()
	assert.FileExists(t, filepath.Join(rootDir, "dir", "new"))

	// O_NOFOLLOW and O_EXCL refuse a final symlink.
	_, err = root.OpenFile("link-in", os.O_RDONLY|0x20000, 0)
	require.Error(t, err)
	_, err = root.OpenFile("link-in", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.ErrorIs(t, err, fs.ErrExist)

	// A symlink loop fails rather than spinning.
	_, err = root.Open("link-loop")
	require.Error(t, err)

	// Creating through a symlink that leaves the root does not touch the outside file.
	_, err = root.OpenFile("link-abs", os.O_WRONLY|os.O_TRUNC, 0)
	requireEscape(t, err)
	content, err := os.ReadFile(filepath.Join(outside, "secret"))
	require.NoError(t, err)
	assert.Equal(t, "secret", string(content))
}

func TestStatAndLstat(t *testing.T) {
	rootDir, _ := setup(t)
	root := openRoot(t, rootDir)

	info, err := root.Stat("link-in")
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	assert.Equal(t, int64(len("inside")), info.Size())

	info, err = root.Lstat("link-in")
	require.NoError(t, err)
	assert.Equal(t, fs.ModeSymlink, info.Mode().Type())
	assert.Equal(t, "link-in", info.Name())

	// Lstat of an escaping symlink describes the link without following it.
	info, err = root.Lstat("link-abs")
	require.NoError(t, err)
	assert.Equal(t, fs.ModeSymlink, info.Mode().Type())

	_, err = root.Stat("link-abs")
	requireEscape(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "statat link-abs: "), err.Error())

	_, err = root.Stat("missing")
	require.ErrorIs(t, err, fs.ErrNotExist)

	info, err = root.Stat(".")
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	target, err := root.Readlink("link-up")
	require.NoError(t, err)
	assert.Equal(t, "../outside", target)
}

func TestMkdirSymlinkRemove(t *testing.T) {
	rootDir, outside := setup(t)
	root := openRoot(t, rootDir)

	require.NoError(t, root.Mkdir("dir/made", 0700))
	require.ErrorIs(t, root.Mkdir("dir/made", 0700), fs.ErrExist)
	require.NoError(t, root.MkdirAll("link-dir/a/b", 0755))
	assert.DirExists(t, filepath.Join(rootDir, "dir", "a", "b"))
	requireEscape(t, root.MkdirAll("link-up/a", 0755))
	assert.NoDirExists(t, filepath.Join(outside, "a"))

	require.NoError(t, root.Symlink("/anywhere", "dir/sym"))
	target, err := os.Readlink(filepath.Join(rootDir, "dir", "sym"))
	require.NoError(t, err)
	assert.Equal(t, "/anywhere", target)

	// Remove deletes a symlink, never its target.
	require.NoError(t, root.Remove("link-abs"))
	assert.FileExists(t, filepath.Join(outside, "secret"))
	require.NoError(t, root.Remove("dir/made"))
	require.Error(t, root.Remove("dir/sub/.."))
	requireEscape(t, root.Remove("link-up/secret"))
	assert.FileExists(t, filepath.Join(outside, "secret"))
}

func TestRemoveAll(t *testing.T) {
	rootDir, outside := setup(t)
	root := openRoot(t, rootDir)

	// A symlink to a directory outside, nested in the tree, is removed but not descended into.
	require.NoError(t, os.Symlink(outside, filepath.Join(rootDir, "dir", "sub", "out")))
	require.NoError(t, root.RemoveAll("dir"))
	assert.NoDirExists(t, filepath.Join(rootDir, "dir"))
	assert.FileExists(t, filepath.Join(outside, "secret"))

	requireEscape(t, root.RemoveAll("link-up/secret"))

	// Removing the symlink itself leaves the outside directory alone.
	require.NoError(t, root.RemoveAll("link-up"))
	assert.FileExists(t, filepath.Join(outside, "secret"))

	require.NoError(t, root.RemoveAll("missing"))
	require.Error(t, root.RemoveAll("."))
}

func TestMetadataOperations(t *testing.T) {
	rootDir, outside := setup(t)
	root := openRoot(t, rootDir)

	require.NoError(t, root.Chmod("link-in", 0600))
	info, err := os.Stat(filepath.Join(rootDir, "dir", "file"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0600), info.Mode().Perm())

	requireEscape(t, root.Chmod("link-abs", 0600))
	info, err = os.Stat(filepath.Join(outside, "secret"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0644), info.Mode().Perm())

	mtime := time.Unix(1000000000, 0)
	require.NoError(t, root.Chtimes("link-dir/file", time.Time{}, mtime))
	info, err = os.Stat(filepath.Join(rootDir, "dir", "file"))
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(mtime))
	requireEscape(t, root.Chtimes("link-abs", mtime, mtime))

	// Changing ownership to the current owner works unprivileged.
	uid, gid := os.Getuid(), os.Getgid()
	require.NoError(t, root.Chown("link-in", uid, gid))
	require.NoError(t, root.Lchown("link-abs", uid, gid))
	requireEscape(t, root.Chown("link-abs", uid, gid))
}

func TestOpenRootAndFS(t *testing.T) {
	rootDir, _ := setup(t)
	root := openRoot(t, rootDir)

	sub, err := root.OpenRoot("link-dir")
	require.NoError(t, err)
	defer func() { _ = sub.Close() }()
	assert.Equal(t, filepath.Join(rootDir, "link-dir"), sub.Name())

	// The new root is confined to the directory, so ".." no longer reaches the parent root.
	_, err = sub.Open("../link-in")
	requireEscape(t, err)

	content, err := fs.ReadFile(sub.FS(), "file")
	require.NoError(t, err)
	assert.Equal(t, "inside", string(content))

	entries, err := fs.ReadDir(root.FS(), "dir")
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	assert.ElementsMatch(t, []string{"file", "sub"}, names)

	_, err = root.FS().Open("/abs")
	require.Error(t, err)

	_, err = root.OpenRoot("link-up")
	requireEscape(t, err)

	require.NoError(t, sub.Close())
	_, err = sub.Open("file")
	require.True(t, errors.Is(err, os.ErrClosed))
}

func TestConcurrentClose(t *testing.T) {
	rootDir, _ := setup(t)

	for i := 0; i < 16; i++ {
		root, err := OpenRoot(rootDir)
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup

		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start

				for j := 0; j < 20; j++ {
					_, statErr := root.Stat("dir/file")
					if statErr != nil {
						assert.ErrorIs(t, statErr, os.ErrClosed)
						return
					}

					f, openErr := root.Open("link-in")
					if openErr != nil {
						assert.ErrorIs(t, openErr, os.ErrClosed)
						return
					}

					_ = f.Close()
				}
			}()
		}

		for c := 0; c < 2; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				assert.NoError(t, root.Close())
			}()
		}

		close(start)
		wg.Wait()

		_, err = root.Open("dir/file")
		require.ErrorIs(t, err, os.ErrClosed)
	}
}
