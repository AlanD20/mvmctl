package jailer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
