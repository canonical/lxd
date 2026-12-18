package apparmor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/shared/api"
)

type forkproxyTestInstance struct {
	instance
}

func (forkproxyTestInstance) Project() api.Project {
	return api.Project{Name: "default"}
}

func (forkproxyTestInstance) Name() string {
	return "c1"
}

func (forkproxyTestInstance) LogPath() string {
	return "/var/log/lxd/c1"
}

type forkproxyTestDevice struct {
	name   string
	config deviceConfig.Device
}

func (d forkproxyTestDevice) Name() string {
	return d.name
}

func (d forkproxyTestDevice) Config() deviceConfig.Device {
	return d.config
}

func TestForkproxyProfileFilename(t *testing.T) {
	inst := forkproxyTestInstance{}
	for _, devName := range []string{"proxy", "proxy-1", "proxy/1", "a..b", "x/../../escaped", "../../../../etc/cron.d/x"} {
		filename := forkproxyProfileFilename(inst, forkproxyTestDevice{name: devName})
		path := filepath.Join(aaPath, "profiles", filename)
		if filepath.Dir(path) != filepath.Join(aaPath, "profiles") {
			t.Errorf("Profile path %q for device %q is outside of the profiles directory", path, devName)
		}
	}
}

func TestForkproxyProfileSocketPaths(t *testing.T) {
	// The profile also gets the resolved path, so a link to a name with a line feed has to be rejected too.
	dir := t.TempDir()
	link := filepath.Join(dir, "link.sock")
	target := filepath.Join(dir, "a\nb.sock")

	err := os.WriteFile(target, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(target, link)
	if err != nil {
		t.Fatal(err)
	}

	const tcp = "tcp:127.0.0.1:80"

	tests := []struct {
		name    string
		listen  string
		connect string
		wantErr bool
	}{
		{name: "Listen path", listen: "unix:/run/a b.sock", connect: tcp},
		{name: "Connect path", listen: tcp, connect: "unix:/run/a b.sock"},
		{name: "Line feed in listen path", listen: "unix:/run/a\nb.sock", connect: tcp, wantErr: true},
		{name: "Line feed in connect path", listen: tcp, connect: "unix:/run/a\nb.sock", wantErr: true},
		{name: "Carriage return", listen: "unix:/run/a\rb.sock", connect: tcp, wantErr: true},
		{name: "Tab", listen: "unix:/run/a\tb.sock", connect: tcp, wantErr: true},
		{name: "Escape", listen: "unix:/run/a\x1bb.sock", connect: tcp, wantErr: true},
		{name: "Delete", listen: "unix:/run/a\x7fb.sock", connect: tcp, wantErr: true},
		{name: "Link to a name with a line feed", listen: "unix:" + link, connect: tcp, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := forkproxyTestDevice{name: "proxy", config: deviceConfig.Device{"listen": tt.listen, "connect": tt.connect}}

			profile, err := forkproxyProfile(forkproxyTestInstance{}, dev)
			if tt.wantErr {
				if err == nil {
					t.Errorf("Expected an error, got profile:\n%s", profile)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(profile, "\n  \"/run/a b.sock\" rw,\n") {
				t.Errorf("Profile has no rule for the socket:\n%s", profile)
			}
		})
	}
}
