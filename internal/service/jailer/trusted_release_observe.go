package jailer

import (
	"context"
	"encoding/hex"
	"errors"

	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

const (
	TrustedReleaseObserveAction = "jailer-release-observe"
	TrustedReleaseObserveLimit  = 64
)

type TrustedReleaseObserveRequest struct {
	Slots              []ReleaseSlot `json:"slots"`
	RemovalEligibility bool          `json:"removal_eligibility,omitempty"`
}

type TrustedReleaseManifestProjection struct {
	ArchiveSHA256 string                         `json:"archive_sha256"`
	Firecracker   TrustedReleaseExecutableResult `json:"firecracker"`
	Jailer        TrustedReleaseExecutableResult `json:"jailer"`
}

type TrustedReleaseObservation struct {
	Slot     ReleaseSlot                       `json:"slot"`
	State    string                            `json:"state"`
	Manifest *TrustedReleaseManifestProjection `json:"manifest,omitempty"`
	Removal  TrustedReleaseRemovalEligibility  `json:"removal,omitempty"`
}

type TrustedReleaseRemovalEligibility string

const (
	TrustedReleaseRemovable TrustedReleaseRemovalEligibility = "removable"
	TrustedReleaseRetained  TrustedReleaseRemovalEligibility = "retained"
)

type TrustedReleaseObserveResult struct {
	Releases []TrustedReleaseObservation `json:"releases"`
}

func (request TrustedReleaseObserveRequest) Validate() error {
	if len(request.Slots) == 0 || len(request.Slots) > TrustedReleaseObserveLimit {
		return errs.New(errs.CodeValidationFailed, "trusted release observation requires a bounded nonempty slot list")
	}
	seen := make(map[ReleaseSlot]struct{}, len(request.Slots))
	for _, slot := range request.Slots {
		if err := slot.Validate(); err != nil {
			return err
		}
		if _, exists := seen[slot]; exists {
			return errs.New(errs.CodeValidationFailed, "trusted release observation contains a duplicate slot")
		}
		seen[slot] = struct{}{}
	}
	return nil
}

func (result TrustedReleaseObserveResult) Validate(request TrustedReleaseObserveRequest) error {
	if err := request.Validate(); err != nil {
		return err
	}
	if len(result.Releases) != len(request.Slots) {
		return errs.New(errs.CodeValidationFailed, "trusted release observation is incomplete")
	}
	for i, entry := range result.Releases {
		if entry.Slot != request.Slots[i] {
			return errs.New(errs.CodeValidationFailed, "trusted release observation slot does not match request")
		}
		if request.RemovalEligibility && entry.State == "present" {
			if entry.Removal != TrustedReleaseRemovable && entry.Removal != TrustedReleaseRetained {
				return errs.New(
					errs.CodeValidationFailed,
					"present trusted release observation has invalid removal eligibility",
				)
			}
		} else if entry.Removal != "" {
			return errs.New(
				errs.CodeValidationFailed,
				"trusted release observation contains unexpected removal eligibility",
			)
		}
		switch entry.State {
		case "absent":
			if entry.Manifest != nil {
				return errs.New(errs.CodeValidationFailed, "absent trusted release observation includes a manifest")
			}
		case "present":
			if entry.Manifest == nil || !authorityHashPattern.MatchString(entry.Manifest.ArchiveSHA256) {
				return errs.New(errs.CodeValidationFailed, "present trusted release observation has no valid manifest")
			}
			if err := validateTrustedReleaseExecutableResult("Firecracker", entry.Manifest.Firecracker); err != nil {
				return err
			}
			if err := validateTrustedReleaseExecutableResult("Jailer", entry.Manifest.Jailer); err != nil {
				return err
			}
		default:
			return errs.New(errs.CodeValidationFailed, "trusted release observation state is invalid")
		}
	}
	return nil
}

func (server *TrustedReleaseServer) Observe(
	ctx context.Context,
	request TrustedReleaseObserveRequest,
) (TrustedReleaseObserveResult, error) {
	if ctx == nil {
		return TrustedReleaseObserveResult{}, errs.New(errs.CodeValidationFailed, "trusted release context is required")
	}
	if err := request.Validate(); err != nil {
		return TrustedReleaseObserveResult{}, err
	}
	result := TrustedReleaseObserveResult{Releases: make([]TrustedReleaseObservation, 0, len(request.Slots))}
	for _, slot := range request.Slots {
		entry, err := server.observeSlot(ctx, slot, request.RemovalEligibility)
		if err != nil {
			return TrustedReleaseObserveResult{}, err
		}
		result.Releases = append(result.Releases, entry)
	}
	return result, nil
}

func (server *TrustedReleaseServer) observeSlot(
	ctx context.Context,
	slot ReleaseSlot,
	removalEligibility bool,
) (_ TrustedReleaseObservation, returnErr error) {
	if removalEligibility {
		return server.observeRemovalEligibility(ctx, slot)
	}
	entry := TrustedReleaseObservation{Slot: slot, State: "absent"}
	prepared, err := server.authority.prepareInstalled(ctx, slot.private())
	if trustedReleaseIsSafelyAbsent(err) {
		return entry, nil
	}
	if err != nil {
		return TrustedReleaseObservation{}, err
	}
	defer func() {
		returnErr = appendPreparedReleaseError(returnErr, "release observed binary authority",
			prepared.Release(context.WithoutCancel(ctx)))
	}()
	return observedTrustedRelease(slot, prepared.snapshot().manifest), nil
}

func observedTrustedRelease(slot ReleaseSlot, manifest trustedReleaseManifest) TrustedReleaseObservation {
	entry := TrustedReleaseObservation{Slot: slot}
	entry.State = "present"
	entry.Manifest = &TrustedReleaseManifestProjection{
		ArchiveSHA256: hex.EncodeToString(manifest.archiveDigest[:]),
		Firecracker: TrustedReleaseExecutableResult{
			SHA256: hex.EncodeToString(manifest.firecracker.digest[:]), SizeBytes: manifest.firecracker.sizeBytes,
		},
		Jailer: TrustedReleaseExecutableResult{
			SHA256: hex.EncodeToString(manifest.jailer.digest[:]), SizeBytes: manifest.jailer.sizeBytes,
		},
	}
	return entry
}

func (server *TrustedReleaseServer) observeRemovalEligibility(
	ctx context.Context, slot ReleaseSlot,
) (_ TrustedReleaseObservation, returnErr error) {
	authority := server.authority
	if authority == nil || authority.instances == nil {
		return TrustedReleaseObservation{}, trustedReleaseRemovalError("release authority is not active", nil)
	}
	absent := TrustedReleaseObservation{Slot: slot, State: "absent"}
	lease, err := authority.instances.lockReleaseSlotMode(ctx, slot.private(), true)
	if releaseObservationAuthorityMissing(err) {
		// With no existing lock authority, an exact read may prove absence. A present
		// slot still requires the retained release and index locks for its census.
		missing, probeErr := authority.isObservedReleaseAbsent(ctx, slot.private())
		if probeErr != nil {
			return TrustedReleaseObservation{}, probeErr
		}
		if missing {
			return absent, nil
		}
	}
	if err != nil {
		return TrustedReleaseObservation{}, err
	}
	cleanupCtx := context.WithoutCancel(ctx)
	defer func() {
		returnErr = appendTrustedReleaseRemovalError(
			returnErr,
			"release observed slot lease",
			lease.Release(cleanupCtx),
		)
	}()
	store, err := openTrustedReleaseStoreForRead(ctx, authority.storeDeps, authority.storePolicy)
	if trustedReleaseIsSafelyAbsent(err) {
		return absent, nil
	}
	if err != nil {
		return TrustedReleaseObservation{}, err
	}
	defer func() {
		returnErr = appendTrustedReleaseRemovalError(
			returnErr,
			"release observed release store",
			store.Release(cleanupCtx),
		)
	}()
	architecture, err := store.openExistingArchitecture(ctx, lease)
	if trustedReleaseIsSafelyAbsent(err) {
		return absent, nil
	}
	if err != nil {
		return TrustedReleaseObservation{}, err
	}
	defer func() {
		returnErr = appendTrustedReleaseRemovalError(
			returnErr,
			"release observed architecture",
			architecture.Release(cleanupCtx),
		)
	}()
	target, err := architecture.openRemovalTarget(ctx)
	if err != nil {
		return TrustedReleaseObservation{}, err
	}
	if target != nil {
		defer func() {
			returnErr = appendTrustedReleaseRemovalError(
				returnErr,
				"release observed target",
				target.Release(cleanupCtx),
			)
		}()
	}
	if err := architecture.checkCandidates(ctx, false); err != nil {
		return TrustedReleaseObservation{}, err
	}
	if target == nil {
		return absent, nil
	}
	entry := observedTrustedRelease(slot, target.admission.manifest)
	err = lease.checkReferences(ctx, target.admission.identity, false)
	switch {
	case err == nil:
		entry.Removal = TrustedReleaseRemovable
	case TrustedReleaseIsInUse(err):
		entry.Removal = TrustedReleaseRetained
	default:
		return TrustedReleaseObservation{}, err
	}
	return entry, nil
}

// A cleanup failure joined to a missing lock remains an authority failure.
func releaseObservationAuthorityMissing(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		return len(causes) == 1 && releaseObservationAuthorityMissing(causes[0])
	}
	if cause := errors.Unwrap(err); cause != nil {
		return releaseObservationAuthorityMissing(cause)
	}
	return err == unix.ENOENT
}

func (authority *releaseAuthority) isObservedReleaseAbsent(
	ctx context.Context, slot releaseSlot,
) (bool, error) {
	store, err := openTrustedReleaseStoreForRead(ctx, authority.storeDeps, authority.storePolicy)
	if trustedReleaseIsSafelyAbsent(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	directory, err := store.openInstalledSlot(ctx, slot)
	cleanupCtx := context.WithoutCancel(ctx)
	var closeErr error
	if directory != nil {
		closeErr = directory.Release(cleanupCtx)
	}
	closeErr = errors.Join(closeErr, store.Release(cleanupCtx))
	if closeErr != nil {
		return false, appendTrustedReleaseRemovalError(err, "release absence observation", closeErr)
	}
	if trustedReleaseIsSafelyAbsent(err) {
		return true, nil
	}
	return false, err
}

func (client *TrustedReleaseClient) Observe(
	ctx context.Context,
	request TrustedReleaseObserveRequest,
) (TrustedReleaseObserveResult, error) {
	if ctx == nil {
		return TrustedReleaseObserveResult{}, errs.New(errs.CodeValidationFailed, "trusted release context is required")
	}
	if err := request.Validate(); err != nil {
		return TrustedReleaseObserveResult{}, err
	}
	return exchangeTrustedRelease(ctx, client, TrustedReleaseObserveAction, request, nil, 0,
		func(result TrustedReleaseObserveResult) error { return result.Validate(request) })
}
