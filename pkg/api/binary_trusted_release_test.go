package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/binary"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/service/jailer"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

type fakeTrustedReleaseClient struct {
	observe func(context.Context, jailer.TrustedReleaseObserveRequest) (jailer.TrustedReleaseObserveResult, error)
	current *jailer.TrustedReleaseInstallResult
	install func(
		context.Context,
		jailer.TrustedReleaseInstallRequest,
		io.ReadCloser,
		uint64,
	) (jailer.TrustedReleaseInstallResult, error)
	remove func(
		context.Context,
		jailer.TrustedReleaseRemoveRequest,
	) (jailer.TrustedReleaseRemoveResult, error)
}

func (client *fakeTrustedReleaseClient) Install(
	ctx context.Context,
	request jailer.TrustedReleaseInstallRequest,
	payload io.ReadCloser,
	payloadLength uint64,
) (jailer.TrustedReleaseInstallResult, error) {
	result, err := client.install(ctx, request, payload, payloadLength)
	if err == nil && client.observe == nil {
		client.current = &result
	}
	return result, err
}

func (client *fakeTrustedReleaseClient) Remove(
	ctx context.Context,
	request jailer.TrustedReleaseRemoveRequest,
) (jailer.TrustedReleaseRemoveResult, error) {
	result, err := client.remove(ctx, request)
	if err == nil && client.observe == nil {
		client.current = nil
	}
	return result, err
}

func (client *fakeTrustedReleaseClient) Observe(
	ctx context.Context, request jailer.TrustedReleaseObserveRequest,
) (jailer.TrustedReleaseObserveResult, error) {
	if client.observe != nil {
		return client.observe(ctx, request)
	}
	result := jailer.TrustedReleaseObserveResult{}
	for _, slot := range request.Slots {
		entry := jailer.TrustedReleaseObservation{Slot: slot, State: "absent"}
		if client.current != nil && client.current.Slot == slot {
			entry.State = "present"
			entry.Manifest = &jailer.TrustedReleaseManifestProjection{
				ArchiveSHA256: client.current.ArchiveSHA256,
				Firecracker:   client.current.Firecracker,
				Jailer:        client.current.Jailer,
			}
		}
		result.Releases = append(result.Releases, entry)
	}
	return result, nil
}

type orderedBinaryProjectionRepo struct {
	binary.Repository
	rootCalled            bool
	enforceRootBeforeRead bool
	reads                 int
	writes                int
	presenceWrites        int
	replaced              *model.BinaryPair
	removedVersion        string
	defaultErr            error
	replaceErr            error
	removeErr             error
}

func (repo *orderedBinaryProjectionRepo) WriteReleaseProjection(
	ctx context.Context, write func(binary.ReleaseProjectionWriter) error,
) error {
	return repo.Repository.WriteReleaseProjection(
		ctx,
		func(binary.ReleaseProjectionWriter) error { return write(repo) },
	)
}

func (repo *orderedBinaryProjectionRepo) MarkReleaseProjectionAbsent(
	ctx context.Context,
	architecture, version string,
) error {
	return repo.Repository.(*testutil.BinaryRepo).MarkReleaseProjectionAbsent(ctx, architecture, version)
}

func (repo *orderedBinaryProjectionRepo) GetDefault(
	ctx context.Context,
	typ string,
	architecture string,
) (*model.BinaryItem, error) {
	if repo.enforceRootBeforeRead && !repo.rootCalled {
		panic("SQLite read occurred before root install")
	}
	repo.reads++
	if repo.defaultErr != nil {
		return nil, repo.defaultErr
	}
	return repo.Repository.GetDefault(ctx, typ, architecture)
}

func (repo *orderedBinaryProjectionRepo) UpdateManyIsPresent(
	ctx context.Context,
	ids []string,
	present bool,
) error {
	repo.presenceWrites++
	return repo.Repository.UpdateManyIsPresent(ctx, ids, present)
}

func (repo *orderedBinaryProjectionRepo) ReplaceReleaseProjection(
	ctx context.Context,
	architecture string,
	version string,
	pair *model.BinaryPair,
	setDefault bool,
) error {
	if !repo.rootCalled {
		panic("SQLite write occurred before root install")
	}
	repo.writes++
	repo.replaced = pair
	if repo.replaceErr != nil {
		return repo.replaceErr
	}
	return repo.Repository.ReplaceReleaseProjection(ctx, architecture, version, pair, setDefault)
}

func (repo *orderedBinaryProjectionRepo) RemoveReleaseProjection(
	ctx context.Context,
	architecture string,
	version string,
) error {
	repo.writes++
	repo.removedVersion = version
	if repo.removeErr != nil {
		return repo.removeErr
	}
	return repo.Repository.RemoveReleaseProjection(ctx, architecture, version)
}

func TestBinaryPullInstallsThroughRootBeforeReadingSQLiteAndProjectsResult(t *testing.T) {
	t.Setenv(assetMirrorEnvironment, "")
	architecture := system.RuntimeArch()
	baseRepo := testutil.NewBinaryRepo()
	repo := &orderedBinaryProjectionRepo{Repository: baseRepo, enforceRootBeforeRead: true}
	root := &fakeTrustedReleaseClient{}
	root.install = func(
		_ context.Context,
		request jailer.TrustedReleaseInstallRequest,
		payload io.ReadCloser,
		payloadLength uint64,
	) (jailer.TrustedReleaseInstallResult, error) {
		repo.rootCalled = true
		assert.Equal(t, jailer.ReleaseSlot{Version: "1.16.1", Architecture: architecture}, request.Slot)
		assert.False(t, request.AllowReplacement)
		assert.Nil(t, payload)
		assert.Zero(t, payloadLength)
		return trustedReleaseResult(request, jailer.TrustedReleaseInstalled), nil
	}
	op := &Operation{
		Repos:                Repos{Binary: repo},
		Services:             Services{Binary: binary.NewService(repo, architecture)},
		trustedReleaseClient: root,
	}

	got, err := op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "v1.16.1"}, nil)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.NotNil(t, repo.replaced)
	assert.Equal(t, architecture, got[0].Architecture)
	assert.Equal(t, "1.16.1", got[0].Version)
	assert.Equal(t, filepath.Join(infra.TrustedBinaryRoot, architecture, "1.16.1", "firecracker"), got[0].Path)
	assert.True(t, got[0].IsDefault)
}

func TestBinaryPullRepairsProjectionForEveryRootOutcome(t *testing.T) {
	for _, outcome := range []jailer.TrustedReleaseInstallOutcome{
		jailer.TrustedReleaseInstalled,
		jailer.TrustedReleaseReplaced,
		jailer.TrustedReleaseUnchanged,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			t.Setenv(assetMirrorEnvironment, "")
			architecture := system.RuntimeArch()
			repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo()}
			root := &fakeTrustedReleaseClient{}
			root.install = func(
				_ context.Context,
				request jailer.TrustedReleaseInstallRequest,
				_ io.ReadCloser,
				_ uint64,
			) (jailer.TrustedReleaseInstallResult, error) {
				repo.rootCalled = true
				return trustedReleaseResult(request, outcome), nil
			}
			op := &Operation{
				Repos:                Repos{Binary: repo},
				Services:             Services{Binary: binary.NewService(repo, architecture)},
				trustedReleaseClient: root,
			}

			_, err := op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "1.16.1"}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, repo.writes)
			require.NotNil(t, repo.replaced)
		})
	}
}

func TestBinaryPullRootErrorIsReturnedUnchangedWithoutSQLiteAccess(t *testing.T) {
	t.Setenv(assetMirrorEnvironment, "")
	architecture := system.RuntimeArch()
	repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo()}
	wantErr := errs.New(errs.CodeBinaryTrustedInstallFailed, "root denied release")
	root := &fakeTrustedReleaseClient{}
	root.install = func(
		_ context.Context,
		_ jailer.TrustedReleaseInstallRequest,
		_ io.ReadCloser,
		_ uint64,
	) (jailer.TrustedReleaseInstallResult, error) {
		repo.rootCalled = true
		return jailer.TrustedReleaseInstallResult{}, wantErr
	}
	op := &Operation{
		Repos:                Repos{Binary: repo},
		Services:             Services{Binary: binary.NewService(repo, architecture)},
		trustedReleaseClient: root,
	}

	got, err := op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "1.16.1"}, nil)
	assert.Nil(t, got)
	assert.Same(t, wantErr, err)
	assert.Zero(t, repo.reads)
	assert.Zero(t, repo.writes)
}

func TestBinaryPullProjectionFailurePreservesRootOutcomeAndRetryRepairs(t *testing.T) {
	t.Setenv(assetMirrorEnvironment, "")
	architecture := system.RuntimeArch()
	projectionErr := errors.New("projection unavailable")
	repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo(), replaceErr: projectionErr}
	outcome := jailer.TrustedReleaseInstalled
	root := &fakeTrustedReleaseClient{}
	root.install = func(
		_ context.Context,
		request jailer.TrustedReleaseInstallRequest,
		_ io.ReadCloser,
		_ uint64,
	) (jailer.TrustedReleaseInstallResult, error) {
		repo.rootCalled = true
		result := trustedReleaseResult(request, outcome)
		outcome = jailer.TrustedReleaseUnchanged
		return result, nil
	}
	op := &Operation{
		Repos:                Repos{Binary: repo},
		Services:             Services{Binary: binary.NewService(repo, architecture)},
		trustedReleaseClient: root,
	}

	pair, err := op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "1.16.1"}, nil)
	require.Len(t, pair, 2)
	var domainErr *errs.DomainError
	require.True(t, errors.As(err, &domainErr))
	assert.Equal(t, jailer.TrustedReleaseInstalled, domainErr.Details["root_outcome"])
	assert.Equal(t, true, domainErr.Details["state_repair_required"])
	assert.NotContains(t, domainErr.Message, "root failed")

	repo.replaceErr = nil
	pair, err = op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "1.16.1"}, nil)
	require.NoError(t, err)
	require.Len(t, pair, 2)
	assert.Equal(t, 2, repo.writes)
	stored, err := repo.Repository.GetByTypeAndVersion(t.Context(), "firecracker", architecture, "1.16.1")
	require.NoError(t, err)
	require.NotNil(t, stored)
}

func TestBinaryPullUsesOnlyExactOptionalMirrorArchive(t *testing.T) {
	architecture := system.RuntimeArch()
	tests := map[string]struct {
		writeArchive bool
		wantPayload  string
	}{
		"exact mirror hit":  {writeArchive: true, wantPayload: "trusted archive"},
		"exact mirror miss": {writeArchive: false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mirror := t.TempDir()
			t.Setenv(assetMirrorEnvironment, mirror)
			if tc.writeArchive {
				require.NoError(t, os.WriteFile(
					filepath.Join(mirror, "firecracker-v1.16.1-"+architecture+".tgz"),
					[]byte(tc.wantPayload),
					0600,
				))
			}
			repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo()}
			root := &fakeTrustedReleaseClient{}
			root.install = func(
				_ context.Context,
				request jailer.TrustedReleaseInstallRequest,
				payload io.ReadCloser,
				payloadLength uint64,
			) (jailer.TrustedReleaseInstallResult, error) {
				repo.rootCalled = true
				if tc.wantPayload == "" {
					assert.Nil(t, payload)
					assert.Zero(t, payloadLength)
				} else {
					require.NotNil(t, payload)
					got, err := io.ReadAll(payload)
					require.NoError(t, err)
					require.NoError(t, payload.Close())
					assert.Equal(t, tc.wantPayload, string(got))
					assert.Equal(t, uint64(len(tc.wantPayload)), payloadLength)
				}
				return trustedReleaseResult(request, jailer.TrustedReleaseInstalled), nil
			}
			op := &Operation{
				Repos:                Repos{Binary: repo},
				Services:             Services{Binary: binary.NewService(repo, architecture)},
				trustedReleaseClient: root,
			}

			_, err := op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "1.16.1"}, nil)
			require.NoError(t, err)
		})
	}
}

func TestBinaryPullClosesMirrorReaderAfterRootReturns(t *testing.T) {
	architecture := system.RuntimeArch()
	mirror := t.TempDir()
	t.Setenv(assetMirrorEnvironment, mirror)
	require.NoError(t, os.WriteFile(
		filepath.Join(mirror, "firecracker-v1.16.1-"+architecture+".tgz"),
		[]byte("trusted archive"),
		0600,
	))
	repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo()}
	wantErr := errs.New(errs.CodeBinaryTrustedInstallFailed, "root rejected archive")
	var captured *os.File
	root := &fakeTrustedReleaseClient{}
	root.install = func(
		_ context.Context,
		_ jailer.TrustedReleaseInstallRequest,
		payload io.ReadCloser,
		_ uint64,
	) (jailer.TrustedReleaseInstallResult, error) {
		repo.rootCalled = true
		var ok bool
		captured, ok = payload.(*os.File)
		require.True(t, ok)
		return jailer.TrustedReleaseInstallResult{}, wantErr
	}
	op := &Operation{
		Repos:                Repos{Binary: repo},
		Services:             Services{Binary: binary.NewService(repo, architecture)},
		trustedReleaseClient: root,
	}

	_, err := op.BinaryPull(t.Context(), inputs.BinaryPullInput{Version: "1.16.1"}, nil)
	assert.Same(t, wantErr, err)
	require.NotNil(t, captured)
	_, readErr := captured.Read(make([]byte, 1))
	assert.ErrorIs(t, readErr, os.ErrClosed)
}

func TestBinaryRemoveUsesExactRootSlotAndReconcilesEveryAuthoritativeOutcome(t *testing.T) {
	tests := map[string]struct {
		removed    bool
		wantStatus string
	}{
		"removed":        {removed: true, wantStatus: "success"},
		"already absent": {removed: false, wantStatus: "skipped"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			architecture := system.RuntimeArch()
			repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo()}
			root := &fakeTrustedReleaseClient{}
			root.remove = func(
				_ context.Context,
				request jailer.TrustedReleaseRemoveRequest,
			) (jailer.TrustedReleaseRemoveResult, error) {
				repo.rootCalled = true
				assert.Equal(t, jailer.ReleaseSlot{Version: "1.16.1", Architecture: architecture}, request.Slot)
				return jailer.TrustedReleaseRemoveResult{Removed: tc.removed}, nil
			}
			op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

			result := op.BinaryRemove(
				t.Context(),
				inputs.BinaryRemoveInput{Versions: []string{"v1.16.1", "1.16.1"}},
				false,
			)

			require.Len(t, result.Items, 1)
			assert.Equal(t, tc.wantStatus, result.Items[0].Status)
			assert.Equal(t, "1.16.1", repo.removedVersion)
			assert.Equal(t, 1, repo.writes)
		})
	}
}

func TestBinaryRemoveForceCannotChangeRootRequestOrDenial(t *testing.T) {
	architecture := system.RuntimeArch()
	wantErr := errs.New(errs.CodeBinaryRemoveFailed, "root denied referenced release")
	requests := make([]jailer.TrustedReleaseRemoveRequest, 0, 2)

	for _, force := range []bool{false, true} {
		baseRepo := testutil.NewBinaryRepo()
		pair := binaryPairFromTrustedRelease(trustedReleaseResult(jailer.TrustedReleaseInstallRequest{
			Slot: jailer.ReleaseSlot{Version: "1.16.1", Architecture: architecture},
		}, jailer.TrustedReleaseInstalled))
		pair.Firecracker.VMs = []*model.VMItem{{Name: "referencing-vm"}}
		require.NoError(t, baseRepo.ReplaceReleaseProjection(t.Context(), architecture, "1.16.1", pair, false))
		repo := &orderedBinaryProjectionRepo{Repository: baseRepo}
		root := &fakeTrustedReleaseClient{}
		root.remove = func(
			_ context.Context,
			request jailer.TrustedReleaseRemoveRequest,
		) (jailer.TrustedReleaseRemoveResult, error) {
			requests = append(requests, request)
			return jailer.TrustedReleaseRemoveResult{}, wantErr
		}
		op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

		result := op.BinaryRemove(
			t.Context(),
			inputs.BinaryRemoveInput{Versions: []string{"1.16.1"}},
			force,
		)

		require.Len(t, result.Items, 1)
		assert.Same(t, wantErr, result.Items[0].Exception)
		assert.Zero(t, repo.writes)
		if force {
			assert.Empty(t, result.Items[0].Warnings)
		} else {
			assert.Len(t, result.Items[0].Warnings, 1)
		}
	}
	require.Len(t, requests, 2)
	assert.Equal(t, requests[0], requests[1])
	assert.Equal(t, jailer.ReleaseSlot{Version: "1.16.1", Architecture: architecture}, requests[0].Slot)
}

func TestBinaryRemoveProjectionFailurePreservesKnownRootOutcome(t *testing.T) {
	projectionErr := errors.New("projection unavailable")
	architecture := system.RuntimeArch()
	baseRepo := testutil.NewBinaryRepo()
	pair := binaryPairFromTrustedRelease(trustedReleaseResult(jailer.TrustedReleaseInstallRequest{
		Slot: jailer.ReleaseSlot{Version: "1.16.1", Architecture: architecture},
	}, jailer.TrustedReleaseInstalled))
	pair.Firecracker.VMs = []*model.VMItem{{Name: "referencing-vm"}}
	require.NoError(t, baseRepo.ReplaceReleaseProjection(t.Context(), architecture, "1.16.1", pair, false))
	repo := &orderedBinaryProjectionRepo{Repository: baseRepo, removeErr: projectionErr}
	root := &fakeTrustedReleaseClient{}
	root.remove = func(
		_ context.Context,
		_ jailer.TrustedReleaseRemoveRequest,
	) (jailer.TrustedReleaseRemoveResult, error) {
		return jailer.TrustedReleaseRemoveResult{Removed: true}, nil
	}
	op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

	result := op.BinaryRemove(
		t.Context(),
		inputs.BinaryRemoveInput{Versions: []string{"1.16.1"}},
		false,
	)

	require.Len(t, result.Items, 1)
	var domainErr *errs.DomainError
	require.True(t, errors.As(result.Items[0].Exception, &domainErr))
	assert.Equal(t, true, domainErr.Details["root_outcome"])
	assert.Equal(t, true, domainErr.Details["state_repair_required"])
	assert.Len(t, result.Items[0].Warnings, 1)
}

func TestBinaryDisplayReadsDoNotVerifyRootOwnedProjectionPaths(t *testing.T) {
	architecture := system.RuntimeArch()
	tests := map[string]func(*testing.T, *Operation) *model.BinaryItem{
		"list": func(t *testing.T, op *Operation) *model.BinaryItem {
			items, _, err := op.BinaryList(t.Context(), false, nil, nil)
			require.NoError(t, err)
			require.Len(t, items, 1)
			return items[0]
		},
		"ensure default": func(t *testing.T, op *Operation) *model.BinaryItem {
			item, err := op.BinaryEnsureDefault(t.Context())
			require.NoError(t, err)
			return item
		},
	}

	for name, invoke := range tests {
		t.Run(name, func(t *testing.T) {
			baseRepo := testutil.NewBinaryRepo()
			projected := &model.BinaryItem{
				ID:           strings.Repeat("d", 64),
				Type:         "firecracker",
				Architecture: architecture,
				Version:      "1.16.1",
				FullVersion:  "v1.16.1",
				Path:         filepath.Join(t.TempDir(), "missing", "firecracker"),
				IsDefault:    true,
				IsPresent:    true,
				CreatedAt:    "2026-01-01T00:00:00Z",
				UpdatedAt:    "2026-01-01T00:00:00Z",
			}
			require.NoError(t, baseRepo.Upsert(t.Context(), projected))
			repo := &orderedBinaryProjectionRepo{Repository: baseRepo}
			op := &Operation{
				Repos:    Repos{Binary: repo},
				Services: Services{Binary: binary.NewService(repo, architecture)},
			}

			got := invoke(t, op)
			require.NotNil(t, got)
			assert.True(t, got.IsPresent)
			assert.Zero(t, repo.presenceWrites)
		})
	}
}

func TestBinaryPrunePropagatesDefaultLookupFailureBeforeRootRemoval(t *testing.T) {
	wantErr := errors.New("default projection unavailable")
	repo := &orderedBinaryProjectionRepo{Repository: testutil.NewBinaryRepo(), defaultErr: wantErr}
	removeCalls := 0
	root := &fakeTrustedReleaseClient{}
	root.remove = func(
		_ context.Context,
		_ jailer.TrustedReleaseRemoveRequest,
	) (jailer.TrustedReleaseRemoveResult, error) {
		removeCalls++
		return jailer.TrustedReleaseRemoveResult{}, nil
	}
	op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

	removed, err := op.BinaryPrune(t.Context(), false, false)
	assert.Nil(t, removed)
	assert.Same(t, wantErr, err)
	assert.Zero(t, removeCalls)
}

func TestBinaryPruneStopsOnExactRootErrorAfterReconciledVersions(t *testing.T) {
	architecture := system.RuntimeArch()
	baseRepo := testutil.NewBinaryRepo()
	for index, releaseVersion := range []string{"1.15.1", "1.16.1", "1.17.1"} {
		pair := binaryPairFromTrustedRelease(trustedReleaseResult(jailer.TrustedReleaseInstallRequest{
			Slot: jailer.ReleaseSlot{Version: releaseVersion, Architecture: architecture},
		}, jailer.TrustedReleaseInstalled))
		createdAt := fmt.Sprintf("2026-01-01T00:00:0%dZ", index)
		pair.Firecracker.CreatedAt, pair.Jailer.CreatedAt = createdAt, createdAt
		require.NoError(t, baseRepo.ReplaceReleaseProjection(t.Context(), architecture, releaseVersion, pair, false))
	}
	repo := &orderedBinaryProjectionRepo{Repository: baseRepo}
	wantErr := errs.New(errs.CodeBinaryRemoveFailed, "root removal denied")
	removeCalls := 0
	root := &fakeTrustedReleaseClient{}
	root.remove = func(
		_ context.Context,
		_ jailer.TrustedReleaseRemoveRequest,
	) (jailer.TrustedReleaseRemoveResult, error) {
		removeCalls++
		if removeCalls == 2 {
			return jailer.TrustedReleaseRemoveResult{}, wantErr
		}
		return jailer.TrustedReleaseRemoveResult{Removed: true}, nil
	}
	op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

	removed, err := op.BinaryPrune(t.Context(), false, false)
	assert.Equal(t, []string{"1.15.1"}, removed)
	require.ErrorIs(t, err, wantErr)
	var failure *results.MutationBatchError
	require.ErrorAs(t, err, &failure)
	require.Len(t, failure.Outcomes, 2)
	assert.Equal(t, "1.16.1", failure.Outcomes[1].ID)
	assert.Equal(t, 2, removeCalls)
}

func TestBinaryPruneRetainsConfirmedAbsenceOnProjectionFailure(t *testing.T) {
	architecture := system.RuntimeArch()
	const releaseVersion = "1.16.1"
	baseRepo := testutil.NewBinaryRepo()
	pair := binaryPairFromTrustedRelease(trustedReleaseResult(jailer.TrustedReleaseInstallRequest{
		Slot: jailer.ReleaseSlot{Version: releaseVersion, Architecture: architecture},
	}, jailer.TrustedReleaseInstalled))
	require.NoError(t, baseRepo.ReplaceReleaseProjection(t.Context(), architecture, releaseVersion, pair, false))
	projectionErr := errors.New("projection unavailable")
	repo := &orderedBinaryProjectionRepo{Repository: baseRepo, removeErr: projectionErr}
	root := &fakeTrustedReleaseClient{
		remove: func(context.Context, jailer.TrustedReleaseRemoveRequest) (jailer.TrustedReleaseRemoveResult, error) {
			return jailer.TrustedReleaseRemoveResult{Removed: false}, nil
		},
	}
	op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

	removed, err := op.BinaryPrune(t.Context(), false, false)
	require.ErrorIs(t, err, projectionErr)
	assert.Empty(t, removed)
	var batch *results.MutationBatchError
	require.ErrorAs(t, err, &batch)
	require.Len(t, batch.Outcomes, 1)
	outcome := batch.Outcomes[0]
	assert.Equal(t, releaseVersion, outcome.ID)
	assert.Equal(t, results.MutationAbsent, outcome.Effect)
	var domain *errs.DomainError
	require.ErrorAs(t, outcome.Err, &domain)
	assert.Equal(t, errs.CodeDatabaseError, domain.Code)
	assert.Equal(t, map[string]any{"root_outcome": false, "state_repair_required": true}, domain.Details)
}

func TestBinaryPruneRemovesEachReleaseSlotOnce(t *testing.T) {
	architecture := system.RuntimeArch()
	baseRepo := testutil.NewBinaryRepo()
	pair := binaryPairFromTrustedRelease(trustedReleaseResult(jailer.TrustedReleaseInstallRequest{
		Slot: jailer.ReleaseSlot{Version: "1.16.1", Architecture: architecture},
	}, jailer.TrustedReleaseInstalled))
	require.NoError(t, baseRepo.ReplaceReleaseProjection(t.Context(), architecture, "1.16.1", pair, false))
	repo := &orderedBinaryProjectionRepo{Repository: baseRepo, rootCalled: true}
	removeCalls := 0
	root := &fakeTrustedReleaseClient{}
	root.remove = func(
		_ context.Context,
		_ jailer.TrustedReleaseRemoveRequest,
	) (jailer.TrustedReleaseRemoveResult, error) {
		removeCalls++
		return jailer.TrustedReleaseRemoveResult{Removed: true}, nil
	}
	op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}

	removed, err := op.BinaryPrune(t.Context(), false, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.16.1"}, removed)
	assert.Equal(t, 1, removeCalls)
}

func TestBinaryPruneSkipsRetainedAndAbsentSlotsAndContinues(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("preview=%t", dryRun), func(t *testing.T) {
			architecture := system.RuntimeArch()
			repo := testutil.NewBinaryRepo()
			manifest := make(map[string]jailer.TrustedReleaseManifestProjection)
			for index, version := range []string{"1.15.1", "1.16.1", "1.17.1", "1.18.1"} {
				claim := trustedReleaseResult(jailer.TrustedReleaseInstallRequest{
					Slot: jailer.ReleaseSlot{Version: version, Architecture: architecture},
				}, jailer.TrustedReleaseInstalled)
				pair := binaryPairFromTrustedRelease(claim)
				createdAt := fmt.Sprintf("2026-01-01T00:00:0%dZ", index)
				pair.Firecracker.CreatedAt, pair.Jailer.CreatedAt = createdAt, createdAt
				require.NoError(
					t,
					repo.ReplaceReleaseProjection(t.Context(), architecture, version, pair, version == "1.18.1"),
				)
				if version != "1.16.1" {
					manifest[version] = jailer.TrustedReleaseManifestProjection{
						ArchiveSHA256: claim.ArchiveSHA256, Firecracker: claim.Firecracker, Jailer: claim.Jailer,
					}
				}
			}
			root := &fakeTrustedReleaseClient{}
			root.observe = func(_ context.Context, req jailer.TrustedReleaseObserveRequest) (jailer.TrustedReleaseObserveResult, error) {
				var observations []jailer.TrustedReleaseObservation
				for _, slot := range req.Slots {
					entry := jailer.TrustedReleaseObservation{Slot: slot, State: "absent"}
					if present, ok := manifest[slot.Version]; ok {
						entry.State, entry.Manifest = "present", &present
						if req.RemovalEligibility {
							entry.Removal = jailer.TrustedReleaseRemovable
							if slot.Version == "1.15.1" {
								entry.Removal = jailer.TrustedReleaseRetained
							}
						}
					}
					observations = append(observations, entry)
				}
				return jailer.TrustedReleaseObserveResult{Releases: observations}, nil
			}
			root.remove = func(_ context.Context, req jailer.TrustedReleaseRemoveRequest) (jailer.TrustedReleaseRemoveResult, error) {
				version := req.Slot.Version
				if version == "1.15.1" {
					return jailer.TrustedReleaseRemoveResult{}, errs.New(errs.CodeVMStateInvalid,
						"release is referenced by privileged VM authority", errs.WithClass(errs.ClassConflict),
						errs.WithDetails(map[string]any{"release_in_use": true}))
				}
				_, present := manifest[version]
				delete(manifest, version)
				return jailer.TrustedReleaseRemoveResult{Removed: present}, nil
			}
			op := &Operation{Repos: Repos{Binary: repo}, trustedReleaseClient: root}
			removed, err := op.BinaryPrune(t.Context(), dryRun, true)
			require.NoError(t, err)
			testutil.AssertDiff(t, []string{"1.17.1"}, removed)
			assert.Contains(t, manifest, "1.15.1")
			assert.Contains(t, manifest, "1.18.1")
			assert.NotContains(t, manifest, "1.16.1")
			if dryRun {
				assert.Contains(t, manifest, "1.17.1")
				return
			}
			assert.NotContains(t, manifest, "1.17.1")
			item, err := repo.GetByTypeAndVersion(t.Context(), "firecracker", architecture, "1.16.1")
			require.NoError(t, err)
			assert.Nil(t, item, "confirmed absence should reconcile the stale projection without counting as a removal")
		})
	}
}

func trustedReleaseResult(
	request jailer.TrustedReleaseInstallRequest,
	outcome jailer.TrustedReleaseInstallOutcome,
) jailer.TrustedReleaseInstallResult {
	return jailer.TrustedReleaseInstallResult{
		Outcome:       outcome,
		Slot:          request.Slot,
		ArchiveSHA256: strings.Repeat("a", 64),
		Firecracker: jailer.TrustedReleaseExecutableResult{
			SHA256: strings.Repeat("b", 64), SizeBytes: 1 << 20,
		},
		Jailer: jailer.TrustedReleaseExecutableResult{
			SHA256: strings.Repeat("c", 64), SizeBytes: 1 << 20,
		},
	}
}

func TestBinarySetDefaultPublishesExactSelectionInItsScope(t *testing.T) {
	ctx := t.Context()
	repo := binary.NewRepository(testutil.NewInMemoryDB(t))
	arch := system.RuntimeArch()
	otherArch := "aarch64"
	if arch == otherArch {
		otherArch = "x86_64"
	}
	previous := model.BinaryItem{
		ID:           "previous",
		Type:         "firecracker",
		Architecture: arch,
		Version:      "1.0",
		IsPresent:    true,
	}
	next := model.BinaryItem{ID: "selected", Type: "firecracker", Architecture: arch, Version: "1.1", IsPresent: true}
	other := model.BinaryItem{
		ID: "other-arch", Type: next.Type, Architecture: otherArch, Version: next.Version, IsPresent: true,
	}
	jailerBinary := model.BinaryItem{
		ID: "jailer", Type: "jailer", Architecture: arch, Version: next.Version, IsPresent: true,
	}
	for _, item := range []*model.BinaryItem{&previous, &next, &other, &jailerBinary} {
		require.NoError(t, repo.Upsert(ctx, item))
	}
	for _, item := range []model.BinaryItem{previous, other, jailerBinary} {
		require.NoError(t, repo.SetDefault(ctx, item.Type, item.Architecture, item.ID))
	}

	require.NoError(t, repo.UpdateManyIsPresent(ctx, []string{next.ID}, false))
	for _, unavailable := range []model.BinaryItem{next, other, jailerBinary} {
		var domainErr *errs.DomainError
		err := repo.SetDefault(ctx, previous.Type, previous.Architecture, unavailable.ID)
		require.ErrorAs(t, err, &domainErr)
		assert.Equal(t, errs.CodeBinaryNotFound, domainErr.Code)
		stored, err := repo.GetDefault(ctx, previous.Type, previous.Architecture)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, previous.ID, stored.ID)
	}
	require.NoError(t, repo.UpdateManyIsPresent(ctx, []string{next.ID}, true))

	op := &Operation{Repos: Repos{Binary: repo}, AuditLog: &logging.AuditLog{}}
	input := inputs.BinaryInput{Identifiers: []string{next.Type + ":" + next.Version}}
	for range 2 {
		item, err := op.BinarySetDefault(ctx, input)
		require.NoError(t, err)
		require.NotNil(t, item)
		assert.Equal(t, next.ID, item.ID)
		assert.True(t, item.IsDefault)
	}
	for _, item := range []model.BinaryItem{next, other, jailerBinary} {
		stored, err := repo.GetDefault(ctx, item.Type, item.Architecture)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, item.ID, stored.ID)
	}
}
