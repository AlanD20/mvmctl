package firewall

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

func TestExactLabelTrafficRemovalAcknowledgesOnlyMatchingReconciledRemoval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		otherOwner bool
		otherID    bool
		otherEdit  bool
	}{
		{name: "owned exact removal"},
		{name: "foreign owner", otherOwner: true},
		{name: "different missing ID", otherID: true},
		{name: "removal accompanied by a label edit", otherEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := openTestGenerationRecordStore(t, prepareGenerationRecordTestRoot(t))
			t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
			before, policy := labelTrafficTestIntent(t)
			before.LabelTrafficPolicies = []LabelTrafficPolicy{policy}
			target := cloneIntent(before)
			target.LabelTrafficPolicies = nil
			if tc.otherEdit {
				endpoint := target.Endpoints[0]
				_, err := target.VMLabels.replace(endpoint.OwnerUID, endpoint.VMID, 1,
					model.VMLabels{"role": "worker", "zone": "east"})
				require.NoError(t, err)
			}
			priorGeneration, err := before.compile()
			require.NoError(t, err)
			targetGeneration, err := target.compile()
			require.NoError(t, err)
			record := applyingRecordForCompiled(t, priorGeneration, targetGeneration)
			_, err = store.create(ctx, record)
			require.NoError(t, err)
			journal := initialIntentJournal(record.binding)
			journal.Before, journal.Target = before, target
			_, _, err = store.writeIntent(ctx, nil, generationRecordFileEvidence{}, journal)
			require.NoError(t, err)
			_, err = readCommittedLabelIntent(ctx, store)
			require.Error(t, err, "read-only inventory must refuse an applying generation")

			// The previous run installed the exact target in the kernel and left the applying journal.
			observation := kernelObservationFromCompiled(targetGeneration)
			kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{observation, observation}}
			global := &fakeFirewallGlobalAuthority{}
			lease := &persistentGenerationLease{state: &persistentGenerationLeaseState{
				global: global, lock: &global.lock, store: store, active: true,
			}}
			mutation, err := admitLogicalPolicyMutation(ctx, store, kernel, lease, record.binding)
			require.NoError(t, err)
			owner, id := policy.OwnerUID, policy.ID
			if tc.otherOwner {
				owner++
			}
			if tc.otherID {
				id = strings.Repeat("f", 64)
			}
			_, err = applySelectedPolicyRemoval(ctx, mutation, owner, PolicyRemovalRequest{PolicyID: id}, 0,
				labelTrafficRemovalPolicies, withoutLabelTrafficPolicy)
			if tc.otherOwner || tc.otherID || tc.otherEdit {
				domain := errs.AsDomainError(err)
				require.NotNil(t, domain)
				assert.Equal(t, errs.CodePolicyNotFound, domain.Code)
				assert.Equal(t, []string{"observe"}, kernel.events)
			} else {
				require.NoError(t, err)
				assert.Equal(t, []string{"observe", "observe"}, kernel.events)
			}
			committed, err := readCommittedLabelIntent(ctx, store)
			require.NoError(t, err)
			assert.Empty(t, committed.LabelTrafficPolicies)
		})
	}
}
