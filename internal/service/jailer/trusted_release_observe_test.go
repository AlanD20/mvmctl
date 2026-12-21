package jailer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestTrustedReleaseObserveSeparatesPresentAbsentAndCorrupt(t *testing.T) {
	t.Parallel()
	fixture := newTrustedReleaseRemovalFixture(t)
	server := &TrustedReleaseServer{authority: fixture.authority}
	slot := ReleaseSlot{Architecture: fixture.store.slot.architecture, Version: fixture.store.slot.version}
	request := TrustedReleaseObserveRequest{
		Slots: []ReleaseSlot{slot, {Architecture: slot.Architecture, Version: "1.16.0"}},
	}
	result, err := server.Observe(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, result.Validate(request))
	require.Len(t, result.Releases, 2)
	identity, err := fixture.manifest.releaseIdentity()
	require.NoError(t, err)
	require.NotNil(t, result.Releases[0].Manifest)
	assert.Equal(t, identity.firecrackerSHA256, result.Releases[0].Manifest.Firecracker.SHA256)
	assert.Equal(t, identity.jailerSHA256, result.Releases[0].Manifest.Jailer.SHA256)
	assert.Equal(t, "absent", result.Releases[1].State)
	assert.Nil(t, result.Releases[1].Manifest)

	require.NoError(t, os.Remove(filepath.Join(fixture.store.slotPath, trustedReleaseManifestLeaf)))
	result, err = server.Observe(t.Context(), request)
	require.Error(t, err)
	assert.Empty(t, result.Releases)
}

func TestTrustedReleasePruneRechecksReferencesAcquiredAfterPreview(t *testing.T) {
	t.Parallel()
	fixture := newTrustedReleaseRemovalFixture(t)
	server := &TrustedReleaseServer{authority: fixture.authority}
	slot := ReleaseSlot{Architecture: fixture.store.slot.architecture, Version: fixture.store.slot.version}
	request := TrustedReleaseObserveRequest{Slots: []ReleaseSlot{slot}, RemovalEligibility: true}

	// Preview must leave both the install and the as-yet unused instance store alone.
	fixture.authority.storeDeps.fsync = func(context.Context, int) error {
		t.Error("release eligibility preview attempted a directory sync")
		return nil
	}
	result, err := server.Observe(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, result.Validate(request))
	require.Len(t, result.Releases, 1)
	assert.Equal(t, TrustedReleaseRemovable, result.Releases[0].Removal)
	assert.NoDirExists(t, filepath.Join(fixture.instanceRoot, "var/lib/mvmctl/instances"))
	assert.FileExists(t, filepath.Join(fixture.store.slotPath, trustedReleaseManifestLeaf))

	record := testLaunchingInstanceRecord()
	record.launch.release, err = fixture.manifest.releaseIdentity()
	require.NoError(t, err)
	writeTestAuthorityRecord(t, fixture.instanceRoot, record)
	result, err = server.Observe(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, result.Releases, 1)
	assert.Equal(t, TrustedReleaseRetained, result.Releases[0].Removal)
	fixture.authority.storeDeps.fsync = fixture.store.deps.fsync
	removed, err := fixture.authority.removeInstalled(t.Context(), slot.private())
	require.Error(t, err)
	assert.True(t, TrustedReleaseIsInUse(err))
	assert.False(t, removed)
	assert.FileExists(t, filepath.Join(fixture.store.slotPath, trustedReleaseManifestLeaf))
}

func TestTrustedReleasePrunePreviewDoesNotCreateMissingAuthority(t *testing.T) {
	t.Parallel()
	fixture := newTrustedReleaseRemovalFixture(t)
	tree := &missingReleaseObservationAuthority{}
	fixture.authority.instances.authorityTree = tree
	server := &TrustedReleaseServer{authority: fixture.authority}
	present := ReleaseSlot{Architecture: fixture.store.slot.architecture, Version: fixture.store.slot.version}
	absent := ReleaseSlot{Architecture: present.Architecture, Version: "1.16.0"}

	request := TrustedReleaseObserveRequest{Slots: []ReleaseSlot{absent}, RemovalEligibility: true}
	result, err := server.Observe(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, result.Validate(request))
	require.Len(t, result.Releases, 1)
	assert.Equal(t, "absent", result.Releases[0].State)

	request.Slots[0] = present
	result, err = server.Observe(t.Context(), request)
	require.ErrorIs(t, err, unix.ENOENT)
	assert.Empty(t, result.Releases)
	assert.FileExists(t, filepath.Join(fixture.store.slotPath, trustedReleaseManifestLeaf))
	assert.NoDirExists(t, filepath.Join(fixture.instanceRoot, "var/lib/mvmctl/instances"))
	assert.Zero(t, tree.createAttempts)
	assert.Equal(t, 2, tree.existingAttempts)
}

type missingReleaseObservationAuthority struct {
	createAttempts, existingAttempts int
}

func (tree *missingReleaseObservationAuthority) openJailer(context.Context) (instanceJailerAuthority, error) {
	tree.createAttempts++
	return nil, unix.ENOENT
}

func (tree *missingReleaseObservationAuthority) openExistingJailer(context.Context) (instanceJailerAuthority, error) {
	tree.existingAttempts++
	return nil, unix.ENOENT
}
