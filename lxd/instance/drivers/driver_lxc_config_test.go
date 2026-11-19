package drivers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A "config" file present at the root of the instance volume (<lxcpath>/<name>/config, which may come from
// an untrusted image or backup) must not be loaded by liblxc.
func TestLXCNewContainerIgnoresVolumeConfig(t *testing.T) {
	lxcPath := t.TempDir()
	name := "c1"

	require.NoError(t, os.MkdirAll(filepath.Join(lxcPath, name), 0o755))

	cfg := "lxc.hook.pre-start = /bin/evil-hook\nlxc.uts.name = evil\n"
	require.NoError(t, os.WriteFile(filepath.Join(lxcPath, name, "config"), []byte(cfg), 0o600))

	cc, err := lxcNewContainer(name, lxcPath)
	require.NoError(t, err)

	defer func() { _ = cc.Release() }()

	for _, key := range []string{"lxc.hook.pre-start", "lxc.uts.name"} {
		for _, v := range cc.ConfigItem(key) {
			assert.Empty(t, v, "Config key %q was loaded from the instance volume", key)
		}
	}
}
