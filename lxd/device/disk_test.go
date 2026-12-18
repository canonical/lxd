package device

import (
	"testing"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
)

func TestDiskSourceIsCeph(t *testing.T) {
	tests := []struct {
		name       string
		config     deviceConfig.Device
		wantCeph   bool
		wantCephFS bool
	}{
		{"ceph source", deviceConfig.Device{"source": "ceph:pool/image"}, true, false},
		{"cephfs source", deviceConfig.Device{"source": "cephfs:fs/path"}, false, true},
		{"local path", deviceConfig.Device{"source": "/mnt/data"}, false, false},
		{"custom volume named like a ceph source", deviceConfig.Device{"pool": "default", "source": "ceph:pool/image"}, false, false},
		{"custom volume named like a cephfs source", deviceConfig.Device{"pool": "default", "source": "cephfs:fs/path"}, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &disk{}
			d.config = tt.config

			if d.sourceIsCeph() != tt.wantCeph {
				t.Errorf("sourceIsCeph() = %v, want %v", d.sourceIsCeph(), tt.wantCeph)
			}

			if d.sourceIsCephFs() != tt.wantCephFS {
				t.Errorf("sourceIsCephFs() = %v, want %v", d.sourceIsCephFs(), tt.wantCephFS)
			}
		})
	}
}
