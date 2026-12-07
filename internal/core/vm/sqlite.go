package vm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"

	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

type sqliteRepo struct {
	db *sqlx.DB
}

func NewRepository(db *sqlx.DB) Repository {
	return &sqliteRepo{db: db}
}

const vmBaseQuery = "SELECT * FROM vm_instances"

// --- Basic CRUD ---

func (r *sqliteRepo) Get(ctx context.Context, id string) (*model.VMItem, error) {
	var vm model.VMItem
	err := sqlx.GetContext(ctx, r.db, &vm, vmBaseQuery+" WHERE id = ?", id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &vm, err
}

func (r *sqliteRepo) GetByName(ctx context.Context, name string) (*model.VMItem, error) {
	var vm model.VMItem
	err := sqlx.GetContext(ctx, r.db, &vm, vmBaseQuery+" WHERE name = ?", name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &vm, err
}

func (r *sqliteRepo) FindByIP(ctx context.Context, ipv4 string) (*model.VMItem, error) {
	var vm model.VMItem
	err := sqlx.GetContext(ctx, r.db, &vm, vmBaseQuery+" WHERE ipv4 = ?", ipv4)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &vm, err
}

func (r *sqliteRepo) FindByMAC(ctx context.Context, mac string) (*model.VMItem, error) {
	var vm model.VMItem
	err := sqlx.GetContext(ctx, r.db, &vm, vmBaseQuery+" WHERE mac = ?", mac)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &vm, err
}

func (r *sqliteRepo) NamesExist(ctx context.Context, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In("SELECT name FROM vm_instances WHERE name IN (?) ORDER BY name", names)
	if err != nil {
		return nil, fmt.Errorf("names exist: %w", err)
	}
	query = r.db.Rebind(query)
	var existingNames []string
	if err := r.db.SelectContext(ctx, &existingNames, query, args...); err != nil {
		return nil, fmt.Errorf("names exist: %w", err)
	}
	return existingNames, nil
}

// --- Lookups ---

func (r *sqliteRepo) FindByPrefix(ctx context.Context, prefix string) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	if err := sqlx.SelectContext(
		ctx,
		r.db,
		&rows,
		vmBaseQuery+" WHERE id LIKE ? ESCAPE '!'",
		db.LikePrefix(prefix),
	); err != nil {
		return nil, fmt.Errorf("find vm by prefix: %w", err)
	}
	return rows, nil
}

// --- Counting ---

func (r *sqliteRepo) Count(ctx context.Context) (int, error) {
	var c int
	if err := sqlx.GetContext(ctx, r.db, &c, "SELECT COUNT(*) FROM vm_instances"); err != nil {
		return 0, err
	}
	return c, nil
}

func (r *sqliteRepo) CountByStatus(ctx context.Context, statuses ...string) (int, error) {
	if len(statuses) == 0 {
		return r.Count(ctx)
	}
	query, args, err := sqlx.In("SELECT COUNT(*) FROM vm_instances WHERE status IN (?)", statuses)
	if err != nil {
		return 0, fmt.Errorf("count vms by status: %w", err)
	}
	query = r.db.Rebind(query)
	var c int
	if err := sqlx.GetContext(ctx, r.db, &c, query, args...); err != nil {
		return 0, err
	}
	return c, nil
}

func (r *sqliteRepo) FindByNetworkID(ctx context.Context, networkID string) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, vmBaseQuery+" WHERE network_id = ?", networkID); err != nil {
		return nil, fmt.Errorf("find vms by network id: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) GetByNetworkIDs(ctx context.Context, networkIDs []string) ([]*model.VMItem, error) {
	if len(networkIDs) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In(vmBaseQuery+" WHERE network_id IN (?)", networkIDs)
	if err != nil {
		return nil, fmt.Errorf("get vms by network ids: %w", err)
	}
	query = r.db.Rebind(query)
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("get vms by network ids: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) FindByKernelID(ctx context.Context, kernelID string) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, vmBaseQuery+" WHERE kernel_id = ?", kernelID); err != nil {
		return nil, fmt.Errorf("find vms by kernel id: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) GetByKernelIDs(ctx context.Context, kernelIDs []string) ([]*model.VMItem, error) {
	if len(kernelIDs) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In(vmBaseQuery+" WHERE kernel_id IN (?)", kernelIDs)
	if err != nil {
		return nil, fmt.Errorf("get vms by kernel ids: %w", err)
	}
	query = r.db.Rebind(query)
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("get vms by kernel ids: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) FindByBinaryID(ctx context.Context, binaryID string) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	if err := sqlx.SelectContext(
		ctx,
		r.db,
		&rows,
		vmBaseQuery+" WHERE binary_id = ? OR jailer_binary_id = ?",
		binaryID,
		binaryID,
	); err != nil {
		return nil, fmt.Errorf("find vms by binary id: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) GetByBinaryIDs(ctx context.Context, binaryIDs []string) ([]*model.VMItem, error) {
	if len(binaryIDs) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In(
		vmBaseQuery+" WHERE binary_id IN (?) OR jailer_binary_id IN (?)",
		binaryIDs,
		binaryIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("get vms by binary ids: %w", err)
	}
	query = r.db.Rebind(query)
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("get vms by binary ids: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) GetByImageIDs(ctx context.Context, imageIDs []string) ([]*model.VMItem, error) {
	if len(imageIDs) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In(vmBaseQuery+" WHERE image_id IN (?)", imageIDs)
	if err != nil {
		return nil, fmt.Errorf("get vms by image ids: %w", err)
	}
	query = r.db.Rebind(query)
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("get vms by image ids: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) FindByVolumeID(ctx context.Context, volumeID string) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	query := vmBaseQuery + ` WHERE EXISTS (
		SELECT 1 FROM json_each(NULLIF(vm_instances.volume_ids, '')) WHERE type = 'text' AND value = ?
	)`
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, volumeID); err != nil {
		return nil, fmt.Errorf("find vms by volume id: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) FindByVolumeIDsBatch(ctx context.Context, volumeIDs []string) ([]*model.VMItem, error) {
	if len(volumeIDs) == 0 {
		return nil, nil
	}
	patterns := make([]string, len(volumeIDs))
	args := make([]any, len(volumeIDs))
	for i, vid := range volumeIDs {
		patterns[i] = "volume_ids LIKE ?"
		args[i] = `%"` + vid + `"%`
	}
	query := "SELECT DISTINCT vm_instances.* FROM vm_instances WHERE " + strings.Join(patterns, " OR ")
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("find vms by volume ids batch: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) FindBySSHKeyID(ctx context.Context, keyID string) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	query := vmBaseQuery + ` WHERE EXISTS (
		SELECT 1 FROM json_each(vm_instances.ssh_keys) WHERE type = 'text' AND value = ?
	)`
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, keyID); err != nil {
		return nil, fmt.Errorf("find vms by ssh key id: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) ListAll(ctx context.Context) ([]*model.VMItem, error) {
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, vmBaseQuery+" ORDER BY created_at"); err != nil {
		return nil, fmt.Errorf("list all vms: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) ListByStatus(ctx context.Context, statuses ...string) ([]*model.VMItem, error) {
	if len(statuses) == 0 {
		return r.ListAll(ctx)
	}
	query, args, err := sqlx.In(vmBaseQuery+" WHERE status IN (?) ORDER BY created_at", statuses)
	if err != nil {
		return nil, fmt.Errorf("list vms by status: %w", err)
	}
	query = r.db.Rebind(query)
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("list vms by status: %w", err)
	}
	return rows, nil
}

func (r *sqliteRepo) ListExcludingStatuses(ctx context.Context, excluded ...string) ([]*model.VMItem, error) {
	if len(excluded) == 0 {
		return r.ListAll(ctx)
	}
	query, args, err := sqlx.In(vmBaseQuery+" WHERE status NOT IN (?) ORDER BY created_at", excluded)
	if err != nil {
		return nil, fmt.Errorf("list vms excluding statuses: %w", err)
	}
	query = r.db.Rebind(query)
	var rows []*model.VMItem
	if err := sqlx.SelectContext(ctx, r.db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("list vms excluding statuses: %w", err)
	}
	return rows, nil
}

// --- Mutations ---

const insertVM = `
		INSERT INTO vm_instances (
			id, name, status, pid, process_start_time, network_placement, ipv4, mac, network_id, tap_device,
			image_id, kernel_id, binary_id, jailer_binary_id,
			relay_socket_path, config_path, cloud_init_mode,
			nocloud_net_port, nocloud_net_pid, relay_pid,
			exit_code, vcpu_count, mem_size_mib, cgroup_limits, disk_size_mib,
			rootfs_path, rootfs_suffix, pci_enabled, nested_virt,
			enable_logging, enable_metrics, enable_console,
			ssh_keys, ssh_user,
			created_at, updated_at,
			log_path, serial_output_path, lsm_flags, boot_args, volume_ids, cpu_config
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func (r *sqliteRepo) Create(ctx context.Context, vm *model.VMItem) error {
	return writeVM(ctx, r.db, insertVM, vm)
}

func (r *sqliteRepo) Upsert(ctx context.Context, vm *model.VMItem) error {
	return writeVM(ctx, r.db, insertVM+`
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			status = excluded.status,
			pid = excluded.pid,
			process_start_time = excluded.process_start_time,
			network_placement = excluded.network_placement,
			ipv4 = excluded.ipv4,
			mac = excluded.mac,
			network_id = excluded.network_id,
			tap_device = excluded.tap_device,
			image_id = excluded.image_id,
			kernel_id = excluded.kernel_id,
			binary_id = excluded.binary_id,
			jailer_binary_id = excluded.jailer_binary_id,
			relay_socket_path = excluded.relay_socket_path,
			config_path = excluded.config_path,
			cloud_init_mode = excluded.cloud_init_mode,
			nocloud_net_port = excluded.nocloud_net_port,
			nocloud_net_pid = excluded.nocloud_net_pid,
			relay_pid = excluded.relay_pid,
			exit_code = excluded.exit_code,
			vcpu_count = excluded.vcpu_count,
			mem_size_mib = excluded.mem_size_mib,
			cgroup_limits = excluded.cgroup_limits,
			disk_size_mib = excluded.disk_size_mib,
			rootfs_path = excluded.rootfs_path,
			rootfs_suffix = excluded.rootfs_suffix,
			pci_enabled = excluded.pci_enabled,
			nested_virt = excluded.nested_virt,
			enable_logging = excluded.enable_logging,
			enable_metrics = excluded.enable_metrics,
			enable_console = excluded.enable_console,
			ssh_keys = excluded.ssh_keys,
			ssh_user = excluded.ssh_user,
			log_path = excluded.log_path,
			serial_output_path = excluded.serial_output_path,
			lsm_flags = excluded.lsm_flags,
			boot_args = excluded.boot_args,
			volume_ids = excluded.volume_ids,
			cpu_config = excluded.cpu_config,
			updated_at = CURRENT_TIMESTAMP
	`, vm)
}

func writeVM(ctx context.Context, writer sqlx.ExecerContext, query string, vm *model.VMItem) error {
	_, err := writer.ExecContext(ctx, query,
		vm.ID,
		vm.Name,
		vm.Status,
		vm.PID,
		vm.ProcessStartTime,
		vm.NetworkPlacement,
		vm.IPv4,
		vm.MAC,
		vm.NetworkID,
		vm.TapDevice,
		vm.ImageID,
		vm.KernelID,
		vm.BinaryID,
		vm.JailerBinaryID,
		vm.RelaySocketPath,
		vm.ConfigPath,
		vm.CloudInitMode,
		vm.NocloudNetPort,
		vm.NocloudNetPID,
		vm.RelayPID,
		vm.ExitCode,
		vm.VCPUCount,
		vm.MemSizeMiB,
		vm.CgroupLimits,
		vm.DiskSizeMiB,
		vm.RootfsPath,
		vm.RootfsSuffix,
		vm.PCIEnabled,
		vm.NestedVirt,
		vm.EnableLogging,
		vm.EnableMetrics,
		vm.EnableConsole,
		vm.SSHKeys,
		vm.SSHUser,
		vm.CreatedAt,
		vm.UpdatedAt,
		vm.LogPath,
		vm.SerialOutputPath,
		vm.LSMFlags,
		vm.BootArgs,
		vm.VolumeIDs,
		vm.CPUConfig,
	)
	return err
}

func (r *sqliteRepo) CreateLaunched(
	ctx context.Context, vm *model.VMItem, verify func(context.Context) error,
) error {
	return r.writeLaunchProjection(ctx, verify, func(tx *sqlx.Tx) error {
		return insertLaunchedVM(ctx, tx, vm)
	})
}

func insertLaunchedVM(ctx context.Context, tx *sqlx.Tx, item *model.VMItem) error {
	if err := writeVM(ctx, tx, insertVM, item); err != nil {
		return err
	}
	// Check under the same writer that publishes the references. Key removal
	// and replacement cannot retire a key between this check and commit.
	for _, id := range item.SSHKeys {
		var present bool
		err := tx.GetContext(ctx, &present, `SELECT is_present FROM ssh_keys WHERE id = ? AND fingerprint = ?`, id, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !present {
			return errs.New(errs.CodeVMSSHKeyNotFound, "selected SSH key was retired before VM registration",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(id))
		}
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "check selected SSH key before VM registration", err)
		}
	}
	return nil
}

func (r *sqliteRepo) CreateLaunchedWithVolumes(
	ctx context.Context,
	vmID string,
	volumeIDs []string,
	launch func(context.Context, []*model.VolumeItem) (*model.VMItem, error),
	verify func(context.Context) error,
) error {
	return r.writeLaunchProjection(ctx, verify, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE volumes SET id = id WHERE 0"); err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "acquire configured volume writer", err)
		}
		volumes := make([]*model.VolumeItem, 0, len(volumeIDs))
		seen := make(map[string]bool, len(volumeIDs))
		for _, id := range volumeIDs {
			var volume model.VolumeItem
			err := tx.GetContext(ctx, &volume, `SELECT * FROM volumes WHERE id = ?
				AND NOT EXISTS (SELECT 1 FROM volume_removals WHERE volume_id = volumes.id)`, id)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.CodeVolumeError, "launch volume is missing or pending removal",
					errs.WithClass(errs.ClassConflict), errs.WithEntity(id))
			}
			if err != nil {
				return errs.WrapMsg(errs.CodeDatabaseError, "read initial configured volume", err)
			}
			if seen[id] || volume.Format != model.VolumeFormatRaw || volume.SizeBytes <= 0 {
				return errs.New(
					errs.CodeValidationFailed,
					"configured launch volume is duplicated or not a valid raw volume",
					errs.WithEntity(id),
				)
			}
			if !(volume.IsReadOnly && volume.IsShareable) &&
				(volume.VMID != nil || volume.Status != model.VolumeStatusAvailable) {
				return errs.New(errs.CodeVolumeError, "launch volume is already configured for another VM",
					errs.WithClass(errs.ClassConflict), errs.WithEntity(id))
			}
			seen[id] = true
			volumes = append(volumes, &volume)
		}
		item, err := launch(ctx, volumes)
		if err != nil {
			return err
		}
		if item == nil || item.ID != vmID {
			return errs.New(errs.CodeDatabaseError, "launched VM differs from configured VM", errs.WithEntity(vmID))
		}
		item.VolumeIDs = volumeIDs
		if err := insertLaunchedVM(ctx, tx, item); err != nil {
			return err
		}
		for _, volume := range volumes {
			if volume.IsReadOnly && volume.IsShareable {
				continue
			}
			result, err := tx.ExecContext(ctx, `UPDATE volumes SET vm_id = ?, status = ?, updated_at = CURRENT_TIMESTAMP
				WHERE id = ?`, vmID, model.VolumeStatusAttached, volume.ID)
			if err := requireExistingVMUpdate(result, err, volume.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *sqliteRepo) RecordLaunch(
	ctx context.Context, vm *model.VMItem, verify func(context.Context) error,
) error {
	return r.writeLaunchProjection(ctx, verify, func(tx *sqlx.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE vm_instances SET pid = ?, process_start_time = ?, status = ?,
			tap_device = ?, relay_socket_path = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			vm.PID, vm.ProcessStartTime, vm.Status, vm.TapDevice, vm.RelaySocketPath, vm.ID)
		return requireExistingVMUpdate(result, err, vm.ID)
	})
}

func (r *sqliteRepo) writeLaunchProjection(
	ctx context.Context, verify func(context.Context) error, write func(*sqlx.Tx) error,
) (returnErr error) {
	conn, err := r.db.Connx(ctx)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "acquire VM launch projection connection", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTxx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "begin VM launch projection", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errs.WrapMsg(
				errs.CodeDatabaseError,
				"roll back VM launch projection",
				errors.Join(returnErr, err),
			)
		}
	}()
	// The write acquires SQLite's writer before the root check. A later generation's
	// publication cannot pass this transaction and then be overwritten by it.
	if err := write(tx); err != nil {
		return err
	}
	if err := verify(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "commit VM launch projection", err)
	}
	return nil
}

func (r *sqliteRepo) RecordSnapshotRestore(
	ctx context.Context, vm *model.VMItem, clones []model.VolumeItem, verify func(context.Context) error,
) error {
	if len(vm.VolumeIDs) != len(clones) {
		return errs.New(errs.CodeDatabaseError, "restored VM volume list differs from the clone rows")
	}
	for index, clone := range clones {
		if clone.ID != vm.VolumeIDs[index] || clone.VMID == nil || *clone.VMID != vm.ID ||
			clone.Status != model.VolumeStatusAttached {
			return errs.New(
				errs.CodeDatabaseError,
				"restored volume clone identity or owner differs from the staged VM",
			)
		}
	}

	return r.writeLaunchProjection(ctx, verify, func(tx *sqlx.Tx) error {
		return writeSnapshotRestore(ctx, tx, vm, clones)
	})
}

func writeSnapshotRestore(ctx context.Context, tx *sqlx.Tx, vm *model.VMItem, clones []model.VolumeItem) error {
	// Runtime observation may mark the staged VM running before this acknowledgment is projected.
	// A PID, configured volume list, or terminal status means the staged row has already changed.
	result, err := tx.ExecContext(ctx, `UPDATE vm_instances SET pid = ?, process_start_time = ?, status = ?,
		ipv4 = ?, mac = ?, network_id = ?, network_placement = ?, vcpu_count = ?, mem_size_mib = ?,
		cgroup_limits = ?, kernel_id = ?, pci_enabled = ?, nested_virt = ?, cpu_config = ?, volume_ids = ?,
		updated_at = CURRENT_TIMESTAMP WHERE id = ? AND name = ? AND created_at = ?
		AND pid = 0 AND process_start_time IS NULL AND volume_ids IS NULL AND status IN (?, ?)
		AND NOT EXISTS (SELECT 1 FROM volume_removals WHERE volume_id IN (SELECT value FROM json_each(?)))`,
		vm.PID, vm.ProcessStartTime, vm.Status, vm.IPv4, vm.MAC, vm.NetworkID, vm.NetworkPlacement,
		vm.VCPUCount, vm.MemSizeMiB, vm.CgroupLimits, vm.KernelID, vm.PCIEnabled, vm.NestedVirt,
		vm.CPUConfig, vm.VolumeIDs, vm.ID, vm.Name, vm.CreatedAt,
		model.VMStatusStarting, model.VMStatusRunning, vm.VolumeIDs)
	if err := requireExistingVMUpdate(result, err, vm.ID); err != nil {
		return err
	}
	for _, clone := range clones {
		// An existing ID or name belongs to an earlier projection and cannot be adopted.
		inserted, err := tx.ExecContext(ctx, `INSERT INTO volumes (
			id, name, size_bytes, format, is_read_only, cache_type, path, status, vm_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			clone.ID, clone.Name, clone.SizeBytes, clone.Format, clone.IsReadOnly,
			clone.CacheType, clone.Path, clone.Status, vm.ID, clone.CreatedAt, clone.UpdatedAt)
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "insert restored volume clone", err, errs.WithEntity(clone.ID))
		}
		count, err := inserted.RowsAffected()
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "read restored volume clone insert count", err)
		}
		if count != 1 {
			return errs.New(errs.CodeDatabaseError, "restored volume clone was not inserted", errs.WithEntity(clone.ID))
		}
	}
	return nil
}

func requireExistingVMUpdate(result sql.Result, err error, id string) error {
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "update exact VM", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "read VM update count", err)
	}
	if count != 1 {
		return errs.New(errs.CodeDatabaseError, "VM was removed or its current state changed", errs.WithEntity(id))
	}
	return nil
}

func (r *sqliteRepo) UpdateStatus(ctx context.Context, id string, status model.VMStatus) error {
	_, err := r.db.ExecContext(
		ctx,
		"UPDATE vm_instances SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		status,
		id,
	)
	return err
}

func (r *sqliteRepo) ReconcileRuntimeStatuses(
	ctx context.Context,
	updates []model.VMRuntimeStatusUpdate,
	persist bool,
) (returnErr error) {
	if len(updates) == 0 {
		return nil
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "begin VM runtime status projection", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errs.WrapMsg(errs.CodeDatabaseError, "roll back VM runtime status projection",
				errors.Join(returnErr, err))
		}
	}()

	var unchanged []model.VMRuntimeStatusUpdate
	for _, update := range updates {
		if !persist || update.Status == update.PreviousStatus {
			unchanged = append(unchanged, update)
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE vm_instances SET status = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND runtime_revision = ?`, update.Status, update.VMID, update.Revision)
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "project VM runtime status", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "read VM runtime status projection count", err)
		}
		if count != 1 {
			return staleRuntimeProjection(update.VMID)
		}
	}
	// Check unchanged rows too. A concurrent pause can invalidate a result that
	// initially needed no write. Checking after writes also avoids upgrading a read transaction.
	if err := checkRuntimeRevisions(ctx, tx, unchanged); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "commit VM runtime status projection", err)
	}
	return nil
}

func checkRuntimeRevisions(ctx context.Context, tx *sqlx.Tx, updates []model.VMRuntimeStatusUpdate) error {
	// Bound the parameter count independently of the size of the full selection.
	const chunkSize = 400
	for offset := 0; offset < len(updates); offset += chunkSize {
		batch := updates[offset:min(offset+chunkSize, len(updates))]
		ids := make([]string, 0, len(batch))
		for _, update := range batch {
			ids = append(ids, update.VMID)
		}
		query, args, err := sqlx.In("SELECT id, runtime_revision FROM vm_instances WHERE id IN (?)", ids)
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "build VM runtime revision check", err)
		}
		var current []struct {
			ID       string `db:"id"`
			Revision string `db:"runtime_revision"`
		}
		if err := tx.SelectContext(ctx, &current, query, args...); err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "check VM runtime revisions", err)
		}
		revisions := make(map[string]string, len(current))
		for _, item := range current {
			revisions[item.ID] = item.Revision
		}
		for _, update := range batch {
			if revision, exists := revisions[update.VMID]; !exists || revision != update.Revision {
				return staleRuntimeProjection(update.VMID)
			}
		}
	}
	return nil
}

func staleRuntimeProjection(id string) error {
	return errs.New(errs.CodeVMStateInvalid, "VM runtime changed while observing it. Retry the operation",
		errs.WithClass(errs.ClassRetryable), errs.WithEntity(id))
}

func (r *sqliteRepo) UpdatePID(ctx context.Context, id string, pid *int) error {
	_, err := r.db.ExecContext(
		ctx,
		"UPDATE vm_instances SET pid = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		pid,
		id,
	)
	return err
}

func (r *sqliteRepo) UpdateProcessInfo(ctx context.Context, id string, pid *int, processStartTime *int64) error {
	_, err := r.db.ExecContext(
		ctx,
		"UPDATE vm_instances SET pid = ?, process_start_time = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		pid,
		processStartTime,
		id,
	)
	return err
}

func (r *sqliteRepo) UpdateExitCode(ctx context.Context, id string, exitCode int) error {
	_, err := r.db.ExecContext(
		ctx,
		"UPDATE vm_instances SET exit_code = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		exitCode,
		id,
	)
	return err
}

// --- Deletion ---

func (r *sqliteRepo) Delete(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, "DELETE FROM vm_instances WHERE id = ?", id)
	return err
}

func (r *sqliteRepo) DeleteMany(ctx context.Context, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	query, args, err := sqlx.In("DELETE FROM vm_instances WHERE id IN (?)", ids)
	if err != nil {
		return 0, err
	}
	query = r.db.Rebind(query)
	result, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	return int(n), nil
}
