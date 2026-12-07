package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sourcePinObservationHook struct {
	pinnedProcess
	beforeObserve func()
}

func (pin sourcePinObservationHook) Alive(ctx context.Context) error {
	pin.beforeObserve()
	return pin.pinnedProcess.Alive(ctx)
}

func (pin sourcePinObservationHook) Exited(ctx context.Context) (bool, error) {
	pin.beforeObserve()
	return pin.pinnedProcess.Exited(ctx)
}

func TestSourceClaimDistinguishesRetiredAndUnresolvedBindings(t *testing.T) {
	observationErr := errors.New("root pin observation unavailable")
	tests := map[string]struct {
		peerParent int
		retire     bool
		exited     bool
		wantErr    string
	}{
		"unresolved authority refuses claim": {peerParent: 100, wantErr: observationErr.Error()},
		"unknown peer with retired binding":  {peerParent: 1, retire: true, wantErr: "not a descendant"},
		"retired during observation":         {peerParent: 100, retire: true},
		"pidfd confirms exit":                {peerParent: 100, exited: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			account := sourceAccount{UID: 1001, GID: 1002}
			liveRoot := processIdentity{PID: 100, ParentPID: 1, StartTime: 10}
			effects := &fakeSourceProcessEffects{
				credentials: peerCredentials{PID: 300, UID: account.UID, GID: account.GID},
				identities: map[int][]processIdentity{
					300: {{PID: 300, ParentPID: tc.peerParent, StartTime: 30}},
					100: {liveRoot},
				},
			}
			live := testPublishedBinding("00112233445566778899aabbccddeeff", account, liveRoot, &fakePinnedProcess{})
			otherRoot := processIdentity{PID: 200, ParentPID: 1, StartTime: 20}
			otherPin := &fakePinnedProcess{exited: tc.exited}
			if !tc.exited && !tc.retire {
				otherPin.aliveErr = observationErr
			}
			other := testPublishedBinding("ffeeddccbbaa99887766554433221100", account, otherRoot, otherPin)
			agent := testSourceAgent(effects, live, other)
			t.Cleanup(agent.closeAllSourceSessions)
			if tc.retire {
				other.rootPin = sourcePinObservationHook{
					pinnedProcess: otherPin,
					beforeObserve: func() {
						// Interleave cleanup after the claim has captured its binding snapshot.
						require.NoError(t, agent.cleanupSourceBinding(other))
					},
				}
			}

			claimed, err := agent.claimSourceForPeer(t.Context(), &discardConn{})
			if tc.wantErr != "" {
				assert.Nil(t, claimed)
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Same(t, live, claimed)
		})
	}
}
