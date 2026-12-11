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

func TestRsyncProfileEscapesPaths(t *testing.T) {
	t.Setenv("LXD_DIR", `/var/lib/lxd "dir"[1]`)

	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", `/src/v[1]{a,b}*?`, `/dst/v"1",x`, `/run/s[1]/sock`)
	if err != nil {
		t.Fatal(err)
	}

	for _, rule := range []string{
		`"/src/v\[1\]\{a,b\}\*\?/**" r,`,
		`"/src/v\[1\]\{a,b\}\*\?" r,`,
		`"/dst/v\"1\",x/**" rwkl,`,
		`"/dst/v\"1\",x" rwkl,`,
		`"/dst/v\"1\",x/" rwkl,`,
		`"/run/s\[1\]/sock" rw,`,
		`"/var/lib/lxd \"dir\"\[1\]/logs/*/netcat.log" rw,`,
	} {
		if !strings.Contains(profile, "\n  "+rule+"\n") {
			t.Errorf("Profile has no rule %q:\n%s", rule, profile)
		}
	}
}

func TestRsyncProfileEscapesExecPath(t *testing.T) {
	profile, err := rsyncProfile(&sys.OS{ExecPath: `/opt/my lxd[1]/lxd`}, "lxd_test", "/src", "/dst", "")
	if err != nil {
		t.Fatal(err)
	}

	rule := `"/opt/my lxd\[1\]/lxd" mixr,`
	if !strings.Contains(profile, "\n  "+rule+"\n") {
		t.Errorf("Profile has no rule %q:\n%s", rule, profile)
	}
}

func TestRsyncProfileRejectsControlCharacters(t *testing.T) {
	_, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/src", "/dst\n  /** rw,", "")
	if err == nil {
		t.Fatal("Expected an error for a path with control characters")
	}
}
