package network

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

const managedNetworkRetirementDirectory = "removing"

// managedNetworkRetirement commits to the complete set of exact final floating-IP records.
// Normalizing live records to their next tombstone preserves the commitment during partial progress.
type managedNetworkRetirement struct {
	Schema           uint32    `json:"schema"`
	OwnerUID         uint32    `json:"owner_uid"`
	NetworkID        NetworkID `json:"network_id"`
	NetworkDigest    string    `json:"network_digest"`
	FloatingIPDigest string    `json:"floating_ip_digest"`
}

func newManagedNetworkRetirement(
	network networkAuthorityRecord, records []floatingIPRecord,
) (managedNetworkRetirement, error) {
	raw, err := encodeNetworkAuthorityRecord(network)
	if err != nil {
		return managedNetworkRetirement{}, err
	}
	selected := make([]floatingIPRecord, 0)
	for _, record := range records {
		if record.NetworkID == string(network.networkID) {
			selected = append(selected, record)
		}
	}
	slices.SortFunc(selected, func(a, b floatingIPRecord) int { return strings.Compare(a.ID, b.ID) })
	history := sha256.New()
	for index, record := range selected {
		if record.OwnerUID != network.ownerUID || index > 0 && selected[index-1].ID == record.ID {
			return managedNetworkRetirement{}, networkAuthorityCorruptError(
				"floating-IP removal inventory differs",
				nil,
			)
		}
		if !record.Retired {
			next, err := floatingIPRetirementRecord(record)
			if err != nil {
				return managedNetworkRetirement{}, errs.WrapMsg(
					errs.CodeNetworkRemoveFailed,
					"network removal requires a stable unassociated floating IP with available generation and revision",
					err,
					errs.WithClass(errs.ClassConflict),
					errs.WithEntity(record.ID),
				)
			}
			record = next
		}
		line, err := encodeFloatingIPRecord(record)
		if err != nil {
			return managedNetworkRetirement{}, err
		}
		_, _ = history.Write(line)
		_, _ = history.Write([]byte{'\n'})
	}
	digest := sha256.Sum256(raw)
	return managedNetworkRetirement{
		Schema: 1, OwnerUID: network.ownerUID, NetworkID: network.networkID,
		NetworkDigest: hex.EncodeToString(digest[:]), FloatingIPDigest: hex.EncodeToString(history.Sum(nil)),
	}, nil
}

func floatingIPRetirementRecord(record floatingIPRecord) (floatingIPRecord, error) {
	if record.Retired || record.Generation == ^uint64(0) ||
		record.Phase != floatingIPUnassociated || record.Revision == ^uint64(0) {
		return floatingIPRecord{}, networkAuthorityValidationError(
			"floating-IP removal requires completed ownership fencing and an available revision",
		)
	}
	next := record
	next.Revision++
	next.Generation++
	next.Retired = true
	if err := validateFloatingIPReplacement(next, &record); err != nil {
		return floatingIPRecord{}, err
	}
	return next, nil
}

func (plan managedNetworkRetirement) validateNetwork(network networkAuthorityRecord) error {
	if plan.Schema != 1 || plan.OwnerUID != network.ownerUID || plan.NetworkID != network.networkID ||
		!networkIDPattern.MatchString(plan.FloatingIPDigest) || !networkIDPattern.MatchString(plan.NetworkDigest) {
		return networkAuthorityCorruptError("network removal plan identity differs", nil)
	}
	raw, err := encodeNetworkAuthorityRecord(network)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != plan.NetworkDigest {
		return networkAuthorityCorruptError("network removal plan record differs", nil)
	}
	return nil
}

// CALLER MUST HOLD: the exact owned network mutation lock.
func readManagedNetworkRetirement(
	ctx context.Context, owner *networkStoreUID, network networkAuthorityRecord,
) (_ *managedNetworkRetirement, returnErr error) {
	fd, err := owner.deps.openAt2(ctx, owner.stateFD, managedNetworkRetirementDirectory, &unix.OpenHow{
		Flags: networkStoreDirectoryFlags, Resolve: networkStoreResolve,
	})
	if errors.Is(err, unix.ENOENT) && ctx.Err() == nil {
		return nil, nil
	}
	if err != nil {
		return nil, networkAuthorityEffectError("open network removal plans", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close network removal plans", owner.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	if err := verifyNetworkStoreDirectory(
		ctx, owner.deps, fd, managedNetworkRetirementDirectory, owner.policy, networkStoreDirectoryMode, true,
	); err != nil {
		return nil, err
	}
	store := &networkStoreUID{deps: owner.deps, policy: owner.policy, uid: owner.uid, stateFD: fd}
	raw, found, err := store.readAuthorityFile(ctx, network.networkID)
	if err != nil || !found {
		return nil, err
	}
	var plan managedNetworkRetirement
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, networkAuthorityCorruptError("decode network removal plan", err)
	}
	canonical, err := json.Marshal(plan)
	if err != nil || !bytes.Equal(canonical, raw) {
		return nil, networkAuthorityCorruptError("network removal plan is not canonical", err)
	}
	if err := plan.validateNetwork(network); err != nil {
		return nil, err
	}
	return &plan, nil
}

// CALLER MUST HOLD: the exact owned network mutation lock across all admission and retirement effects.
func publishManagedNetworkRetirement(
	ctx context.Context, owner *networkStoreUID, network networkAuthorityRecord, plan managedNetworkRetirement,
) (returnErr error) {
	if err := plan.validateNetwork(network); err != nil {
		return err
	}
	current, err := readManagedNetworkRetirement(ctx, owner, network)
	if err != nil {
		return err
	}
	if current != nil && *current != plan {
		return networkAuthorityCorruptError("retirement inventory differs from the admitted removal plan", nil)
	}
	fd, err := openNetworkStoreDirectory(
		ctx, owner.deps, owner.stateFD, managedNetworkRetirementDirectory, true, owner.policy,
	)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close network removal plans", owner.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	if current == nil {
		raw, err := json.Marshal(plan)
		if err != nil {
			return networkAuthorityCorruptError("encode network removal plan", err)
		}
		store := &networkStoreUID{deps: owner.deps, policy: owner.policy, uid: owner.uid, stateFD: fd}
		if err := store.createAuthorityFile(ctx, network.networkID, raw); err != nil {
			return err
		}
	}
	// A prior publication may be visible even when the file's parent sync did not finish.
	return networkAuthorityEffectErrorIfPresent(
		"sync network removal plan",
		errors.Join(owner.deps.fsync(ctx, fd), owner.deps.fsync(ctx, owner.stateFD)),
	)
}

func pendingManagedNetworkRetirement(networkID NetworkID) error {
	return errs.New(
		errs.CodeNetworkRemoveFailed,
		"network removal is pending. Retry with --force and the original full network ID",
		errs.WithClass(errs.ClassConflict),
		errs.WithEntity(string(networkID)),
	)
}
