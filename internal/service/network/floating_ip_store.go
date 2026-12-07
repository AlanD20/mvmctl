package network

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const floatingIPDirectory = "floating-ips"

// floatingIPStore owns a pinned root-only directory. Mutation callers retain the network index,
// selected network mutation and host-global firewall locks, in that order, until publication completes.
type floatingIPStore struct {
	owner     *networkStoreUID
	parent    *networkStoreUID
	ambiguous bool
}

func openFloatingIPStore(ctx context.Context, owner *networkStoreUID, create bool) (*floatingIPStore, error) {
	if owner == nil || owner.stateFD < 0 {
		return nil, networkAuthorityCorruptError("floating-IP owner authority is released", nil)
	}
	fd, err := openNetworkStoreDirectory(ctx, owner.deps, owner.stateFD, floatingIPDirectory, create, owner.policy)
	if !create && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := verifyNetworkStoreDirectory(
		ctx,
		owner.deps,
		fd,
		floatingIPDirectory,
		owner.policy,
		networkStoreDirectoryMode,
		true,
	); err != nil {
		return nil, closeRejectedNetworkStoreFD(ctx, owner.deps, fd, err)
	}
	return &floatingIPStore{
		owner:  &networkStoreUID{deps: owner.deps, policy: owner.policy, uid: owner.uid, stateFD: fd},
		parent: owner,
	}, nil
}

func (store *floatingIPStore) release(ctx context.Context) error {
	if store == nil {
		return nil
	}
	return store.owner.Release(ctx)
}

func (store *floatingIPStore) read(
	ctx context.Context, id string,
) (_ floatingIPRecord, _ []byte, _ unix.Stat_t, found bool, returnErr error) {
	fd, found, err := store.openRecord(ctx, id)
	if err != nil || !found {
		return floatingIPRecord{}, nil, unix.Stat_t{}, false, err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close floating-IP record", store.owner.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	record, raw, stat, err := store.readRecordFD(ctx, id, fd)
	return record, raw, stat, err == nil, err
}

func (store *floatingIPStore) openRecord(ctx context.Context, id string) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return -1, false, networkAuthorityEffectError("open floating-IP record", err)
	}
	if store == nil || store.owner == nil || store.owner.stateFD < 0 || store.ambiguous ||
		!vmIDPattern.MatchString(id) {
		return -1, false, networkAuthorityCorruptError("floating-IP store or identity is invalid", nil)
	}
	owner := store.owner
	fd, err := owner.deps.openAt2(ctx, owner.stateFD, id+".json", &unix.OpenHow{
		Flags: networkStoreReadFlags, Resolve: networkStoreResolve,
	})
	if errors.Is(err, unix.ENOENT) {
		if err := ctx.Err(); err != nil {
			return -1, false, networkAuthorityEffectError("open floating-IP record", err)
		}
		return -1, false, nil
	}
	if err != nil {
		return -1, false, networkAuthorityEffectError("open floating-IP record", err)
	}
	return fd, true, nil
}

func (store *floatingIPStore) readRecordFD(
	ctx context.Context, id string, fd int,
) (floatingIPRecord, []byte, unix.Stat_t, error) {
	raw, stat, err := store.owner.readAuthorityRecordFD(ctx, fd)
	if err != nil {
		return floatingIPRecord{}, nil, unix.Stat_t{}, err
	}
	record, err := decodeFloatingIPRecord(raw)
	if err != nil || record.OwnerUID != store.owner.uid || record.ID != id {
		return floatingIPRecord{}, nil, unix.Stat_t{}, networkAuthorityCorruptError(
			"floating-IP record owner or identity differs", err,
		)
	}
	return record, raw, stat, nil
}

// seal confirms the exact record and directory entries before acknowledging or projecting a reservation.
// The caller retains network mutation and host-global firewall authority through the dependent action.
// A retirement replay that only acknowledges a tombstone needs only network mutation authority.
func (store *floatingIPStore) seal(ctx context.Context, expected floatingIPRecord) (returnErr error) {
	fd, found, err := store.openRecord(ctx, expected.ID)
	if err != nil {
		return err
	}
	if !found {
		return networkAuthorityCorruptError("floating-IP record unavailable before durability confirmation", nil)
	}
	owner := store.owner
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close floating-IP record", owner.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	current, raw, before, err := store.readRecordFD(ctx, expected.ID, fd)
	if err != nil || current != expected {
		return networkAuthorityCorruptError("floating-IP record changed before durability confirmation", err)
	}
	if err := owner.deps.fsync(ctx, fd); err != nil {
		return networkAuthorityEffectError("sync floating-IP record", err)
	}
	if err := store.syncDirectories(ctx); err != nil {
		return err
	}
	return store.verifySealedRecord(ctx, expected.ID, raw, before)
}

func (store *floatingIPStore) syncDirectories(ctx context.Context) error {
	parent := store.parent
	if parent == nil || parent.stateFD < 0 || parent.root == nil || parent.root.stateFD < 0 {
		return networkAuthorityCorruptError("floating-IP directory ancestry is unavailable", nil)
	}
	if err := store.owner.deps.fsync(ctx, store.owner.stateFD); err != nil {
		return networkAuthorityEffectError("sync floating-IP directory", err)
	}
	if err := parent.deps.fsync(ctx, parent.stateFD); err != nil {
		return networkAuthorityEffectError("sync floating-IP owner directory", err)
	}
	// The ancestor directories can also be visible after an earlier mkdir sync failed.
	root := parent.root
	for index := len(root.retained) - 1; index >= 2; index-- {
		if err := ctx.Err(); err != nil {
			return networkAuthorityEffectError("sync floating-IP authority directory", err)
		}
		if err := root.deps.fsync(ctx, root.retained[index]); err != nil {
			return networkAuthorityEffectError("sync floating-IP authority directory", err)
		}
	}
	return nil
}

func (store *floatingIPStore) verifySealedRecord(
	ctx context.Context, id string, raw []byte, before unix.Stat_t,
) (returnErr error) {
	parent := store.parent
	namedParent, err := parent.root.openUID(ctx, parent.uid, false)
	if err != nil {
		return err
	}
	cleanup := context.WithoutCancel(ctx)
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close named floating-IP owner",
			namedParent.Release(cleanup),
		)
	}()
	if err := verifyFloatingIPDirectoryIdentity(ctx, parent, namedParent); err != nil {
		return err
	}
	named, err := openFloatingIPStore(ctx, namedParent, false)
	if err != nil || named == nil {
		return networkAuthorityCorruptError("floating-IP directory unavailable after durability confirmation", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(returnErr, "close named floating-IP store", named.release(cleanup))
	}()
	if err := verifyFloatingIPDirectoryIdentity(ctx, store.owner, named.owner); err != nil {
		return err
	}
	_, readback, after, found, err := named.read(ctx, id)
	if err != nil || !found || !sameNetworkAuthorityRecordStat(before, after) || !bytes.Equal(raw, readback) {
		return networkAuthorityCorruptError("floating-IP record changed during durability confirmation", err)
	}
	return nil
}

func verifyFloatingIPDirectoryIdentity(ctx context.Context, pinned, named *networkStoreUID) error {
	var before, after unix.Stat_t
	if err := pinned.deps.fstat(ctx, pinned.stateFD, &before); err != nil {
		return networkAuthorityEffectError("inspect retained floating-IP authority directory", err)
	}
	if err := named.deps.fstat(ctx, named.stateFD, &after); err != nil {
		return networkAuthorityEffectError("inspect named floating-IP authority directory", err)
	}
	if before.Dev != after.Dev || before.Ino != after.Ino {
		return networkAuthorityCorruptError(
			"floating-IP authority directory changed during durability confirmation",
			nil,
		)
	}
	return nil
}

func (store *floatingIPStore) list(ctx context.Context) ([]floatingIPRecord, error) {
	return store.inventory(ctx, false)
}

// listRecoveringStages requires the host-global firewall mutation lock or exclusive host admission.
func (store *floatingIPStore) listRecoveringStages(ctx context.Context) ([]floatingIPRecord, error) {
	return store.inventory(ctx, true)
}

func (store *floatingIPStore) inventory(ctx context.Context, recoverStages bool) ([]floatingIPRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, networkAuthorityEffectError("enumerate floating-IP records", err)
	}
	if store == nil {
		return nil, nil
	}
	if store.owner == nil || store.owner.stateFD < 0 || store.ambiguous {
		return nil, networkAuthorityCorruptError("floating-IP inventory authority is unavailable", nil)
	}
	names, err := floatingIPInventoryNames(ctx, store.owner, recoverStages)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	items := make([]floatingIPRecord, 0, len(names))
	namesSeen := make(map[string]struct{})
	addressesSeen := make(map[string]struct{})
	for _, name := range names {
		id := strings.TrimSuffix(name, ".json")
		if name != id+".json" || !vmIDPattern.MatchString(id) {
			return nil, networkAuthorityCorruptError("floating-IP inventory contains pending or unknown state", nil)
		}
		record, _, _, found, err := store.read(ctx, id)
		if err != nil || !found {
			return nil, networkAuthorityCorruptError("floating-IP inventory record is unavailable", err)
		}
		if !record.Retired {
			nameKey := record.NetworkID + ":" + record.Name
			if _, duplicate := namesSeen[nameKey]; duplicate {
				return nil, networkAuthorityCorruptError("floating-IP name is reserved more than once", nil)
			}
			addressKey := record.NetworkID + ":" + record.IPv4
			if _, duplicate := addressesSeen[addressKey]; duplicate {
				return nil, networkAuthorityCorruptError("floating-IP address is reserved more than once", nil)
			}
			namesSeen[nameKey] = struct{}{}
			addressesSeen[addressKey] = struct{}{}
		}
		items = append(items, record)
	}
	return items, nil
}

func (store *floatingIPStore) persist(ctx context.Context, record floatingIPRecord, previous *floatingIPRecord) error {
	if store == nil || store.owner == nil || store.owner.stateFD < 0 || store.ambiguous ||
		record.OwnerUID != store.owner.uid {
		return networkAuthorityCorruptError("floating-IP store cannot admit another mutation", nil)
	}
	raw, err := encodeFloatingIPRecord(record)
	if err != nil {
		return err
	}
	before, beforeRaw, evidence, found, err := store.read(ctx, record.ID)
	if err != nil {
		return err
	}
	if (previous == nil && found) || (previous != nil && (!found || before != *previous)) {
		return networkAuthorityCorruptError("floating-IP previous record changed", nil)
	}
	if err := validateFloatingIPReplacement(record, previous); err != nil {
		return err
	}
	owner := store.owner
	if _, err := floatingIPInventoryNames(ctx, owner, true); err != nil {
		return err
	}
	name, fd, err := createNetworkAuthorityTemp(ctx, owner)
	if err != nil {
		return err
	}
	open := true
	abort := func(cause error) error { return abortNetworkAuthorityWrite(ctx, owner, fd, name, open, cause) }
	if err := writeAllNetworkAuthorityRecord(ctx, owner.deps, fd, raw); err != nil {
		return abort(err)
	}
	if err := owner.deps.fchown(ctx, fd, int(owner.policy.expectedUID), int(owner.policy.expectedGID)); err != nil {
		return abort(err)
	}
	if err := owner.deps.fchmod(ctx, fd, networkStoreRecordMode); err != nil {
		return abort(err)
	}
	if _, err := inspectNetworkAuthorityRecordFile(ctx, owner.deps, fd, owner.policy); err != nil {
		return abort(err)
	}
	if err := owner.deps.fsync(ctx, fd); err != nil {
		return abort(err)
	}
	open = false
	if err := owner.deps.close(context.WithoutCancel(ctx), fd); err != nil {
		return abort(err)
	}
	_, observedRaw, observedStat, observedFound, err := store.read(ctx, record.ID)
	if err != nil || found != observedFound || (found && (!bytes.Equal(beforeRaw, observedRaw) ||
		!sameNetworkAuthorityRecordStat(evidence, observedStat))) {
		return abort(networkAuthorityCorruptError("floating-IP replacement evidence changed", err))
	}
	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	if !found {
		err = owner.deps.renameNoReplace(ctx, owner.stateFD, name, owner.stateFD, record.ID+".json")
	} else {
		err = unix.Renameat(owner.stateFD, name, owner.stateFD, record.ID+".json")
	}
	if err != nil {
		return abort(networkAuthorityEffectError("publish floating-IP record", err))
	}
	cleanup := context.WithoutCancel(ctx)
	syncErr := owner.deps.fsync(cleanup, owner.stateFD)
	_, published, _, publishedFound, observeErr := store.read(cleanup, record.ID)
	if observeErr != nil || !publishedFound || !bytes.Equal(published, raw) {
		store.ambiguous = true
		return networkAuthorityCorruptError(
			"floating-IP publication outcome is unknown",
			errors.Join(syncErr, observeErr),
		)
	}
	if syncErr != nil {
		store.ambiguous = true
		failure := networkAuthorityEffectError("sync floating-IP directory", syncErr)
		failure.Details = map[string]any{"record_replaced": true, "durability_uncertain": true}
		return failure
	}
	return nil
}
