package apparmor

import (
	"strings"
	"testing"

	"github.com/canonical/lxd/lxd/sys"
)

func TestRsyncProfileSocketPath(t *testing.T) {
	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "", "/run/lxd_rsync_123/sock", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, rule := range []string{
		`"/run/lxd_rsync_123/sock" rw,`,
		`"/usr/bin/lxd" mixr,`,
	} {
		if !strings.Contains(profile, "\n  "+rule+"\n") {
			t.Errorf("Profile has no rule %q:\n%s", rule, profile)
		}
	}

	// Without a socket path, no socket, netcat log or LXD executable rule is added.
	profile, err = rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, unexpected := range []string{"/run/lxd_rsync_123/sock", "netcat.log", `"/usr/bin/lxd"`} {
		if strings.Contains(profile, unexpected) {
			t.Errorf("Profile has unexpected %q:\n%s", unexpected, profile)
		}
	}
}

func TestRsyncProfileEscapesLogPath(t *testing.T) {
	t.Setenv("LXD_DIR", `/var/lib/lxd "dir"[1]`)

	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "", "/run/s/sock", false)
	if err != nil {
		t.Fatal(err)
	}

	rule := `"/var/lib/lxd \"dir\"\[1\]/logs/*/netcat.log" rw,`
	if !strings.Contains(profile, "\n  "+rule+"\n") {
		t.Errorf("Profile has no rule %q:\n%s", rule, profile)
	}
}

func TestRsyncProfileEscapesExecPaths(t *testing.T) {
	profile, err := rsyncProfile(&sys.OS{ExecPath: `/opt/my lxd[1]/lxd`}, "lxd_test", `/opt/my "rsync"/rsync`, "/src", "", "/run/s/sock", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, rule := range []string{
		`"/opt/my lxd\[1\]/lxd" mixr,`,
		`"/opt/my \"rsync\"/rsync" mrix,`,
	} {
		if !strings.Contains(profile, "\n  "+rule+"\n") {
			t.Errorf("Profile has no rule %q:\n%s", rule, profile)
		}
	}
}

func TestRsyncProfileRejectsControlCharacters(t *testing.T) {
	t.Setenv("LXD_DIR", "/var/lib/lxd\n  capability sys_module,")

	_, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "", "/run/s/sock", false)
	if err == nil {
		t.Fatal("Expected an error for a log path with control characters")
	}
}

