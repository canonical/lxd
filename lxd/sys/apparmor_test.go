//go:build linux && cgo && !agent

package sys

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db/warningtype"
	"github.com/canonical/lxd/shared"
)

func TestAppArmorToolPaths(t *testing.T) {
	if !shared.IsDir("/sys/kernel/security/apparmor") {
		t.Skip("AppArmor securityfs is unavailable")
	}

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("LXD_SECURITY_APPARMOR", "true")
	parserPath := filepath.Join(binDir, "apparmor_parser")
	err := os.WriteFile(parserPath, []byte("#!/bin/sh\necho 4.0\n"), 0755)
	require.NoError(t, err)

	s := &OS{}
	warnings := s.initAppArmor()
	require.False(t, s.AppArmorAvailable)
	require.Empty(t, s.AppArmorExecPath)
	require.Empty(t, s.AppArmorParserPath)
	require.Len(t, warnings, 1)
	require.Equal(t, warningtype.AppArmorNotAvailable, warnings[0].TypeCode)
	require.Contains(t, warnings[0].LastMessage, "aa-exec")

	execPath := filepath.Join(binDir, "aa-exec")
	err = os.Symlink("/bin/true", execPath)
	require.NoError(t, err)

	s = &OS{}
	warnings = s.initAppArmor()
	require.Empty(t, warnings)
	require.True(t, s.AppArmorAvailable)
	require.Equal(t, execPath, s.AppArmorExecPath)
	require.Equal(t, parserPath, s.AppArmorParserPath)
}
