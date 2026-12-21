package jailer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

func TestVolumeDetachInterruptedACLObservationAndRecovery(t *testing.T) {
	// Rationale: Revoke may crash on either side of its ACL write while the detach journal remains transitional.
	for _, applied := range []bool{false, true} {
		name := "old ACL"
		if applied {
			name = "next ACL"
		}
		t.Run(name, func(t *testing.T) {
			f := preparePendingVolumeRevoke(t)
			if applied {
				require.NoError(t, setProtectedACL(t.Context(), f.lease.fd, f.lease.record.NextReferences))
			}
			before := f.persisted(t)
			assert.NoError(t, admitVolumeDetachBacking(t.Context(), f.lease, f.transaction, f.instance, true))
			f.comparePersisted(t, before)
			assert.NoError(t, recoverVolumeDetachBacking(t.Context(), f.lease, f.transaction, f.instance, true))
			var got protectedBackingRecord
			require.NoError(t, readProtectedRecord(t.Context(), f.lease.metadataFD, "record.json", &got))
			want := before.Record
			want.Phase, want.References, want.NextReferences = "ready", before.Record.NextReferences, nil
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("exact revoke recovery (-want +got):\n%s", diff)
			}
			assert.NoError(t, verifyProtectedACL(t.Context(), f.lease.fd, want.References))
			assert.NoError(t, f.transaction.proveTargetAbsent(t.Context()))
			completed := f.persisted(t)
			assert.NoError(t, f.lease.Revoke(t.Context(), f.instance.vmID, f.instance.active.userIDs.effective))
			f.comparePersisted(t, completed)
		})
	}
}

func TestVolumeDetachPendingACLRefusalPreservesEvidence(t *testing.T) {
	// Rationale: A detaching receipt must never authorize another grant/revoke or a still-retained drive/target.
	for name, mutate := range map[string]func(*testing.T, *pendingVolumeRevokeFixture){
		"foreign revoke": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			f.lease.record.NextReferences = f.lease.record.References[:1]
		},
		"other grant changed": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			f.lease.record.NextReferences[0].Writable = false
		},
		"execution changed": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			f.instance.active.userIDs.effective++
		},
		"access changed": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			f.transaction.record.Volume.ReadOnly = true
		},
		"drive retained": func(t *testing.T, f *pendingVolumeRevokeFixture) { f.driveAbsent = false },
		"target retained": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			require.NoError(t, os.WriteFile(filepath.Join(f.targets, f.transaction.record.basename()), nil, 0600))
		},
		"unrelated ACL": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			require.NoError(t, setProtectedACL(t.Context(), f.lease.fd, nil))
		},
		"growth intent": func(t *testing.T, f *pendingVolumeRevokeFixture) { f.lease.record.GrowBytes = 8192 },
		"cancelled": func(t *testing.T, f *pendingVolumeRevokeFixture) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			f.ctx = ctx
		},
	} {
		t.Run(name, func(t *testing.T) {
			for boundary, operation := range map[string]func(
				context.Context, *protectedBackingLease, *volumeHotplugTransaction, instanceRecord, bool,
			) error{
				"read-only admission": admitVolumeDetachBacking,
				"typed recovery":      recoverVolumeDetachBacking,
			} {
				t.Run(boundary, func(t *testing.T) {
					f := preparePendingVolumeRevoke(t)
					mutate(t, f)
					require.NoError(
						t,
						writeProtectedRecord(t.Context(), f.lease.metadataFD, "record.json", f.lease.record),
					)
					before := f.persisted(t)
					defer f.comparePersisted(t, before)
					assert.Error(t, operation(f.ctx, f.lease, f.transaction, f.instance, f.driveAbsent))
				})
			}
		})
	}
}

func TestVolumeDetachACLWriteCompletedButRecordPublicationFailedCanRetry(t *testing.T) {
	// Rationale: A failed completion write leaves old durable intent with the new ACL, not permanent retry rejection.
	f := preparePendingVolumeRevoke(t)
	before := f.persisted(t)
	metadata := f.lease.metadataFD
	require.NoError(t, admitVolumeDetachBacking(t.Context(), f.lease, f.transaction, f.instance, true))
	fault := errors.New("injected ACL completion publication failure")
	deps := realProtectedBackingACLDeps()
	deps.writeRecord = func(context.Context, int, string, protectedBackingRecord) error { return fault }
	require.ErrorIs(t, f.lease.finishACLWithDeps(t.Context(), deps), fault)
	assert.Equal(t, "acl", f.lease.record.Phase)
	got, err := os.ReadFile(filepath.Join(f.metadata, "record.json"))
	require.NoError(t, err)
	if diff := cmp.Diff(before.Bytes, got); diff != "" {
		t.Errorf("failed completion changed durable intent (-want +got):\n%s", diff)
	}
	assert.NoError(t, verifyProtectedACL(t.Context(), f.lease.fd, before.Record.NextReferences))
	require.NoError(t, readProtectedRecord(t.Context(), metadata, "record.json", &f.lease.record))
	assert.NoError(t, admitVolumeDetachBacking(t.Context(), f.lease, f.transaction, f.instance, true))
	assert.NoError(t, recoverVolumeDetachBacking(t.Context(), f.lease, f.transaction, f.instance, true))
	var completed protectedBackingRecord
	require.NoError(t, readProtectedRecord(t.Context(), metadata, "record.json", &completed))
	want := before.Record
	want.Phase, want.References, want.NextReferences = "ready", before.Record.NextReferences, nil
	if diff := cmp.Diff(want, completed); diff != "" {
		t.Errorf("retry changed exact revoke intent (-want +got):\n%s", diff)
	}
}

func TestProtectedBackingACLReplaySealsBeforeChangingInode(t *testing.T) {
	// Rationale: An interrupted rename may expose the intent without making it durable.
	grant := []protectedBackingReference{{VMID: strings.Repeat("a", 32), ExecutionUID: 20000}}
	for _, tc := range []struct {
		name      string
		old, next []protectedBackingReference
	}{
		{name: "grant", next: grant},
		{name: "revoke", old: grant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := os.CreateTemp(t.TempDir(), "disk")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, disk.Close()) })
			fd := int(disk.Fd())
			require.NoError(t, disk.Truncate(4096))
			identity, err := protectedIdentity(fd)
			require.NoError(t, err)
			require.NoError(t, setProtectedACL(t.Context(), fd, tc.old))
			intent := protectedBackingRecord{
				Kind: protectedBackingKernel, Phase: "acl", Backing: identity,
				References: tc.old, NextReferences: tc.next,
			}
			lease := &protectedBackingLease{fd: fd, record: intent}
			fault := errors.New("injected ACL intent sync failure")
			deps := realProtectedBackingACLDeps()
			deps.sealRecord = func(context.Context, int) error { return fault }
			deps.writeRecord = func(context.Context, int, string, protectedBackingRecord) error {
				t.Fatal("ACL completion published without a durable intent")
				return nil
			}
			require.ErrorIs(t, lease.finishACLWithDeps(t.Context(), deps), fault)
			assert.NoError(t, verifyProtectedACL(t.Context(), fd, tc.old))
			if diff := cmp.Diff(intent, lease.record); diff != "" {
				t.Errorf("failed sync changed ACL intent (-want +got):\n%s", diff)
			}
		})
	}
}

func TestVolumeDetachACLRecoveryRefusesChangedBacking(t *testing.T) {
	// Rationale: Exact pending intent does not authorize effects on a substituted inode.
	f := preparePendingVolumeRevoke(t)
	f.lease.record.Backing.Inode++
	require.NoError(t, writeProtectedRecord(t.Context(), f.lease.metadataFD, "record.json", f.lease.record))
	before := f.persisted(t)
	defer f.comparePersisted(t, before)
	assert.Error(t, recoverVolumeDetachBacking(t.Context(), f.lease, f.transaction, f.instance, true))
}

type pendingVolumeRevokeFixture struct {
	lease       *protectedBackingLease
	transaction *volumeHotplugTransaction
	instance    instanceRecord
	metadata    string
	targets     string
	driveAbsent bool
	ctx         context.Context
}

func preparePendingVolumeRevoke(t *testing.T) *pendingVolumeRevokeFixture {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("protected backing authority requires root in the disposable runner")
	}
	root := t.TempDir()
	metadata, targets := filepath.Join(root, "metadata"), filepath.Join(root, "volumes")
	require.NoError(t, os.Mkdir(metadata, 0700))
	require.NoError(t, os.Mkdir(targets, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "disk"), make([]byte, 4096), 0600))
	fd, err := unix.Open(filepath.Join(root, "disk"), unix.O_RDWR|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	metadataFD, err := unix.Open(metadata, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	targetFD, err := unix.Open(targets, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	lock, err := acquireProtectedLock(t.Context(), metadataFD)
	require.NoError(t, err)
	identity, err := protectedIdentity(fd)
	require.NoError(t, err)
	vmID, volumeID := strings.Repeat("a", 32), strings.Repeat("b", 64)
	selected := protectedBackingReference{VMID: vmID, ExecutionUID: 20000, Writable: true}
	peer := protectedBackingReference{VMID: strings.Repeat("c", 32), ExecutionUID: 20001, Writable: true}
	lease := &protectedBackingLease{
		fd: fd, metadataFD: metadataFD, lockFD: lock, retained: []int{fd, metadataFD, targetFD, lock},
		record: protectedBackingRecord{
			Version: 1, Kind: protectedBackingVolume, ID: volumeID, Phase: "acl", Backing: identity,
			References: []protectedBackingReference{selected, peer}, NextReferences: []protectedBackingReference{peer},
		},
	}
	t.Cleanup(func() { require.NoError(t, lease.Release(context.Background())) })
	require.NoError(t, setProtectedACL(t.Context(), fd, lease.record.References))
	require.NoError(t, writeProtectedRecord(t.Context(), metadataFD, "record.json", lease.record))
	return &pendingVolumeRevokeFixture{
		lease: lease, metadata: metadata, targets: targets, driveAbsent: true, ctx: t.Context(),
		transaction: &volumeHotplugTransaction{directory: targetFD, record: volumeHotplugRecord{
			VMID:         vmID,
			GuestDriveID: volumeID,
			State:        "detaching",
			Volume:       VMLaunchVolume{ID: volumeID, ExpectedBytes: 4096},
		}},
		instance: instanceRecord{vmID: vmID, active: &instanceActiveIdentity{
			userIDs: processCredentialIdentity{effective: 20000},
		}},
	}
}

type pendingRevokePersistence struct {
	Record  protectedBackingRecord
	Bytes   []byte
	ACL     []byte
	Targets []string
}

func (f *pendingVolumeRevokeFixture) persisted(t *testing.T) pendingRevokePersistence {
	t.Helper()
	var result pendingRevokePersistence
	require.NoError(t, readProtectedRecord(t.Context(), f.lease.metadataFD, "record.json", &result.Record))
	var err error
	result.Bytes, err = os.ReadFile(filepath.Join(f.metadata, "record.json"))
	require.NoError(t, err)
	buffer := make([]byte, 4096)
	n, err := unix.Fgetxattr(f.lease.fd, protectedBackingACL, buffer)
	require.NoError(t, err)
	result.ACL = buffer[:n]
	entries, err := os.ReadDir(f.targets)
	require.NoError(t, err)
	for _, entry := range entries {
		result.Targets = append(result.Targets, entry.Name())
	}
	return result
}

func (f *pendingVolumeRevokeFixture) comparePersisted(t *testing.T, want pendingRevokePersistence) {
	t.Helper()
	if diff := cmp.Diff(want, f.persisted(t)); diff != "" {
		t.Errorf("admission changed pending evidence (-want +got):\n%s", diff)
	}
}

func TestProtectedVolumeGrantCompetingVMs(t *testing.T) {
	for name, policy := range map[string]vmVolumeResourceSpec{
		"writable exclusive":  {access: vmVolumeReadWrite},
		"read-only exclusive": {access: vmVolumeReadOnly},
		"read-only shared":    {access: vmVolumeReadOnly, shareable: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := preparePendingVolumeRevoke(t)
			lease := f.lease
			lease.record.Phase, lease.record.References, lease.record.NextReferences = "ready", nil, nil
			require.NoError(t, setProtectedACL(t.Context(), lease.fd, nil))
			require.NoError(t, writeProtectedRecord(t.Context(), lease.metadataFD, "record.json", lease.record))
			policy.id = vmVolumeResourceID(lease.record.ID)
			policy.expectedBytes, policy.cacheType = 4096, model.CacheTypeUnsafe
			ids := []string{strings.Repeat("a", 32), strings.Repeat("c", 32)}
			uids := []uint32{20000, 20001}
			results := make([]error, 2)
			start := make(chan struct{})
			var contenders sync.WaitGroup
			for i := range ids {
				contenders.Go(func() {
					<-start
					results[i] = lease.GrantVolume(t.Context(), ids[i], uids[i], policy)
				})
			}
			close(start)
			contenders.Wait()
			accepted := 0
			for i, err := range results {
				if err != nil {
					assert.ErrorContains(t, err, "already attached to another VM")
					continue
				}
				accepted++
				assert.NoError(t, lease.GrantVolume(t.Context(), ids[i], uids[i], policy), "exact retry")
			}
			expected := 1
			if policy.shareable {
				expected = 2
			}
			require.Equal(t, expected, accepted)
			record := f.persisted(t).Record
			assert.Len(t, record.References, expected)
			assert.NoError(t, verifyProtectedACL(t.Context(), lease.fd, record.References))
		})
	}
}
