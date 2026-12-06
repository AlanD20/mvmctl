package jailer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"

	"mvmctl/internal/lib/instancerecord"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/privilegedwire"
)

func encodeSnapshotRestoreReceipt(ctx context.Context, result model.SnapshotRestoreResult) (string, error) {
	// Admit the exact response before asking Firecracker to change guest state.
	if err := privilegedwire.EncodeSuccess(ctx, io.Discard, VMSnapshotRestoreAction, result); err != nil {
		return "", err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(raw), nil
}

func (lease *activeLease) recordSnapshotRestoreReceipt(ctx context.Context, receipt string) error {
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	record := state.record
	if state.released || !state.activationComplete || state.vmLock == nil || state.directories == nil ||
		record.lifecycle != instanceLifecycleActive || record.launch == nil || record.launch.snapshotID == "" ||
		record.launch.snapshotRestoreReceipt != "" || receipt == "" {
		return instanceStateError(record.vmID, "snapshot completion requires the registered active restore")
	}
	next := cloneInstanceRecord(record)
	next.launch.snapshotRestoreReceipt = receipt
	err := state.directories.writeRecord(ctx, next)
	if err == nil || instanceRecordWasReplaced(err) {
		state.record = next
	}
	return err
}

func readSnapshotRestoreReceipt(record instanceRecord, request VMSnapshotRestoreRequest) (
	model.SnapshotRestoreResult, error,
) {
	var result model.SnapshotRestoreResult
	if record.vmID != request.VMID || record.lifecycle != instanceLifecycleActive ||
		record.retirement != instanceRetirementNone || record.launch == nil ||
		record.launch.snapshotID != request.SnapshotID || record.launch.snapshotRestoreReceipt == "" {
		return result, instanceStateError(record.vmID, "snapshot restore has no matching confirmed active result")
	}
	encoded := record.launch.snapshotRestoreReceipt
	if len(encoded) > base64.RawStdEncoding.EncodedLen(instancerecord.SnapshotRestoreReceiptMaxBytes) {
		return result, instanceValidationError("snapshot restore completion exceeds its bound")
	}
	raw, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return result, instanceAtomicError("decode snapshot restore completion", err)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, instanceAtomicError("decode snapshot restore result", err)
	}
	canonical, err := json.Marshal(result)
	if err != nil || !bytes.Equal(raw, canonical) {
		return result, instanceAtomicError("snapshot restore completion is not canonical", err)
	}
	if err := validateSnapshotRestoreResult(result, request); err != nil {
		return result, err
	}
	exact := VMLaunchResult{VMID: result.VMID, PID: result.PID, StartTimeTicks: result.StartTimeTicks,
		LaunchGeneration: result.LaunchGeneration}
	if err := requireLaunchReceipt(record, exact); err != nil {
		return result, err
	}
	release := record.launch.release
	if result.Configuration.NetworkPlacement != record.networkPlacement ||
		result.Configuration.ReleaseVersion != release.version ||
		result.Configuration.ReleaseArchitecture != release.architecture ||
		result.Configuration.FirecrackerSHA256 != release.firecrackerSHA256 ||
		result.Configuration.JailerSHA256 != release.jailerSHA256 {
		return result, instanceValidationError("snapshot restore completion differs from launch authority")
	}
	return result, nil
}

func (server *VMSnapshotServer) recoverSnapshotRestore(
	ctx context.Context,
	caller instanceCaller,
	request VMSnapshotRestoreRequest,
) (_ model.SnapshotRestoreResult, returnErr error) {
	cache, err := pinSnapshotCache(ctx, caller, request.CacheRoot)
	if err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	locked, err := server.instances.lockObservedInstance(ctx, caller, request.VMID)
	if err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, locked.Release(context.WithoutCancel(ctx))) }()
	record := locked.record
	if record.launch == nil || record.launch.cacheIdentity != cache.identity {
		return model.SnapshotRestoreResult{}, instanceValidationError(
			"snapshot restore recovery cache differs from launch",
		)
	}
	result, err := readSnapshotRestoreReceipt(record, request)
	if err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	bootID, err := readCurrentProcessBootID(ctx)
	if err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	if record.launch.hostBootID != bootID {
		return model.SnapshotRestoreResult{}, instanceStateError(
			record.vmID,
			"snapshot restore belongs to a prior boot",
		)
	}
	processes, err := reopenRecordedProcesses(ctx, realProcessRecoveryDeps(), record)
	if err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, processes.Release(context.WithoutCancel(ctx))) }()
	if _, err := verifyRecoveredActiveIdentity(ctx, realProcessIdentityVerifierDeps(), record); err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	if err := processes.verifyLocators(ctx); err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	// A prior receiver can have published the complete result before its directory sync failed.
	if err := locked.directories.deps.fsync(ctx, locked.directories.stateFD); err != nil {
		return result, err
	}
	if result.Configuration.Mode == "disks" {
		if err := removeSnapshotReference(ctx, record, true); err != nil {
			return result, err
		}
	}
	return result, nil
}
