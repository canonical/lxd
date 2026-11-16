package device

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProxyKillProxyProcFailsOnEscapingPIDFile(t *testing.T) {
	root := t.TempDir()
	devicesPath := filepath.Join(root, "devices")
	err := os.Mkdir(devicesPath, 0700)
	if err != nil {
		t.Fatalf("Failed creating devices directory: %v", err)
	}

	canaryPath := filepath.Join(root, "outside.pid")
	err = os.WriteFile(canaryPath, []byte("not a process file"), 0600)
	if err != nil {
		t.Fatalf("Failed creating PID canary: %v", err)
	}

	err = os.Symlink(canaryPath, filepath.Join(devicesPath, "proxy.dev"))
	if err != nil {
		t.Fatalf("Failed creating PID file symlink: %v", err)
	}

	devices, err := os.OpenRoot(devicesPath)
	if err != nil {
		t.Fatalf("Failed opening devices directory: %v", err)
	}

	defer func() { _ = devices.Close() }()

	d := &proxy{deviceCommon: deviceCommon{config: map[string]string{"listen": "tcp:127.0.0.1:1234"}}}
	err = d.killProxyProc(devices, "proxy.dev")
	if err == nil {
		t.Fatal("Expected killing a forkproxy with an escaping PID file to fail")
	}
}
