package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.yaml.in/yaml/v2"

	"github.com/canonical/lxd/lxd/backup"
	backupConfig "github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/operationtype"
	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instancewriter"
	"github.com/canonical/lxd/lxd/lifecycle"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	"github.com/canonical/lxd/lxd/task"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/ioprogress"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

// Create a new backup.
func backupCreate(ctx context.Context, s *state.State, args db.InstanceBackup, sourceInst instance.Instance, version uint32, op *operations.Operation) error {
	projectName := sourceInst.Project().Name
	l := logger.AddContext(logger.Ctx{"project": projectName, "instance": sourceInst.Name(), "name": args.Name})
	l.Debug("Instance backup started")
	defer l.Debug("Instance backup finished")

	revert := revert.New()
	defer revert.Fail()

	// Get storage pool.
	pool, err := storagePools.LoadByInstance(s, sourceInst)
	if err != nil {
		return fmt.Errorf("Failed loading instance storage pool: %w", err)
	}

	// Ignore requests for optimized backups when pool driver doesn't support it.
	if args.OptimizedStorage && !pool.Driver().Info().OptimizedBackups {
		args.OptimizedStorage = false
	}

	// Create the database entry.
	var backupRow db.InstanceBackup

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		err := tx.CreateInstanceBackup(ctx, args)
		if err != nil {
			return fmt.Errorf("Failed creating instance backup record: %w", err)
		}

		backupRow, err = tx.GetInstanceBackup(ctx, projectName, args.Name)
		if err != nil {
			return fmt.Errorf("Failed getting instance backup record: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.DeleteInstanceBackup(ctx, backupRow.ID)
		})
	})

	// Get the backup struct.
	b, err := instance.BackupLoadByName(s, projectName, args.Name)
	if err != nil {
		return fmt.Errorf("Load backup object: %w", err)
	}

	// Detect compression method.
	var compress string
	b.SetCompressionAlgorithm(args.CompressionAlgorithm)
	if b.CompressionAlgorithm() != "" {
		compress = b.CompressionAlgorithm()
	} else {
		var p *api.Project
		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			project, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
			if err != nil {
				return err
			}

			p, err = project.ToAPI(ctx, tx.Tx())

			return err
		})
		if err != nil {
			return err
		}

		if p.Config["backups.compression_algorithm"] != "" {
			compress = p.Config["backups.compression_algorithm"]
		} else {
			compress = s.GlobalConfig.BackupsCompressionAlgorithm()
		}
	}

	// Create the target path if needed.
	backupsPathBase := s.BackupsStoragePath(projectName)

	backupsPath := filepath.Join(backupsPathBase, "instances", project.Instance(projectName, sourceInst.Name()))
	err = os.MkdirAll(filepath.Dir(backupsPath), 0700)
	if err != nil {
		return err
	}

	err = os.Mkdir(backupsPath, 0700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	} else if err == nil {
		revert.Add(func() { _ = os.Remove(backupsPath) })
	}

	target := filepath.Join(backupsPathBase, "instances", project.Instance(projectName, b.Name()))

	// Setup the tarball writer.
	l.Debug("Opening backup tarball for writing", logger.Ctx{"path": target})
	tarFileWriter, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("Error opening backup tarball for writing %q: %w", target, err)
	}

	defer func() { _ = tarFileWriter.Close() }()
	revert.Add(func() { _ = os.Remove(target) })

	// Get IDMap to unshift container as the tarball is created.
	var idmap *idmap.IdmapSet
	if sourceInst.Type() == instancetype.Container {
		c, ok := sourceInst.(instance.Container)
		if !ok {
			return errors.New("Invalid instance type")
		}

		idmap, err = c.DiskIdmap()
		if err != nil {
			return fmt.Errorf("Error getting container IDMAP: %w", err)
		}
	}

	// Create the tarball.
	tarPipeReader, tarPipeWriter := io.Pipe()
	defer func() { _ = tarPipeWriter.Close() }() // Ensure that go routine below always ends.

	// Fail the remaining tarball writes when the backup is cancelled.
	stopOnCancel := context.AfterFunc(ctx, func() { _ = tarPipeReader.CloseWithError(ctx.Err()) })
	defer stopOnCancel()

	tarWriter := instancewriter.NewInstanceTarWriter(tarPipeWriter, idmap)

	// Setup tar writer go routine, with optional compression.
	// The channel is buffered so that the writer can always end, also when the backup fails before it reads the result.
	tarWriterRes := make(chan error, 1)

	writerWrapper := ioprogress.NewProgressWriterWrapper(ioprogress.WithProgressReporter("create_backup", op))
	go func(resCh chan<- error) {
		l.Debug("Started backup tarball writer")
		defer l.Debug("Finished backup tarball writer")

		var writeErr error
		if compress != "none" {
			writeErr = compressFile(s.OS, compress, tarPipeReader, writerWrapper(tarFileWriter))
		} else {
			_, writeErr = io.Copy(writerWrapper(tarFileWriter), tarPipeReader)
		}

		// Report a cancellation rather than the error it caused in the writer.
		if writeErr != nil && ctx.Err() != nil {
			writeErr = ctx.Err()
		}

		// If a write error occurred, close the tarPipeReader to end the export.
		// Closing the reader rather than the writer keeps the first close error, so the remaining tarball writes
		// fail with the cancellation error instead of io.ErrClosedPipe.
		if writeErr != nil {
			_ = tarPipeReader.CloseWithError(writeErr)
		}

		resCh <- writeErr
	}(tarWriterRes)

	// waitTarballWriter ends the tarball writer and returns its error. It runs once, so that each return path waits
	// for the writer before the deferred calls close and remove the tarball file.
	waitTarballWriter := sync.OnceValue(func() error {
		_ = tarPipeWriter.Close()
		return <-tarWriterRes
	})
	defer func() { _ = waitTarballWriter() }()

	// Write index file.
	l.Debug("Adding backup index file")
	err = backupWriteIndex(sourceInst, pool, b.OptimizedStorage(), !b.InstanceOnly(), version, tarWriter)

	// Check backupWriteIndex for errors, and report a tarball writer error that caused them first.
	if err != nil {
		writeErr := waitTarballWriter()
		if writeErr != nil {
			return writeErr
		}

		return fmt.Errorf("Error writing backup index file: %w", err)
	}

	err = storagePools.CommitInstanceDiskOverlays(sourceInst)
	if err != nil {
		return err
	}

	err = pool.BackupInstance(sourceInst, tarWriter, b.OptimizedStorage(), !b.InstanceOnly(), version, nil)
	if err != nil {
		return fmt.Errorf("Backup create: %w", err)
	}

	// Close off the tarball file.
	err = tarWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tarball writer: %w", err)
	}

	// Close off the tarball pipe writer and wait for the go routine above to end.
	err = waitTarballWriter()
	if err != nil {
		return fmt.Errorf("Error writing tarball: %w", err)
	}

	err = tarFileWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tar file: %w", err)
	}

	// A cancel can arrive after the last tarball write, so do not keep a backup that was cancelled.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	revert.Success()
	s.Events.SendLifecycle(projectName, lifecycle.InstanceBackupCreated.Event(ctx, args.Name, b.Instance(), nil))

	return nil
}

// uploadSpaceTracker tracks in-flight upload disk reservations per project so concurrent
// uploads cannot each consume the project's full remaining disk budget.
type uploadSpaceTracker struct {
	mu       sync.Mutex
	reserved map[string]int64
}

var projectUploadSpace = &uploadSpaceTracker{
	reserved: map[string]int64{},
}

// uploadSpaceReservation represents a per-project disk space reservation held while an upload
// is streaming or waiting to be unpacked from its temporary file.
type uploadSpaceReservation struct {
	tracker     *uploadSpaceTracker
	projectName string
	bytes       int64
	budget      int64
	released    bool
}

// reserve deducts any already-reserved in-flight bytes for projectName from rawBudget and
// reserves the remaining budget for this upload. A negative rawBudget indicates no limit.
func (t *uploadSpaceTracker) reserve(projectName string, rawBudget int64) *uploadSpaceReservation {
	if rawBudget < 0 {
		return &uploadSpaceReservation{budget: -1, released: true}
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	avail := max(rawBudget-t.reserved[projectName], 0)
	t.reserved[projectName] += avail

	return &uploadSpaceReservation{
		tracker:     t,
		projectName: projectName,
		bytes:       avail,
		budget:      avail,
	}
}

// Budget returns the maximum number of bytes this upload may write, or -1 if unlimited.
func (r *uploadSpaceReservation) Budget() int64 {
	if r == nil {
		return -1
	}

	return r.budget
}

// Shrink lowers the reservation to actualBytes once streaming finishes, returning any unused
// budget to concurrent uploads while keeping the temporary file's actual size accounted for.
func (r *uploadSpaceReservation) Shrink(actualBytes int64) {
	if r == nil || r.tracker == nil {
		return
	}

	r.tracker.mu.Lock()
	defer r.tracker.mu.Unlock()

	if r.released {
		return
	}

	actualBytes = max(actualBytes, 0)
	if actualBytes < r.bytes {
		r.tracker.reserved[r.projectName] -= r.bytes - actualBytes
		r.bytes = actualBytes
		if r.tracker.reserved[r.projectName] <= 0 {
			delete(r.tracker.reserved, r.projectName)
		}
	}
}

// Release frees any bytes still held by this reservation. Calling Release multiple times is safe.
func (r *uploadSpaceReservation) Release() {
	if r == nil || r.tracker == nil {
		return
	}

	r.tracker.mu.Lock()
	defer r.tracker.mu.Unlock()

	if r.released {
		return
	}

	r.released = true
	r.tracker.reserved[r.projectName] -= r.bytes
	r.bytes = 0
	if r.tracker.reserved[r.projectName] <= 0 {
		delete(r.tracker.reserved, r.projectName)
	}
}

// reserveUploadSpace computes the project's remaining disk budget and reserves it for an
// in-flight upload. Callers must call Release on the returned reservation when the temporary
// upload file is no longer held.
func reserveUploadSpace(ctx context.Context, s *state.State, projectName string, poolName string) (*uploadSpaceReservation, error) {
	rawBudget, err := uploadSpaceBudget(ctx, s, projectName, poolName)
	if err != nil {
		return nil, err
	}

	return projectUploadSpace.reserve(projectName, rawBudget), nil
}

// uploadQuotaWriter wraps the writer used to store uploaded data for the given project and
// storage pool so that it cannot exceed the disk space left under the project limits, while
// reserving that space against concurrent uploads.
// If the pool is not known yet, the data is bounded by what any pool of the project allows.
func uploadQuotaWriter(ctx context.Context, s *state.State, projectName string, poolName string, w io.Writer) (io.Writer, *uploadSpaceReservation, error) {
	res, err := reserveUploadSpace(ctx, s, projectName, poolName)
	if err != nil {
		return nil, nil, err
	}

	return shared.NewQuotaWriter(w, res.Budget()), res, nil
}

// uploadSpaceBudget returns the disk space left under the project limits for data uploaded to the given
// storage pool, or -1 if there is no limit. If the pool is not known yet, it is what any pool of the project allows.
func uploadSpaceBudget(ctx context.Context, s *state.State, projectName string, poolName string) (int64, error) {
	var budget int64

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		budget, err = limits.GetSpaceBudget(ctx, s.GlobalConfig, tx, projectName, poolName)

		return err
	})
	if err != nil {
		return 0, fmt.Errorf("Failed getting the disk space budget of project %q: %w", projectName, err)
	}

	return budget, nil
}

// backupWriteIndex generates an index.yaml file and then writes it to the root of the backup tarball.
func backupWriteIndex(sourceInst instance.Instance, pool storagePools.Pool, optimized bool, snapshots bool, version uint32, tarWriter *instancewriter.InstanceTarWriter) error {
	driverInfo := pool.Driver().Info()

	// Indicate whether the driver will include a driver-specific optimized header.
	poolDriverOptimizedHeader := false
	if optimized {
		poolDriverOptimizedHeader = driverInfo.OptimizedBackupHeader
	}

	backupType := backup.InstanceTypeToBackupType(api.InstanceType(sourceInst.Type().String()))
	if backupType == backupConfig.TypeUnknown {
		return errors.New("Unrecognised instance type for backup type conversion")
	}

	// We only write backup files out for actual instances.
	if sourceInst.IsSnapshot() {
		return errors.New("Cannot generate backup config for snapshots")
	}

	// Immediately return if the instance directory doesn't exist yet.
	if !shared.PathExists(sourceInst.Path()) {
		return os.ErrNotExist
	}

	// Try to include as much information as possible in the backup's index.
	// The index is used during import to re-create the backup's config.
	volBackupConf, err := pool.GenerateInstanceCustomVolumeBackupConfig(sourceInst, nil, true, nil)
	if err != nil {
		return fmt.Errorf("Failed generating instance custom volume config: %w", err)
	}

	config, err := pool.GenerateInstanceBackupConfig(sourceInst, snapshots, volBackupConf, nil)
	if err != nil {
		return fmt.Errorf("Failed generating instance backup config: %w", err)
	}

	// Downgrade the config in case the old backup format was requested.
	config, err = backup.ConvertFormat(config, version)
	if err != nil {
		return fmt.Errorf("Failed converting backup config to version %d: %w", version, err)
	}

	indexInfo := backup.Info{
		Name:             sourceInst.Name(),
		Pool:             pool.Name(),
		Backend:          driverInfo.Name,
		Type:             backupType,
		OptimizedStorage: &optimized,
		OptimizedHeader:  &poolDriverOptimizedHeader,
		Config:           config,
	}

	if snapshots {
		indexInfo.Snapshots = make([]string, 0, len(config.Snapshots))
		for i, s := range config.Snapshots {
			if s == nil {
				return fmt.Errorf("Backup config contains nil snapshot at index %d", i)
			}

			indexInfo.Snapshots = append(indexInfo.Snapshots, s.Name)
		}
	}

	// Convert to YAML.
	indexData, err := yaml.Marshal(&indexInfo)
	if err != nil {
		return err
	}

	r := bytes.NewReader(indexData)

	indexFileInfo := instancewriter.FileInfo{
		FileName:    "backup/index.yaml",
		FileSize:    int64(len(indexData)),
		FileMode:    0644,
		FileModTime: time.Now(),
	}

	// Write to tarball.
	err = tarWriter.WriteFileFromReader(r, &indexFileInfo)
	if err != nil {
		return err
	}

	return nil
}

func pruneExpiredBackupsTask(stateFunc func() *state.State) (task.Func, task.Schedule) {
	f := func(ctx context.Context) {
		s := stateFunc()

		opRun := func(ctx context.Context, op *operations.Operation) error {
			err := pruneExpiredInstanceBackups(ctx, s)
			if err != nil {
				return fmt.Errorf("Failed pruning expired instance backups: %w", err)
			}

			err = pruneExpiredStorageVolumeBackups(ctx, s)
			if err != nil {
				return fmt.Errorf("Failed pruning expired storage volume backups: %w", err)
			}

			return nil
		}

		args := operations.OperationArgs{
			Type:    operationtype.BackupsExpire,
			Class:   operationtype.OperationClassTask,
			RunHook: opRun,
		}

		logger.Info("Pruning expired backups")
		op, err := operations.ScheduleServerOperation(s, args)
		if err != nil {
			logger.Error("Failed creating expired backups operation", logger.Ctx{"err": err})
			return
		}

		err = op.Wait(ctx)
		if err != nil {
			logger.Error("Failed pruning expired backups", logger.Ctx{"err": err})
			return
		}

		logger.Info("Done pruning expired backups")
	}

	f(context.Background())

	first := true
	schedule := func() (time.Duration, error) {
		interval := time.Hour

		if first {
			first = false
			return interval, task.ErrSkip
		}

		return interval, nil
	}

	return f, schedule
}

func pruneExpiredInstanceBackups(ctx context.Context, s *state.State) error {
	var backups []db.InstanceBackup

	// Get the list of expired backups.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		backups, err = tx.GetExpiredInstanceBackups(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("Cannot retrieve the list of expired instance backups: %w", err)
	}

	for _, b := range backups {
		inst, err := instance.LoadByID(s, b.InstanceID)
		if err != nil {
			return fmt.Errorf("Error loading instance for deleting backup %q: %w", b.Name, err)
		}

		instBackup := backup.NewInstanceBackup(s, inst, b.ID, b.Name, b.CreationDate, b.ExpiryDate, b.InstanceOnly, b.OptimizedStorage)
		err = instBackup.Delete(ctx)
		if err != nil {
			return fmt.Errorf("Error deleting instance backup %q: %w", b.Name, err)
		}
	}

	return nil
}

func volumeBackupCreate(ctx context.Context, s *state.State, args db.StoragePoolVolumeBackup, projectName string, poolName string, volumeName string, version uint32) error {
	l := logger.AddContext(logger.Ctx{"project": projectName, "storage_volume": volumeName, "name": args.Name})
	l.Debug("Volume backup started")
	defer l.Debug("Volume backup finished")

	revert := revert.New()
	defer revert.Fail()

	// Get storage pool.
	pool, err := storagePools.LoadByName(s, poolName)
	if err != nil {
		return fmt.Errorf("Failed loading storage pool %q: %w", poolName, err)
	}

	// Ignore requests for optimized backups when pool driver doesn't support it.
	if args.OptimizedStorage && !pool.Driver().Info().OptimizedBackups {
		args.OptimizedStorage = false
	}

	// Create the database entry.
	var backupRow db.StoragePoolVolumeBackup

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		err := tx.CreateStoragePoolVolumeBackup(ctx, args)
		if err != nil {
			return fmt.Errorf("Failed creating storage volume backup record: %w", err)
		}

		backupRow, err = tx.GetStoragePoolVolumeBackup(ctx, projectName, poolName, args.Name)
		if err != nil {
			return fmt.Errorf("Failed getting backup record: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		_ = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.DeleteStoragePoolVolumeBackup(ctx, backupRow.ID)
		})
	})

	// Detect compression method.
	var compress string

	backupRow.CompressionAlgorithm = args.CompressionAlgorithm

	if backupRow.CompressionAlgorithm != "" {
		compress = backupRow.CompressionAlgorithm
	} else {
		compress = s.GlobalConfig.BackupsCompressionAlgorithm()
	}

	// Create the target path if needed.
	backupsPathBase := s.BackupsStoragePath(projectName)

	backupsPath := filepath.Join(backupsPathBase, "custom", poolName, project.StorageVolume(projectName, volumeName))
	err = os.MkdirAll(filepath.Dir(backupsPath), 0700)
	if err != nil {
		return err
	}

	err = os.Mkdir(backupsPath, 0700)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	} else if err == nil {
		revert.Add(func() { _ = os.Remove(backupsPath) })
	}

	target := filepath.Join(backupsPathBase, "custom", poolName, project.StorageVolume(projectName, backupRow.Name))

	// Setup the tarball writer.
	l.Debug("Opening backup tarball for writing", logger.Ctx{"path": target})
	tarFileWriter, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("Error opening backup tarball for writing %q: %w", target, err)
	}

	defer func() { _ = tarFileWriter.Close() }()
	revert.Add(func() { _ = os.Remove(target) })

	// Create the tarball.
	tarPipeReader, tarPipeWriter := io.Pipe()
	defer func() { _ = tarPipeWriter.Close() }() // Ensure that go routine below always ends.

	// Fail the remaining tarball writes when the backup is cancelled.
	stopOnCancel := context.AfterFunc(ctx, func() { _ = tarPipeReader.CloseWithError(ctx.Err()) })
	defer stopOnCancel()

	tarWriter := instancewriter.NewInstanceTarWriter(tarPipeWriter, nil)

	// Setup tar writer go routine, with optional compression.
	// The channel is buffered so that the writer can always end, also when the backup fails before it reads the result.
	tarWriterRes := make(chan error, 1)

	go func(resCh chan<- error) {
		l.Debug("Started backup tarball writer")
		defer l.Debug("Finished backup tarball writer")

		var writeErr error
		if compress != "none" {
			writeErr = compressFile(s.OS, compress, tarPipeReader, tarFileWriter)
		} else {
			_, writeErr = io.Copy(tarFileWriter, tarPipeReader)
		}

		// Report a cancellation rather than the error it caused in the writer.
		if writeErr != nil && ctx.Err() != nil {
			writeErr = ctx.Err()
		}

		// If a write error occurred, close the tarPipeReader to end the export.
		// Closing the reader rather than the writer keeps the first close error, so the remaining tarball writes
		// fail with the cancellation error instead of io.ErrClosedPipe.
		if writeErr != nil {
			_ = tarPipeReader.CloseWithError(writeErr)
		}

		resCh <- writeErr
	}(tarWriterRes)

	// waitTarballWriter ends the tarball writer and returns its error. It runs once, so that each return path waits
	// for the writer before the deferred calls close and remove the tarball file.
	waitTarballWriter := sync.OnceValue(func() error {
		_ = tarPipeWriter.Close()
		return <-tarWriterRes
	})
	defer func() { _ = waitTarballWriter() }()

	// Write index file.
	l.Debug("Adding backup index file")
	err = volumeBackupWriteIndex(projectName, volumeName, pool, backupRow.OptimizedStorage, !backupRow.VolumeOnly, version, tarWriter)

	// Check backupWriteIndex for errors, and report a tarball writer error that caused them first.
	if err != nil {
		writeErr := waitTarballWriter()
		if writeErr != nil {
			return writeErr
		}

		return fmt.Errorf("Error writing backup index file: %w", err)
	}

	err = pool.BackupCustomVolume(projectName, volumeName, tarWriter, backupRow.OptimizedStorage, !backupRow.VolumeOnly, nil)
	if err != nil {
		return fmt.Errorf("Backup create: %w", err)
	}

	// Close off the tarball file.
	err = tarWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tarball writer: %w", err)
	}

	// Close off the tarball pipe writer and wait for the go routine above to end.
	err = waitTarballWriter()
	if err != nil {
		return fmt.Errorf("Error writing tarball: %w", err)
	}

	err = tarFileWriter.Close()
	if err != nil {
		return fmt.Errorf("Error closing tar file: %w", err)
	}

	// A cancel can arrive after the last tarball write, so do not keep a backup that was cancelled.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	revert.Success()
	return nil
}

// volumeBackupWriteIndex generates an index.yaml file and then writes it to the root of the backup tarball.
func volumeBackupWriteIndex(projectName string, volumeName string, pool storagePools.Pool, optimized bool, snapshots bool, version uint32, tarWriter *instancewriter.InstanceTarWriter) error {
	driverInfo := pool.Driver().Info()
	poolName := pool.Name()

	// Indicate whether the driver will include a driver-specific optimized header.
	poolDriverOptimizedHeader := false
	if optimized {
		poolDriverOptimizedHeader = driverInfo.OptimizedBackupHeader
	}

	config, err := pool.GenerateCustomVolumeBackupConfig(projectName, volumeName, snapshots, nil)
	if err != nil {
		return fmt.Errorf("Failed generating backup config of volume %q in pool %q and project %q: %w", volumeName, poolName, projectName, err)
	}

	customVol, err := config.CustomVolume()
	if err != nil {
		return fmt.Errorf("Failed getting the custom volume: %w", err)
	}

	// Downgrade the config in case the old backup format was requested.
	config, err = backup.ConvertFormat(config, version)
	if err != nil {
		return fmt.Errorf("Failed converting backup config to version %d: %w", version, err)
	}

	indexInfo := backup.Info{
		Name:             customVol.Name,
		Pool:             poolName,
		Backend:          driverInfo.Name,
		OptimizedStorage: &optimized,
		OptimizedHeader:  &poolDriverOptimizedHeader,
		Type:             backupConfig.TypeCustom,
		Config:           config,
	}

	if snapshots {
		indexInfo.Snapshots = make([]string, 0, len(customVol.Snapshots))
		for i, s := range customVol.Snapshots {
			if s == nil {
				return fmt.Errorf("Backup config contains nil snapshot at index %d", i)
			}

			indexInfo.Snapshots = append(indexInfo.Snapshots, s.Name)
		}
	}

	// Convert to YAML.
	indexData, err := yaml.Marshal(indexInfo)
	if err != nil {
		return err
	}

	r := bytes.NewReader(indexData)

	indexFileInfo := instancewriter.FileInfo{
		FileName:    "backup/index.yaml",
		FileSize:    int64(len(indexData)),
		FileMode:    0644,
		FileModTime: time.Now(),
	}

	// Write to tarball.
	err = tarWriter.WriteFileFromReader(r, &indexFileInfo)
	if err != nil {
		return err
	}

	return nil
}

func pruneExpiredStorageVolumeBackups(ctx context.Context, s *state.State) error {
	var volumeBackups []*backup.VolumeBackup

	// Get the list of expired backups.
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		nodeID := tx.GetNodeID()

		backups, err := tx.GetExpiredStorageVolumeBackups(ctx)
		if err != nil {
			return fmt.Errorf("Cannot retrieve the list of expired storage volume backups: %w", err)
		}

		for _, b := range backups {
			vol, err := tx.GetStoragePoolVolumeWithID(ctx, int(b.VolumeID))
			if err != nil {
				logger.Warn("Failed getting storage pool of backup", logger.Ctx{"backup": b.Name, "err": err})
				continue
			}

			// Ignore volumes on other nodes, but include remote pools (NodeID == -1).
			if vol.NodeID != -1 && vol.NodeID != nodeID {
				continue
			}

			volBackup := backup.NewVolumeBackup(s, vol.ProjectName, vol.PoolName, vol.Name, b.ID, b.Name, b.CreationDate, b.ExpiryDate, b.VolumeOnly, b.OptimizedStorage)

			volumeBackups = append(volumeBackups, volBackup)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// The deletion is done outside of the transaction to avoid any unnecessary IO while inside of
	// the transaction.
	for _, b := range volumeBackups {
		err := b.Delete()
		if err != nil {
			return fmt.Errorf("Error deleting storage volume backup %q: %w", b.Name(), err)
		}
	}

	return nil
}
