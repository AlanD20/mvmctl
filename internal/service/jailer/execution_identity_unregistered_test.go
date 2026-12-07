package jailer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/pkg/errs"
)

func TestVMRemoveRetiresConfirmedExecutionAccountWithoutInstance(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("unregistered VM account retirement requires root authority")
	}
	ctx := t.Context()
	authority, root := newTestInstanceAuthority(t)
	authority.cgroupDeps = newManagedVMCgroupTestFixture(t).deps()
	caller := testInstanceCaller()
	// Allocation succeeds, then the first instance publication never takes place.
	locked, err := authority.lockOwnedInstanceMode(ctx, caller, testVMID, true, nil)
	require.NoError(t, err)
	execution, err := locked.vmLock.prepareExecutionIdentity(ctx, caller, testVMID)
	require.NoError(t, err)
	require.NoError(t, execution.Release(ctx))
	require.NoError(t, locked.Release(ctx))

	path := filepath.Join(root, "var/lib/mvmctl/execution-identities", testVMID+".json")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	var ready executionIdentityRecord
	require.NoError(t, json.Unmarshal(before, &ready))
	require.Equal(t, executionIdentityReady, ready.Phase)
	accountPath := filepath.Join(root, "fixture-accounts", ready.Name+".json")
	accountBefore, err := os.ReadFile(accountPath)
	require.NoError(t, err)

	server := &VMLifecycleServer{instances: authority}
	request := VMRemoveRequest{VMID: testVMID, Force: true}
	// A fixed runtime artifact blocks retirement even when there is no canonical instance.
	residual := filepath.Join(root, "var/lib/mvmctl/jailer/firecracker", testVMID)
	require.NoError(t, os.MkdirAll(residual, 0700))
	_, err = server.Remove(ctx, caller.uid, caller.gid, request)
	require.Error(t, err)
	survivingAccount, err := os.ReadFile(accountPath)
	require.NoError(t, err)
	require.Equal(t, accountBefore, survivingAccount)
	survivingReservation, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, survivingReservation)
	require.NoError(t, os.Remove(residual))

	want := VMCleanupResult{VMID: testVMID, Cleaned: true}
	got, err := server.Remove(ctx, caller.uid, caller.gid, request)
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, err = os.Stat(accountPath)
	require.True(t, errors.Is(err, os.ErrNotExist))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var retired executionIdentityRecord
	require.NoError(t, json.Unmarshal(raw, &retired))
	ready.Phase = executionIdentityRetired
	require.Equal(t, ready, retired)

	got, err = server.Remove(ctx, caller.uid, caller.gid, request)
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, err = authority.lockOwnedInstance(ctx, caller, testVMID)
	require.Error(t, err, "allocation retirement must not synthesize a VM instance")
}

func TestVMRemoveLeavesAmbiguousUnregisteredExecutionAccountUntouched(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("unregistered VM account retirement requires root authority")
	}
	ctx := t.Context()
	authority, root := newTestInstanceAuthority(t)
	createAccount := authority.deps.accounts.create
	ambiguous := errors.New("account tool was interrupted after creating the account")
	authority.deps.accounts.create = func(
		ctx context.Context, record executionIdentityRecord, caller instanceCaller,
	) (vmExecutionIdentity, error) {
		identity, err := createAccount(ctx, record, caller)
		return identity, errors.Join(err, ambiguous)
	}
	caller := testInstanceCaller()
	locked, err := authority.lockOwnedInstanceMode(ctx, caller, testVMID, true, nil)
	require.NoError(t, err)
	execution, err := locked.vmLock.prepareExecutionIdentity(ctx, caller, testVMID)
	require.ErrorIs(t, err, ambiguous)
	require.Nil(t, execution)
	require.NoError(t, locked.Release(ctx))

	path := filepath.Join(root, "var/lib/mvmctl/execution-identities", testVMID+".json")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	var pending executionIdentityRecord
	require.NoError(t, json.Unmarshal(before, &pending))
	require.Equal(t, executionIdentityPending, pending.Phase)
	require.Nil(t, pending.UID)
	require.Nil(t, pending.GID)
	accountPath := filepath.Join(root, "fixture-accounts", pending.Name+".json")
	accountBefore, err := os.ReadFile(accountPath)
	require.NoError(t, err)

	server := &VMLifecycleServer{instances: authority}
	_, err = server.Remove(ctx, caller.uid, caller.gid, VMRemoveRequest{VMID: testVMID})
	domain := errs.AsDomainError(err)
	require.NotNil(t, domain)
	require.Equal(t, errs.CodeVMStateInvalid, domain.Code)
	accountAfter, err := os.ReadFile(accountPath)
	require.NoError(t, err)
	require.Equal(t, accountBefore, accountAfter)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
