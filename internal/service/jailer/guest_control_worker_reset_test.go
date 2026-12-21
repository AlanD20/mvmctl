package jailer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGuestControlWorkerResetRefusesUnfinishedAuthorityAndAcceptsRetirement(t *testing.T) {
	store := guestControlWorkerStoreFixture(t)
	record := guestControlWorkerTestRecord()
	guard := &HostResetGuard{state: &hostResetGuardState{roots: &instanceAuthorityRoots{
		deps: store.directories.deps, policy: store.directories.policy, retained: store.retained,
	}}}
	ownerDir := filepath.Join(store.directories.policy.rootPath, "var/lib/mvmctl/guest-control/1000")
	legacy := filepath.Join(ownerDir, ".mvm-instance-"+strings.Repeat("b", 32)+".tmp")
	scoped := filepath.Join(ownerDir, record.VMID+".mvm-instance-"+strings.Repeat("c", 32)+".tmp")
	require.NoError(t, os.WriteFile(legacy, []byte(`{"schema":`), 0600))
	require.NoError(t, os.WriteFile(scoped, nil, 0600))
	require.NoError(t, guard.requireRetiredGuestControlWorkers(t.Context()), "staged first writes carry no authority")
	require.NoError(t, store.persist(t.Context(), record))
	require.Error(t, guard.requireRetiredGuestControlWorkers(t.Context()))
	record.Revision++
	record.Phase = "stopping"
	require.NoError(t, store.persist(t.Context(), record))
	require.Error(t, guard.requireRetiredGuestControlWorkers(t.Context()))
	record.Revision++
	record.Phase = "stopped"
	require.NoError(t, store.persist(t.Context(), record))
	require.NoError(t, guard.requireRetiredGuestControlWorkers(t.Context()))
	require.FileExists(t, legacy, "the reset guard is read-only")
	require.FileExists(t, scoped, "the reset guard is read-only")
	unknown := filepath.Join(ownerDir, filepath.Base(scoped)+".unexpected")
	require.NoError(t, os.WriteFile(unknown, nil, 0600))
	require.Error(t, guard.requireRetiredGuestControlWorkers(t.Context()))
	require.NoError(t, os.Remove(unknown))
	require.NoError(t, os.Remove(scoped))
	require.NoError(t, os.Mkdir(scoped, 0700))
	require.Error(t, guard.requireRetiredGuestControlWorkers(t.Context()))
}

func TestGuestControlWorkerResetAdmitsOnlyRetiredAliasAckHistory(t *testing.T) {
	store := guestControlWorkerStoreFixture(t)
	record := guestControlWorkerTestRecord()
	require.NoError(t, store.persist(t.Context(), record))
	receipt := GuestControlAliasAcknowledgement{
		Schema:           1,
		Principal:        record.principal(),
		WorkerGeneration: record.Generation,
		SessionID:        "11111111-1111-4111-8111-111111111111",
		SnapshotID:       "22222222-2222-4222-8222-222222222222",
		Digest:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	require.NoError(t, store.writeAliasAcknowledgement(t.Context(), receipt))
	guard := &HostResetGuard{
		state: &hostResetGuardState{
			roots: &instanceAuthorityRoots{
				deps:     store.directories.deps,
				policy:   store.directories.policy,
				retained: store.retained,
			},
		},
	}
	require.Error(t, guard.requireRetiredGuestControlWorkers(t.Context()))
	record.Revision++
	record.Phase = "stopping"
	require.NoError(t, store.persist(t.Context(), record))
	record.Revision++
	record.Phase = "stopped"
	require.NoError(t, store.persist(t.Context(), record))
	require.NoError(t, guard.requireRetiredGuestControlWorkers(t.Context()))
}
