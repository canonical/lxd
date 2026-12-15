package apparmor

import (
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"unicode"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/sys"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

var archiveProfileTpl = template.Must(template.New("archiveProfile").Parse(`#include <tunables/global>
profile "{{.name}}" flags=(attach_disconnected,mediate_deleted) {
  #include <abstractions/base>

{{range $index, $element := .allowedCommandPaths}}
  "{{$element}}" mixr,
{{- end }}

{{- if .inputPath }}
  "{{ .inputPath }}" r,
{{- end }}

{{- if .outputPath }}
  "{{ .outputPath }}" rw,
  "{{ .outputPath }}/" rw,
  "{{ .outputPath }}/**" rwl,
{{- end }}

  signal (receive) set=("term"),

{{- if .outputPath }}
  # Capabilities
  capability chown,
  capability dac_override,
  capability dac_read_search,
  capability fowner,
  capability fsetid,
  capability setfcap,
{{- end }}

{{- if .snap }}
  # Snap-specific libraries
  /snap/lxd/*/lib/**.so*                  mr,
{{- end }}

{{if .libraryPath -}}
  # Shared libraries
{{range $index, $element := .libraryPath}}
  "{{$element}}/**" mr,
{{- end }}
{{- end }}
}
`))

// ArchiveLoad loads a temporary AppArmor profile confining an archive helper to the given commands,
// optional input file, and optional output path. A system without AppArmor receives a no-op cleanup.
// When AppArmor is enabled, failure to administer the profile is an error.
func ArchiveLoad(sysOS *sys.OS, inputPath string, outputPath string, allowedCommandPaths []string) (string, func(), error) {
	if !sysOS.AppArmorAvailable {
		return "", func() {}, nil
	}

	if !sysOS.AppArmorAdmin {
		return "", nil, errors.New("Cannot load archive AppArmor profile without policy administration privileges")
	}

	revert := revert.New()
	defer revert.Fail()

	name := profileName("archive", uuid.New().String())
	content, err := archiveProfile(name, inputPath, outputPath, allowedCommandPaths)
	if err != nil {
		return "", nil, err
	}

	profilePath := filepath.Join(aaPath, "profiles", name)
	err = os.WriteFile(profilePath, []byte(content), 0600)
	if err != nil {
		return "", nil, err
	}

	revert.Add(func() { _ = os.Remove(profilePath) })

	err = loadProfile(sysOS, name)
	if err != nil {
		return "", nil, err
	}

	cleanup := func() {
		_ = deleteProfile(sysOS, name, name)
	}

	revert.Success()
	return name, cleanup, nil
}

var rulePathEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`, `{`, `\{`, `}`, `\}`, `"`, `\"`)

// escapeRulePaths returns the given paths escaped for use inside a quoted AppArmor rule.
func escapeRulePaths(paths []string) []string {
	escaped := make([]string, 0, len(paths))
	for _, path := range paths {
		escaped = append(escaped, rulePathEscaper.Replace(path))
	}

	return escaped
}

// validateRulePath rejects control characters in quoted AppArmor rules.
func validateRulePath(path string) error {
	if strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return fmt.Errorf("Path %q contains control characters", path)
	}

	return nil
}

// originToken matches $ORIGIN like the dynamic loader, which ignores it when followed by an identifier character.
var originToken = regexp.MustCompile(`\$(ORIGIN\b|\{ORIGIN\})`)

// libraryPathEntries returns the entries of a dynamic loader search path that
// are safe to render as profile rules: absolute, not the root directory and
// without a dynamic loader token.
func libraryPathEntries(value string, origin string) []string {
	entries := []string{}
	for entry := range strings.SplitSeq(value, ":") {
		if origin != "" {
			entry = originToken.ReplaceAllLiteralString(entry, origin)
		}

		entry = filepath.Clean(entry)
		if !filepath.IsAbs(entry) || entry == "/" || strings.Contains(entry, "$") {
			continue
		}

		if slices.Contains(entries, entry) {
			continue
		}

		entries = append(entries, entry)
	}

	return entries
}

// ldLibraryPaths returns the absolute entries of LD_LIBRARY_PATH, except the root directory.
func ldLibraryPaths() []string {
	return libraryPathEntries(os.Getenv("LD_LIBRARY_PATH"), "")
}

// execLibraryPaths returns the entries of the given binary's DT_RPATH and
// DT_RUNPATH, except the root directory and with $ORIGIN expanded.
func execLibraryPaths(exe string) []string {
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		logger.Warn("Failed resolving the executable for AppArmor library rules", logger.Ctx{"path": exe, "err": err})
		return nil
	}

	paths, err := exeLibraryPaths(resolved)
	if err != nil {
		logger.Warn("Failed reading the library paths of the executable for AppArmor profiles", logger.Ctx{"path": resolved, "err": err})
		return nil
	}

	return paths
}

// exeLibraryPaths returns the DT_RPATH and DT_RUNPATH entries of the given binary.
func exeLibraryPaths(exe string) ([]string, error) {
	f, err := elf.Open(exe)
	if err != nil {
		return nil, fmt.Errorf("Failed opening %q: %w", exe, err)
	}

	defer func() { _ = f.Close() }()

	values := []string{}
	for _, tag := range []elf.DynTag{elf.DT_RPATH, elf.DT_RUNPATH} {
		tagValues, err := f.DynString(tag)
		if err != nil {
			continue
		}

		values = append(values, tagValues...)
	}

	return libraryPathEntries(strings.Join(values, ":"), filepath.Dir(exe)), nil
}

// archiveProfile generates the AppArmor profile template from the given input, output, and command paths.
func archiveProfile(name string, inputPath string, outputPath string, allowedCommandPaths []string) (string, error) {
	inputPathFull := inputPath
	if inputPath != "" {
		resolved, err := filepath.EvalSymlinks(inputPath)
		if err == nil {
			inputPathFull = resolved
		}

		err = validateRulePath(inputPathFull)
		if err != nil {
			return "", err
		}
	}

	outputPathFull := outputPath
	if outputPath != "" {
		resolved, err := filepath.EvalSymlinks(outputPath)
		if err == nil {
			outputPathFull = resolved
		}

		err = validateRulePath(outputPathFull)
		if err != nil {
			return "", err
		}
	}

	derefCommandPaths := make([]string, len(allowedCommandPaths))
	libraryPaths := ldLibraryPaths()
	for i, cmd := range allowedCommandPaths {
		cmdFull, err := filepath.EvalSymlinks(cmd)
		if err == nil {
			derefCommandPaths[i] = cmdFull
		} else {
			derefCommandPaths[i] = cmd
		}

		err = validateRulePath(derefCommandPaths[i])
		if err != nil {
			return "", err
		}

		for _, entry := range execLibraryPaths(derefCommandPaths[i]) {
			if !slices.Contains(libraryPaths, entry) {
				libraryPaths = append(libraryPaths, entry)
			}
		}
	}

	// Render the profile.
	sb := &strings.Builder{}
	err := archiveProfileTpl.Execute(sb, map[string]any{
		"name":                name,
		"inputPath":           rulePathEscaper.Replace(inputPathFull),
		"outputPath":          rulePathEscaper.Replace(outputPathFull),
		"allowedCommandPaths": escapeRulePaths(derefCommandPaths),
		"libraryPath":         escapeRulePaths(libraryPaths),
		"snap":                shared.InSnap(),
	})
	if err != nil {
		return "", err
	}

	return sb.String(), nil
}

// compressProfileTpl is a template for a highly restricted apparmor profile for use when compressing instances or
// storage volumes with a user supplied compression algorithm. Commands running under this profile should expect input
// via stdin. The template only grants write access to an output file if requested (`hasDstPath` template argument),
// otherwise it is expected that the command should write to stdout. Only the given set of command paths may be executed.
var compressProfileTpl = template.Must(template.New("compressProfile").Parse(`#include <tunables/global>
profile "{{.name}}" {
  #include <abstractions/base>
{{range $index, $element := .allowedCommandPaths}}
  {{$element}} mixr,
{{- end }}

{{- if .hasDstPath }}
	{{ .dstPath }} rw,
{{- end }}

  signal (receive) set=("term"),

{{- if .snap }}
  # Snap-specific libraries
  /snap/lxd/*/lib/**.so*                  mr,
{{- end }}
}
`))

// CompressWrapper should be used when applying a user specified compression algorithm.
// The given command is directly modified such that it runs under `aa-exec` with a restricted profile (see [compressProfileTpl]).
// It returns a cleanup function that deletes the AppArmor profile that the command is running in.
func CompressWrapper(sysOS *sys.OS, cmd *exec.Cmd, dstPath string, extraAllowedCommands []string) (func(), error) {
	if !sysOS.AppArmorAvailable || !sysOS.AppArmorAdmin {
		return func() {}, nil
	}

	revert := revert.New()
	defer revert.Fail()

	if dstPath != "" {
		fullPath, err := filepath.EvalSymlinks(dstPath)
		if err == nil {
			dstPath = fullPath
		}
	}

	cmds := append(extraAllowedCommands, cmd.Args[0])
	allowedCmdPaths := make([]string, 0, len(cmds))
	for _, c := range cmds {
		cmdPath, err := exec.LookPath(c)
		if err != nil {
			return nil, fmt.Errorf("Failed starting compression: Failed finding executable: %w", err)
		}

		cmdPathFull, err := filepath.EvalSymlinks(cmdPath)
		if err == nil {
			cmdPath = cmdPathFull
		}

		allowedCmdPaths = append(allowedCmdPaths, cmdPath)
	}

	// Load the profile.
	profileName, err := compressProfileLoad(sysOS, allowedCmdPaths, dstPath)
	if err != nil {
		return nil, fmt.Errorf("Failed loading compression profile: %w", err)
	}

	cleanup := func() { _ = deleteProfile(sysOS, profileName, profileName) }
	revert.Add(cleanup)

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

	revert.Success()
	return cleanup, nil
}

// compressProfileLoad loads [compressProfileTpl] with the given arguments. A name is generated at random for the profile
// because it should be loaded and unloaded as necessary using [CompressWrapper].
func compressProfileLoad(sysOS *sys.OS, allowedCommandPaths []string, dstPath string) (string, error) {
	revert := revert.New()
	defer revert.Fail()

	// Generate a temporary profile name.
	name := profileName("compress", uuid.New().String())
	profilePath := filepath.Join(aaPath, "profiles", name)

	// Generate the profile
	content, err := compressProfile(name, allowedCommandPaths, dstPath)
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

// compressProfile generates the AppArmor profile template from the given destination path.
func compressProfile(name string, allowedCommandPaths []string, dstPath string) (string, error) {
	sb := &strings.Builder{}
	err := compressProfileTpl.Execute(sb, map[string]any{
		"allowedCommandPaths": allowedCommandPaths,
		"name":                name,
		"hasDstPath":          dstPath != "",
		"dstPath":             dstPath,
		"snap":                shared.InSnap(),
	})
	if err != nil {
		return "", err
	}

	return sb.String(), nil
}
