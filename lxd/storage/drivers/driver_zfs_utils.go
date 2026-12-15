package drivers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/units"
)

const (
	// zfsBlockVolSuffix suffix used for block content type volumes.
	zfsBlockVolSuffix = ".block"

	// zfsISOVolSuffix suffix used for iso content type volumes.
	zfsISOVolSuffix = ".iso"

	// zfsMinBlocksize is a minimum value for recordsize and volblocksize properties.
	zfsMinBlocksize = 512

	// zfsMaxBlocksize is a maximum value for recordsize and volblocksize properties.
	zfsMaxBlocksize = 16 * 1024 * 1024

	// zfsMaxVolBlocksize is a maximum value for volblocksize property.
	zfsMaxVolBlocksize = 128 * 1024
)

func (d *zfs) dataset(vol Volume, deleted bool) string {
	name, snapName, _ := api.GetParentAndSnapshotName(vol.name)

	if vol.volType == VolumeTypeImage && vol.contentType == ContentTypeFS && d.isBlockBacked(vol) {
		name = name + "_" + vol.ConfigBlockFilesystem()
	}

	if (vol.volType == VolumeTypeVM || vol.volType == VolumeTypeImage) && vol.contentType == ContentTypeBlock {
		name = name + zfsBlockVolSuffix
	} else if vol.volType == VolumeTypeCustom && vol.contentType == ContentTypeISO {
		name = name + zfsISOVolSuffix
	}

	if snapName != "" {
		if deleted {
			name = name + "@deleted-" + uuid.New().String()
		} else {
			name = name + "@snapshot-" + snapName
		}
	} else if deleted {
		if vol.volType != VolumeTypeImage {
			name = uuid.New().String()
		}

		return d.config["zfs.pool_name"] + "/deleted/" + string(vol.volType) + "/" + name
	}

	return d.config["zfs.pool_name"] + "/" + string(vol.volType) + "/" + name
}

func (d *zfs) createDataset(dataset string, options ...string) error {
	args := make([]string, 0, 1+2*len(options)+1)
	args = append(args, "create")
	for _, option := range options {
		args = append(args, "-o", option)
	}

	args = append(args, dataset)

	_, err := shared.RunCommand(context.TODO(), "zfs", args...)
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) createVolume(dataset string, size int64, options ...string) error {
	args := make([]string, 0, 4+2*len(options)+1)
	args = append(args, "create", "-s", "-V", strconv.FormatInt(size, 10))
	for _, option := range options {
		args = append(args, "-o", option)
	}

	args = append(args, dataset)

	_, err := shared.RunCommand(context.TODO(), "zfs", args...)
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) datasetExists(dataset string) (bool, error) {
	out, err := shared.RunCommand(context.TODO(), "zfs", "get", "-H", "-o", "name", "name", dataset)
	if err != nil {
		return false, nil
	}

	return strings.TrimSpace(out) == dataset, nil
}

func (d *zfs) deleteDatasetRecursive(dataset string) error {
	// Locate the origin snapshot (if any).
	origin, err := d.getDatasetProperty(dataset, "origin")
	if err != nil {
		return err
	}

	// Delete the dataset (and any snapshots left).
	_, err = shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "zfs", "destroy", "-r", dataset)
	if err != nil {
		return err
	}

	// Check if the origin can now be deleted.
	if origin != "" && origin != "-" {
		// It will be set non-empty if origin (or parent of) should be deleted.
		var originToDelete string

		// Determine if the origin is a temporary snapshot created.
		if strings.Contains(origin, "@deleted-") || strings.Contains(origin, "@copy-") {
			originToDelete = origin
		} else if strings.HasPrefix(origin, d.config["zfs.pool_name"]+"/deleted/") {
			// This is a snapshot in deleted/ dataset.
			// Keep it as a snapshot path, don't strip the @ part
			originToDelete = origin
		}

		// If no origin needs to be deleted we're done.
		if originToDelete == "" {
			return nil
		}

		// Check if the origin has any clones.
		clones, err := d.getClones(originToDelete)
		if err != nil {
			return err
		}

		// If there are clones, we can't delete the origin.
		if len(clones) > 0 {
			return nil
		}

		// For snapshots in deleted/ datasets, we need special handling
		if strings.Contains(originToDelete, "@") && strings.HasPrefix(originToDelete, d.config["zfs.pool_name"]+"/deleted/") {
			parentVolume, _, _ := strings.Cut(originToDelete, "@")
			// Delete just this snapshot (not recursive)
			_, err = shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "zfs", "destroy", originToDelete)
			if err != nil {
				return err
			}

			// Check if the parent volume has any remaining snapshots or clones.
			parentClones, err := d.getClones(parentVolume)
			if err != nil {
				return err
			}

			parentSnapshots, err := d.getDatasets(parentVolume, "snapshot")
			if err != nil {
				return err
			}

			// If no clones and no snapshots, delete the parent volume and recurse
			if len(parentClones) == 0 && len(parentSnapshots) == 0 {
				// Use recursive deletion to continue up the chain
				err = d.deleteDatasetRecursive(parentVolume)
				if err != nil {
					return err
				}
			}
		} else {
			// For regular temporary snapshots or volumes, recurse
			err = d.deleteDatasetRecursive(originToDelete)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (d *zfs) getClones(dataset string) ([]string, error) {
	out, err := shared.RunCommand(context.TODO(), "zfs", "get", "-H", "-p", "-r", "-o", "value", "clones", dataset)
	if err != nil {
		return nil, err
	}

	clones := []string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == dataset || line == "" || line == "-" {
			continue
		}

		clones = append(clones, strings.TrimPrefix(line, dataset+"/"))
	}

	return clones, nil
}

func (d *zfs) getDatasets(dataset string, types string) ([]string, error) {
	out, err := shared.RunCommand(context.TODO(), "zfs", "get", "-H", "-r", "-o", "name", "-t", types, "name", dataset)
	if err != nil {
		return nil, err
	}

	children := []string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == dataset || line == "" {
			continue
		}

		children = append(children, strings.TrimPrefix(line, dataset))
	}

	return children, nil
}

// filterRedundantOptions filters out options for setting dataset properties that match with the values already set.
func (d *zfs) filterRedundantOptions(dataset string, options ...string) ([]string, error) {
	keys := make([]string, 0, len(options))
	values := make([]string, 0, len(options))

	// Extract keys and values from options.
	for _, option := range options {
		key, value, found := strings.Cut(option, "=")
		if !found {
			return nil, fmt.Errorf("Wrongly formatted option %q", option)
		}

		keys = append(keys, key)
		values = append(values, value)
	}

	// Get current values for the keys.
	currentProperties, err := d.getDatasetProperties(dataset, keys...)
	if err != nil {
		return nil, err
	}

	var resultantOptions []string

	// Change property values that are different from the current value.
	for propertyIndex := range keys {
		if currentProperties[keys[propertyIndex]] == "posix" && values[propertyIndex] == "posixacl" { // "posixacl" is an alias for "posix"
			continue
		}

		if currentProperties[keys[propertyIndex]] != values[propertyIndex] {
			resultantOptions = append(resultantOptions, options[propertyIndex])
		}
	}

	return resultantOptions, nil
}

func (d *zfs) setDatasetProperties(dataset string, options ...string) error {
	args := make([]string, 0, 1+len(options)+1)
	args = append(args, "set")
	args = append(args, options...)
	args = append(args, dataset)

	_, err := shared.RunCommand(context.TODO(), "zfs", args...)
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) setBlocksizeFromConfig(vol Volume) error {
	size := vol.ExpandedConfig("zfs.blocksize")
	if size == "" {
		return nil
	}

	// Convert to bytes.
	sizeBytes, err := units.ParseByteSizeString(size)
	if err != nil {
		return err
	}

	return d.setBlocksize(vol, sizeBytes)
}

func (d *zfs) setBlocksize(vol Volume, size int64) error {
	if vol.contentType != ContentTypeFS {
		return nil
	}

	err := d.setDatasetProperties(d.dataset(vol, false), fmt.Sprintf("recordsize=%d", size))
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) getDatasetProperty(dataset string, key string) (string, error) {
	output, err := shared.RunCommand(context.TODO(), "zfs", "get", "-H", "-p", "-o", "value", key, dataset)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(output), nil
}

// checkReceivedVolumeSize checks that a received zvol is not larger than the configured size of the volume.
func (d *zfs) checkReceivedVolumeSize(vol Volume) error {
	sizeBytes, err := units.ParseByteSizeString(vol.ConfigSize())
	if err != nil {
		return err
	}

	dataset := d.dataset(vol, false)
	props, err := d.getDatasetProperties(dataset, "volsize", "volblocksize")
	if err != nil {
		return err
	}

	volSize, err := strconv.ParseInt(props["volsize"], 10, 64)
	if err != nil {
		return fmt.Errorf("Failed parsing size of received dataset %q: %w", dataset, err)
	}

	blockSize, err := strconv.ParseInt(props["volblocksize"], 10, 64)
	if err != nil || blockSize <= 0 {
		return fmt.Errorf("Invalid block size of received dataset %q", dataset)
	}

	// The source rounded the size up to its own block size.
	if volSize > roundAbove(blockSize, sizeBytes) {
		return fmt.Errorf("Received dataset %q is larger than the volume size", dataset)
	}

	return nil
}

func (d *zfs) getDatasetProperties(dataset string, keys ...string) (map[string]string, error) {
	output, err := shared.RunCommand(context.TODO(), "zfs", "get", "-H", "-p", "-o", "property,value", strings.Join(keys, ","), dataset)
	if err != nil {
		return nil, err
	}

	props := make(map[string]string, len(keys))

	for row := range strings.SplitSeq(output, "\n") {
		key, val, found := strings.Cut(row, "\t")
		if !found {
			continue
		}

		props[key] = val
	}

	return props, nil
}

// version returns the ZFS version based on kernel module version on package.
func (d *zfs) version() (string, error) {
	// Loaded kernel module version
	outBytes, err := os.ReadFile("/sys/module/zfs/version")
	if err == nil {
		return strings.TrimSpace(string(outBytes)), nil
	}

	// Module information version
	out, err := shared.RunCommand(context.TODO(), "modinfo", "-F", "version", "zfs")
	if err == nil {
		return strings.TrimSpace(out), nil
	}

	// This function is only really ever relevant on Ubuntu as the only
	// distro that ships out of sync tools and kernel modules
	out, err = shared.RunCommand(context.TODO(), "dpkg-query", "--showformat=${Version}", "--show", "zfsutils-linux")
	if out != "" && err == nil {
		return strings.TrimSpace(out), nil
	}

	return "", errors.New("Could not determine ZFS module version")
}

// initialDatasets returns the list of all expected datasets.
func (d *zfs) initialDatasets() []string {
	entries := make([]string, 0, 1+len(d.Info().VolumeTypes)*2)
	entries = append(entries, "deleted")

	// Iterate over the listed supported volume types.
	for _, volType := range d.Info().VolumeTypes {
		entries = append(entries, BaseDirectories[volType].Paths[0], "deleted/"+BaseDirectories[volType].Paths[0])
	}

	return entries
}

func (d *zfs) needsRecursion(dataset string) bool {
	// Ignore snapshots for the test.
	dataset, _, _ = strings.Cut(dataset, "@")

	entries, err := d.getDatasets(dataset, "filesystem,volume")
	if err != nil {
		return false
	}

	return len(entries) != 0
}

func (d *zfs) sendDataset(dataset string, parent string, volSrcArgs *migration.VolumeSourceArgs, conn io.ReadWriteCloser, wrapper ioprogress.WriterWrapper) error {
	defer func() { _ = conn.Close() }()

	// Assemble zfs send command.
	args := []string{"send"}

	// Check if nesting is required.
	// We only want to use recursion (and possible raw) mode if required as it can interfere with ZFS encryption.
	if d.needsRecursion(dataset) {
		args = append(args, "--replicate")

		if zfsRaw {
			args = append(args, "--raw")
		}
	}

	if slices.Contains(volSrcArgs.MigrationType.Features, "compress") {
		args = append(args, "-c", "-L")
	}

	if parent != "" {
		args = append(args, "-i", parent)
	}

	cmd := exec.Command("zfs", append(args, dataset)...)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	// Setup progress tracker.
	var stdout io.WriteCloser = conn
	if wrapper != nil {
		stdout = wrapper(conn)
	}

	cmd.Stdout = stdout

	// Run the command.
	err = cmd.Start()
	if err != nil {
		return err
	}

	// Read any error.
	output, _ := io.ReadAll(stderr)

	// Handle errors.
	err = cmd.Wait()
	if err != nil {
		return fmt.Errorf("zfs send failed: %w (%s)", err, string(output))
	}

	return nil
}

// zfsReceiveArgs returns the zfs arguments for receiving a stream from a backup or from another server.
func zfsReceiveArgs(dataset string) []string {
	// The stream is untrusted, do not mount the dataset and ignore the stream's mountpoint and holds.
	return []string{"receive", "-u", "-h", "-x", "mountpoint", "-F", dataset}
}

// checkReceivedDataset checks that the dataset received for the volume has the type the volume needs.
// A dataset of another type is deleted.
func (d *zfs) checkReceivedDataset(vol Volume) error {
	dataset, _, _ := strings.Cut(d.dataset(vol, false), "@")

	// Same rule as in CreateVolume.
	wantType := "volume"
	if vol.contentType == ContentTypeFS && !d.isBlockBacked(vol) {
		wantType = "filesystem"
	}

	gotType, err := d.getDatasetProperty(dataset, "type")
	if err != nil {
		return fmt.Errorf("Failed getting type of received dataset %q: %w", dataset, err)
	}

	if gotType == wantType {
		return nil
	}

	// The sender chose the properties of this dataset, do not keep it.
	_, err = shared.RunCommandRetry(context.TODO(), noKillRetryOpts, "zfs", "destroy", "-r", dataset)
	if err != nil {
		return fmt.Errorf("Failed deleting received dataset %q of unexpected type %q: %w", dataset, gotType, err)
	}

	return fmt.Errorf("Received dataset %q has type %q, expected %q", dataset, gotType, wantType)
}

func (d *zfs) receiveDataset(vol Volume, conn io.ReadWriteCloser, writeWrapper func(io.WriteCloser) io.WriteCloser) error {
	// Assemble zfs receive command.
	cmd := exec.Command("zfs", zfsReceiveArgs(d.dataset(vol, false))...)

	// Prepare stdin/stderr.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	// Forward input through stdin.
	chCopyConn := make(chan error, 1)
	go func() {
		_, err = io.Copy(stdin, conn)
		_ = stdin.Close()
		chCopyConn <- err
	}()

	// Run the command.
	err = cmd.Start()
	if err != nil {
		return err
	}

	// Read any error.
	output, _ := io.ReadAll(stderr)

	// Handle errors.
	errs := []error{}
	chCopyConnErr := <-chCopyConn

	err = cmd.Wait()
	if err != nil {
		errs = append(errs, err)

		if chCopyConnErr != nil {
			errs = append(errs, chCopyConnErr)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("Problem with zfs receive: (%v) %s", errs, string(output))
	}

	return d.checkReceivedDataset(vol)
}

// ValidateZfsBlocksize validates blocksize property value on the pool.
func ValidateZfsBlocksize(value string) error {
	// Convert to bytes.
	sizeBytes, err := units.ParseByteSizeString(value)
	if err != nil {
		return err
	}

	if sizeBytes < zfsMinBlocksize || sizeBytes > zfsMaxBlocksize || (sizeBytes&(sizeBytes-1)) != 0 {
		return errors.New("Value should be between 512B and 16MiB, and be power of 2")
	}

	return nil
}

// ZFSDataset is the structure used to store information about a dataset.
type ZFSDataset struct {
	Name string `json:"name" yaml:"name"`
	GUID string `json:"guid" yaml:"guid"`
}

// ZFSMetaDataHeader is the meta data header about the datasets being sent/stored.
type ZFSMetaDataHeader struct {
	SnapshotDatasets []ZFSDataset `json:"snapshot_datasets" yaml:"snapshot_datasets"`
}

// validateDatasetHeader rejects a migration header received from the peer whose snapshot names
// could escape the parent volume, or that lists a snapshot more than once.
func (d *zfs) validateDatasetHeader(header ZFSMetaDataHeader) error {
	seen := make(map[string]struct{}, len(header.SnapshotDatasets))
	for _, dataset := range header.SnapshotDatasets {
		err := instancetype.ValidSnapName(dataset.Name)
		if err != nil {
			return fmt.Errorf("Invalid dataset snapshot name %q: %w", dataset.Name, err)
		}

		// ValidSnapName accepts ".", which filepath.Clean collapses to the parent snapshot directory.
		if dataset.Name == "." {
			return fmt.Errorf("Invalid dataset snapshot name %q", dataset.Name)
		}

		_, found := seen[dataset.Name]
		if found {
			return fmt.Errorf("Dataset snapshot %q is listed more than once", dataset.Name)
		}

		seen[dataset.Name] = struct{}{}
	}

	return nil
}

// validateSnapshotsToSync rejects a refresh that would receive a snapshot which was neither
// negotiated for the migration nor already present on the target.
func (d *zfs) validateSnapshotsToSync(syncSnapshots []string, negotiatedSnapshots []string, localSnapshots []string) error {
	for _, snapName := range syncSnapshots {
		if !slices.Contains(negotiatedSnapshots, snapName) && !slices.Contains(localSnapshots, snapName) {
			return fmt.Errorf("Dataset snapshot %q was not negotiated for this migration", snapName)
		}
	}

	return nil
}

func (d *zfs) datasetHeader(vol Volume, snapshots []string) (*ZFSMetaDataHeader, error) {
	migrationHeader := ZFSMetaDataHeader{
		SnapshotDatasets: make([]ZFSDataset, len(snapshots)),
	}

	for i, snapName := range snapshots {
		snapVol, _ := vol.NewSnapshot(snapName)

		guid, err := d.getDatasetProperty(d.dataset(snapVol, false), "guid")
		if err != nil {
			return nil, err
		}

		migrationHeader.SnapshotDatasets[i].Name = snapName
		migrationHeader.SnapshotDatasets[i].GUID = guid
	}

	return &migrationHeader, nil
}

func (d *zfs) delegateDataset(vol Volume, pid int) error {
	_, err := shared.RunCommand(context.TODO(), "zfs", "zone", fmt.Sprintf("/proc/%d/ns/user", pid), d.dataset(vol, false))
	if err != nil {
		return err
	}

	return nil
}

// ZFSSupportsDelegation returns true if the ZFS version on the system supports user namespace delegation.
func ZFSSupportsDelegation() bool {
	return zfsDelegate
}

// parseImageVariantName parses an image dataset name into fingerprint and
// variant suffix. For example:
//   - "abc123" -> ("abc123", "")
//   - "abc123_btrfs" -> ("abc123", "btrfs")
func parseImageVariantName(name string) (fingerprint string, suffix string) {
	// Image fingerprints are hex strings (SHA256) and don't contain underscores.
	// The variant suffix is appended after an underscore.
	fingerprint, suffix, found := strings.Cut(name, "_")
	if found && fingerprint != "" {
		return fingerprint, suffix
	}

	return name, ""
}

// variantMatchesConfig checks if a variant (identified by its suffix) matches
// the given pool configuration. For example:
//   - ("", false, "ext4") -> true
//   - ("ext4", true, "ext4") -> true
//   - ("btrfs", true, "ext4") -> false
func variantMatchesConfig(suffix string, poolIsBlockBacked bool, poolBlockFS string) bool {
	if suffix == "" {
		return !poolIsBlockBacked
	}

	return poolIsBlockBacked && poolBlockFS == suffix
}

// getPoolBlockConfig extracts block mode and filesystem settings from a pool config map.
// Returns whether block mode is enabled and the effective filesystem (defaulting to DefaultFilesystem).
func getPoolBlockConfig(config map[string]string) (isBlockBacked bool, blockFS string) {
	isBlockBacked = shared.IsTrue(config["volume.zfs.block_mode"])
	blockFS = config["volume.block.filesystem"]
	if blockFS == "" {
		blockFS = DefaultFilesystem
	}

	return isBlockBacked, blockFS
}

// variantNeedsRecreateForBlocksize checks if an existing variant's volblocksize
// differs from what the new config requires.
func (d *zfs) variantNeedsRecreateForBlocksize(dataset string, vol Volume) (bool, error) {
	currentBlocksize, err := d.getDatasetProperty(dataset, "volblocksize")
	if err != nil {
		return false, err
	}

	desiredBlocksize := vol.ExpandedConfig("zfs.blocksize")
	if desiredBlocksize == "" {
		// No specific blocksize requested, use default (don't need to recreate).
		return false, nil
	}

	desiredBytes, err := units.ParseByteSizeString(desiredBlocksize)
	if err != nil {
		return false, err
	}

	// zfs.blocksize may be configured up to 16MiB but volblocksize is capped at 128KiB.
	if desiredBytes > zfsMaxVolBlocksize {
		desiredBytes = zfsMaxVolBlocksize
	}

	currentBytes, err := units.ParseByteSizeString(currentBlocksize)
	if err != nil {
		return false, err
	}

	return currentBytes != desiredBytes, nil
}
