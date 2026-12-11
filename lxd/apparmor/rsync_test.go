package apparmor

import (
	"strings"
	"testing"

	"github.com/canonical/lxd/lxd/sys"
)

func TestRsyncProfileEscapesPaths(t *testing.T) {
	t.Setenv("LXD_DIR", "/var/lib/my lxd[1]")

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
		`"/var/lib/my lxd\[1\]/logs/*/netcat.log" rw,`,
	} {
		if !strings.Contains(profile, "\n  "+rule+"\n") {
			t.Errorf("Profile has no rule %q:\n%s", rule, profile)
		}
	}
}
