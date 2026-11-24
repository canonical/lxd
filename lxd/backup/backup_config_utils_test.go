package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/shared/api"
)

func TestConvertFormat(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name               string
		sourceBackupConf   *config.Config
		expectedBackupConf *config.Config
		convertToVersion   uint32
	}{
		{
			name:               "The conversion does not drop the internal metadata (to 2)",
			sourceBackupConf:   config.NewConfig(now),
			expectedBackupConf: config.NewConfig(now),
			convertToVersion:   api.BackupMetadataVersion2,
		},
		{
			name:               "The conversion does not drop the internal metadata (to 1)",
			sourceBackupConf:   config.NewConfig(now),
			expectedBackupConf: config.NewConfig(now),
			convertToVersion:   api.BackupMetadataVersion1,
		},
	}

	for _, test := range tests {
		convertedBackupConf, err := ConvertFormat(test.sourceBackupConf, test.convertToVersion)
		if err != nil {
			t.Errorf("%s: Failed converting the format: %v", test.name, err)
		}

		if !convertedBackupConf.LastModified().Equal(test.expectedBackupConf.LastModified()) {
			t.Errorf("%s: Last modified times do not match: %q != %q", test.name, convertedBackupConf.LastModified(), test.expectedBackupConf.LastModified())
		}
	}
}

func TestBackupConfigOmitsStoragePoolConfig(t *testing.T) {
	const secretKey = "secret.pool.key"
	const secretValue = "secret-pool-config-value"

	newPool := func(name string) *api.StoragePool {
		return &api.StoragePool{
			Name:        name,
			Driver:      "dir",
			Config:      map[string]string{secretKey: secretValue, "source": "/" + secretValue},
			Description: "Pool " + name,
		}
	}

	instance := &api.Instance{
		Name:    "c1",
		Type:    string(api.InstanceTypeContainer),
		Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "pool1"}},
	}

	instanceVolume := &config.Volume{StorageVolume: api.StorageVolume{Name: "c1", Type: "container", Pool: "pool1"}}
	customVolume := &config.Volume{StorageVolume: api.StorageVolume{Name: "vol1", Type: "custom", Pool: "pool2"}}

	tests := []struct {
		name          string
		backupConf    *config.Config
		version       uint32
		expectedPools []string
	}{
		{
			name: "Instance backup config (version 2)",
			backupConf: &config.Config{
				Version:  api.BackupMetadataVersion2,
				Instance: instance,
				Pools:    []*config.BackupStoragePool{{StoragePool: newPool("pool1")}, {StoragePool: newPool("pool2")}},
				Volumes:  []*config.Volume{instanceVolume, customVolume},
			},
			version:       api.BackupMetadataVersion2,
			expectedPools: []string{"pool1", "pool2"},
		},
		{
			name: "Instance backup config (version 1)",
			backupConf: &config.Config{
				Version:  api.BackupMetadataVersion2,
				Instance: instance,
				Pools:    []*config.BackupStoragePool{{StoragePool: newPool("pool1")}},
				Volumes:  []*config.Volume{instanceVolume},
			},
			version:       api.BackupMetadataVersion1,
			expectedPools: []string{"pool1"},
		},
		{
			name: "Legacy instance backup config converted to version 2",
			backupConf: &config.Config{
				Container: instance,                                                 //nolint:govet,staticcheck
				Pool:      &config.BackupStoragePool{StoragePool: newPool("pool1")}, //nolint:govet,staticcheck
				Volume:    &instanceVolume.StorageVolume,                            //nolint:govet,staticcheck
			},
			version:       api.BackupMetadataVersion2,
			expectedPools: []string{"pool1"},
		},
		{
			name: "Custom volume backup config (version 2)",
			backupConf: &config.Config{
				Version: api.BackupMetadataVersion2,
				Pools:   []*config.BackupStoragePool{{StoragePool: newPool("pool2")}},
				Volumes: []*config.Volume{customVolume},
			},
			version:       api.BackupMetadataVersion2,
			expectedPools: []string{"pool2"},
		},
		{
			name: "Custom volume backup config (version 1)",
			backupConf: &config.Config{
				Version: api.BackupMetadataVersion2,
				Pools:   []*config.BackupStoragePool{{StoragePool: newPool("pool2")}},
				Volumes: []*config.Volume{customVolume},
			},
			version: api.BackupMetadataVersion1,
		},
	}

	// collectPools returns all pools (current and deprecated) in a backup config.
	collectPools := func(c *config.Config) []*config.BackupStoragePool {
		pools := append([]*config.BackupStoragePool{}, c.Pools...)
		if c.Pool != nil { //nolint:staticcheck
			pools = append(pools, c.Pool) //nolint:staticcheck
		}

		return pools
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			converted, err := ConvertFormat(test.backupConf, test.version)
			require.NoError(t, err)

			// The in-memory representation must retain the pool config.
			for _, pool := range collectPools(converted) {
				assert.Equal(t, secretValue, pool.Config[secretKey])
			}

			// Both the backup.yaml file and the index.yaml file (which embeds the config) are checked.
			index := Info{Name: "backup", Pool: "pool1", Config: converted}

			encoders := map[string]struct {
				marshal   func(any) ([]byte, error)
				unmarshal func([]byte, any) error
			}{
				"yaml": {marshal: yaml.Marshal, unmarshal: yaml.Unmarshal},
				"json": {marshal: json.Marshal, unmarshal: json.Unmarshal},
			}

			for encName, enc := range encoders {
				backupFile, err := enc.marshal(converted)
				require.NoError(t, err)

				indexFile, err := enc.marshal(&index)
				require.NoError(t, err)

				for fileName, data := range map[string][]byte{"backup": backupFile, "index": indexFile} {
					assert.NotContains(t, string(data), secretKey, "%s %s file contains storage pool config", fileName, encName)
					assert.NotContains(t, string(data), secretValue, "%s %s file contains storage pool config", fileName, encName)
				}

				decoded := config.NewConfig(time.Time{})
				require.NoError(t, enc.unmarshal(backupFile, decoded))

				decodedIndex := Info{}
				require.NoError(t, enc.unmarshal(indexFile, &decodedIndex))
				require.NotNil(t, decodedIndex.Config)

				for _, c := range []*config.Config{decoded, decodedIndex.Config} {
					pools := collectPools(c)
					require.Len(t, pools, len(collectPools(converted)))

					for _, pool := range pools {
						require.NotNil(t, pool.StoragePool)
						assert.Empty(t, pool.Config, "Decoded %s pool %q contains config", encName, pool.Name)
					}

					// Metadata other than the pool config must be preserved.
					if test.version >= api.BackupMetadataVersion2 {
						names := make([]string, 0, len(c.Pools))
						for _, pool := range c.Pools {
							names = append(names, pool.Name)
							assert.Equal(t, "dir", pool.Driver)
							assert.Equal(t, "Pool "+pool.Name, pool.Description)
						}

						assert.Equal(t, test.expectedPools, names)
					}
				}
			}

			// Serializing must not mutate the original pool config.
			for _, pool := range collectPools(converted) {
				assert.Equal(t, secretValue, pool.Config[secretKey])
			}
		})
	}
}

func TestParseConfigYamlFileRejectsNonRegularFiles(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "target.yaml"), []byte("version: 2\n"), 0600))
		require.NoError(t, os.Symlink("target.yaml", filepath.Join(dir, "backup.yaml")))

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)

		defer func() { _ = root.Close() }()

		_, err = ParseConfigYamlFile(root)
		require.ErrorContains(t, err, "not a regular file")
	})

	t.Run("fifo", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "backup.yaml"), 0600))

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)

		defer func() { _ = root.Close() }()

		_, err = ParseConfigYamlFile(root)
		require.ErrorContains(t, err, "not a regular file")
	})
}
