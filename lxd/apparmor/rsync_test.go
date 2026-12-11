package apparmor

import (
	"strings"
	"testing"

	"github.com/canonical/lxd/lxd/sys"
)

func TestRsyncProfileEscapesPaths(t *testing.T) {
	t.Setenv("LXD_DIR", `/var/lib/lxd "dir"[1]`)

	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_test", "/usr/bin/rsync", `/src/v[1]{a,b}*?`, `/dst/v"1",x`, `/run/s[1]/sock`, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, rule := range []string{
		`"/usr/bin/rsync" mrix,`,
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
	profile, err := rsyncProfile(&sys.OS{ExecPath: `/opt/my lxd[1]/lxd`}, "lxd_test", "/usr/bin/rsync", "/src", "", "/run/s/sock", false)
	if err != nil {
		t.Fatal(err)
	}

	rule := `"/opt/my lxd\[1\]/lxd" mixr,`
	if !strings.Contains(profile, "\n  "+rule+"\n") {
		t.Errorf("Profile has no rule %q:\n%s", rule, profile)
	}
}

func TestRsyncProfileCapabilityScoping(t *testing.T) {
	sysOS := &sys.OS{ExecPath: "/usr/bin/lxd"}

	// Recv without xattrs: write capabilities without mknod, sys_admin, netcat.log, or execPath.
	recvProfile, err := rsyncProfile(sysOS, "lxd_recv", "/usr/bin/rsync", "", "/dst", "", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"capability chown,", "capability setfcap,"} {
		if !strings.Contains(recvProfile, want) {
			t.Errorf("Recv profile missing %q:\n%s", want, recvProfile)
		}
	}

	for _, forbidden := range []string{"capability mknod,", "capability sys_admin,", "netcat.log", `"/usr/bin/lxd"`} {
		if strings.Contains(recvProfile, forbidden) {
			t.Errorf("Recv profile without xattrs unexpectedly contains %q:\n%s", forbidden, recvProfile)
		}
	}

	// Recv with xattrs: grants sys_admin, still omits mknod.
	recvXattrProfile, err := rsyncProfile(sysOS, "lxd_recv_xattr", "/usr/bin/rsync", "", "/dst", "", true)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(recvXattrProfile, "capability sys_admin,") {
		t.Errorf("Recv profile with xattrs missing capability sys_admin:\n%s", recvXattrProfile)
	}

	if strings.Contains(recvXattrProfile, "capability mknod,") {
		t.Errorf("Recv profile with xattrs unexpectedly contains capability mknod:\n%s", recvXattrProfile)
	}

	// Send without xattrs: read-only capabilities plus socket/netcat access.
	sendProfile, err := rsyncProfile(sysOS, "lxd_send", "/usr/bin/rsync", "/src", "", "/run/lxd_rsync/sock", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, forbidden := range []string{"capability chown,", "capability mknod,", "capability setfcap,", "capability sys_admin,"} {
		if strings.Contains(sendProfile, forbidden) {
			t.Errorf("Send profile without xattrs unexpectedly contains %q:\n%s", forbidden, sendProfile)
		}
	}

	// LocalCopy: grants mknod so local snapshots/copies of privileged volumes work.
	localProfile, err := rsyncProfile(sysOS, "lxd_local", "/usr/bin/rsync", "/src", "/dst", "", false)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(localProfile, "capability mknod,") {
		t.Errorf("LocalCopy profile missing capability mknod:\n%s", localProfile)
	}
}

func TestRsyncRequiresAppArmorAdmin(t *testing.T) {
	_, err := RsyncWrapper(&sys.OS{AppArmorAvailable: true}, nil, "", "", "", false)
	if err == nil {
		t.Fatal("Expected an error when the helper profile cannot be loaded")
	}
}

func TestRsyncProfileIncludesRsyncLibraryPaths(t *testing.T) {
	rsyncBin := writeELF(t, nil, []string{"/opt/rsync/lib"})
	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_recv", rsyncBin, "", "/dst", "", false)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(profile, `"/opt/rsync/lib/**" mr,`) {
		t.Errorf("Profile missing rsync RPATH/RUNPATH library rule:\n%s", profile)
	}
}
