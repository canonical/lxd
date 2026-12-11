package apparmor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

  capability dac_override,
  capability dac_read_search,
{{- if .dstPath }}
  capability chown,
  capability fowner,
  capability fsetid,
  capability setfcap,
{{- end }}
{{- if .allowMknod }}
  capability mknod,
{{- end }}
{{- if .xattrs }}
  # CAP_SYS_ADMIN is needed to access 'trusted.*' and 'security.*' extended attributes
  capability sys_admin,
{{- end }}

  unix (connect, send, receive) type=stream,

{{- if .socketPath }}
  "{{ .socketPath }}" rw,
  "{{ .logPath }}/*/netcat.log" rw,
  "{{ .execPath }}" mixr,
{{- end }}

{{- if .rsyncPath }}
  "{{ .rsyncPath }}" mrix,
{{- end }}

  @{PROC}/@{pid}/cmdline r,
  @{PROC}/@{pid}/cpuset r,
  {{ .rootPath }}/{etc,lib,usr/lib}/os-release r,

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
// The profile allows the command to connect to socketPath, if any, and scopes
// capabilities to the transfer direction and whether extended attributes are enabled.
// It returns a cleanup function that deletes the AppArmor profile that the command is running in.
func RsyncWrapper(sysOS *sys.OS, cmd *exec.Cmd, sourcePath string, dstPath string, socketPath string, xattrs bool) (func(), error) {
	if !sysOS.AppArmorAvailable {
		return func() {}, nil
	}

	if !sysOS.AppArmorAdmin {
		return nil, errors.New("Cannot load rsync AppArmor profile without policy administration privileges")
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

	rsyncPath := ""
	if len(cmd.Args) > 0 {
		lookedUp, err := exec.LookPath(cmd.Args[0])
		if err == nil {
			rsyncPath = lookedUp
			fullRsyncPath, err := filepath.EvalSymlinks(rsyncPath)
			if err == nil {
				rsyncPath = fullRsyncPath
			}
		}
	}

	// Load the profile.
	profileName, err := rsyncProfileLoad(sysOS, rsyncPath, sourcePath, dstPath, socketPath, xattrs)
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

func rsyncProfileLoad(sysOS *sys.OS, rsyncPath string, sourcePath string, dstPath string, socketPath string, xattrs bool) (string, error) {
	revert := revert.New()
	defer revert.Fail()

	// Generate a temporary profile name.
	name := profileName("rsync", uuid.New().String())
	profilePath := filepath.Join(aaPath, "profiles", name)

	// Generate the profile
	content, err := rsyncProfile(sysOS, name, rsyncPath, sourcePath, dstPath, socketPath, xattrs)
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
func rsyncProfile(sysOS *sys.OS, name string, rsyncPath string, sourcePath string, dstPath string, socketPath string, xattrs bool) (string, error) {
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

	for _, p := range []string{execPath, rsyncPath, sourcePath, dstPath, socketPath, logPath} {
		err = validateRulePath(p)
		if err != nil {
			return "", err
		}
	}

	var libraryPaths []string
	if socketPath != "" {
		libraryPaths = profileLibraryPaths(execPath)
	} else {
		libraryPaths = ldLibraryPaths()
	}

	if rsyncPath != "" {
		for _, entry := range execLibraryPaths(rsyncPath) {
			if !slices.Contains(libraryPaths, entry) {
				libraryPaths = append(libraryPaths, entry)
			}
		}
	}

	sb := &strings.Builder{}
	err = rsyncProfileTpl.Execute(sb, map[string]any{
		"name":        name,
		"execPath":    rulePathEscaper.Replace(execPath),
		"rsyncPath":   rulePathEscaper.Replace(rsyncPath),
		"sourcePath":  rulePathEscaper.Replace(sourcePath),
		"dstPath":     rulePathEscaper.Replace(dstPath),
		"socketPath":  rulePathEscaper.Replace(socketPath),
		"allowMknod":  sourcePath != "" && dstPath != "",
		"xattrs":      xattrs,
		"snap":        shared.InSnap(),
		"rootPath":    rootPath,
		"logPath":     rulePathEscaper.Replace(logPath),
		"libraryPath": escapeRulePaths(libraryPaths),
		"goCoverDir":  goCoverDir(),
	})
	if err != nil {
		return "", err
	}

	return sb.String(), nil
}
