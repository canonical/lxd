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
	rsyncBin := writeELF(t, nil, []string{"/opt/rsync [1]/lib"})
	profile, err := rsyncProfile(&sys.OS{ExecPath: "/usr/bin/lxd"}, "lxd_recv", rsyncBin, "/src [1]", "/dst [2]", "", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, rule := range []string{
		`"/opt/rsync \[1\]/lib/**" mr,`,
		`"/src \[1\]/**" r,`,
		`"/dst \[2\]/**" rwkl,`,
	} {
		if !strings.Contains(profile, "\n  "+rule+"\n") {
			t.Errorf("Profile has no rule %q:\n%s", rule, profile)
		}
	}
}
