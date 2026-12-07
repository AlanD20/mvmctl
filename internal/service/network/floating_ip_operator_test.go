package network

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/service/firewall"
	"mvmctl/pkg/errs"
)

func persistentFloatingIPOwner() floatingIPOwner {
	return floatingIPOwner{Origin: floatingIPOperatorOrigin, Lifetime: firewall.FloatingIPPersistent,
		BootID: "123e4567-e89b-42d3-a456-426614174000", VMID: strings.Repeat("a", 32), LaunchGeneration: 7, ExecutionUID: 2000}
}

func TestPersistentFloatingIPJournalReadbackAndRecoveryNeverRenew(t *testing.T) {
	fixture, store := floatingIPStoreFixture(t)
	records := floatingIPAssociationRecords()
	for i := range records {
		if records[i].TargetOwner != (floatingIPOwner{}) {
			records[i].TargetOwner = persistentFloatingIPOwner()
		}
		if records[i].Owner != (floatingIPOwner{}) {
			records[i].Owner = persistentFloatingIPOwner()
		}
		var previous *floatingIPRecord
		if i > 0 {
			previous = &records[i-1]
		}
		require.NoError(t, store.persist(t.Context(), records[i], previous))
	}
	reopened, err := openFloatingIPStore(t.Context(), fixture.uid, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.release(context.Background())) })
	owned := records[4]
	got, _, _, found, err := reopened.read(t.Context(), owned.ID)
	require.NoError(t, err)
	require.True(t, found)
	if diff := cmp.Diff(owned, got); diff != "" {
		t.Fatalf("persistent journal (-want +got):\n%s", diff)
	}
	renewing := owned
	renewing.Revision++
	renewing.Phase = floatingIPRenewing
	renewing.Operation = floatingIPRenew
	renewing.Owner = floatingIPOwner{}
	renewing.BeforeOwner = owned.Owner
	renewing.TargetOwner = owned.Owner
	require.Error(
		t,
		validateFloatingIPReplacement(renewing, &owned),
		"persistent authority must never enter finite renewal",
	)
	recovering, err := beginFloatingIPRecovery(t.Context(), reopened, owned)
	require.NoError(t, err)
	require.Equal(t, owned.Generation+1, recovering.Generation)
	require.Equal(t, owned.Owner, recovering.BeforeOwner, "cleanup preserves exact persistent incarnation")
	_, err = commitFloatingIPOwned(t.Context(), reopened, recovering)
	require.Error(t, err, "recovery cannot reactivate persistent packet authority")
}

func TestFloatingIPLifetimeOriginGrammar(t *testing.T) {
	for name, owner := range map[string]floatingIPOwner{
		"persistent delegated": {Origin: floatingIPDelegatedOrigin, Lifetime: firewall.FloatingIPPersistent},
		"finite operator":      {Origin: floatingIPOperatorOrigin, Lifetime: firewall.FloatingIPFinite, LeaseDuration: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			base := persistentFloatingIPOwner()
			base.Origin, base.Lifetime, base.LeaseDuration = owner.Origin, owner.Lifetime, owner.LeaseDuration
			require.False(t, validFloatingIPOwner(base, testOwnerUID))
		})
	}
	require.True(t, validFloatingIPOwner(persistentFloatingIPOwner(), testOwnerUID))
	finite := floatingIPTransitionOwner()
	require.True(t, validFloatingIPOwner(finite, testOwnerUID))
	finite.LeaseDuration = 0
	require.False(t, validFloatingIPOwner(finite, testOwnerUID))
}

func TestGuestCannotRenewOrAcquirePersistentOperatorAuthorityButMayRelease(t *testing.T) {
	resource, principal, grant := delegationFixture(t)
	resource.Phase = floatingIPOwned
	resource.Owner = persistentFloatingIPOwner()
	observed := firewall.FloatingIPLeaseObservation{
		Binding:  floatingIPFirewallBinding(resource, resource.Owner),
		Present:  true,
		Lifetime: firewall.FloatingIPPersistent,
	}
	require.Error(t, admitFloatingIPGuestMutation(resource, principal, grant, floatingIPDelegationRenew, observed))
	require.Error(t, admitFloatingIPGuestMutation(resource, principal, grant, floatingIPDelegationAssociate, observed))
	// CONTRACT: the coordinator independently admits the exact current release grant before this owner check.
	require.NoError(t, admitFloatingIPGuestMutation(resource, principal, grant, floatingIPDelegationRelease, observed))
	observed.Present = false
	require.Error(
		t,
		admitFloatingIPGuestMutation(resource, principal, grant, floatingIPDelegationAssociate, observed),
		"missing kernel key never delegates explicit operator takeover",
	)
	observed.Present = true
	require.False(
		t,
		floatingIPRecordSustainedByDelegation(resource, grant),
		"unrelated grant revocation cannot fence operator ownership",
	)
	result, err := floatingIPGuestResult(resource, principal, observed)
	require.NoError(t, err)
	require.Equal(t, FloatingIPGuestSelf, result.Ownership)
	require.Equal(t, "persistent", result.Lifetime)
	require.Zero(t, result.LeaseRemainingMillis)
}

func TestOperatorFloatingIPGenerationAndRetainedAdmission(t *testing.T) {
	record := floatingIPContractRecord()
	require.NoError(t, admitFloatingIPOperatorGeneration(record, record.Generation))
	err := admitFloatingIPOperatorGeneration(record, record.Generation+1)
	require.Error(t, err)
	require.Equal(t, errs.ClassConflict, errs.AsDomainError(err).Class)
	record.Phase = floatingIPGranting
	require.Error(t, admitFloatingIPOperatorGeneration(record, record.Generation))
	request := FloatingIPAssociateRequest{
		ID:                 strings.Repeat("b", 32),
		NetworkID:          testNetworkID,
		VMID:               strings.Repeat("a", 32),
		ExpectedGeneration: 1,
	}
	require.NoError(t, request.Validate())
	for _, lease := range []*FloatingIPVMLease{nil, {}, {state: &floatingIPVMLeaseState{released: true}}} {
		_, err := lease.AssociateFloatingIP(t.Context(), request)
		require.Error(t, err, "caller identity alone cannot replace genuine retained VM authority")
	}
}

func TestOperatorFloatingIPAssociationReplayAdoptsExactActiveOwnership(t *testing.T) {
	ctx := t.Context()
	_, store := floatingIPStoreFixture(t)
	records := floatingIPAssociationRecords()
	for i, record := range records {
		if record.TargetOwner != (floatingIPOwner{}) {
			record.TargetOwner = persistentFloatingIPOwner()
		}
		if record.Owner != (floatingIPOwner{}) {
			record.Owner = persistentFloatingIPOwner()
		}
		var previous *floatingIPRecord
		if i > 0 {
			previous = &records[i-1]
		}
		records[i] = record
		require.NoError(t, store.persist(ctx, record, previous))
	}
	owned := records[len(records)-1]
	_, principal, _ := delegationFixture(t)
	observation := firewall.FloatingIPLeaseObservation{
		Binding:  floatingIPFirewallBinding(owned, owned.Owner),
		Present:  true,
		Lifetime: firewall.FloatingIPPersistent,
	}
	for name, generation := range map[string]uint64{"original": 1, "current": 2} {
		t.Run(name, func(t *testing.T) {
			require.True(t, matchesOperatorFloatingIPAssociationReplay(owned, principal, generation))
			got, err := adoptOperatorFloatingIPAssociationReplay(t.Context(), store, owned, observation)
			require.NoError(t, err)
			want := owned.result()
			want.AuthorityState = "active"
			want.AliasSynchronization = "pending"
			require.Equal(t, want, got)
			requireFloatingIPReadback(t, store, owned)
		})
	}

	for name, change := range map[string]func(*floatingIPGuestPrincipal){
		"different owner":         func(p *floatingIPGuestPrincipal) { p.ownerUID++ },
		"different network":       func(p *floatingIPGuestPrincipal) { p.networkID = "different" },
		"different VM":            func(p *floatingIPGuestPrincipal) { p.vmID = strings.Repeat("c", 32) },
		"different boot":          func(p *floatingIPGuestPrincipal) { p.bootID = "123e4567-e89b-42d3-a456-426614174001" },
		"different launch":        func(p *floatingIPGuestPrincipal) { p.launchGeneration++ },
		"different execution UID": func(p *floatingIPGuestPrincipal) { p.executionUID++ },
	} {
		t.Run(name, func(t *testing.T) {
			foreign := principal
			change(&foreign)
			require.False(t, matchesOperatorFloatingIPAssociationReplay(owned, foreign, 1))
			require.False(t, matchesOperatorFloatingIPAssociationReplay(owned, foreign, 2))
		})
	}
	require.False(t, matchesOperatorFloatingIPAssociationReplay(owned, principal, 0))
	require.False(t, matchesOperatorFloatingIPAssociationReplay(owned, principal, 3))
	delegated := owned
	delegated.Owner = floatingIPTransitionOwner()
	require.False(t, matchesOperatorFloatingIPAssociationReplay(delegated, principal, 1))

	absent := observation
	absent.Present = false
	_, err := adoptOperatorFloatingIPAssociationReplay(ctx, store, owned, absent)
	require.Error(t, err)
	foreign := observation
	foreign.Binding.OwnerLaunchGeneration++
	_, err = adoptOperatorFloatingIPAssociationReplay(ctx, store, owned, foreign)
	require.Error(t, err)
	requireFloatingIPReadback(t, store, owned)
}

func TestOperatorFloatingIPAssociationReplayAcknowledgementMayRetainGeneration(t *testing.T) {
	record := floatingIPContractRecord()
	record.Generation = 2
	record.Phase = floatingIPOwned
	record.Owner = persistentFloatingIPOwner()
	result := record.result()
	result.AuthorityState = "active"
	result.AliasSynchronization = "synchronized"
	for _, generation := range []uint64{1, 2} {
		require.NoError(t, validateFloatingIPOperatorResult(
			result, record.ID, record.NetworkID, record.Owner.VMID, generation, true,
		))
	}
	require.Error(t, validateFloatingIPOperatorResult(
		result, record.ID, record.NetworkID, record.Owner.VMID, 3, true,
	))
	require.Error(t, validateFloatingIPOperatorResult(
		result, record.ID, record.NetworkID, record.Owner.VMID, 2, false,
	))
	result.AliasSynchronization = "pending"
	require.Error(t, validateFloatingIPOperatorResult(
		result, record.ID, record.NetworkID, record.Owner.VMID, 2, true,
	))
}

func TestOperatorFloatingIPReleaseFailureOutcomeTracksPublicationAndDeferredCleanup(t *testing.T) {
	// Rationale: root intent can be durable before fencing fails; an authoritative error frame must still
	// tell the operator to inspect rather than replay a release using its old generation.
	for _, failure := range []string{"stale generation", "write before rename", "directory fsync", "fence admission", "deferred close"} {
		t.Run(failure, func(t *testing.T) {
			fixture := newNetworkStoreFixture(t)
			store, err := openFloatingIPStore(t.Context(), fixture.uid, true)
			require.NoError(t, err)
			t.Cleanup(func() {
				if !store.owner.released {
					require.NoError(t, store.release(context.Background()))
				}
			})
			records := floatingIPAssociationRecords()
			for index, record := range records {
				var before *floatingIPRecord
				if index > 0 {
					before = &records[index-1]
				}
				require.NoError(t, store.persist(t.Context(), record, before))
			}
			owned := records[4]
			release := owned
			release.Revision++
			release.Generation++
			release.Phase, release.Operation = floatingIPFencing, floatingIPRelease
			release.BeforeOwner, release.Owner = owned.Owner, floatingIPOwner{}
			if failure == "write before rename" {
				installNetworkStoreWriteFault(t, store.owner, "write", unix.EIO)
			}
			if failure == "directory fsync" {
				original := store.owner.deps.fsync
				store.owner.deps.fsync = func(ctx context.Context, fd int) error {
					if fd == store.owner.stateFD {
						return unix.EIO
					}
					return original(ctx, fd)
				}
			}
			if failure == "deferred close" {
				original, stateFD := store.owner.deps.close, store.owner.stateFD
				store.owner.deps.close = func(ctx context.Context, fd int) error {
					err := original(ctx, fd)
					if fd == stateFD {
						return errors.Join(err, unix.EIO)
					}
					return err
				}
			}
			// Use genuine record publication and descriptor cleanup. Missing effect authority refuses fencing
			// after publication without touching the host, while the directory-fsync case has already renamed.
			releaseErr := func() (returnErr error) {
				publicationAttempted := false
				defer func() { returnErr = operatorFloatingIPReleaseOutcome(owned.ID, publicationAttempted, returnErr) }()
				defer func() { returnErr = errors.Join(returnErr, store.release(context.Background())) }()
				if failure == "stale generation" {
					return admitFloatingIPOperatorGeneration(owned, owned.Generation+1)
				}
				publicationAttempted = true
				_, err := publishOperatorFloatingIPRelease(
					t.Context(),
					&managedNetworkTransaction{firewall: &firewall.MutationLease{}},
					store,
					owned,
					release,
				)
				return err
			}()
			require.Error(t, releaseErr)
			domain := errs.AsDomainError(releaseErr)
			require.NotNil(t, domain)
			if failure == "stale generation" {
				require.Equal(t, errs.ClassConflict, domain.Class)
				require.NotContains(t, domain.Details, "outcome_unknown")
			} else {
				require.Equal(t, true, domain.Details["outcome_unknown"])
				require.Equal(t, owned.ID, domain.Details["id"])
				require.NotContains(t, domain.Details, "root_committed", "a failed publication may not be durable")
			}
			if failure == "write before rename" || failure == "directory fsync" || failure == "deferred close" {
				require.ErrorIs(t, releaseErr, unix.EIO)
			}
			reopened, err := openFloatingIPStore(t.Context(), fixture.uid, false)
			require.NoError(t, err)
			defer func() { require.NoError(t, reopened.release(context.Background())) }()
			got, _, _, found, err := reopened.read(t.Context(), owned.ID)
			require.NoError(t, err)
			require.True(t, found)
			expected := release
			if failure == "stale generation" || failure == "write before rename" {
				expected = owned
			}
			if diff := cmp.Diff(expected, got); diff != "" {
				t.Fatalf("release failure durable state (-want +got):\n%s", diff)
			}
		})
	}
}

func TestOperatorFloatingIPReleaseValidationRemainsBeforeEffects(t *testing.T) {
	_, err := NewFloatingIPServer().ReleaseFloatingIP(t.Context(), testOwnerUID, FloatingIPReleaseRequest{})
	require.Error(t, err)
	domain := errs.AsDomainError(err)
	require.Equal(t, errs.ClassValidation, domain.Class)
	require.NotContains(t, domain.Details, "outcome_unknown")
	require.Nil(t, operatorFloatingIPReleaseOutcome("id", true, nil))
}

func TestOperatorFloatingIPReleaseResumesExactDurableFence(t *testing.T) {
	for _, phase := range []floatingIPPhase{floatingIPFencing, floatingIPFenced} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			_, store := floatingIPStoreFixture(t)
			records := floatingIPAssociationRecords()
			for index, record := range records {
				var before *floatingIPRecord
				if index > 0 {
					before = &records[index-1]
				}
				require.NoError(t, store.persist(ctx, record, before))
			}
			owned := records[len(records)-1]
			pending := owned
			pending.Revision++
			pending.Generation++
			pending.Phase, pending.Operation = floatingIPFencing, floatingIPRelease
			pending.BeforeOwner, pending.Owner = owned.Owner, floatingIPOwner{}
			require.NoError(t, store.persist(ctx, pending, &owned))
			if phase == floatingIPFenced {
				fenced := pending
				fenced.Revision++
				fenced.Phase = floatingIPFenced
				require.NoError(t, store.persist(ctx, fenced, &pending))
				pending = fenced
			}

			_, err := prepareOperatorFloatingIPRelease(pending, pending.Generation)
			require.Error(t, err, "the current pending generation cannot stand in for the original generation")
			other := pending
			other.Operation = floatingIPRecover
			_, err = prepareOperatorFloatingIPRelease(other, owned.Generation)
			require.Error(t, err, "the release command cannot take over a distinct recovery operation")
			replay, err := prepareOperatorFloatingIPRelease(pending, owned.Generation)
			require.NoError(t, err)
			require.Equal(t, pending, replay)

			sync := store.owner.deps.fsync
			store.owner.deps.fsync = func(context.Context, int) error { return unix.EIO }
			tx := &managedNetworkTransaction{firewall: &firewall.MutationLease{}}
			_, err = publishOperatorFloatingIPRelease(ctx, tx, store, pending, replay)
			require.ErrorIs(t, err, unix.EIO, "a visible fence intent must be durable before starting kernel effects")
			store.owner.deps.fsync = sync
			_, err = publishOperatorFloatingIPRelease(ctx, tx, store, pending, replay)
			require.Error(t, err)
			require.Equal(t, errs.CodeNetworkFirewallFailed, errs.AsDomainError(err).Code)
			got, _, _, found, err := store.read(ctx, pending.ID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, pending, got, "a failed fencing retry preserves its exact pending journal")

			// A proven kernel fence permits the real store completion without advancing the generation again.
			completed, err := completeFloatingIPRecovery(ctx, store, got)
			require.NoError(t, err)
			got, _, _, found, err = store.read(ctx, pending.ID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, completed, got)
			require.Equal(t, owned.Generation+1, got.Generation)
			require.Equal(t, floatingIPUnassociated, got.Phase)
			_, err = prepareOperatorFloatingIPRelease(got, owned.Generation)
			require.Error(t, err, "a terminal record cannot attest which release action completed")
		})
	}
}
