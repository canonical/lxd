package apparmor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/revert"
)

var rsyncProfileTpl = template.Must(template.New("rsyncProfile").Parse(`#include <tunables/global>
profile "{{ .name }}" flags=(attach_disconnected,mediate_deleted) {
  #include <abstractions/base>

  # Allow processes to send us signals by default
  signal (receive),

  capability chown,
  capability dac_override,
  capability dac_read_search,
  capability fowner,
  capability fsetid,
  capability mknod,
  capability setfcap,
  # CAP_SYS_ADMIN is needed to set 'trusted.*' and 'security.*' extended attributes
  capability sys_admin,

  unix (connect, send, receive) type=stream,

{{- if .socketPath }}
  "{{ .socketPath }}" rw,
{{- end }}

  @{PROC}/@{pid}/cmdline r,
  @{PROC}/@{pid}/cpuset r,
  {{ .rootPath }}/{etc,lib,usr/lib}/os-release r,

  "{{ .logPath }}/*/netcat.log" rw,

  {{ .rootPath }}/run/{resolvconf,NetworkManager,systemd/resolve,connman,netconfig}/resolv.conf r,
  {{ .rootPath }}/run/systemd/resolve/stub-resolv.conf r,

{{- if .sourcePath }}
  "{{ .sourcePath }}/**" r,
  "{{ .sourcePath }}" r,
  "{{ .sourcePath }}/" r,
{{- end }}

{{- if .dstPath }}
  "{{ .dstPath }}/**" rwkl,
  "{{ .dstPath }}" rwkl,
  "{{ .dstPath }}/" rwkl,
{{- end }}

{{- if .goCoverDir }}

  # Go coverage data.
  "{{ .goCoverDir }}/{covmeta,covcounters,tmp.covmeta,tmp.covcounters}.*" rw,
{{- end }}

{{- if .snap }}
  /snap/lxd/*/bin/rsync mrix,

  # Snap-specific libraries
  /snap/lxd/*/lib/**.so* mr,
{{- end }}

  "{{ .execPath }}" mixr,

{{if .libraryPath -}}
  # Shared libraries
{{range $index, $element := .libraryPath}}
  "{{$element}}/**" mr,
{{- end }}
{{- end }}

  # Silence denials on files that aren't required.
  deny @{PROC}/@{pid}/cgroup r,
  deny {{ .rootPath }}/etc/ssl/openssl.cnf r,
  deny /sys/devices/virtual/dmi/id/product_uuid r,
  deny /sys/kernel/mm/transparent_hugepage/hpage_pmd_size r,
}
`))

// RsyncWrapper is used as a RunWrapper in the rsync package.
// The profile allows the command to connect to socketPath, if any.
// It returns a cleanup function that deletes the AppArmor profile that the command is running in.
func RsyncWrapper(sysOS *sys.OS, cmd *exec.Cmd, sourcePath string, dstPath string, socketPath string) (func(), error) {
	if !sysOS.AppArmorAvailable {
		return func() {}, nil
	}

	revert := revert.New()
	defer revert.Fail()

	// Attempt to deref all paths.
	if sourcePath != "" {
		fullPath, err := filepath.EvalSymlinks(sourcePath)
		if err == nil {
			sourcePath = fullPath
		}
	}

	if dstPath != "" {
		fullPath, err := filepath.EvalSymlinks(dstPath)
		if err == nil {
			dstPath = fullPath
		}
	}

	// Load the profile.
	profileName, err := rsyncProfileLoad(sysOS, sourcePath, dstPath, socketPath)
	if err != nil {
		return nil, fmt.Errorf("Failed loading rsync profile: %w", err)
	}

	revert.Add(func() { _ = deleteProfile(sysOS, profileName, profileName) })

	// Resolve aa-exec.
	execPath, err := exec.LookPath("aa-exec")
	if err != nil {
		return nil, err
	}

	// Override the command.
	newArgs := make([]string, 0, 3+len(cmd.Args))
	newArgs = append(newArgs, "aa-exec", "-p", profileName)
	newArgs = append(newArgs, cmd.Args...)
	cmd.Args = newArgs
	cmd.Path = execPath

	// All done, setup a cleanup function and disarm reverter.
	cleanup := func() {
		_ = deleteProfile(sysOS, profileName, profileName)
	}

	revert.Success()

	return cleanup, nil
}

func rsyncProfileLoad(sysOS *sys.OS, sourcePath string, dstPath string, socketPath string) (string, error) {
	revert := revert.New()
	defer revert.Fail()

	// Generate a temporary profile name.
	name := profileName("rsync", uuid.New().String())
	profilePath := filepath.Join(aaPath, "profiles", name)

	// Generate the profile
	content, err := rsyncProfile(sysOS, name, sourcePath, dstPath, socketPath)
	if err != nil {
		return "", err
	}

	// Write it to disk.
	err = os.WriteFile(profilePath, []byte(content), 0600)
	if err != nil {
		return "", err
	}

	revert.Add(func() { os.Remove(profilePath) })

	// Load it.
	err = loadProfile(sysOS, name)
	if err != nil {
		return "", err
	}

	revert.Success()
	return name, nil
}

// rsyncProfile generates the AppArmor profile template from the given source, destination and socket paths.
func rsyncProfile(sysOS *sys.OS, name string, sourcePath string, dstPath string, socketPath string) (string, error) {
	// Render the profile.
	rootPath := ""
	if shared.InSnap() {
		rootPath = "/var/lib/snapd/hostfs"
	}

	logPath := shared.LogPath("")
	fullLogPath, err := filepath.EvalSymlinks(logPath)
	if err == nil {
		logPath = fullLogPath
	}

	// Fully deref the executable path.
	execPath := sysOS.ExecPath
	fullPath, err := filepath.EvalSymlinks(execPath)
	if err == nil {
		execPath = fullPath
	}

	for _, p := range []string{execPath, sourcePath, dstPath, socketPath, logPath} {
		err = validateRulePath(p)
		if err != nil {
			return "", err
		}
	}

	sb := &strings.Builder{}
	err = rsyncProfileTpl.Execute(sb, map[string]any{
		"name":        name,
		"execPath":    rulePathEscaper.Replace(execPath),
		"sourcePath":  rulePathEscaper.Replace(sourcePath),
		"dstPath":     rulePathEscaper.Replace(dstPath),
		"socketPath":  rulePathEscaper.Replace(socketPath),
		"snap":        shared.InSnap(),
		"rootPath":    rootPath,
		"logPath":     rulePathEscaper.Replace(logPath),
		"libraryPath": escapeRulePaths(profileLibraryPaths(execPath)),
		"goCoverDir":  goCoverDir(),
	})
	if err != nil {
		return "", err
	}

	return sb.String(), nil
}
