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

// TestReceiveDatasetVerifiesType checks that a received stream of the wrong dataset type is rejected.
func TestReceiveDatasetVerifiesType(t *testing.T) {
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
