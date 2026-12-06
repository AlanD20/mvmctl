package jailer

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/pkg/errs"
)

func TestVMRemoveRequiresDurableIntentBeforeShutdown(t *testing.T) {
	t.Parallel()

	authority, root := newTestInstanceAuthority(t)
	record := testActiveInstanceRecord(false)
	writeTestAuthorityRecord(t, root, record)
	caller := testInstanceCaller()
	server := &VMLifecycleServer{instances: authority}
	request := VMRemoveRequest{VMID: record.vmID}

	syncErr := errors.New("instance journal directory sync interrupted")
	realFsync := authority.deps.fsync
	fileSynced := false
	authority.deps.fsync = func(ctx context.Context, fd int) error {
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return err
		}
		if stat.Mode&unix.S_IFMT == unix.S_IFREG {
			fileSynced = true
		} else if fileSynced {
			return syncErr
		}
		return realFsync(ctx, fd)
	}
	for _, attempt := range []string{"initial", "retry"} {
		t.Run(attempt, func(t *testing.T) {
			fileSynced = false
			_, err := server.Remove(t.Context(), caller.uid, caller.gid, request)
			require.ErrorIs(t, err, syncErr)
			domainErr := errs.AsDomainError(err)
			require.NotNil(t, domainErr)
			assert.Equal(t, true, domainErr.Details["durability_uncertain"])

			locked, err := authority.lockOwnedInstance(t.Context(), caller, request.VMID)
			require.NoError(t, err, "retirement must release its lock when durability is uncertain")
			defer func() { require.NoError(t, locked.Release(t.Context())) }()
			want := cloneInstanceRecord(record)
			want.lifecycle = instanceLifecycleCleaning
			want.retirement = instanceRetirementPending
			want.cleanupGeneration = record.launchGeneration
			assertInstanceRecordEqual(t, want, locked.record)
		})
	}
}

func TestVMRemoveFencesCleanedGenerationAndRetriesCompletedRetirement(t *testing.T) {
	t.Parallel()

	authority, root := newTestInstanceAuthority(t)
	caller := testInstanceCaller()
	record, err := beginInstanceCleanup(caller, testActiveInstanceRecord(false))
	require.NoError(t, err)
	record.retirement = instanceRetirementPending
	record, err = completeInstanceCleanup(record)
	require.NoError(t, err)
	writeTestAuthorityRecord(t, root, record)

	denyRelaunch := func(t *testing.T) {
		t.Helper()
		lease, err := registerTestLaunch(t, t.Context(), authority, caller, testLaunchIntent(false))
		require.Error(t, err)
		assert.Nil(t, lease)
		domainErr := errs.AsDomainError(err)
		require.NotNil(t, domainErr)
		assert.Equal(t, errs.CodeVMStateInvalid, domainErr.Code)
		assert.Contains(t, domainErr.Message, "pending removal or retired")
	}
	denyRelaunch(t)

	record, err = completeInstanceRetirement(record)
	require.NoError(t, err)
	writeTestAuthorityRecord(t, root, record)
	server := &VMLifecycleServer{instances: authority}
	request := VMRemoveRequest{VMID: record.vmID, Force: true}
	got, err := server.Remove(t.Context(), caller.uid, caller.gid, request)
	require.NoError(t, err, "completed removal can retry without topology authority")
	assert.Equal(t, VMCleanupResult{VMID: record.vmID, Cleaned: true}, got)
	denyRelaunch(t)
}

func TestVMRemoveWireRequiresExplicitForce(t *testing.T) {
	t.Parallel()

	var frame bytes.Buffer
	ctx := t.Context()
	require.NoError(t, privilegedwire.EncodeRequest(ctx, &frame, VMRemoveAction, VMCleanupRequest{VMID: testVMID}, 0))
	_, err := privilegedwire.DecodeRequest[VMRemoveRequest](ctx, &frame, VMRemoveAction, 0)
	require.ErrorContains(t, err, "VM remove force is required")

	for _, force := range []bool{false, true} {
		want := VMRemoveRequest{VMID: testVMID, Force: force, InactiveOnly: force}
		frame.Reset()
		require.NoError(t, privilegedwire.EncodeRequest(ctx, &frame, VMRemoveAction, want, 0))
		got, err := privilegedwire.DecodeRequest[VMRemoveRequest](ctx, &frame, VMRemoveAction, 0)
		require.NoError(t, err)
		assert.Equal(t, want, got.Body)
	}
}

func TestVMPruneDoesNotRetireGenerationThatStartedAfterSelection(t *testing.T) {
	t.Parallel()
	authority, root := newTestInstanceAuthority(t)
	caller := testInstanceCaller()
	record := testLaunchingInstanceRecord()
	var err error
	record.launch.hostBootID, err = realProcessIdentityVerifierDeps().readBootID(t.Context())
	require.NoError(t, err)
	writeTestAuthorityRecord(t, root, record)
	server := &VMLifecycleServer{instances: authority}

	result, err := server.Remove(t.Context(), caller.uid, caller.gid,
		VMRemoveRequest{VMID: record.vmID, Force: true, InactiveOnly: true})
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMPruneActive, errs.AsDomainError(err).Code)
	assert.False(t, result.Cleaned)
	locked, err := authority.lockOwnedInstance(t.Context(), caller, record.vmID)
	require.NoError(t, err)
	defer func() { require.NoError(t, locked.Release(t.Context())) }()
	assertInstanceRecordEqual(t, record, locked.record)
}
