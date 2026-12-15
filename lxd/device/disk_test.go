package device

import (
	"testing"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/shared/api"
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

type diskTestInstance struct {
	instance.Instance
	name    string
	project string
}

func (i diskTestInstance) Name() string {
	return i.name
}

func (i diskTestInstance) Project() api.Project {
	return api.Project{Name: i.project}
}

func TestIsSameInstance(t *testing.T) {
	tests := []struct {
		name string
		a    diskTestInstance
		b    diskTestInstance
		want bool
	}{
		{"same project and name", diskTestInstance{name: "c1", project: "p1"}, diskTestInstance{name: "c1", project: "p1"}, true},
		{"same name in another project", diskTestInstance{name: "c1", project: "p1"}, diskTestInstance{name: "c1", project: "p2"}, false},
		{"another name in the same project", diskTestInstance{name: "c1", project: "p1"}, diskTestInstance{name: "c2", project: "p1"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSameInstance(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("isSameInstance() = %v, want %v", got, tt.want)
			}
		})
	}
}
