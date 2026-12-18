package backup

import (
	"fmt"
	"path/filepath"

	"gopkg.in/yaml.v2"

	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/osroot"
)

// Config represents the config of a backup that can be stored in a backup.yaml file (or embedded in index.yaml).
type Config struct {
	Container       *api.Instance                `yaml:"container,omitempty"` // Used by VM backups too.
	Snapshots       []*api.InstanceSnapshot      `yaml:"snapshots,omitempty"`
	Pool            *api.StoragePool             `yaml:"pool,omitempty"`
	Volume          *api.StorageVolume           `yaml:"volume,omitempty"`
	VolumeSnapshots []*api.StorageVolumeSnapshot `yaml:"volume_snapshots,omitempty"`
}

// ToInstanceDBArgs converts the instance config in the backup config to DB InstanceArgs.
func (c *Config) ToInstanceDBArgs(projectName string) *db.InstanceArgs {
	if c.Container == nil {
		return nil
	}

	arch, _ := osarch.ArchitectureId(c.Container.Architecture)
	instanceType, _ := instancetype.New(c.Container.Type)

	inst := &db.InstanceArgs{
		Project:      projectName,
		Architecture: arch,
		BaseImage:    c.Container.Config["volatile.base_image"],
		Config:       c.Container.Config,
		CreationDate: c.Container.CreatedAt,
		Type:         instanceType,
		Description:  c.Container.Description,
		Devices:      deviceConfig.NewDevices(c.Container.Devices),
		Ephemeral:    c.Container.Ephemeral,
		LastUsedDate: c.Container.LastUsedAt,
		Name:         c.Container.Name,
		Profiles:     c.Container.Profiles,
		Stateful:     c.Container.Stateful,
	}

	return inst
}

// ParseConfigYamlFile decodes the YAML file at path specified into a Config.
// The file is opened through a root confined to its parent directory as it may come from an untrusted
// source. It must be a regular file (no symlink, FIFO or device) within that directory.
func ParseConfigYamlFile(path string) (*Config, error) {
	root, err := osroot.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}

	defer func() { _ = root.Close() }()

	data, err := filesystem.ReadRegularFileNoFollowInRoot(root, filepath.Base(path))
	if err != nil {
		return nil, err
	}

	backup := Config{}
	if err := yaml.Unmarshal(data, &backup); err != nil {
		return nil, err
	}

	return &backup, nil
}

// updateRootDevicePool updates the root disk device in the supplied list of devices to the pool
// specified. Returns true if a root disk device has been found and updated otherwise false.
func updateRootDevicePool(devices map[string]map[string]string, poolName string) bool {
	if devices != nil {
		devName, _, err := shared.GetRootDiskDevice(devices)
		if err == nil {
			devices[devName]["pool"] = poolName
			return true
		}
	}

	return false
}

// UpdateInstanceConfigStoragePool changes the pool information in the backup.yaml to the pool specified in b.Pool.
func UpdateInstanceConfigStoragePool(c *db.Cluster, b Info, mountPath string) error {
	// Load the storage pool.
	_, pool, _, err := c.GetStoragePool(b.Pool)
	if err != nil {
		return err
	}

	f := func(path string) error {
		// Read in the backup.yaml file.
		backup, err := ParseConfigYamlFile(path)
		if err != nil {
			return err
		}

		if backup.Container == nil {
			return fmt.Errorf("Instance definition in backup config is missing")
		}

		for i, snapshot := range backup.Snapshots {
			if snapshot == nil {
				return fmt.Errorf("Instance snapshot definition %d in backup config is missing", i)
			}
		}

		for i, snapshot := range backup.VolumeSnapshots {
			if snapshot == nil {
				return fmt.Errorf("Volume snapshot definition %d in backup config is missing", i)
			}
		}

		rootDiskDeviceFound := false

		// Change the pool in the backup.yaml.
		backup.Pool = pool

		if updateRootDevicePool(backup.Container.Devices, pool.Name) {
			rootDiskDeviceFound = true
		}

		if updateRootDevicePool(backup.Container.ExpandedDevices, pool.Name) {
			rootDiskDeviceFound = true
		}

		for _, snapshot := range backup.Snapshots {
			updateRootDevicePool(snapshot.Devices, pool.Name)
			updateRootDevicePool(snapshot.ExpandedDevices, pool.Name)
		}

		if !rootDiskDeviceFound {
			return fmt.Errorf("No root device could be found")
		}

		data, err := yaml.Marshal(&backup)
		if err != nil {
			return err
		}

		root, err := osroot.OpenRoot(filepath.Dir(path))
		if err != nil {
			return err
		}

		defer func() { _ = root.Close() }()

		return filesystem.WriteRegularFileInRoot(root, filepath.Base(path), data, 0644)
	}

	err = f(filepath.Join(mountPath, "backup.yaml"))
	if err != nil {
		return err
	}

	return nil
}
