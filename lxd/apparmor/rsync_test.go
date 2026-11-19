package apparmor

import (
	"strings"
	"testing"

	"github.com/canonical/lxd/lxd/sys"
)

func TestRsyncProfileSocketPath(t *testing.T) {
	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/src", "", "/run/lxd_rsync_123/sock")
	if err != nil {
		t.Fatal(err)
	}

	rule := `"/run/lxd_rsync_123/sock" rw,`
	if !strings.Contains(profile, "\n  "+rule+"\n") {
		t.Errorf("Profile has no rule %q:\n%s", rule, profile)
	}

	// Without a socket path, no socket rule is added.
	profile, err = rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/src", "", "")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(profile, "/run/lxd_rsync_123/sock") {
		t.Errorf("Profile has unexpected socket rule:\n%s", profile)
	}
}
