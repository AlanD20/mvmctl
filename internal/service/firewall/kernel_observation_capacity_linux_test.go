package firewall

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFirewallAdmissionKeepsExactRuleBoundaryReadable(t *testing.T) {
	ctx := t.Context()
	before, policy := labelTrafficTestIntent(t)
	before.LabelTrafficPolicies = []LabelTrafficPolicy{policy}
	before.VMGrants = []VMTrafficGrant{{
		ID: "exact-worker-controller", SourceVMID: before.Endpoints[0].VMID, DestinationVMID: before.Endpoints[2].VMID,
		Protocol: TCP, Ports: PortInterval{First: 443, Last: 443},
	}}
	base, err := before.compile()
	require.NoError(t, err)
	require.NotEmpty(t, base.bridge.labelAddressSets)
	require.NotEmpty(t, base.inet.labelAddressSets)
	// Every additive HostService grants one inet input rule. Keep the existing label and exact
	// endpoint grants in both families, and fill the remaining observer rule budget.
	boundary := cloneIntent(before)
	for index := range maxKernelObservationRules - len(base.bridge.rules) - len(base.inet.rules) {
		boundary.HostServices = append(boundary.HostServices, HostServiceIntent{
			ID: fmt.Sprintf("service-%05d", index), SourceNetworkID: before.Networks[0].NetworkID,
			Protocol: TCP, Ports: PortInterval{First: uint16(index + 1), Last: uint16(index + 1)},
		})
	}
	compiled, err := boundary.compile()
	require.NoError(t, err)
	raw := kernelMessagesFromObservation(t, kernelDumpObservationFromCompiled(compiled))
	require.Len(t, raw.ruleReplies, maxKernelObservationRules)
	observed, err := decodeKernelObservation(raw)
	require.NoError(t, err)
	require.NoError(t, compareKernelObservation(observed, compiled))

	store := openTestGenerationRecordStore(t, prepareGenerationRecordTestRoot(t))
	t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
	binding := testGenerationRecordBinding()
	record := mustCommittedGenerationRecord(t, binding, generationRecordIdentityFromCompiled(compiled))
	recordEvidence, err := store.create(ctx, record)
	require.NoError(t, err)
	journal := intentJournal{
		SchemaVersion: intentJournalSchema, BootID: binding.bootID,
		HostNamespace: NamespaceIdentity{Device: binding.namespace.device, Inode: binding.namespace.inode},
		Before:        before, Target: boundary,
	}
	journalRaw, journalEvidence, err := store.writeIntent(ctx, nil, generationRecordFileEvidence{}, journal)
	require.NoError(t, err)

	state := &mutationLeaseState{
		persistent: &persistentGenerationLease{state: &persistentGenerationLeaseState{
			store: store, record: record, evidence: recordEvidence, active: true,
		}},
		store: store, intent: boundary, compiled: compiled, journalRaw: journalRaw, journalEvidence: journalEvidence,
	}
	over := cloneIntent(boundary)
	over.HostServices = append(over.HostServices, HostServiceIntent{
		ID: "service-extra", SourceNetworkID: before.Networks[0].NetworkID,
		Protocol: UDP, Ports: PortInterval{First: 53, Last: 53},
	})
	err = state.applyIntent(ctx, over)
	require.ErrorContains(t, err, "exact kernel readback rule count")
	assertGenerationAuthorityErrorMetadata(t, err)
	_, reopened, evidence, found, err := store.readIntent(ctx)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, journalEvidence, evidence)
	assert.Equal(t, journalRaw, reopened)
	current, evidence, found, err := store.read(ctx)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, recordEvidence, evidence)
	assert.True(t, generationRecordsEqual(record, current))
	assert.False(t, state.uncertain)
}
