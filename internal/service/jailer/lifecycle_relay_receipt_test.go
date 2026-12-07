package jailer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/instancerecord"
)

func TestStartupRelayRecoveryRequiresExactDurableIdentity(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		alter func(*instanceActiveRelay) *instanceActiveRelay
	}{
		"exact original": {},
		"missing startup receipt": {alter: func(_ *instanceActiveRelay) *instanceActiveRelay {
			return nil
		}},
		"different mount namespace": {alter: func(relay *instanceActiveRelay) *instanceActiveRelay {
			relay.mountNamespace.inode++
			return relay
		}},
		"different executable bytes": {alter: func(relay *instanceActiveRelay) *instanceActiveRelay {
			relay.executable.sha256 = testReleaseHash
			return relay
		}},
	} {
		t.Run(name, func(t *testing.T) {
			active, fake := newActiveRecoveryIdentityFixture(t, true)
			relay := active.active.relay
			record, err := beginInstanceCleanup(testInstanceCaller(), active)
			require.NoError(t, err)
			record.active = nil
			record.launch.startupRelay = &relay
			if tc.alter != nil {
				record.launch.startupRelay = tc.alter(&relay)
			}
			raw, err := encodeInstanceRecord(record)
			require.NoError(t, err)
			historical, err := instancerecord.DecodeCleaning(raw, record.ownerUID, record.vmID)
			require.NoError(t, err)
			decoded, err := decodeInstanceRecord(raw)
			require.NoError(t, err)
			if tc.alter != nil {
				require.Error(t, verifyLifecycleRelayIdentity(t.Context(), fake.deps(), decoded))
				return
			}
			require.NotNil(t, historical.Launch.StartupRelay)
			require.Equal(t, relay.executable.sha256, historical.Launch.StartupRelay.Executable.SHA256)
			require.NoError(t, verifyLifecycleRelayIdentity(t.Context(), fake.deps(), decoded))
		})
	}
}
