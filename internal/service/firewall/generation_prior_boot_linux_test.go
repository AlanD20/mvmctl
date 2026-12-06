package firewall

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
)

func TestPriorBootRebindPreservesLargestAdmittedDormantPolicyJournal(t *testing.T) {
	ctx := t.Context()
	store := openTestGenerationRecordStore(t, prepareGenerationRecordTestRoot(t))
	t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
	empty, err := compileGeneration(generationIntent{})
	require.NoError(t, err)
	binding := testGenerationRecordBinding()
	active := secondaryDurableIntent()
	active.Endpoints, active.Reservations, active.FloatingIPs = nil, nil, nil
	compiled, err := active.compile()
	require.NoError(t, err)
	previous := applyingRecordForCompiled(t, empty, compiled)
	recordEvidence, err := store.create(ctx, previous)
	require.NoError(t, err)

	journal := intentJournal{
		SchemaVersion: intentJournalSchema, BootID: binding.bootID,
		HostNamespace: NamespaceIdentity{Device: binding.namespace.device, Inode: binding.namespace.inode},
		Target:        active,
	}
	policy := LabelTrafficPolicy{
		OwnerUID: 1000, Protocol: TCP, Incarnation: "11111111-1111-4111-8111-111111111111",
		Source:      VMPolicyEndpoint{Labels: make(model.VMLabelSelector)},
		Destination: VMPolicyEndpoint{Labels: make(model.VMLabelSelector)},
	}
	for i := range 32 {
		policy.Source.Labels[fmt.Sprintf("source-%02d", i)] = strings.Repeat("x", 63)
		policy.Destination.Labels[fmt.Sprintf("destination-%02d", i)] = strings.Repeat("y", 63)
	}
	for i := range 2 {
		journal.Target.LabelTrafficPolicies = append(
			journal.Target.LabelTrafficPolicies,
			dormantJournalPolicy(t, policy, i),
		)
	}
	two, err := json.Marshal(journal)
	require.NoError(t, err)
	journal.Target.LabelTrafficPolicies = journal.Target.LabelTrafficPolicies[:1]
	one, err := json.Marshal(journal)
	require.NoError(t, err)
	stride := len(two) - len(one)
	policyCount := 1 + (maxIntentRecordBytes-len(one))/stride
	for i := 1; i < policyCount; i++ {
		journal.Target.LabelTrafficPolicies = append(
			journal.Target.LabelTrafficPolicies,
			dormantJournalPolicy(t, policy, i),
		)
	}
	oldRaw, oldEvidence, err := store.writeIntent(ctx, nil, generationRecordFileEvidence{}, journal)
	require.NoError(t, err)
	assert.Greater(t, len(oldRaw), maxIntentRecordBytes-stride)

	over := journal
	over.Target.LabelTrafficPolicies = append(
		over.Target.LabelTrafficPolicies,
		dormantJournalPolicy(t, policy, policyCount),
	)
	_, _, err = store.writeIntent(ctx, oldRaw, oldEvidence, over)
	require.ErrorContains(t, err, "encode bounded firewall intent journal")
	_, raw, reopenedEvidence, found, err := store.readIntent(ctx)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, oldEvidence, reopenedEvidence)
	assert.Equal(t, oldRaw, raw)

	next := binding
	next.bootID = "22345678-1234-4abc-8def-1234567890ab"
	kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{
		{empty: true},                // Before interrupting between the intent rename and authority rename.
		{empty: true}, {empty: true}, // Resume under the same new boot.
		{empty: true}, {empty: true}, // Rebind on one more boot without any intervening mutation.
	}}
	plan, err := inspectPriorBootRetirement(ctx, kernel, store, next, previous)
	require.NoError(t, err)
	compactRaw, _, err := store.writeIntent(ctx, plan.raw, plan.evidence, plan.reset)
	require.NoError(t, err)
	assert.Less(t, len(compactRaw), len(oldRaw)+maxGenerationRecordBytes)
	current, recordEvidence, err := retirePriorBootGeneration(ctx, kernel, store, next, previous, recordEvidence)
	require.NoError(t, err)
	assert.Equal(t, next, current.binding)
	assert.Equal(t, generationRecordIdentityFromCompiled(empty), current.committed)

	next.bootID = "32345678-1234-4abc-8def-1234567890ab"
	current, _, err = retirePriorBootGeneration(ctx, kernel, store, next, current, recordEvidence)
	require.NoError(t, err)
	assert.Equal(t, next, current.binding)
	assert.Equal(t, generationRecordIdentityFromCompiled(empty), current.committed)
	assert.Equal(t, []string{"observe", "observe", "observe", "observe", "observe"}, kernel.events)

	recovered, _, _, found, err := store.readIntent(ctx)
	require.NoError(t, err)
	require.True(t, found)
	assert.Empty(t, recovered.Target.ActiveNetworks)
	assert.Equal(t, active.Networks, recovered.Target.Networks)
	assert.Equal(t, journal.Target.LabelTrafficPolicies, recovered.Target.LabelTrafficPolicies)
}

func dormantJournalPolicy(t *testing.T, template LabelTrafficPolicy, index int) LabelTrafficPolicy {
	t.Helper()
	port := uint16(10000 + index)
	template.Ports = PortInterval{First: port, Last: port}
	var err error
	template.ID, err = template.identity()
	require.NoError(t, err)
	return template
}
