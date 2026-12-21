package api

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

func TestRuntimeObservationRejectsLifecycleChangesBeforePublication(t *testing.T) {
	tests := map[string]struct {
		stale   jailer.RuntimeStatus
		current jailer.RuntimeStatus
		want    model.VMStatus
		change  func(*testing.T, vm.Repository, string)
	}{
		"pause invalidates an otherwise unchanged sample": {
			stale: jailer.RuntimeStatusRunning, current: jailer.RuntimeStatusRunning, want: model.VMStatusPaused,
			change: func(t *testing.T, repo vm.Repository, id string) {
				require.NoError(t, repo.UpdateStatus(t.Context(), id, model.VMStatusPaused))
			},
		},
		"pause and resume invalidate a sample even when the status repeats": {
			stale: jailer.RuntimeStatusCrashed, current: jailer.RuntimeStatusRunning, want: model.VMStatusRunning,
			change: func(t *testing.T, repo vm.Repository, id string) {
				require.NoError(t, repo.UpdateStatus(t.Context(), id, model.VMStatusPaused))
				require.NoError(t, repo.UpdateStatus(t.Context(), id, model.VMStatusRunning))
			},
		},
		"stop invalidates a live sample": {
			stale: jailer.RuntimeStatusRunning, current: jailer.RuntimeStatusStopped, want: model.VMStatusStopped,
			change: func(t *testing.T, repo vm.Repository, id string) {
				require.NoError(t, repo.UpdateStatus(t.Context(), id, model.VMStatusStopped))
			},
		},
		"relaunch invalidates an old crash sample": {
			stale: jailer.RuntimeStatusCrashed, current: jailer.RuntimeStatusRunning, want: model.VMStatusRunning,
			change: func(t *testing.T, repo vm.Repository, id string) {
				require.NoError(t, repo.UpdateStatus(t.Context(), id, model.VMStatusStopped))
				startTime := int64(200)
				require.NoError(t, repo.RecordLaunch(t.Context(), &model.VMItem{
					ID: id, PID: 120, ProcessStartTime: &startTime, Status: model.VMStatusRunning,
				}, func(context.Context) error { return nil }))
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "runtime.db")
			dbHandle, peerHandle := db.New(path), db.New(path)
			t.Cleanup(func() {
				assert.NoError(t, peerHandle.Close())
				assert.NoError(t, dbHandle.Close())
			})
			_, err := dbHandle.RunMigrationsCtx(ctx)
			require.NoError(t, err)
			_, err = dbHandle.DB().ExecContext(ctx, "PRAGMA foreign_keys = OFF")
			require.NoError(t, err)
			repo, peer := vm.NewRepository(dbHandle.DB()), vm.NewRepository(peerHandle.DB())
			const stableID = "00000000000000000000000000000001"
			const changedID = "00000000000000000000000000000002"
			for _, id := range []string{stableID, changedID} {
				require.NoError(t, repo.Create(ctx, &model.VMItem{
					ID: id, Name: id, NetworkPlacement: model.VMNetworkPlacementNetworkless,
					ImageID: "image", KernelID: "kernel", BinaryID: "firecracker", Status: model.VMStatusRunning,
				}))
			}
			readOriginalSelection := func() []*model.VMItem {
				first, err := repo.Get(ctx, stableID)
				require.NoError(t, err)
				require.NotNil(t, first)
				second, err := repo.Get(ctx, changedID)
				require.NoError(t, err)
				require.NotNil(t, second)
				return []*model.VMItem{first, second}
			}

			selected := readOriginalSelection()
			err = refreshVMRuntimeStatus(ctx, repo, selected, true, func(
				_ context.Context, request jailer.RuntimeStatusRequest,
			) (jailer.RuntimeStatusResult, error) {
				require.Equal(t, []string{stableID, changedID}, request.VMIDs)
				result := jailer.RuntimeStatusResult{VMs: []jailer.RuntimeStatusObservation{
					{VMID: stableID, Status: jailer.RuntimeStatusStopped},
					{VMID: changedID, Status: tc.stale},
				}}
				// Commit through a second SQLite connection after sampling and before publishing.
				tc.change(t, peer, changedID)
				return result, nil
			})
			require.Error(t, err)
			domain := errs.AsDomainError(err)
			require.NotNil(t, domain)
			assert.Equal(t, errs.ClassRetryable, domain.Class)
			assert.Equal(t, model.VMStatusRunning, selected[0].Status)
			assert.Equal(t, model.VMStatusRunning, selected[1].Status)
			current := readOriginalSelection()
			assert.Equal(t, model.VMStatusRunning, current[0].Status, "stale batch cannot update any row")
			assert.Equal(t, tc.want, current[1].Status)

			observeCurrent := func(
				_ context.Context, request jailer.RuntimeStatusRequest,
			) (jailer.RuntimeStatusResult, error) {
				require.Equal(t, []string{stableID, changedID}, request.VMIDs)
				return jailer.RuntimeStatusResult{VMs: []jailer.RuntimeStatusObservation{
					{VMID: stableID, Status: jailer.RuntimeStatusStopped},
					{VMID: changedID, Status: tc.current},
				}}, nil
			}
			err = refreshVMRuntimeStatus(ctx, repo, selected, false, observeCurrent)
			require.Error(t, err)
			domain = errs.AsDomainError(err)
			require.NotNil(t, domain)
			assert.Equal(t, errs.ClassRetryable, domain.Class)

			require.NoError(t, refreshVMRuntimeStatus(ctx, repo, current, false, observeCurrent))
			assert.Equal(t, model.VMStatusStopped, current[0].Status)
			assert.Equal(t, tc.want, current[1].Status)
			fresh := readOriginalSelection()
			assert.Equal(t, model.VMStatusRunning, fresh[0].Status, "a read-only observation cannot publish")
			require.NoError(t, refreshVMRuntimeStatus(ctx, repo, fresh, true, observeCurrent))
			assert.Equal(t, model.VMStatusStopped, fresh[0].Status)
			assert.Equal(t, tc.want, fresh[1].Status)
			stored := readOriginalSelection()
			assert.Equal(t, model.VMStatusStopped, stored[0].Status)
			assert.Equal(t, tc.want, stored[1].Status)
		})
	}
}
