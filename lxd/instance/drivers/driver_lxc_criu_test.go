package drivers

import (
	"os"
	"path/filepath"
	"testing"

	liblxc "github.com/lxc/go-lxc"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/shared/api"
)

// newCRIUTestInstance returns a minimal container whose paths are under a temporary LXD_DIR.
func newCRIUTestInstance(t *testing.T, projectConfig map[string]string) *lxc {
	t.Helper()

	t.Setenv("LXD_DIR", t.TempDir())

	d := &lxc{
		common: common{
			dbType:  instancetype.Container,
			name:    "c1",
			project: api.Project{Name: api.ProjectDefaultName, Config: projectConfig},
		},
	}

	for _, dir := range []string{d.Path(), d.LogPath()} {
		require.NoError(t, os.MkdirAll(dir, 0700))
	}

	return d
}

// TestMigrateRestrictedProject checks that CRIU only runs in a restricted project that allows low-level options.
func TestMigrateRestrictedProject(t *testing.T) {
	cmds := map[string]uint{
		"pre-dump": liblxc.MIGRATE_PRE_DUMP,
		"dump":     liblxc.MIGRATE_DUMP,
		"restore":  liblxc.MIGRATE_RESTORE,
	}

	tests := []struct {
		name      string
		config    map[string]string
		forbidden bool
	}{
		{name: "Restricted", config: map[string]string{"restricted": "true"}, forbidden: true},
		{name: "Low-level options blocked", config: map[string]string{"restricted": "true", "restricted.containers.lowlevel": "block"}, forbidden: true},
		{name: "Low-level options allowed", config: map[string]string{"restricted": "true", "restricted.containers.lowlevel": "allow"}},
	}

	for _, tt := range tests {
		for name, cmd := range cmds {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				d := newCRIUTestInstance(t, tt.config)

				// Without CRIU in PATH, an allowed operation stops at the lookup.
				t.Setenv("PATH", t.TempDir())

				err := d.migrate(&instance.CriuMigrationArgs{Cmd: cmd, StateDir: d.StatePath(), Function: "snapshot"})
				if tt.forbidden {
					require.ErrorContains(t, err, "forbidden in restricted projects")

					return
				}

				require.ErrorIs(t, err, migration.ErrNoLiveMigration)
			})
		}
	}
}

// TestCRIULogFiles checks that CRIU logs are only read from regular files inside the state directory.
func TestCRIULogFiles(t *testing.T) {
	const logContent = "Error: boom\ninfo\nWarn: careful\n"
	const logErrors = "Error: boom\nWarn: careful"

	tests := []struct {
		name    string
		setup   func(t *testing.T, stateDir string, outsideDir string)
		wantErr bool
	}{
		{
			name: "Regular log file",
			setup: func(t *testing.T, stateDir string, outsideDir string) {
				require.NoError(t, os.Mkdir(stateDir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(stateDir, "restore.log"), []byte(logContent), 0600))
			},
		},
		{
			name: "Log is a link to a file outside the state directory",
			setup: func(t *testing.T, stateDir string, outsideDir string) {
				require.NoError(t, os.Mkdir(stateDir, 0700))
				require.NoError(t, os.Symlink(filepath.Join(outsideDir, "restore.log"), filepath.Join(stateDir, "restore.log")))
			},
			wantErr: true,
		},
		{
			name: "Log is a link to a file next to the state directory",
			setup: func(t *testing.T, stateDir string, outsideDir string) {
				require.NoError(t, os.Mkdir(stateDir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(stateDir), "backup.yaml"), []byte(logContent), 0600))
				require.NoError(t, os.Symlink("../backup.yaml", filepath.Join(stateDir, "restore.log")))
			},
			wantErr: true,
		},
		{
			name: "State directory is a link to another directory",
			setup: func(t *testing.T, stateDir string, outsideDir string) {
				require.NoError(t, os.Symlink(outsideDir, stateDir))
			},
			wantErr: true,
		},
		{
			name: "Log is a FIFO",
			setup: func(t *testing.T, stateDir string, outsideDir string) {
				require.NoError(t, os.Mkdir(stateDir, 0700))
				require.NoError(t, unix.Mkfifo(filepath.Join(stateDir, "restore.log"), 0600))
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newCRIUTestInstance(t, nil)

			outsideDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "restore.log"), []byte(logContent), 0600))

			tt.setup(t, d.StatePath(), outsideDir)

			logErrs, err := getCRIULogErrors(d.StatePath(), "restore")
			collectErr := collectCRIULogFile(d, d.StatePath(), "snapshot", "restore")

			collected, readErr := os.ReadDir(d.LogPath())
			require.NoError(t, readErr)

			if tt.wantErr {
				require.Error(t, err)
				require.Error(t, collectErr)
				require.Empty(t, collected)

				return
			}

			require.NoError(t, err)
			require.NoError(t, collectErr)
			require.Equal(t, logErrors, logErrs)
			require.Len(t, collected, 1)
			require.True(t, collected[0].Type().IsRegular())

			content, err := os.ReadFile(filepath.Join(d.LogPath(), collected[0].Name()))
			require.NoError(t, err)
			require.Equal(t, logContent, string(content))
		})
	}
}
