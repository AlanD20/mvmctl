package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestVolumeRemoveChecksEverySharedReferenceBeforeEffects(t *testing.T) {
	op, _, vol := volumeRemovalFixture(t)
	batch := op.VolumeRemove(t.Context(), inputs.VolumeInput{Identifiers: []string{vol.Name, vol.ID}}, false)
	require.Len(t, batch.Items, 2)
	for _, result := range batch.Items {
		assert.True(t, result.IsError())
		assert.Contains(t, result.Message, "--force")
	}

	require.NoError(t, op.Repos.Volume.RequireNoPendingRemoval(t.Context(), vol.ID))

	for _, status := range []model.VMStatus{model.VMStatusRunning, model.VMStatusPaused, model.VMStatusStarting} {
		t.Run(string(status), func(t *testing.T) {
			observe := func(_ context.Context, vms []*model.VMItem, persist bool) error {
				assert.False(t, persist)
				var ids []string
				for _, item := range vms {
					ids = append(ids, item.ID)
					item.Status = model.VMStatusStopped
					if item.ID == "vm-b" {
						item.Status = status
					}
				}
				assert.ElementsMatch(t, []string{"vm-a", "vm-b"}, ids)
				return nil
			}
			err := op.removeVolume(t.Context(), vol, true, observe, func(context.Context, string) error {
				t.Fatal("root removal attempted while a referencing VM was not stopped")
				return nil
			})
			require.ErrorContains(t, err, "referencing VM 'vm-b' must be stopped")
			require.NoError(t, op.Repos.Volume.RequireNoPendingRemoval(t.Context(), vol.ID))
			assertVolumeRemovalProjection(t, op, vol, true,
				db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID})
		})
	}
}

func TestVolumeRemoveRootAcknowledgmentAndAtomicProjection(t *testing.T) {
	ctx := t.Context()
	op, database, vol := volumeRemovalFixture(t)
	reader := volumeRemovalPeer(t, database)
	originalA, originalB := db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID}
	rootFailure := errors.New("root denied backing removal")
	rootRequests := 0
	removeBacking := func(_ context.Context, id string) error {
		rootRequests++
		assert.Equal(t, vol.ID, id)
		assertVolumeRemovalProjection(t, reader, vol, true, originalA, originalB)
		if rootRequests == 1 {
			return rootFailure
		}
		return nil
	}
	err := op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, removeBacking)
	require.ErrorIs(t, err, rootFailure)
	assertVolumeRemovalProjection(t, op, vol, true, originalA, originalB)

	// Fail one VM update after the first update has executed in the transaction.
	_, err = database.ExecContext(ctx, `CREATE TRIGGER reject_volume_reference_update
		BEFORE UPDATE OF volume_ids ON vm_instances WHEN OLD.id = 'vm-b'
		BEGIN SELECT RAISE(FAIL, 'reference projection rejected'); END`)
	require.NoError(t, err)
	err = op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, removeBacking)
	require.ErrorContains(t, err, "volume backing was removed")
	domain := errs.AsDomainError(err)
	require.NotNil(t, domain)
	assert.Equal(t, errs.ClassRetryable, domain.Class)
	assert.Equal(t, true, domain.Details["backing_removed"])
	assertVolumeRemovalProjection(t, op, vol, true, originalA, originalB)
	stored, err := op.VolumeGet(ctx, inputs.VolumeInput{Identifiers: []string{vol.Name}})
	require.NoError(t, err)
	assert.Equal(t, vol.ID, stored.ID)

	_, err = database.ExecContext(ctx, `DROP TRIGGER reject_volume_reference_update`)
	require.NoError(t, err)
	require.NoError(t, op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, removeBacking))
	assert.Equal(t, 3, rootRequests)
	assertVolumeRemovalProjection(t, op, vol, false, db.StringSlice{"before", "after"}, db.StringSlice{})
}

func TestVolumeRemoveHoldsWriterAndFailedProjectionFencesNewAttachment(t *testing.T) {
	ctx := t.Context()
	op, database, vol := volumeRemovalFixture(t)
	peer := volumeRemovalPeer(t, database)
	removeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	tombstone := errors.New("root backing removed")
	var rootRemoved bool
	admission := func(context.Context, *model.VolumeItem) error {
		if rootRemoved {
			return tombstone
		}
		return nil
	}
	err := op.removeVolume(removeCtx, vol, true, observeVolumeRemovalStopped, func(_ context.Context, id string) error {
		// Use a second SQLite connection while the root exchange is still returning after cancellation.
		cancel()
		err := peer.Repos.Volume.AttachConfiguredVolumes(ctx, "vm-c", []string{id}, admission)
		require.ErrorContains(t, err, "acquire configured volume writer")
		rootRemoved = true
		return nil
	})
	require.ErrorContains(t, err, "volume backing was removed")
	require.ErrorIs(t, err, context.Canceled)
	err = peer.Repos.Volume.AttachConfiguredVolumes(ctx, "vm-c", []string{vol.ID}, admission)
	require.ErrorContains(t, err, "volume removal is pending")
	assertVolumeRemovalProjection(t, op, vol, true,
		db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID})
	unattached, err := op.Repos.VM.Get(ctx, "vm-c")
	require.NoError(t, err)
	assert.Equal(t, db.StringSlice{strings.ToUpper(vol.ID), "prefix" + vol.ID}, unattached.VolumeIDs)
}

func TestVolumeRemoveFencesAttachmentBeforeUncertainReceiverStarts(t *testing.T) {
	ctx := t.Context()
	op, database, vol := volumeRemovalFixture(t)
	peer := volumeRemovalPeer(t, database)
	uncertain := errors.New("receiver did not exit after interruption")
	err := op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, func(_ context.Context, id string) error {
		assert.Equal(t, vol.ID, id)
		// Check visibility from an independent connection before simulating the delayed root effect.
		require.ErrorContains(t, peer.Repos.Volume.RequireNoPendingRemoval(ctx, id), "volume removal is pending")
		return uncertain
	})
	require.ErrorIs(t, err, uncertain)
	err = peer.Repos.Volume.AttachConfiguredVolumes(ctx, "vm-c", []string{vol.ID},
		func(context.Context, *model.VolumeItem) error {
			t.Error("pending volume attempted backing admission before the root receiver finished")
			return nil
		})
	require.ErrorContains(t, err, "volume removal is pending")
	err = peer.Repos.Volume.GrowConfiguredVolume(ctx, vol.ID, func(context.Context, []*model.VMItem) (int64, error) {
		t.Error("pending volume attempted root growth")
		return 4096, nil
	})
	require.ErrorContains(t, err, "volume removal is pending")
	stagedRestore, err := peer.Repos.VM.Get(ctx, "vm-c")
	require.NoError(t, err)
	stagedRestore.ID, stagedRestore.Name = "restore-vm", "restored"
	stagedRestore.Status, stagedRestore.VolumeIDs = model.VMStatusStarting, nil
	// Seed the staged row through the fixture connection, whose image and kernel FKs are disabled.
	require.NoError(t, op.Repos.VM.Create(ctx, stagedRestore))
	completed := *stagedRestore
	completed.PID, completed.Status, completed.VolumeIDs = 1234, model.VMStatusPaused, db.StringSlice{vol.ID}
	clone := *vol
	clone.VMID, clone.Status = &completed.ID, model.VolumeStatusAttached
	require.Error(t, peer.Repos.VM.RecordSnapshotRestore(ctx, &completed, []model.VolumeItem{clone},
		func(context.Context) error { return nil }))
	current, err := peer.Repos.VM.Get(ctx, stagedRestore.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, model.VMStatusStarting, current.Status)
	assert.Empty(t, current.VolumeIDs)
	assertVolumeRemovalProjection(t, op, vol, true,
		db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID})

	require.NoError(
		t,
		op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, func(_ context.Context, id string) error {
			assert.Equal(t, vol.ID, id)
			return nil
		}),
	)
	require.NoError(t, peer.Repos.Volume.RequireNoPendingRemoval(ctx, vol.ID))
	assertVolumeRemovalProjection(t, op, vol, false, db.StringSlice{"before", "after"}, db.StringSlice{})
}

func volumeRemovalPeer(t *testing.T, database *sqlx.DB) *Operation {
	t.Helper()
	var path string
	require.NoError(
		t,
		database.GetContext(t.Context(), &path, `SELECT file FROM pragma_database_list WHERE name = 'main'`),
	)
	handle := db.New(path)
	t.Cleanup(func() { require.NoError(t, handle.Close()) })
	peer := handle.DB()
	_, err := peer.ExecContext(t.Context(), `PRAGMA busy_timeout = 1`)
	require.NoError(t, err)
	return &Operation{Repos: Repos{Volume: volume.NewRepository(peer), VM: vm.NewRepository(peer)}}
}

func observeVolumeRemovalStopped(_ context.Context, items []*model.VMItem, _ bool) error {
	for _, item := range items {
		item.Status = model.VMStatusStopped
	}
	return nil
}

func volumeRemovalFixture(t *testing.T) (*Operation, *sqlx.DB, *model.VolumeItem) {
	t.Helper()
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	volumeRepo, vmRepo := volume.NewRepository(database), vm.NewRepository(database)
	vol := &model.VolumeItem{
		ID: strings.Repeat("a", 64), Name: "shared-volume", SizeBytes: 512, Format: model.VolumeFormatRaw,
		IsReadOnly: true, IsShareable: true, Status: model.VolumeStatusAvailable,
	}
	require.NoError(t, volumeRepo.Upsert(ctx, vol))
	for id, volumeIDs := range map[string]db.StringSlice{
		"vm-a": {"before", vol.ID, "after", vol.ID},
		"vm-b": {vol.ID},
		"vm-c": {strings.ToUpper(vol.ID), "prefix" + vol.ID},
	} {
		require.NoError(t, vmRepo.Upsert(ctx, &model.VMItem{
			ID: id, Name: id, Status: model.VMStatusRunning, NetworkPlacement: model.VMNetworkPlacementNetworkless,
			VolumeIDs: volumeIDs, ImageID: "image", KernelID: "kernel", BinaryID: "firecracker", CloudInitMode: "off",
			VCPUCount: 1, MemSizeMiB: 128, DiskSizeMiB: 64,
		}))
	}
	return &Operation{
			Repos:    Repos{Volume: volumeRepo, VM: vmRepo},
			Services: Services{Volume: volume.NewService(volumeRepo)},
		},
		database, vol
}

func assertVolumeRemovalProjection(
	t *testing.T, op *Operation, vol *model.VolumeItem, retained bool, volumeIDsA, volumeIDsB db.StringSlice,
) {
	t.Helper()
	current, err := op.Repos.Volume.Get(t.Context(), vol.ID)
	require.NoError(t, err)
	assert.Equal(t, retained, current != nil, "volume row retained")
	for id, volumeIDs := range map[string]db.StringSlice{"vm-a": volumeIDsA, "vm-b": volumeIDsB} {
		item, err := op.Repos.VM.Get(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, item)
		assert.Equal(t, volumeIDs, item.VolumeIDs, "volume IDs for %s", id)
		assert.Equal(t, model.VMStatusRunning, item.Status, "persisted runtime status for %s", id)
	}
}

func TestVolumeRemoveRechecksCreationIdentityUnderWriter(t *testing.T) {
	ctx := t.Context()
	op, database, selected := volumeRemovalFixture(t)
	replacementTime := "2026-07-14T16:34:12Z"
	require.NotEqual(t, replacementTime, selected.CreatedAt)
	_, err := database.ExecContext(ctx, `UPDATE volumes SET created_at = ? WHERE id = ?`, replacementTime, selected.ID)
	require.NoError(t, err)

	err = op.removeVolume(ctx, selected, true, observeVolumeRemovalStopped, func(context.Context, string) error {
		t.Error("replacement volume must not reach backing removal")
		return nil
	})
	require.ErrorContains(t, err, "selected volume was replaced")
	assert.Equal(t, errs.ClassConflict, errs.AsDomainError(err).Class)
	require.NoError(t, op.Repos.Volume.RequireNoPendingRemoval(ctx, selected.ID))
	stored, err := op.Repos.Volume.Get(ctx, selected.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, replacementTime, stored.CreatedAt)
	assertVolumeRemovalProjection(t, op, selected, true,
		db.StringSlice{"before", selected.ID, "after", selected.ID}, db.StringSlice{selected.ID})
}
