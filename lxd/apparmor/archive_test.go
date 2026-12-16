package apparmor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/lxd/lxd/sys"
)

func TestArchiveProfileScopingAndEscaping(t *testing.T) {
	t.Setenv("LD_LIBRARY_PATH", `/opt/lxd/lib[1]:relative::/`)

	profile, err := archiveProfile(
		"lxd_archive-test",
		`/var/lib/lxd/images/img[1]{a,b}`,
		`/var/lib/lxd/pools/default/containers/c"1"`,
		[]string{`/usr/bin/tar`, `/usr/bin/xz`},
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`"/var/lib/lxd/images/img\[1\]\{a,b\}" r,`,
		`"/var/lib/lxd/pools/default/containers/c\"1\"" rw,`,
		`"/var/lib/lxd/pools/default/containers/c\"1\"/" rw,`,
		`"/var/lib/lxd/pools/default/containers/c\"1\"/**" rwl,`,
		`"/opt/lxd/lib\[1\]/**" mr,`,
		`capability chown,`,
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("Profile missing expected rule %q:\n%s", want, profile)
		}
	}

	for _, forbidden := range []string{
		`<abstractions/nameservice>`,
		`capability mknod`,
		`capability sys_admin`,
		`/backups/**`,
		`/images/**`,
		`"/**" mr,`,
		`"relative`,
	} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("Profile unexpectedly contains %q:\n%s", forbidden, profile)
		}
	}
}

func TestArchiveProfileStreamOnly(t *testing.T) {
	profile, err := archiveProfile("lxd_archive-stream", "", "", []string{"/usr/bin/gzip"})
	if err != nil {
		t.Fatal(err)
	}

	for _, forbidden := range []string{
		`capability `,
		` rwl,`,
		`<abstractions/nameservice>`,
	} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("Stream-only profile unexpectedly contains %q:\n%s", forbidden, profile)
		}
	}
}

func TestArchiveProfileRejectsControlCharacters(t *testing.T) {
	tmpDir := t.TempDir()
	_, err := archiveProfile("lxd_archive-bad", filepath.Join(tmpDir, "bad\npath"), filepath.Join(tmpDir, "out"), []string{"/usr/bin/tar"})
	if err == nil {
		t.Error("Expected control character in input path to be rejected")
	}

	_, err = archiveProfile("lxd_archive-bad", filepath.Join(tmpDir, "in"), filepath.Join(tmpDir, "bad\npath"), []string{"/usr/bin/tar"})
	if err == nil {
		t.Error("Expected control character in output path to be rejected")
	}
}

func TestArchiveRequiresAppArmorAdmin(t *testing.T) {
	_, _, err := ArchiveLoad(&sys.OS{AppArmorAvailable: true}, "", "", nil)
	if err == nil {
		t.Fatal("Expected an error when the helper profile cannot be loaded")
	}
}
