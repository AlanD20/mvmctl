package api

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/binary"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/service/jailer"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
)

func TestBinaryRemoveDelayedReplyKeepsIdenticalReinstallation(t *testing.T) {
	t.Setenv(assetMirrorEnvironment, "")
	ctx := t.Context()
	slot := jailer.ReleaseSlot{Version: "1.16.1", Architecture: system.RuntimeArch()}
	installed := trustedReleaseResult(jailer.TrustedReleaseInstallRequest{Slot: slot}, jailer.TrustedReleaseInstalled)
	first := newReleaseProjectionTestOperation(t)
	second := newReleaseProjectionTestOperation(t)
	seed := binaryPairFromTrustedRelease(installed)
	require.NoError(t, first.Repos.Binary.ReplaceReleaseProjection(ctx, slot.Architecture, slot.Version, seed, true))
	state := &fakeTrustedReleaseClient{current: &installed}
	root := &fakeTrustedReleaseClient{observe: state.Observe}
	second.trustedReleaseClient = root
	first.trustedReleaseClient = root

	root.install = func(context.Context, jailer.TrustedReleaseInstallRequest, io.ReadCloser, uint64) (
		jailer.TrustedReleaseInstallResult, error,
	) {
		state.current = &installed
		return installed, nil
	}
	root.remove = func(context.Context, jailer.TrustedReleaseRemoveRequest) (jailer.TrustedReleaseRemoveResult, error) {
		state.current = nil
		// The root removal has committed. This reinstall and its projection finish before its caller sees the reply.
		items, err := second.BinaryPull(ctx, inputs.BinaryPullInput{Version: slot.Version}, nil)
		require.NoError(t, err)
		require.Len(t, items, 2)
		assert.Equal(t, seed.Firecracker.ID, items[0].ID)
		return jailer.TrustedReleaseRemoveResult{Removed: true}, nil
	}

	result := first.BinaryRemove(ctx, inputs.BinaryRemoveInput{Versions: []string{slot.Version}}, true)
	require.Len(t, result.Items, 1)
	assert.Equal(t, "binary.remove_superseded", result.Items[0].Code)
	got, err := first.Repos.Binary.GetDefault(ctx, "firecracker", slot.Architecture)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, seed.Firecracker.ID, got.ID)
}

func TestBinaryPullDelayedReplyDoesNotResurrectRemovedRelease(t *testing.T) {
	t.Setenv(assetMirrorEnvironment, "")
	ctx := t.Context()
	slot := jailer.ReleaseSlot{Version: "1.16.1", Architecture: system.RuntimeArch()}
	installed := trustedReleaseResult(jailer.TrustedReleaseInstallRequest{Slot: slot}, jailer.TrustedReleaseInstalled)
	first := newReleaseProjectionTestOperation(t)
	second := newReleaseProjectionTestOperation(t)
	state := &fakeTrustedReleaseClient{}
	root := &fakeTrustedReleaseClient{observe: state.Observe}
	first.trustedReleaseClient = root
	second.trustedReleaseClient = root
	root.remove = func(context.Context, jailer.TrustedReleaseRemoveRequest) (jailer.TrustedReleaseRemoveResult, error) {
		state.current = nil
		return jailer.TrustedReleaseRemoveResult{Removed: true}, nil
	}
	root.install = func(context.Context, jailer.TrustedReleaseInstallRequest, io.ReadCloser, uint64) (
		jailer.TrustedReleaseInstallResult, error,
	) {
		state.current = &installed
		result := second.BinaryRemove(ctx, inputs.BinaryRemoveInput{Versions: []string{slot.Version}}, true)
		require.False(t, result.HasErrors())
		return installed, nil
	}

	_, err := first.BinaryPull(ctx, inputs.BinaryPullInput{Version: slot.Version}, nil)
	require.ErrorContains(t, err, "release slot changed after the root install completed")
	items, err := first.Repos.Binary.ListAll(ctx, slot.Architecture)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestBinaryListReconcilesReleaseRemovedAndReinstalledByAnotherCache(t *testing.T) {
	ctx := t.Context()
	slot := jailer.ReleaseSlot{Version: "1.16.1", Architecture: system.RuntimeArch()}
	installed := trustedReleaseResult(jailer.TrustedReleaseInstallRequest{Slot: slot}, jailer.TrustedReleaseInstalled)
	first := newReleaseProjectionTestOperation(t)
	second := newReleaseProjectionTestOperation(t)
	state := &fakeTrustedReleaseClient{current: &installed}
	root := &fakeTrustedReleaseClient{observe: state.Observe}
	first.trustedReleaseClient = root
	second.trustedReleaseClient = root
	for _, cache := range []*Operation{first, second} {
		require.NoError(t, cache.Repos.Binary.ReplaceReleaseProjection(
			ctx, slot.Architecture, slot.Version, binaryPairFromTrustedRelease(installed), true,
		))
	}
	root.remove = func(context.Context, jailer.TrustedReleaseRemoveRequest) (jailer.TrustedReleaseRemoveResult, error) {
		state.current = nil
		return jailer.TrustedReleaseRemoveResult{Removed: true}, nil
	}
	result := first.BinaryRemove(ctx, inputs.BinaryRemoveInput{Versions: []string{slot.Version}}, true)
	require.False(t, result.HasErrors())
	secondItems, _, err := second.BinaryList(ctx, false, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, secondItems)
	unavailable, err := second.Repos.Binary.ListAll(ctx, slot.Architecture)
	require.NoError(t, err)
	assertProjectionPresence(t, unavailable, false)
	defaultFC, err := second.Repos.Binary.GetDefault(ctx, "firecracker", slot.Architecture)
	require.NoError(t, err)
	assert.Nil(t, defaultFC)

	state.current = &installed
	secondItems, _, err = second.BinaryList(ctx, false, nil, nil)
	require.NoError(t, err)
	assertProjectionPresence(t, secondItems, true)
	defaultFC, err = second.Repos.Binary.GetDefault(ctx, "firecracker", slot.Architecture)
	require.NoError(t, err)
	require.NotNil(t, defaultFC)
	assert.True(t, defaultFC.IsDefault)

	root.observe = func(context.Context, jailer.TrustedReleaseObserveRequest) (jailer.TrustedReleaseObserveResult, error) {
		return jailer.TrustedReleaseObserveResult{}, errors.New("root release inventory unavailable")
	}
	_, _, err = second.BinaryList(ctx, false, nil, nil)
	require.ErrorContains(t, err, "root release inventory unavailable")
	unchanged, err := second.Repos.Binary.ListAll(ctx, slot.Architecture)
	require.NoError(t, err)
	assertProjectionPresence(t, unchanged, true)
}

func assertProjectionPresence(t *testing.T, items []*model.BinaryItem, present bool) {
	t.Helper()
	require.Len(t, items, 2)
	for _, item := range items {
		assert.Equal(t, present, item.IsPresent, item.Type)
	}
}

func newReleaseProjectionTestOperation(t *testing.T) *Operation {
	t.Helper()
	repo := binary.NewRepository(testutil.NewInMemoryDB(t))
	return &Operation{
		Repos:    Repos{Binary: repo},
		Services: Services{Binary: binary.NewService(repo, system.RuntimeArch())},
	}
}
