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

	rule := `"/run/lxd_rsync_123/sock" rw,`
	if !strings.Contains(profile, "\n  "+rule+"\n") {
		t.Errorf("Profile has no rule %q:\n%s", rule, profile)
	}

	// Without a socket path, no socket rule is added.
	profile, err = rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(profile, "/run/lxd_rsync_123/sock") {
		t.Errorf("Profile has unexpected socket rule:\n%s", profile)
	}
}

func TestRsyncProfileEscapesPaths(t *testing.T) {
	t.Setenv("LXD_DIR", `/var/lib/lxd "dir"[1]`)

	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "/dst", `/run/s[1]/sock`, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, rule := range []string{
		`"/usr/bin/rsync" mrix,`,
		`"/run/s\[1\]/sock" rw,`,
		`"/var/lib/lxd \"dir\"\[1\]/logs/*/netcat.log" rw,`,
	} {
		if !strings.Contains(profile, "\n  "+rule+"\n") {
			t.Errorf("Profile has no rule %q:\n%s", rule, profile)
		}
	}

	_, err = rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", "/src", "/dst\n  /** rw,", "", false)
	if err == nil {
		t.Error("Expected a path with a control character to be rejected")
	}
}

func TestRsyncProfileEscapesExecPath(t *testing.T) {
	profile, err := rsyncProfile(&sys.OS{ExecPath: `/opt/my lxd[1]/lxd`}, "lxd_test", "/usr/bin/rsync", "/src", "", "/run/s/sock", false)
	if err != nil {
		t.Fatal(err)
	}

	rule := `"/opt/my lxd\[1\]/lxd" mixr,`
	if !strings.Contains(profile, "\n  "+rule+"\n") {
		t.Errorf("Profile has no rule %q:\n%s", rule, profile)
	}
}

