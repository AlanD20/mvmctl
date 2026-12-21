package firewall

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

func TestPristineForgetVMLabelsLeavesGenerationAndIntentAbsent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := prepareGenerationRecordTestRoot(t)
	store := openTestGenerationRecordStore(t, root)
	t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
	kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{{empty: true}}}
	lease := &persistentGenerationLease{state: &persistentGenerationLeaseState{store: store, active: true}}
	const owner = 1000

	mutation, err := admitLogicalPolicyMutation(ctx, store, kernel, lease, testGenerationRecordBinding())
	require.NoError(t, err)
	require.NoError(t, mutation.recoverExecPolicyIndex(ctx, owner))
	require.NoError(t, mutation.forgetVMLabels(ctx, owner, strings.Repeat("a", 32)))

	_, _, recordFound, err := store.read(ctx)
	require.NoError(t, err)
	assert.False(t, recordFound)
	_, _, _, intentFound, err := store.readIntent(ctx)
	require.NoError(t, err)
	assert.False(t, intentFound)
	assert.Equal(t, []string{"observe"}, kernel.events)
}

func TestInterruptedFirewallBootstrapRecoversOnCurrentOrLaterBoot(t *testing.T) {
	t.Parallel()
	for name, nextBoot := range map[string]bool{"same boot": false, "later boot": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := prepareGenerationRecordTestRoot(t)
			store, setSyncFailure := openGenerationStoreWithDirectorySyncFailure(t, root)
			binding := testGenerationRecordBinding()
			kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{{empty: true}}}
			setSyncFailure(true)

			_, _, err := initializeEmptyGeneration(ctx, kernel, store, binding)
			require.ErrorIs(t, err, unix.EIO)
			require.NoError(t, store.Release(ctx))

			store = openTestGenerationRecordStore(t, root)
			t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
			pending, _, found, err := store.read(ctx)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, generationRecordBootstrapping, pending.lifecycle)
			_, raw, _, found, err := store.readIntent(ctx)
			require.NoError(t, err)
			assert.False(t, found)
			empty, err := compileGeneration(generationIntent{})
			require.NoError(t, err)
			current := binding
			if nextBoot {
				current.bootID = "22345678-1234-4abc-8def-1234567890ab"
			}
			require.NoError(t, admitHostResetIntent(ctx, nil, pending, intentJournal{}, raw, empty, current))
			kernel = &fakeKernelGenerationApplication{observations: []kernelObservation{{empty: true}, {empty: true}}}
			lease := &persistentGenerationLease{state: &persistentGenerationLeaseState{store: store, active: true}}
			_, err = admitLogicalPolicyMutation(ctx, store, kernel, lease, current)
			require.NoError(t, err)

			got, _, found, err := store.read(ctx)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, generationRecordCommitted, got.lifecycle)
			assert.Equal(t, current, got.binding)
			assert.Equal(t, generationRecordIdentityFromCompiled(empty), got.committed)
			journal, _, _, found, err := store.readIntent(ctx)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, current.bootID, journal.BootID)
			assert.True(t, hostResetIntentEmpty(journal.Target))
			assert.NotContains(t, kernel.events, "apply")
		})
	}
}

func TestFirewallBootstrapRefusesMissingHistoricalOrConflictingIntent(t *testing.T) {
	t.Parallel()
	for name, bootstrap := range map[string]bool{"unmarked missing journal": false, "marked dormant labels": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := openTestGenerationRecordStore(t, prepareGenerationRecordTestRoot(t))
			t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
			binding := testGenerationRecordBinding()
			empty, err := compileGeneration(generationIntent{})
			require.NoError(t, err)
			record := mustCommittedGenerationRecord(t, binding, generationRecordIdentityFromCompiled(empty))
			if bootstrap {
				record.lifecycle = generationRecordBootstrapping
				journal := initialIntentJournal(binding)
				journal.Target.VMLabels = vmLabelRecords{
					strings.Repeat("a", 32): {OwnerUID: 1000, Revision: 1, Labels: model.VMLabels{}},
				}
				_, _, err := store.writeIntent(ctx, nil, generationRecordFileEvidence{}, journal)
				require.NoError(t, err)
			}
			proof, err := store.create(ctx, record)
			require.NoError(t, err)
			kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{{empty: true}}}
			lease := &persistentGenerationLease{state: &persistentGenerationLeaseState{store: store, active: true}}

			_, err = admitLogicalPolicyMutation(ctx, store, kernel, lease, binding)
			require.Error(t, err)
			binding.bootID = "22345678-1234-4abc-8def-1234567890ab"
			_, err = inspectPriorBootRetirement(ctx, kernel, store, binding, record)
			require.Error(t, err)
			_, err = readCommittedLabelIntent(ctx, store)
			require.Error(t, err)
			got, after, found, err := store.read(ctx)
			require.NoError(t, err)
			require.True(t, found)
			assert.True(t, generationRecordsEqual(record, got))
			assert.Equal(t, proof, after)
			assert.NotContains(t, kernel.events, "apply")
		})
	}
}

func openGenerationStoreWithDirectorySyncFailure(
	t *testing.T, root string,
) (*generationRecordStore, func(bool)) {
	t.Helper()
	deps := realGenerationRecordStoreDeps()
	fsync := deps.fsync
	directory := -1
	failed := false
	deps.fsync = func(ctx context.Context, fd int) error {
		if failed && fd == directory {
			return unix.EIO
		}
		return fsync(ctx, fd)
	}
	store, err := openGenerationRecordStore(t.Context(), deps, testGenerationRecordStorePolicy(root))
	require.NoError(t, err)
	directory = store.state.directory
	t.Cleanup(func() { require.NoError(t, store.Release(t.Context())) })
	return store, func(fail bool) { failed = fail }
}

func TestReopenedApplyingFirewallRecordMustSealBeforeKernelMutation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := prepareGenerationRecordTestRoot(t)
	store, setSyncFailure := openGenerationStoreWithDirectorySyncFailure(t, root)
	before, target := testGenerationApplicationPair(t)
	committed := committedRecordForCompiled(t, before)
	applying := applyingRecordForCompiled(t, before, target)
	priorEvidence, err := store.create(ctx, committed)
	require.NoError(t, err)
	setSyncFailure(true)
	_, err = store.replace(ctx, committed, priorEvidence, applying)
	require.ErrorIs(t, err, unix.EIO)
	require.NoError(t, store.Release(ctx))

	store, setSyncFailure = openGenerationStoreWithDirectorySyncFailure(t, root)
	pending, evidence, found, err := store.read(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, generationRecordsEqual(applying, pending))
	global := &fakeFirewallGlobalAuthority{}
	lease := &persistentGenerationLease{state: &persistentGenerationLeaseState{
		global: global, lock: &global.lock, store: store, record: pending, evidence: evidence, active: true,
	}}
	kernel := &fakeKernelGenerationApplication{observations: []kernelObservation{
		kernelObservationFromCompiled(before), kernelObservationFromCompiled(target),
	}, results: []kernelApplicationResult{{commitAttempted: true}}}
	setSyncFailure(true)

	err = lease.applyCompiledGeneration(ctx, kernel, before, target)
	require.ErrorIs(t, err, unix.EIO)
	assert.Empty(t, kernel.events)
	got, after, found, err := store.read(ctx)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, generationRecordsEqual(applying, got))
	assert.Equal(t, evidence, after)

	setSyncFailure(false)
	require.NoError(t, lease.applyCompiledGeneration(ctx, kernel, before, target))
	assert.Equal(t, []string{"observe", "apply", "observe"}, kernel.events)
	got, _, found, err = store.read(ctx)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, generationRecordCommitted, got.lifecycle)
	assert.Equal(t, generationRecordIdentityFromCompiled(target), got.committed)
}
