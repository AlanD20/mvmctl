package network

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"golang.org/x/sys/unix"
)

var networkStoreTempNamePattern = regexp.MustCompile(`^\.mvm-network-[a-f0-9]{32}\.tmp$`)

func (uid *networkStoreUID) readRecord(
	ctx context.Context,
	networkID NetworkID,
) (networkAuthorityRecord, bool, error) {
	raw, found, readErr := uid.readAuthorityFile(ctx, networkID)
	if !found {
		return networkAuthorityRecord{}, false, readErr
	}
	record, err := decodeNetworkAuthorityRecord(raw)
	if err != nil {
		return networkAuthorityRecord{}, false, appendNetworkAuthorityError(
			err,
			"close network authority record",
			readErr,
		)
	}
	if record.ownerUID != uid.uid || record.networkID != networkID {
		err := networkAuthorityCorruptError(
			"network authority record identity is inconsistent",
			nil,
		)
		return networkAuthorityRecord{}, false, appendNetworkAuthorityError(
			err,
			"close network authority record",
			readErr,
		)
	}
	return record, true, readErr
}

func (uid *networkStoreUID) readAuthorityFile(
	ctx context.Context,
	networkID NetworkID,
) (_ []byte, found bool, returnErr error) {
	fd, found, err := uid.openAuthorityRecord(ctx, networkID)
	if err != nil || !found {
		return nil, false, err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close network authority record", uid.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	raw, _, err := uid.readAuthorityRecordFD(ctx, fd)
	return raw, err == nil, err
}

func (uid *networkStoreUID) openAuthorityRecord(ctx context.Context, networkID NetworkID) (int, bool, error) {
	if !networkIDPattern.MatchString(string(networkID)) {
		return -1, false, networkAuthorityValidationError("network ID is invalid")
	}
	return uid.openNamedAuthorityFile(ctx, string(networkID)+".json")
}

func (uid *networkStoreUID) openNamedAuthorityFile(ctx context.Context, name string) (int, bool, error) {
	if uid == nil || uid.stateFD < 0 {
		return -1, false, networkAuthorityCorruptError("network authority owner directory is released", nil)
	}
	if err := ctx.Err(); err != nil {
		return -1, false, networkAuthorityEffectError("open network authority record", err)
	}
	fd, err := uid.deps.openAt2(ctx, uid.stateFD, name, &unix.OpenHow{
		Flags:   networkStoreReadFlags,
		Resolve: networkStoreResolve,
	})
	if errors.Is(err, unix.ENOENT) {
		if contextErr := ctx.Err(); contextErr != nil {
			return -1, false, networkAuthorityEffectError(
				"open network authority record",
				contextErr,
			)
		}
		return -1, false, nil
	}
	if err != nil {
		return -1, false, networkAuthorityEffectError("open network authority record", err)
	}
	return fd, true, nil
}

func (uid *networkStoreUID) readAuthorityRecordFD(ctx context.Context, fd int) ([]byte, unix.Stat_t, error) {
	before, err := inspectNetworkAuthorityRecordFile(ctx, uid.deps, fd, uid.policy)
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	raw, err := readAllNetworkAuthorityRecord(ctx, uid.deps, fd)
	if err != nil {
		return nil, unix.Stat_t{}, networkAuthorityEffectError("read network authority record", err)
	}
	after, err := inspectNetworkAuthorityRecordFile(ctx, uid.deps, fd, uid.policy)
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	if !sameNetworkAuthorityRecordStat(before, after) || after.Size != int64(len(raw)) {
		return nil, unix.Stat_t{}, networkAuthorityCorruptError(
			"network authority record changed while being read",
			nil,
		)
	}
	return raw, after, nil
}

func inspectNetworkAuthorityRecordFile(
	ctx context.Context,
	deps networkStoreDeps,
	fd int,
	policy networkStorePolicy,
) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := deps.fstat(ctx, fd, &stat); err != nil {
		return unix.Stat_t{}, networkAuthorityEffectError("inspect network authority record", err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return unix.Stat_t{}, networkAuthorityCorruptError(
			"network authority record is not a one-link regular file",
			nil,
		)
	}
	if stat.Uid != policy.expectedUID || stat.Gid != policy.expectedGID ||
		stat.Mode&07777 != networkStoreRecordMode {
		return unix.Stat_t{}, networkAuthorityCorruptError(
			"network authority record has unexpected owner or mode",
			nil,
		)
	}
	if stat.Size <= 0 || stat.Size > maxNetworkAuthorityRecordBytes {
		return unix.Stat_t{}, networkAuthorityCorruptError("network authority record size is invalid", nil)
	}
	return stat, nil
}

func sameNetworkAuthorityRecordStat(first, second unix.Stat_t) bool {
	return first.Dev == second.Dev &&
		first.Ino == second.Ino &&
		first.Mode == second.Mode &&
		first.Nlink == second.Nlink &&
		first.Uid == second.Uid &&
		first.Gid == second.Gid &&
		first.Size == second.Size &&
		first.Mtim == second.Mtim &&
		first.Ctim == second.Ctim
}

// sealRecord confirms the exact live record and its directory entries before dependent host effects.
// CALLER MUST HOLD: network ownership index and exact network mutation lock.
func (root *networkStoreRoot) sealRecord(
	ctx context.Context, uid *networkStoreUID, expected networkAuthorityRecord,
) error {
	want, err := encodeNetworkAuthorityRecord(expected)
	if err != nil {
		return err
	}
	return root.sealAuthorityFile(ctx, uid, string(expected.networkID)+".json", want, func(raw []byte) ([]byte, error) {
		current, err := decodeNetworkAuthorityRecord(raw)
		if err != nil {
			return nil, err
		}
		if current.ownerUID != uid.uid {
			return nil, networkAuthorityCorruptError("managed network record owner changed", nil)
		}
		return encodeNetworkAuthorityRecord(current)
	})
}

func (root *networkStoreRoot) sealAuthorityFile(
	ctx context.Context, uid *networkStoreUID, name string, want []byte, canonicalize func([]byte) ([]byte, error),
) (returnErr error) {
	fd, found, err := uid.openNamedAuthorityFile(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return networkAuthorityCorruptError("managed network record unavailable before durability confirmation", nil)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close network authority record", uid.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	raw, before, err := uid.readAuthorityRecordFD(ctx, fd)
	if err != nil {
		return err
	}
	canonical, err := canonicalize(raw)
	if err != nil || !bytes.Equal(canonical, want) {
		return networkAuthorityCorruptError("managed network record changed before durability confirmation", err)
	}
	if err := uid.deps.fsync(ctx, fd); err != nil {
		return networkAuthorityEffectError("sync managed network record", err)
	}
	if err := uid.deps.fsync(ctx, uid.stateFD); err != nil {
		return networkAuthorityEffectError("sync managed network owner directory", err)
	}
	// Directory creation can itself have failed after mkdir. Sync through the parent of the state base.
	for index := len(root.retained) - 1; index >= 2; index-- {
		if err := ctx.Err(); err != nil {
			return networkAuthorityEffectError("sync managed network authority directory", err)
		}
		if err := root.deps.fsync(ctx, root.retained[index]); err != nil {
			return networkAuthorityEffectError("sync managed network authority directory", err)
		}
	}
	named, err := root.openUID(ctx, uid.uid, false)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(returnErr, "close readmitted network owner", named.Release(ctx))
	}()
	var owner, namedOwner unix.Stat_t
	if err := uid.deps.fstat(ctx, uid.stateFD, &owner); err != nil {
		return networkAuthorityEffectError("inspect retained network owner directory", err)
	}
	if err := named.deps.fstat(ctx, named.stateFD, &namedOwner); err != nil {
		return networkAuthorityEffectError("inspect named network owner directory", err)
	}
	if owner.Dev != namedOwner.Dev || owner.Ino != namedOwner.Ino {
		return networkAuthorityCorruptError(
			"managed network owner directory changed during durability confirmation",
			nil,
		)
	}
	checkFD, found, err := named.openNamedAuthorityFile(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return networkAuthorityCorruptError("managed network record unavailable after durability confirmation", nil)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close readmitted network record", named.deps.close(context.WithoutCancel(ctx), checkFD),
		)
	}()
	readback, after, err := named.readAuthorityRecordFD(ctx, checkFD)
	if err != nil || !sameNetworkAuthorityRecordStat(before, after) || !bytes.Equal(raw, readback) {
		return networkAuthorityCorruptError("managed network record changed during durability confirmation", err)
	}
	return nil
}

func (uid *networkStoreUID) writeRecord(ctx context.Context, record networkAuthorityRecord) error {
	if uid == nil || uid.stateFD < 0 {
		return networkAuthorityCorruptError("network authority owner directory is released", nil)
	}
	if record.ownerUID != uid.uid {
		return networkAuthorityCorruptError("network authority record owner does not match directory", nil)
	}
	raw, err := encodeNetworkAuthorityRecord(record)
	if err != nil {
		return err
	}
	return uid.createAuthorityFile(ctx, record.networkID, raw)
}

func (uid *networkStoreUID) createAuthorityFile(ctx context.Context, networkID NetworkID, raw []byte) error {
	if !networkIDPattern.MatchString(string(networkID)) {
		return networkAuthorityValidationError("network ID is invalid")
	}
	return uid.createNamedAuthorityFile(ctx, string(networkID)+".json", raw)
}

func (uid *networkStoreUID) createNamedAuthorityFile(ctx context.Context, name string, raw []byte) error {
	tempName, tempFD, err := createNetworkAuthorityTemp(ctx, uid)
	if err != nil {
		return err
	}
	tempOpen := true
	abort := func(cause error) error {
		return abortNetworkAuthorityWrite(ctx, uid, tempFD, tempName, tempOpen, cause)
	}
	if err := writeAllNetworkAuthorityRecord(ctx, uid.deps, tempFD, raw); err != nil {
		return abort(networkAuthorityEffectError("write network authority temporary record", err))
	}
	if err := uid.deps.fchown(ctx, tempFD, int(uid.policy.expectedUID), int(uid.policy.expectedGID)); err != nil {
		return abort(networkAuthorityEffectError("set network authority record owner", err))
	}
	if err := uid.deps.fchmod(ctx, tempFD, networkStoreRecordMode); err != nil {
		return abort(networkAuthorityEffectError("set network authority record mode", err))
	}
	beforeSync, err := inspectNetworkAuthorityRecordFile(ctx, uid.deps, tempFD, uid.policy)
	if err != nil {
		return abort(err)
	}
	if beforeSync.Size != int64(len(raw)) {
		return abort(networkAuthorityCorruptError("network authority temporary record is incomplete", nil))
	}
	if err := uid.deps.fsync(ctx, tempFD); err != nil {
		return abort(networkAuthorityEffectError("sync network authority temporary record", err))
	}
	afterSync, err := inspectNetworkAuthorityRecordFile(ctx, uid.deps, tempFD, uid.policy)
	if err != nil {
		return abort(err)
	}
	if !sameNetworkAuthorityRecordStat(beforeSync, afterSync) {
		return abort(networkAuthorityCorruptError("network authority temporary record changed while syncing", nil))
	}
	tempOpen = false
	if err := uid.deps.close(context.WithoutCancel(ctx), tempFD); err != nil {
		return abort(networkAuthorityEffectError("close network authority temporary record", err))
	}
	if err := ctx.Err(); err != nil {
		return abort(networkAuthorityEffectError("publish network authority record", err))
	}
	if err := uid.deps.renameNoReplace(ctx, uid.stateFD, tempName, uid.stateFD, name); err != nil {
		return abort(networkAuthorityEffectError("atomically create network authority record", err))
	}
	if err := uid.deps.fsync(ctx, uid.stateFD); err != nil {
		result := networkAuthorityEffectError("sync network authority record directory", err)
		result.Details = map[string]any{"record_created": true, "durability_uncertain": true}
		return result
	}
	return nil
}

func createNetworkAuthorityTemp(ctx context.Context, uid *networkStoreUID) (string, int, error) {
	for range networkStoreTempAttempts {
		if err := ctx.Err(); err != nil {
			return "", -1, networkAuthorityEffectError("create network authority temporary record", err)
		}
		name, err := uid.deps.randomName(ctx)
		if err != nil {
			return "", -1, networkAuthorityEffectError("generate network authority temporary name", err)
		}
		if !networkStoreTempNamePattern.MatchString(name) {
			return "", -1, networkAuthorityCorruptError("generated network authority temporary name is invalid", nil)
		}
		fd, err := uid.deps.openAt2(ctx, uid.stateFD, name, &unix.OpenHow{
			Flags:   networkStoreTempFlags,
			Mode:    uint64(networkStoreRecordMode),
			Resolve: networkStoreResolve,
		})
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", -1, networkAuthorityEffectError("create network authority temporary record", err)
		}
		return name, fd, nil
	}
	return "", -1, networkAuthorityCorruptError("exclusive network authority temporary names exhausted", nil)
}

func writeAllNetworkAuthorityRecord(ctx context.Context, deps networkStoreDeps, fd int, value []byte) error {
	for written := 0; written < len(value); {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, err := deps.write(ctx, fd, value[written:])
		if count < 0 || count > len(value)-written {
			return fmt.Errorf("invalid write count %d", count)
		}
		written += count
		if err != nil {
			return err
		}
		if count == 0 {
			return errors.New("zero-length network authority write")
		}
	}
	return nil
}

func abortNetworkAuthorityWrite(
	ctx context.Context,
	uid *networkStoreUID,
	tempFD int,
	tempName string,
	tempOpen bool,
	primary error,
) error {
	cleanupCtx := context.WithoutCancel(ctx)
	result := primary
	if tempOpen {
		if err := uid.deps.close(cleanupCtx, tempFD); err != nil {
			result = appendNetworkAuthorityError(result, "close incomplete network authority record", err)
		}
	}
	if err := uid.deps.unlinkAt(cleanupCtx, uid.stateFD, tempName, 0); err != nil {
		result = appendNetworkAuthorityError(result, "remove incomplete network authority record", err)
	}
	return result
}

func (root *networkStoreRoot) findClaim(
	ctx context.Context,
	networkID NetworkID,
) (*networkAuthorityRecord, error) {
	record, preparation, err := root.findManagedClaims(ctx, networkID)
	if err == nil && preparation != nil {
		return nil, networkAuthorityCorruptError("managed bridge preparation requires managed network recovery", nil)
	}
	return record, err
}

func (root *networkStoreRoot) findManagedClaims(
	ctx context.Context, networkID NetworkID,
) (*networkAuthorityRecord, *managedNetworkPreparation, error) {
	if root == nil || root.stateFD < 0 {
		return nil, nil, networkAuthorityCorruptError("network authority root is released", nil)
	}
	if !networkIDPattern.MatchString(string(networkID)) {
		return nil, nil, networkAuthorityValidationError("network ID is invalid")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, networkAuthorityEffectError("enumerate network authority owners", err)
	}
	names, err := root.deps.readDirNames(ctx, root.stateFD)
	if err != nil {
		return nil, nil, networkAuthorityEffectError("enumerate network authority owners", err)
	}
	var found *networkAuthorityRecord
	var prepared *managedNetworkPreparation
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, nil, networkAuthorityEffectError("enumerate network authority owners", err)
		}
		uidValue, parseErr := strconv.ParseUint(name, 10, 32)
		if parseErr != nil || uidValue == 0 || strconv.FormatUint(uidValue, 10) != name {
			return nil, nil, networkAuthorityCorruptError("network authority owner index is inconsistent", nil)
		}
		uid, openErr := root.openUID(ctx, uint32(uidValue), false)
		if openErr != nil {
			return nil, nil, openErr
		}
		record, recordFound, readErr := uid.readRecord(ctx, networkID)
		preparation, prepareErr := uid.readPreparation(ctx, networkID)
		readErr = errors.Join(readErr, prepareErr)
		closeErr := uid.Release(context.WithoutCancel(ctx))
		if readErr != nil {
			return nil, nil, appendNetworkAuthorityError(readErr, "close indexed network authority owner", closeErr)
		}
		if closeErr != nil {
			return nil, nil, closeErr
		}
		if preparation != nil {
			if prepared != nil {
				return nil, nil, networkAuthorityCorruptError("duplicate managed bridge preparation", nil)
			}
			prepared = preparation
		}
		if !recordFound {
			continue
		}
		if found != nil {
			return nil, nil, networkAuthorityCorruptError("duplicate network authority identity", nil)
		}
		copy := record
		found = &copy
	}
	if found != nil && prepared != nil && found.ownerUID != prepared.record.ownerUID {
		return nil, nil, networkAuthorityCorruptError("conflicting network authority and bridge preparation", nil)
	}
	return found, prepared, nil
}
