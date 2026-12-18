package drivers

import (
	"slices"
	"strings"
	"testing"
)

func Test_cephobject_radosgwadminSecrets(t *testing.T) {
	d := &cephobject{}
	d.config = map[string]string{"cephobject.cluster_name": "ceph", "cephobject.user.name": "admin"}

	t.Setenv("CEPH_ARGS", "--debug-rgw=0")

	args, secretArgs := radosgwadminSubUserAddArgs("user", "key", "full", "access123", "secret/456")
	cmd, env, err := d.radosgwadminCommand(secretArgs, args...)
	if err != nil {
		t.Fatalf("radosgwadminCommand() error = %v", err)
	}

	for _, arg := range cmd {
		if strings.Contains(arg, "access123") || strings.Contains(arg, "secret/456") {
			t.Errorf("Credentials found on the command line: %q", cmd)
		}
	}

	if !slices.Contains(env, "CEPH_ARGS=--access-key=access123 --secret=secret/456 --debug-rgw=0") {
		t.Errorf("Credentials not passed through CEPH_ARGS")
	}

	// Generated credentials need no environment.
	args, secretArgs = radosgwadminSubUserAddArgs("user", "key", "full", "", "")
	cmd, env, err = d.radosgwadminCommand(secretArgs, args...)
	if err != nil {
		t.Fatalf("radosgwadminCommand() error = %v", err)
	}

	if env != nil || !slices.Contains(cmd, "--gen-access-key") || !slices.Contains(cmd, "--gen-secret") {
		t.Errorf("Unexpected command %q with environment %q", cmd, env)
	}

	// Whitespace would split a secret into several arguments.
	_, _, err = d.radosgwadminCommand([]string{"--secret=a --b"})
	if err == nil {
		t.Errorf("Secret with whitespace accepted")
	}
}
