package jailer

import (
	"context"
	"encoding/hex"

	"mvmctl/pkg/errs"
)

const (
	TrustedReleaseObserveAction = "jailer-release-observe"
	TrustedReleaseObserveLimit  = 64
)

type TrustedReleaseObserveRequest struct {
	Slots []ReleaseSlot `json:"slots"`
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
}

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
		entry, err := server.observeSlot(ctx, slot)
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
) (_ TrustedReleaseObservation, returnErr error) {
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
	manifest := prepared.snapshot().manifest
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
	return entry, nil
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
