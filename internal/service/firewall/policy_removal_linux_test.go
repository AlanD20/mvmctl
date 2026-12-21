package firewall

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

func TestPolicyRemovalSelectionUsesOnlyCurrentOwnerAndIncarnation(t *testing.T) {
	const owner = uint32(1000)
	const incarnation = "99999999-9999-4999-8999-999999999999"
	selectedID := "abcd" + strings.Repeat("0", 60)
	otherID := "abcd" + strings.Repeat("f", 60)
	selected := ExecPolicyIntent{ID: selectedID, OwnerUID: owner, Incarnation: incarnation}
	other := ExecPolicyIntent{ID: otherID, OwnerUID: owner + 1, Incarnation: incarnation}
	pinned := PolicyRemovalRequest{PolicyID: "abcd", MatchID: selectedID, Incarnation: incarnation}

	index, err := selectPolicyRemoval([]ExecPolicyIntent{other, selected}, owner, pinned)
	require.NoError(t, err)
	require.Equal(t, 1, index)

	other.OwnerUID = owner
	_, err = selectPolicyRemoval([]ExecPolicyIntent{other, selected}, owner, pinned)
	require.Error(t, err)
	require.Equal(t, errs.CodePolicyAmbiguous, errs.AsDomainError(err).Code)
	_, err = selectPolicyRemoval([]ExecPolicyIntent{other}, owner, pinned)
	require.Error(t, err)
	require.Equal(t, errs.CodePolicyAlreadyExists, errs.AsDomainError(err).Code)
	selected.Incarnation = "88888888-8888-4888-8888-888888888888"
	_, err = selectPolicyRemoval([]ExecPolicyIntent{selected}, owner, pinned)
	require.Error(t, err)
	require.Equal(t, errs.CodePolicyAlreadyExists, errs.AsDomainError(err).Code)
}

func TestDormantLabelPolicyRemovalReplayRetainsExactPredecessor(t *testing.T) {
	ctx := t.Context()
	store := openTestGenerationRecordStore(t, prepareGenerationRecordTestRoot(t))
	t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
	policy := LabelTrafficPolicy{
		OwnerUID:    1000,
		Source:      VMPolicyEndpoint{Labels: model.VMLabelSelector{"role": "worker"}},
		Destination: VMPolicyEndpoint{Labels: model.VMLabelSelector{"role": "controller"}},
		Protocol:    TCP, Ports: PortInterval{First: 1, Last: 1},
		Incarnation: "99999999-9999-4999-8999-999999999999",
	}
	var err error
	policy.ID, err = policy.identity()
	require.NoError(t, err)
	before := Intent{LabelTrafficPolicies: []LabelTrafficPolicy{policy}}
	compiled, err := before.compile()
	require.NoError(t, err)
	record := committedRecordForCompiled(t, compiled)
	_, err = store.create(ctx, record)
	require.NoError(t, err)
	journal := initialIntentJournal(record.binding)
	journal.Before, journal.Target = before, before
	_, _, err = store.writeIntent(ctx, nil, generationRecordFileEvidence{}, journal)
	require.NoError(t, err)

	request := PolicyRemovalRequest{PolicyID: policy.ID}
	for range 2 {
		kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{
			kernelObservationFromCompiled(compiled),
		}}
		global := &fakeFirewallGlobalAuthority{}
		lease := &persistentGenerationLease{state: &persistentGenerationLeaseState{
			global: global, lock: &global.lock, store: store, active: true,
		}}
		mutation, err := admitLogicalPolicyMutation(ctx, store, kernel, lease, record.binding)
		require.NoError(t, err)
		selection, err := applySelectedPolicyRemoval(ctx, mutation, policy.OwnerUID, request, 0,
			labelTrafficRemovalPolicies, withoutLabelTrafficPolicy)
		require.NoError(t, err)
		require.Equal(t, PolicyRemovalResult{PolicyID: policy.ID, Incarnation: policy.Incarnation}, selection)
		require.Equal(t, []string{"observe"}, kernel.events)
		committed, err := readCommittedLabelIntent(ctx, store)
		require.NoError(t, err)
		require.Empty(t, committed.LabelTrafficPolicies)
	}
}
