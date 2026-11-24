package drivers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	yaml "gopkg.in/yaml.v2"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/idmap"
	"github.com/canonical/lxd/shared/osarch"
)

// newTemplateTestInstance builds a minimal *lxc instance backed by an on-disk
// layout under a temporary LXD_DIR, suitable for exercising templateApplyNow.
// It writes the provided metadata to metadata.yaml and returns the instance
// along with the paths of its rootfs and templates directories.
func newTemplateTestInstance(t *testing.T, meta api.ImageMetadata) (d *lxc, rootfsDir string, templatesDir string) {
	t.Helper()

	lxdDir := t.TempDir()
	t.Setenv("LXD_DIR", lxdDir)

	// project.Instance() does not prefix instance names in the default project,
	// so the on-disk directory is simply containers/<name>.
	const instName = "c1"
	instDir := filepath.Join(lxdDir, "containers", instName)

	rootfsDir = filepath.Join(instDir, "rootfs")
	templatesDir = filepath.Join(instDir, "templates")

	for _, dir := range []string{instDir, rootfsDir, templatesDir} {
		err := os.MkdirAll(dir, 0755)
		if err != nil {
			t.Fatalf("Failed creating instance directory %q: %v", dir, err)
		}
	}

	metaBytes, err := yaml.Marshal(meta)
	if err != nil {
		t.Fatalf("Failed marshalling metadata: %v", err)
	}

	err = os.WriteFile(filepath.Join(instDir, "metadata.yaml"), metaBytes, 0644)
	if err != nil {
		t.Fatalf("Failed writing metadata.yaml: %v", err)
	}

	// Map the container root (uid/gid 0) onto the current user so that the
	// ownership fixups performed by templateApplyNow (which chown created files
	// and directories to the mapped root) succeed when the test runs unprivileged.
	uid := int64(os.Getuid())
	gid := int64(os.Getgid())
	idmapJSON, err := json.Marshal([]idmap.IdmapEntry{
		{Isuid: true, Nsid: 0, Hostid: uid, Maprange: 1},
		{Isgid: true, Nsid: 0, Hostid: gid, Maprange: 1},
	})
	if err != nil {
		t.Fatalf("Failed marshalling idmap: %v", err)
	}

	d = &lxc{
		common: common{
			architecture:    osarch.ARCH_64BIT_INTEL_X86,
			dbType:          instancetype.Container,
			name:            instName,
			project:         project.Default,
			expandedConfig:  map[string]string{},
			expandedDevices: deviceConfig.Devices{},
			localConfig:     map[string]string{"volatile.last_state.idmap": string(idmapJSON)},
		},
	}

	return d, rootfsDir, templatesDir
}

func TestTemplateApplyNowSecurity(t *testing.T) {
	t.Run("renders regular template source", func(t *testing.T) {
		meta := api.ImageMetadata{
			Templates: map[string]*api.ImageMetadataTemplate{
				"/etc/target": {
					When:     []string{string(instance.TemplateTriggerCreate)},
					Template: "hello.tpl",
				},
			},
		}

		d, rootfsDir, templatesDir := newTemplateTestInstance(t, meta)

		err := os.WriteFile(filepath.Join(templatesDir, "hello.tpl"), []byte("hello"), 0644)
		if err != nil {
			t.Fatalf("Failed writing template source: %v", err)
		}

		err = d.templateApplyNow(instance.TemplateTriggerCreate)
		if err != nil {
			t.Fatalf("templateApplyNow returned error: %v", err)
		}

		content, err := os.ReadFile(filepath.Join(rootfsDir, "etc", "target"))
		if err != nil {
			t.Fatalf("Failed reading rendered file: %v", err)
		}

		if string(content) != "hello" {
			t.Fatalf("Unexpected rendered content %q", string(content))
		}
	})

	t.Run("rejects FIFO template source", func(t *testing.T) {
		meta := api.ImageMetadata{
			Templates: map[string]*api.ImageMetadataTemplate{
				"/etc/target": {
					When:     []string{string(instance.TemplateTriggerCreate)},
					Template: "pipe.tpl",
				},
			},
		}

		d, rootfsDir, templatesDir := newTemplateTestInstance(t, meta)

		err := syscall.Mkfifo(filepath.Join(templatesDir, "pipe.tpl"), 0600)
		if err != nil {
			t.Fatalf("Failed creating FIFO template source: %v", err)
		}

		err = d.templateApplyNow(instance.TemplateTriggerCreate)
		if err == nil {
			t.Fatalf("Expected error for FIFO template source")
		}

		_, err = os.Stat(filepath.Join(rootfsDir, "etc", "target"))
		if !os.IsNotExist(err) {
			t.Fatalf("Expected no target file to be created, got err: %v", err)
		}
	})

	t.Run("rejects FIFO metadata.yaml", func(t *testing.T) {
		d, _, _ := newTemplateTestInstance(t, api.ImageMetadata{})

		metaPath := filepath.Join(d.Path(), "metadata.yaml")
		err := os.Remove(metaPath)
		if err != nil {
			t.Fatalf("Failed removing metadata.yaml: %v", err)
		}

		err = syscall.Mkfifo(metaPath, 0600)
		if err != nil {
			t.Fatalf("Failed creating FIFO metadata.yaml: %v", err)
		}

		err = d.templateApplyNow(instance.TemplateTriggerCreate)
		if err == nil {
			t.Fatalf("Expected error for FIFO metadata.yaml")
		}
	})

	t.Run("rejects intra-root symlink metadata.yaml", func(t *testing.T) {
		d, _, _ := newTemplateTestInstance(t, api.ImageMetadata{})

		metaPath := filepath.Join(d.Path(), "metadata.yaml")
		err := os.Rename(metaPath, filepath.Join(d.Path(), "real.yaml"))
		if err != nil {
			t.Fatalf("Failed moving metadata.yaml: %v", err)
		}

		err = os.Symlink("real.yaml", metaPath)
		if err != nil {
			t.Fatalf("Failed creating metadata.yaml symlink: %v", err)
		}

		err = d.templateApplyNow(instance.TemplateTriggerCreate)
		if err == nil {
			t.Fatalf("Expected error for symlinked metadata.yaml")
		}
	})
}
