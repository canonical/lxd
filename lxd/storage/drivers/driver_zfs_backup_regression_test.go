package drivers

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared/logger"
)

// TestZFSCreateVolumeFromBackupRejectsFilesystemStreamForBlock checks that an optimized block
// volume backup carrying a filesystem stream is rejected, deleted and never received without -u.
func TestZFSCreateVolumeFromBackupRejectsFilesystemStreamForBlock(t *testing.T) {
	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	lxdDir := filepath.Join(tmpDir, "lxd")
	err := os.MkdirAll(binDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(filepath.Join(lxdDir, "storage-pools", "testpool", "custom-snapshots"), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(tmpDir, "zfs.log")
	script := `#!/bin/sh
echo "$@" >> "$FAKE_ZFS_LOG"
case "$1" in
	get)
		for arg in "$@"; do
			if [ "$arg" = "-t" ]; then
				exit 0
			fi
			if [ "$arg" = "type" ]; then
				echo filesystem
				exit 0
			fi
		done
		exit 1
		;;
	receive)
		cat >/dev/null
		exit 0
		;;
esac
exit 0
`
	err = os.WriteFile(filepath.Join(binDir, "zfs"), []byte(script), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("FAKE_ZFS_LOG", logPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LXD_DIR", lxdDir)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("filesystem-stream")
	err = tw.WriteHeader(&tar.Header{Name: "backup/volume.bin", Mode: 0o600, Size: int64(len(content))})
	if err != nil {
		t.Fatal(err)
	}

	_, err = tw.Write(content)
	if err != nil {
		t.Fatal(err)
	}

	err = tw.Close()
	if err != nil {
		t.Fatal(err)
	}

	d := &zfs{}
	d.init(&state.State{OS: &sys.OS{}}, "testpool", map[string]string{"zfs.pool_name": "tank"}, logger.AddContext(logger.Ctx{"driver": "zfs"}), nil, nil)

	vol := NewVolume(d, "testpool", VolumeTypeCustom, ContentTypeBlock, "default_vol", map[string]string{}, d.config)
	optimized := true
	srcBackup := backup.Info{Name: "vol", Backend: "zfs", Pool: "testpool", OptimizedStorage: &optimized}

	_, _, err = d.CreateVolumeFromBackup(NewVolumeCopy(vol), srcBackup, bytes.NewReader(buf.Bytes()), nil)
	if err == nil {
		t.Fatal("expected filesystem stream to be rejected for a block volume")
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, line := range strings.Split(string(rawLog), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "receive" && !strings.Contains(" "+line+" ", " -u ") {
			t.Fatalf("zfs receive called without -u: %q", line)
		}
	}

	if !strings.Contains(string(rawLog), "destroy -r "+d.dataset(vol, false)+"\n") {
		t.Fatalf("received dataset of the wrong type was not destroyed: %q", rawLog)
	}
}
