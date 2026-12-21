package network

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

func TestFloatingIPDelegationAdministrationPersistsImmutableGrantAndExactRetry(t *testing.T) {
	fixture, resources := floatingIPStoreFixture(t)
	store, err := openFloatingIPDelegationStore(t.Context(), fixture.uid, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.release(context.Background())) })
	resource, principal, seed := delegationFixture(t)
	require.NoError(t, resources.persist(t.Context(), resource, nil))
	created, err := ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, principal,
		floatingIPDelegationAssociate, 5*time.Second)
	require.NoError(t, err)
	read, _, _, found, err := store.read(t.Context(), created.ID)
	require.NoError(t, err)
	require.True(t, found)
	if diff := cmp.Diff(created, read); diff != "" {
		t.Errorf("persisted grant (-want +got):\n%s", diff)
	}
	retry, err := ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, principal,
		floatingIPDelegationAssociate, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, created.ID, retry.ID)
	_, err = ensureFloatingIPDelegation(t.Context(), store, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", resource,
		principal, floatingIPDelegationAssociate, 5*time.Second)
	require.Error(t, err, "different-ID tuple must not adopt existing authority")
	_, err = ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, principal,
		floatingIPDelegationAssociate, 6*time.Second)
	require.Error(t, err)
	changed := principal
	changed.launchGeneration++
	_, err = ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, changed,
		floatingIPDelegationAssociate, 5*time.Second)
	require.Error(t, err)
	foreign := principal
	foreign.ownerUID++
	_, err = ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, foreign, floatingIPDelegationInspect, 0)
	require.Error(t, err)
	request := FloatingIPDelegationRevokeRequest{NetworkID: resource.NetworkID, ID: created.ID, ExpectedRevision: 2}
	tx := &managedNetworkTransaction{store: fixture.uid}
	_, err = revokeStoredFloatingIPDelegation(t.Context(), tx, store, request)
	require.Error(t, err)
	read, _, _, _, err = store.read(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, floatingIPDelegationActive, read.State, "stale revoke must publish nothing")
	request.ExpectedRevision = 1
	revoked, err := revokeStoredFloatingIPDelegation(t.Context(), tx, store, request)
	require.NoError(t, err)
	assert.Equal(t, "revoked", revoked.State)
	assert.Equal(t, uint64(3), revoked.Revision)
	// No VM admission is present in tx: revoking a stopped incarnation remains possible.
	request.ExpectedRevision = 3
	_, err = revokeStoredFloatingIPDelegation(t.Context(), tx, store, request)
	require.NoError(t, err)
	_, err = ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, principal,
		floatingIPDelegationAssociate, 5*time.Second)
	require.Error(t, err, "revoked identity cannot reactivate")
	fresh, err := ensureFloatingIPDelegation(t.Context(), store, "dddddddddddddddddddddddddddddddd", resource,
		changed, floatingIPDelegationAssociate, 5*time.Second)
	require.NoError(t, err)
	assert.NotEqual(t, created.ID, fresh.ID)
	old, _, _, _, err := store.read(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, floatingIPDelegationRevoked, old.State, "regrant cannot revive a retired identity")
}

func TestFloatingIPDelegationInteractiveRetryReusesOnlyCurrentExactGrant(t *testing.T) {
	ctx := t.Context()
	fixture, resources := floatingIPStoreFixture(t)
	resource, principal, grant := delegationFixture(t)
	require.NoError(t, resources.persist(ctx, resource, nil))
	request := FloatingIPDelegationGrantRequest{
		ID: grant.ID, NetworkID: resource.NetworkID, ResourceID: resource.ID, VMID: principal.vmID,
		Method: "associate", LeaseDuration: 5 * time.Second, ReuseMatching: true,
	}
	// The initial reply is lost. A fresh interactive invocation supplies another candidate ID.
	_, err := publishFloatingIPDelegation(ctx, fixture.uid, principal, request)
	require.NoError(t, err)
	request.ID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	t.Run("durability unconfirmed", func(t *testing.T) {
		sync := fixture.uid.deps.fsync
		t.Cleanup(func() { fixture.uid.deps.fsync = sync })
		fixture.uid.deps.fsync = func(ctx context.Context, fd int) error {
			if fd == fixture.uid.stateFD {
				return unix.EIO
			}
			return sync(ctx, fd)
		}
		_, err := publishFloatingIPDelegation(t.Context(), fixture.uid, principal, request)
		assert.ErrorIs(t, err, unix.EIO)
	})
	receipt, err := publishFloatingIPDelegation(ctx, fixture.uid, principal, request)
	require.NoError(t, err)
	want := FloatingIPDelegationResult{
		ID: grant.ID, NetworkID: resource.NetworkID, ResourceID: resource.ID, VMID: principal.vmID,
		Method: "associate", LeaseDuration: 5 * time.Second, BootID: principal.bootID,
		LaunchGeneration: principal.launchGeneration, ExecutionUID: principal.executionUID,
		Revision: 1, State: "active",
	}
	if diff := cmp.Diff(want, receipt); diff != "" {
		t.Errorf("retried grant receipt (-want +got):\n%s", diff)
	}

	t.Run("different lease", func(t *testing.T) {
		changed := request
		changed.LeaseDuration = 6 * time.Second
		_, err := publishFloatingIPDelegation(t.Context(), fixture.uid, principal, changed)
		assert.Error(t, err)
	})
	t.Run("different launch", func(t *testing.T) {
		changed := principal
		changed.launchGeneration++
		_, err := publishFloatingIPDelegation(t.Context(), fixture.uid, changed, request)
		assert.Error(t, err)
	})
	t.Run("workflow creation ID", func(t *testing.T) {
		exact := request
		exact.ReuseMatching = false
		_, err := publishFloatingIPDelegation(t.Context(), fixture.uid, principal, exact)
		assert.Error(t, err)
	})

	grants, err := openFloatingIPDelegationStore(ctx, fixture.uid, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, grants.release(context.Background())) })
	records, err := grants.list(ctx)
	require.NoError(t, err)
	require.Len(t, records, 1)
	if diff := cmp.Diff(want, floatingIPDelegationProjection(records[0])); diff != "" {
		t.Errorf("stored grant receipt (-want +got):\n%s", diff)
	}
}

func TestFloatingIPDelegationGrantResultRetainsCommittedReceiptOnWorkerFailure(t *testing.T) {
	resource, principal, seed := delegationFixture(t)
	request := FloatingIPDelegationGrantRequest{
		ID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", NetworkID: resource.NetworkID,
		ResourceID: resource.ID, VMID: principal.vmID, Method: "associate",
		LeaseDuration: 5 * time.Second, ReuseMatching: true,
	}
	want := FloatingIPDelegationResult{
		ID: seed.ID, NetworkID: resource.NetworkID, ResourceID: resource.ID, VMID: principal.vmID,
		Method: "associate", LeaseDuration: 5 * time.Second, BootID: principal.bootID,
		LaunchGeneration: principal.launchGeneration, ExecutionUID: principal.executionUID,
		Revision: 1, State: "active",
	}
	outcome := FloatingIPDelegationGrantOutcome{
		FloatingIPDelegationResult: want, WorkerReconciliationFailed: true,
	}
	got, err := floatingIPDelegationGrantResult(request, outcome)
	domain := errs.AsDomainError(err)
	require.NotNil(t, domain)
	assert.Equal(t, errs.CodeNetworkError, domain.Code)
	assert.Equal(t, true, domain.Details["root_committed"])
	assert.Equal(t, true, domain.Details["worker_reconciliation_failed"])
	assert.Equal(t, seed.ID, domain.Details["id"])
	assert.Equal(t, uint64(1), domain.Details["revision"])
	assert.Equal(t, resource.NetworkID, domain.Details["network_id"])
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("committed grant receipt (-want +got):\n%s", diff)
	}

	request.ReuseMatching = false
	got, err = floatingIPDelegationGrantResult(request, outcome)
	domain = errs.AsDomainError(err)
	require.NotNil(t, domain)
	assert.ErrorContains(t, domain.Err, "delegation grant acknowledgement differs")
	assert.Empty(t, got)
}

func TestFloatingIPDelegationAdministrationPagesAndRefusesReboundReplies(t *testing.T) {
	resource, _, grant := delegationFixture(t)
	records := make([]floatingIPDelegationRecord, 0, floatingIPPageSize+1)
	for index := 0; index < floatingIPPageSize+1; index++ {
		item := grant
		item.ID = fmt.Sprintf("%032x", index+1)
		records = append(records, item)
	}
	request := FloatingIPDelegationListRequest{NetworkID: resource.NetworkID, ResourceID: resource.ID}
	first := floatingIPDelegationRecordPage(records, request)
	require.NoError(t, validateFloatingIPDelegationPage(first, request))
	assert.Equal(t, fmt.Sprintf("%032x", floatingIPPageSize), first.NextID)
	request.AfterID = first.NextID
	last := floatingIPDelegationRecordPage(records, request)
	require.NoError(t, validateFloatingIPDelegationPage(last, request))
	require.Len(t, last.Items, 1)
	assert.Equal(t, fmt.Sprintf("%032x", floatingIPPageSize+1), last.Items[0].ID)
	assert.Empty(t, last.NextID)
	last.Items[0].NetworkID = string(make([]byte, 64))
	require.Error(t, validateFloatingIPDelegationPage(last, request))
}

func TestFloatingIPDelegationGrantWireRequiresExplicitLeaseAndNoPrincipal(t *testing.T) {
	resource, principal, _ := delegationFixture(t)
	for name, request := range map[string]FloatingIPDelegationGrantRequest{
		"associate missing": {Method: "associate"}, "renew missing": {Method: "renew"},
		"subsecond":     {Method: "associate", LeaseDuration: time.Millisecond},
		"inspect lease": {Method: "inspect", LeaseDuration: time.Second},
		"release lease": {Method: "release", LeaseDuration: time.Second}, "unknown": {Method: "any"},
		"inspect": {Method: "inspect"}, "release": {Method: "release"},
		"associate": {Method: "associate", LeaseDuration: time.Second}, "renew": {Method: "renew",
			LeaseDuration: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			request.ID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			request.NetworkID = resource.NetworkID
			request.ResourceID = resource.ID
			request.VMID = principal.vmID
			err := request.Validate()
			if name == "inspect" || name == "release" || name == "associate" || name == "renew" {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestFloatingIPDelegationGrantWireValidatesExpectedIncarnation(t *testing.T) {
	resource, principal, grant := delegationFixture(t)
	request := FloatingIPDelegationGrantRequest{
		ID: grant.ID, NetworkID: resource.NetworkID, ResourceID: resource.ID, VMID: principal.vmID, Method: "inspect",
	}
	valid := model.FloatingIPGrantIncarnation{
		BootID: principal.bootID, LaunchGeneration: principal.launchGeneration, ExecutionUID: principal.executionUID,
	}
	badBoot, zeroGeneration, zeroUID, reservedUID := valid, valid, valid, valid
	badBoot.BootID = "noncanonical"
	zeroGeneration.LaunchGeneration = 0
	zeroUID.ExecutionUID = 0
	reservedUID.ExecutionUID = ^uint32(0)

	for name, expected := range map[string]*model.FloatingIPGrantIncarnation{
		"noncanonical boot": &badBoot, "zero generation": &zeroGeneration,
		"zero UID": &zeroUID, "reserved UID": &reservedUID,
	} {
		t.Run(name, func(t *testing.T) {
			request.Expected = expected
			assert.ErrorContains(t, request.Validate(), "expected delegation launch identity is invalid")
		})
	}
	t.Run("valid guard", func(t *testing.T) {
		request.Expected = &valid
		assert.NoError(t, request.Validate())
	})
}

func TestFloatingIPDelegationGrantPublishesOnlyForExpectedIncarnation(t *testing.T) {
	for _, name := range []string{"different boot", "different generation", "different execution UID", "exact"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fixture, resources := floatingIPStoreFixture(t)
			resource, principal, grant := delegationFixture(t)
			require.NoError(t, resources.persist(ctx, resource, nil))
			grants, err := openFloatingIPDelegationStore(ctx, fixture.uid, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, grants.release(context.Background())) })
			expected := model.FloatingIPGrantIncarnation{
				BootID: principal.bootID, LaunchGeneration: principal.launchGeneration, ExecutionUID: principal.executionUID,
			}
			switch name {
			case "different boot":
				expected.BootID = "22222222-2222-4222-8222-222222222222"
			case "different generation":
				expected.LaunchGeneration++
			case "different execution UID":
				expected.ExecutionUID++
			}
			request := FloatingIPDelegationGrantRequest{
				ID: grant.ID, NetworkID: resource.NetworkID, ResourceID: resource.ID, VMID: principal.vmID,
				Method: "inspect", Expected: &expected,
			}
			require.NoError(t, request.Validate())

			_, publishErr := publishFloatingIPDelegation(ctx, fixture.uid, principal, request)
			record, _, _, found, err := grants.read(ctx, request.ID)
			require.NoError(t, err)
			if name != "exact" {
				assert.ErrorContains(t, publishErr, "delegation VM launch has changed")
				assert.False(t, found, "mismatched incarnation must leave the fresh grant ID unpublished")
				return
			}
			require.NoError(t, publishErr)
			require.True(t, found)
			assert.Equal(t, floatingIPDelegationActive, record.State)
			assert.Equal(t, floatingIPDelegationInspect, record.Method)
			assert.Equal(t, principal.bootID, record.BootID)
			assert.Equal(t, principal.launchGeneration, record.LaunchGeneration)
			assert.Equal(t, principal.executionUID, record.ExecutionUID)
		})
	}
}

func TestFloatingIPDelegationOwnedCleanupComparesReceiptAndResumesRevoking(t *testing.T) {
	fixture, resources := floatingIPStoreFixture(t)
	store, err := openFloatingIPDelegationStore(t.Context(), fixture.uid, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.release(context.Background())) })
	resource, principal, seed := delegationFixture(t)
	require.NoError(t, resources.persist(t.Context(), resource, nil))
	grant, err := ensureFloatingIPDelegation(t.Context(), store, seed.ID, resource, principal,
		floatingIPDelegationRenew, 5*time.Second)
	require.NoError(t, err)
	receipt := floatingIPDelegationProjection(grant)
	tx := &managedNetworkTransaction{store: fixture.uid}
	bad := receipt
	bad.LaunchGeneration++
	_, err = removeOwnedStoredFloatingIPDelegation(t.Context(), tx, store,
		FloatingIPDelegationRemoveOwnedRequest{Grant: bad})
	require.Error(t, err)
	current, _, _, _, err := store.read(t.Context(), grant.ID)
	require.NoError(t, err)
	assert.Equal(t, floatingIPDelegationActive, current.State, "rebound receipt must not revoke")
	revoking := grant
	revoking.State = floatingIPDelegationRevoking
	revoking.Revision++
	require.NoError(t, store.persist(t.Context(), revoking, &grant))
	removed, err := removeOwnedStoredFloatingIPDelegation(t.Context(), tx, store,
		FloatingIPDelegationRemoveOwnedRequest{Grant: receipt})
	require.NoError(t, err)
	assert.Equal(t, "revoked", removed.State)
	assert.Equal(t, uint64(3), removed.Revision)
	_, err = removeOwnedStoredFloatingIPDelegation(t.Context(), tx, store,
		FloatingIPDelegationRemoveOwnedRequest{Grant: receipt})
	require.NoError(t, err, "same immutable active receipt may acknowledge completed cleanup")
}
