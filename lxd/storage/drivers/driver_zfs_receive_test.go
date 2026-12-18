package drivers

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type zfsRecvTestConn struct{ io.Reader }

func (c zfsRecvTestConn) Write(p []byte) (int, error) { return len(p), nil }
func (c zfsRecvTestConn) Close() error                { return nil }

// setZFSRecvFeatures sets the detected zfs receive features for the duration of the test.
func setZFSRecvFeatures(t *testing.T, skipHolds bool, excludeVolumeMountpoint bool) {
	oldSkipHolds := zfsRecvSkipHolds
	oldExcludeVolumeMountpoint := zfsRecvExcludeVolumeMountpoint
	t.Cleanup(func() {
		zfsRecvSkipHolds = oldSkipHolds
		zfsRecvExcludeVolumeMountpoint = oldExcludeVolumeMountpoint
	})

	zfsRecvSkipHolds = skipHolds
	zfsRecvExcludeVolumeMountpoint = excludeVolumeMountpoint
}

// TestZFSReceiveArgs checks the zfs receive arguments depending on the detected ZFS version.
func TestZFSReceiveArgs(t *testing.T) {
	tests := []struct {
		name                    string
		skipHolds               bool
		excludeVolumeMountpoint bool
		volume                  bool
		want                    string
	}{
		{"zfs 2.1 filesystem", true, true, false, "receive -u -h -x mountpoint -F tank/vol"},
		{"zfs 2.1 volume", true, true, true, "receive -u -h -x mountpoint -F tank/vol"},
		{"zfs 0.8 filesystem", true, false, false, "receive -u -h -x mountpoint -F tank/vol"},
		{"zfs 0.8 volume", true, false, true, "receive -u -h -F tank/vol"},
		{"zfs 0.7 filesystem", false, false, false, "receive -u -x mountpoint -F tank/vol"},
		{"zfs 0.7 volume", false, false, true, "receive -u -F tank/vol"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setZFSRecvFeatures(t, tc.skipHolds, tc.excludeVolumeMountpoint)

			got := strings.Join(zfsReceiveArgs("tank/vol", tc.volume), " ")
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestReceiveDatasetVerifiesType checks that a received stream of the wrong dataset type is rejected.
func TestReceiveDatasetVerifiesType(t *testing.T) {
	setZFSRecvFeatures(t, true, true)

	blockMode := map[string]string{"zfs.block_mode": "true"}

	tests := []struct {
		name        string
		contentType ContentType
		config      map[string]string
		recvType    string
		wantErr     bool
	}{
		{"block receives volume", ContentTypeBlock, nil, "volume", false},
		{"block receives filesystem", ContentTypeBlock, nil, "filesystem", true},
		{"iso receives volume", ContentTypeISO, nil, "volume", false},
		{"iso receives filesystem", ContentTypeISO, nil, "filesystem", true},
		{"fs receives filesystem", ContentTypeFS, nil, "filesystem", false},
		{"fs receives volume", ContentTypeFS, nil, "volume", true},
		{"block backed fs receives volume", ContentTypeFS, blockMode, "volume", false},
		{"block backed fs receives filesystem", ContentTypeFS, blockMode, "filesystem", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "zfs.log")
			script := "#!/bin/sh\necho \"$@\" >> " + logPath + "\nif [ \"$1\" = receive ]; then cat > /dev/null; fi\nif [ \"$1\" = get ]; then echo " + tc.recvType + "; fi\nexit 0\n"
			err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0o755)
			if err != nil {
				t.Fatal(err)
			}

			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

			d := &zfs{}
			d.name = "pool1"
			d.config = map[string]string{"zfs.pool_name": "tank"}

			vol := NewVolume(d, "pool1", VolumeTypeCustom, tc.contentType, "default_vol", tc.config, d.config)
			err = d.receiveDataset(vol, zfsRecvTestConn{Reader: strings.NewReader("stream")}, nil)
			if tc.wantErr && err == nil {
				t.Fatal("expected error for mismatched dataset type")
			}

			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			rawLog, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}

			// The stream must not decide whether or where the dataset is mounted.
			zfsLog := string(rawLog)
			if !strings.Contains(zfsLog, "receive -u -h -x mountpoint -F ") {
				t.Fatalf("unexpected zfs receive arguments: %q", zfsLog)
			}

			// A dataset of the wrong type must not be kept.
			destroyed := strings.Contains(zfsLog, "destroy -r "+d.dataset(vol, false)+"\n")
			if destroyed != tc.wantErr {
				t.Fatalf("dataset destroyed: %v, want %v: %q", destroyed, tc.wantErr, zfsLog)
			}
		})
	}
}
