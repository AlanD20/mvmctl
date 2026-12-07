package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/errs"
)

var volumeAttachCompare = cmp.Options{
	cmpopts.IgnoreFields(model.VMItem{}, "UpdatedAt"),
	cmpopts.IgnoreFields(model.VolumeItem{}, "UpdatedAt"),
}

type volumeAttachAuthority struct {
	result                jailer.VMVolumeResult
	observations          []jailer.VMVolumeObservation
	attachErr, observeErr error
	beforeAck             func()
	beforeObserve         func()
}

func (authority *volumeAttachAuthority) AttachManagedVolume(
	_ context.Context, _ string, _ *model.VolumeItem, _ uint64,
) (jailer.VMVolumeResult, error) {
	if authority.beforeAck != nil {
		authority.beforeAck()
	}
	return authority.result, authority.attachErr
}

func (authority *volumeAttachAuthority) ObserveVolume(
	_ context.Context, _ string,
) (jailer.VMVolumeObservation, error) {
	if len(authority.observations) == 0 {
		if authority.observeErr != nil {
			return jailer.VMVolumeObservation{}, authority.observeErr
		}
		return jailer.VMVolumeObservation{}, errs.New(errs.CodeInternal, "unexpected additional volume observation")
	}
	observed := authority.observations[0]
	authority.observations = authority.observations[1:]
	if authority.beforeObserve != nil {
		authority.beforeObserve()
	}
	return observed, nil
}

type volumeReadyGuest struct {
	identity  model.PCIVolumeIdentity
	err       error
	forbidden bool
	cancel    context.CancelFunc
	calls     int
}

func (guest *volumeReadyGuest) EnsurePCIVolumeReady(ctx context.Context, identity model.PCIVolumeIdentity) error {
	guest.calls++
	if guest.forbidden {
		return errs.New(errs.CodeInternal, "guest readiness must not be attempted")
	}
	if identity != guest.identity {
		return errs.New(errs.CodeVolumeGuestNotReady, "wrong root-derived identity selected")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if guest.cancel != nil {
		guest.cancel()
	}
	return guest.err
}

func TestVolumeAttachCancellationAfterGuestAckRetainsBinding(t *testing.T) {
	// Rationale: Even an acknowledged device cannot turn a cancelled attach into successful completion.
	op, vmItem, vol, observed, _ := volumeAttachFixture(t, model.VMStatusRunning)
	authority := &volumeAttachAuthority{
		result: jailer.VMVolumeResult{
			VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: observed.LaunchGeneration, Attached: true,
		},
		observations: []jailer.VMVolumeObservation{absentVolumeObservation(observed), observed, observed},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	guest := &volumeReadyGuest{
		identity: model.PCIVolumeIdentity{
			Serial:        observed.Serial,
			ExpectedBytes: observed.ExpectedBytes,
		},
		cancel: cancel,
	}
	err := op.attachVolumeToVM(ctx, vmItem, vol, authority, guest, nil, acceptVolumeAdmission)
	assert.Equal(t, 1, guest.calls)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	de := errs.AsDomainError(err)
	assert.Equal(t, errs.CodeVolumeGuestNotReady, de.Code)
	assert.Equal(t, true, de.Details["vmm_attached"])
	stored, repoErr := op.Repos.Volume.Get(t.Context(), vol.ID)
	require.NoError(t, repoErr)
	assert.Equal(t, model.VolumeStatusAttached, stored.Status)
	require.NotNil(t, stored.VMID)
	assert.Equal(t, vmItem.ID, *stored.VMID)
	storedVM, repoErr := op.Repos.VM.Get(t.Context(), vmItem.ID)
	require.NoError(t, repoErr)
	if diff := cmp.Diff([]string{"prior-volume", vol.ID}, []string(storedVM.VolumeIDs)); diff != "" {
		t.Errorf("cancelled attachment binding (-want +got):\n%s", diff)
	}
}

func TestVolumeAttachLegacyCapacityRetainsBinding(t *testing.T) {
	op, vmItem, vol, observed, _ := volumeAttachFixture(t, model.VMStatusRunning)
	vol.SizeBytes = 4097
	observed.ExpectedBytes = 4097
	require.NoError(t, op.Repos.Volume.Upsert(t.Context(), vol))
	authority := &volumeAttachAuthority{
		result: jailer.VMVolumeResult{
			VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: observed.LaunchGeneration, Attached: true,
		},
		observations: []jailer.VMVolumeObservation{observed, observed},
	}
	guest := &volumeReadyGuest{forbidden: true}

	err := op.attachVolumeToVM(t.Context(), vmItem, vol, authority, guest, nil, acceptVolumeAdmission)

	require.Error(t, err)
	de := errs.AsDomainError(err)
	require.NotNil(t, de)
	assert.Equal(t, errs.CodeVMStateInvalid, de.Code)
	assert.Equal(t, errs.ClassConflict, de.Class)
	assert.Zero(t, guest.calls)
	stored, err := op.Repos.Volume.Get(t.Context(), vol.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.VMID)
	assert.Equal(t, vmItem.ID, *stored.VMID)
	assert.Equal(t, model.VolumeStatusAttached, stored.Status)
	assert.Equal(t, int64(4097), stored.SizeBytes)
	storedVM, err := op.Repos.VM.Get(t.Context(), vmItem.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"prior-volume", vol.ID}, []string(storedVM.VolumeIDs))
}

func acceptVolumeAdmission(context.Context, *model.VolumeItem) error { return nil }

// volumeAttachFixture supplies distinct caller labels and root-derived guest identity.
func volumeAttachFixture(t *testing.T, status model.VMStatus) (
	*Operation, *model.VMItem, *model.VolumeItem, jailer.VMVolumeObservation, *sqlx.DB,
) {
	t.Helper()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(t.Context(), "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	vmRepo, volumeRepo := vm.NewRepository(database), volume.NewRepository(database)
	vmItem := &model.VMItem{
		ID: "33333333333333333333333333333333", Name: "running-source", Status: status,
		VolumeIDs: []string{"prior-volume"}, NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID: "image", KernelID: "kernel", BinaryID: "firecracker", CloudInitMode: "off",
		VCPUCount: 1, MemSizeMiB: 128, DiskSizeMiB: 64,
	}
	vol := &model.VolumeItem{
		ID: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", Name: "named-data",
		SizeBytes: 4096, Format: model.VolumeFormatRaw, Status: model.VolumeStatusAvailable,
	}
	require.NoError(t, vmRepo.Upsert(t.Context(), vmItem))
	vmItem, err = vmRepo.Get(t.Context(), vmItem.ID)
	require.NoError(t, err)
	require.NotNil(t, vmItem)
	require.NoError(t, volumeRepo.Create(t.Context(), vol))
	op := &Operation{Repos: Repos{VM: vmRepo, Volume: volumeRepo}}
	observed := jailer.VMVolumeObservation{
		VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: 7, Attached: true,
		GuestDriveID: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		Serial:       "987654", ExpectedBytes: 4096, MountID: 29, SourceMajor: 1, SourceMinor: 2, SourceInode: 31,
	}
	return op, vmItem, vol, observed, database
}

func TestVolumeAttachCompletionRetainsBindingUntilExactReadiness(t *testing.T) {
	// Rationale: A root-attached drive must stay owned when the guest cannot use it or completion is deferred.
	for name, tc := range map[string]struct {
		status                                                                                                     model.VMStatus
		guestFailure, missingGuest, acquisitionFailure, changedGeneration, changedMount, initialGenerationMismatch bool
		observationFailure, shareable                                                                              bool
		wantError                                                                                                  bool
		wantGuestCalls                                                                                             int
	}{
		"guest readiness failure retains binding":          {guestFailure: true, wantError: true, wantGuestCalls: 1},
		"agent configuration absent":                       {missingGuest: true, wantError: true},
		"agent acquisition failed":                         {acquisitionFailure: true, wantError: true},
		"guest ready but launch generation changed":        {changedGeneration: true, wantError: true, wantGuestCalls: 1},
		"guest ready but mount identity changed":           {changedMount: true, wantError: true, wantGuestCalls: 1},
		"root generation changed before projection":        {initialGenerationMismatch: true, wantError: true},
		"root identity observation failed":                 {observationFailure: true, wantError: true},
		"paused staging defers guest readiness":            {status: model.VMStatusPaused, wantError: true},
		"running exact guest and root readiness":           {wantGuestCalls: 1},
		"shareable read-only retains available projection": {shareable: true, wantGuestCalls: 1},
		"stopped configuration remains supported":          {status: model.VMStatusStopped},
	} {
		t.Run(name, func(t *testing.T) {
			status := tc.status
			if status == "" {
				status = model.VMStatusRunning
			}
			op, vmItem, vol, observed, _ := volumeAttachFixture(t, status)
			if tc.shareable {
				vol.IsReadOnly, vol.IsShareable = true, true
				require.NoError(t, op.Repos.Volume.Upsert(t.Context(), vol))
			}
			fresh := observed
			if tc.changedGeneration {
				fresh.LaunchGeneration++
			}
			if tc.changedMount {
				fresh.MountID++
			}
			result := jailer.VMVolumeResult{
				VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: observed.LaunchGeneration, Attached: true,
			}
			if tc.initialGenerationMismatch {
				result.LaunchGeneration--
			}
			authority := &volumeAttachAuthority{
				result:       result,
				observations: []jailer.VMVolumeObservation{absentVolumeObservation(observed), observed, fresh},
			}
			if tc.observationFailure {
				authority.observations = authority.observations[:1]
				authority.observeErr = errors.New("root observation unavailable")
			}
			guestProbe := &volumeReadyGuest{
				identity:  model.PCIVolumeIdentity{Serial: observed.Serial, ExpectedBytes: observed.ExpectedBytes},
				forbidden: status != model.VMStatusRunning || tc.initialGenerationMismatch || tc.observationFailure,
			}
			var guest pciVolumeReadinessClient = guestProbe
			if tc.guestFailure {
				guestProbe.err = errs.New(
					errs.CodeVolumeGuestNotReady,
					"selected block device is absent",
				)
			}
			if tc.missingGuest {
				guest = nil
			}
			var guestErr error
			if tc.acquisitionFailure {
				guestErr = errors.New("vsock configuration read failed")
			}
			err := op.attachVolumeToVM(t.Context(), vmItem, vol, authority, guest, guestErr, acceptVolumeAdmission)
			assert.Equal(t, tc.wantGuestCalls, guestProbe.calls, "guest contact follows readiness admission")
			if tc.wantError {
				require.Error(t, err)
				de := errs.AsDomainError(err)
				require.NotNil(t, de)
				assert.Equal(t, errs.CodeVolumeGuestNotReady, de.Code)
				assert.Equal(t, errs.ClassRetryable, de.Class)
				assert.Equal(t, vol.ID, de.Entity)
				want := map[string]any{
					"vm_id": vmItem.ID, "vmm_attached": true, "guest_ready": false,
					"readiness_deferred": status == model.VMStatusPaused,
				}
				if tc.initialGenerationMismatch || tc.observationFailure {
					want = map[string]any{"vm_id": vmItem.ID, "guest_ready": false, "vmm_outcome_unknown": true}
				}
				if diff := cmp.Diff(want, de.Details); diff != "" {
					t.Errorf("partial completion details (-want +got):\n%s", diff)
				}
			} else {
				assert.NoError(t, err)
			}
			stored, repoErr := op.Repos.Volume.Get(t.Context(), vol.ID)
			require.NoError(t, repoErr)
			wantVol := *vol
			projectionConfirmed := !tc.initialGenerationMismatch && !tc.observationFailure
			if !tc.shareable && projectionConfirmed {
				wantVol.Status, wantVol.VMID = model.VolumeStatusAttached, &vmItem.ID
			}
			if diff := cmp.Diff(&wantVol, stored, volumeAttachCompare); diff != "" {
				t.Errorf("configured volume ownership (-want +got):\n%s", diff)
			}
			storedVM, repoErr := op.Repos.VM.Get(t.Context(), vmItem.ID)
			require.NoError(t, repoErr)
			wantVM := *vmItem
			if projectionConfirmed {
				wantVM.VolumeIDs = []string{"prior-volume", vol.ID}
			}
			if diff := cmp.Diff(&wantVM, storedVM, volumeAttachCompare); diff != "" {
				t.Errorf("configured VM volume set (-want +got):\n%s", diff)
			}
		})
	}
}

func TestVolumeAttachRootFailureDistinguishesAppliedFromUnknown(t *testing.T) {
	for name, tc := range map[string]struct{ unknown, absent, changedGeneration, missingAnchor bool }{
		"unknown root outcome":                          {unknown: true},
		"root observation proves absence":               {absent: true},
		"root observation proves attachment":            {},
		"attachment belongs to a later launch":          {unknown: true, changedGeneration: true},
		"lost acknowledgment without generation anchor": {unknown: true, missingAnchor: true},
	} {
		t.Run(name, func(t *testing.T) {
			op, vmItem, vol, observed, _ := volumeAttachFixture(t, model.VMStatusRunning)
			rootErr := errors.New("root transport closed before acknowledgment")
			authority := &volumeAttachAuthority{attachErr: rootErr}
			if !tc.missingAnchor {
				authority.observations = []jailer.VMVolumeObservation{absentVolumeObservation(observed)}
			}
			switch {
			case tc.changedGeneration:
				observed.LaunchGeneration++
				authority.observations = append(authority.observations, observed)
			case tc.unknown:
				authority.observeErr = errors.New("root transition remains unobservable")
			case tc.absent:
				authority.observations = append(authority.observations, absentVolumeObservation(observed))
			default:
				authority.observations = append(authority.observations, observed)
			}
			guest := &volumeReadyGuest{forbidden: true}
			err := op.attachVolumeToVM(t.Context(), vmItem, vol, authority, guest, nil, acceptVolumeAdmission)
			assert.Zero(t, guest.calls, "an unacknowledged root effect must not contact the guest")
			require.Error(t, err)
			assert.ErrorIs(t, err, rootErr)
			if !tc.absent {
				de := errs.AsDomainError(err)
				require.NotNil(t, de)
				assert.Equal(t, errs.CodeVolumeGuestNotReady, de.Code)
				if tc.unknown {
					assert.Equal(t, true, de.Details["vmm_outcome_unknown"])
					_, claimed := de.Details["vmm_attached"]
					assert.False(t, claimed, "unknown root fate cannot be claimed attached")
				} else {
					assert.Equal(t, true, de.Details["vmm_attached"])
				}
			}
			stored, repoErr := op.Repos.Volume.Get(t.Context(), vol.ID)
			require.NoError(t, repoErr)
			wantVol := *vol
			wantVM := *vmItem
			if !tc.unknown && !tc.absent {
				wantVol.Status, wantVol.VMID = model.VolumeStatusAttached, &vmItem.ID
				wantVM.VolumeIDs = []string{"prior-volume", vol.ID}
			}
			if diff := cmp.Diff(&wantVol, stored, volumeAttachCompare); diff != "" {
				t.Errorf("root-fate volume projection (-want +got):\n%s", diff)
			}
			storedVM, repoErr := op.Repos.VM.Get(t.Context(), vmItem.ID)
			require.NoError(t, repoErr)
			if diff := cmp.Diff(&wantVM, storedVM, volumeAttachCompare); diff != "" {
				t.Errorf("root-fate VM projection (-want +got):\n%s", diff)
			}
		})
	}
}

func TestVolumeAttachProjectionFailureRetryRepairsWithoutDuplicateBinding(t *testing.T) {
	// Rationale: A root effect survives a failed second projection; retry must repair rather than roll it back.
	op, vmItem, vol, observed, database := volumeAttachFixture(t, model.VMStatusRunning)
	vmRepo := op.Repos.VM
	_, err := database.ExecContext(
		t.Context(),
		`CREATE TRIGGER reject_attachment BEFORE UPDATE OF volume_ids ON vm_instances
		BEGIN SELECT RAISE(FAIL, 'reference projection rejected'); END`,
	)
	require.NoError(t, err)
	result := jailer.VMVolumeResult{
		VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: observed.LaunchGeneration, Attached: true,
	}
	authority := &volumeAttachAuthority{
		result: result, observations: []jailer.VMVolumeObservation{absentVolumeObservation(observed), observed},
	}
	guest := &volumeReadyGuest{forbidden: true}
	err = op.attachVolumeToVM(t.Context(), vmItem, vol, authority, guest, nil, acceptVolumeAdmission)
	assert.Zero(t, guest.calls, "failed projection must not contact the guest")
	require.Error(t, err)
	require.ErrorContains(t, errors.Unwrap(err), "update configured VM volumes")
	de := errs.AsDomainError(err)
	assert.Equal(t, errs.CodeDatabaseError, de.Code)
	assert.Equal(t, true, de.Details["vmm_attached"])
	assert.Equal(t, true, de.Details["projection_failed"])
	stored, repoErr := op.Repos.Volume.Get(t.Context(), vol.ID)
	require.NoError(t, repoErr)
	assert.Equal(t, model.VolumeStatusAvailable, stored.Status)
	assert.Nil(t, stored.VMID)
	storedVM, repoErr := vmRepo.Get(t.Context(), vmItem.ID)
	require.NoError(t, repoErr)
	if diff := cmp.Diff([]string{"prior-volume"}, []string(storedVM.VolumeIDs)); diff != "" {
		t.Errorf("failed VM projection must not change durable state (-want +got):\n%s", diff)
	}
	_, err = database.ExecContext(t.Context(), `DROP TRIGGER reject_attachment`)
	require.NoError(t, err)
	for _, attempt := range []string{"repair", "already complete"} {
		t.Run(attempt, func(t *testing.T) {
			currentVM, err := vmRepo.Get(t.Context(), vmItem.ID)
			require.NoError(t, err)
			currentVol, err := op.Repos.Volume.Get(t.Context(), vol.ID)
			require.NoError(t, err)
			authority.observations = []jailer.VMVolumeObservation{absentVolumeObservation(observed), observed, observed}
			guest := &volumeReadyGuest{identity: model.PCIVolumeIdentity{Serial: observed.Serial, ExpectedBytes: 4096}}
			assert.NoError(
				t,
				op.attachVolumeToVM(t.Context(), currentVM, currentVol, authority, guest, nil, acceptVolumeAdmission),
			)
			assert.Equal(t, 1, guest.calls)
			got, err := vmRepo.Get(t.Context(), vmItem.ID)
			require.NoError(t, err)
			if diff := cmp.Diff([]string{"prior-volume", vol.ID}, []string(got.VolumeIDs)); diff != "" {
				t.Errorf("retry VM binding (-want +got):\n%s", diff)
			}
		})
	}
}

func absentVolumeObservation(attached jailer.VMVolumeObservation) jailer.VMVolumeObservation {
	return jailer.VMVolumeObservation{
		VMID: attached.VMID, VolumeID: attached.VolumeID, LaunchGeneration: attached.LaunchGeneration,
	}
}

type volumeDetachAuthority struct {
	volumeAttachAuthority
	detachErr error
}

func (authority *volumeDetachAuthority) DetachVolume(context.Context, jailer.VMVolumeObservation) error {
	if authority.beforeAck != nil {
		authority.beforeAck()
	}
	return authority.detachErr
}

func TestLiveVolumeCompletionUsesCurrentRootStateBeforeProjection(t *testing.T) {
	for _, staleAttach := range []bool{true, false} {
		name := "detach acknowledgment arrives after later attach"
		if staleAttach {
			name = "attach acknowledgment arrives after later detach"
		}
		t.Run(name, func(t *testing.T) {
			op, vmItem, vol, attached, _ := volumeAttachFixture(t, model.VMStatusRunning)
			absent := absentVolumeObservation(attached)
			attach := &volumeAttachAuthority{
				result: jailer.VMVolumeResult{
					VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: attached.LaunchGeneration, Attached: true,
				},
				observations: []jailer.VMVolumeObservation{absent, attached, attached},
			}
			detach := &volumeDetachAuthority{volumeAttachAuthority: volumeAttachAuthority{
				observations: []jailer.VMVolumeObservation{absent},
			}}
			guest := &volumeReadyGuest{identity: model.PCIVolumeIdentity{
				Serial: attached.Serial, ExpectedBytes: attached.ExpectedBytes,
			}}
			var err error
			if staleAttach {
				attach.observations = []jailer.VMVolumeObservation{absent, absent}
				attach.beforeAck = func() {
					require.NoError(t, op.completeLiveVolumeDetach(t.Context(), detach, attached))
				}
				err = op.attachVolumeToVM(t.Context(), vmItem, vol, attach, guest, nil, acceptVolumeAdmission)
				require.ErrorContains(t, err, "detached before attachment could be recorded")
				assert.Zero(t, guest.calls)
				assertVolumeBinding(t, op, vmItem, vol, false)
				return
			}
			require.NoError(t, op.Repos.Volume.AttachConfiguredVolumes(t.Context(), vmItem.ID,
				[]string{vol.ID}, acceptVolumeAdmission))
			detach.observations = []jailer.VMVolumeObservation{attached}
			detach.beforeAck = func() {
				require.NoError(t,
					op.attachVolumeToVM(t.Context(), vmItem, vol, attach, guest, nil, acceptVolumeAdmission))
			}
			err = op.completeLiveVolumeDetach(t.Context(), detach, attached)
			require.ErrorContains(t, err, "VMM volume is attached")
			assert.Equal(t, 1, guest.calls)
			assertVolumeBinding(t, op, vmItem, vol, true)
		})
	}
}

func TestLiveVolumeDetachLostAckRequiresSameGenerationAbsence(t *testing.T) {
	for _, sameGeneration := range []bool{true, false} {
		name := "detached in the selected launch"
		if !sameGeneration {
			name = "absence in a later launch"
		}
		t.Run(name, func(t *testing.T) {
			op, vmItem, vol, attached, _ := volumeAttachFixture(t, model.VMStatusRunning)
			require.NoError(t, op.Repos.Volume.AttachConfiguredVolumes(t.Context(), vmItem.ID,
				[]string{vol.ID}, acceptVolumeAdmission))
			absent := absentVolumeObservation(attached)
			if !sameGeneration {
				absent.LaunchGeneration++
			}
			rootErr := errors.New("root transport closed before acknowledgment")
			detach := &volumeDetachAuthority{
				volumeAttachAuthority: volumeAttachAuthority{observations: []jailer.VMVolumeObservation{absent}},
				detachErr:             rootErr,
			}
			err := op.completeLiveVolumeDetach(t.Context(), detach, attached)
			require.ErrorIs(t, err, rootErr)
			if sameGeneration {
				assert.ErrorContains(t, err, "VMM volume is detached")
			} else {
				domain := errs.AsDomainError(err)
				require.NotNil(t, domain)
				assert.ErrorContains(t, domain, "VMM detach outcome is unconfirmed")
				assert.ErrorContains(t, domain.Unwrap(), "VM launch generation changed")
			}
			assertVolumeBinding(t, op, vmItem, vol, !sameGeneration)
		})
	}
}

func assertVolumeBinding(t *testing.T, op *Operation, vmItem *model.VMItem, vol *model.VolumeItem, attached bool) {
	t.Helper()
	wantVolume, wantVM := *vol, *vmItem
	if attached {
		wantVolume.Status, wantVolume.VMID = model.VolumeStatusAttached, &vmItem.ID
		wantVM.VolumeIDs = []string{"prior-volume", vol.ID}
	}
	storedVolume, err := op.Repos.Volume.Get(t.Context(), vol.ID)
	require.NoError(t, err)
	if diff := cmp.Diff(&wantVolume, storedVolume, volumeAttachCompare); diff != "" {
		t.Errorf("configured volume owner (-want +got):\n%s", diff)
	}
	storedVM, err := op.Repos.VM.Get(t.Context(), vmItem.ID)
	require.NoError(t, err)
	if diff := cmp.Diff(&wantVM, storedVM, volumeAttachCompare); diff != "" {
		t.Errorf("configured VM volumes (-want +got):\n%s", diff)
	}
}

func TestLiveVolumeAttachChecksRemovalFenceBeforeObservingCompletion(t *testing.T) {
	op, vmItem, vol, attached, _ := volumeAttachFixture(t, model.VMStatusRunning)
	rootErr := errors.New("root removal result uncertain")
	attach := &volumeAttachAuthority{
		result: jailer.VMVolumeResult{
			VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: attached.LaunchGeneration, Attached: true,
		},
		observations: []jailer.VMVolumeObservation{absentVolumeObservation(attached), attached},
		beforeAck: func() {
			removeErr := op.removeVolume(t.Context(), vol, false, observeVolumeRemovalStopped,
				func(context.Context, string) error { return rootErr })
			require.ErrorIs(t, removeErr, rootErr)
		},
	}
	err := op.attachVolumeToVM(t.Context(), vmItem, vol, attach, nil, nil, acceptVolumeAdmission)
	require.Error(t, err)
	require.ErrorContains(t, errors.Unwrap(err), "volume removal is pending")
	assert.Len(t, attach.observations, 1, "pending removal must prevent root completion observation")
	assertVolumeBinding(t, op, vmItem, vol, false)
}

func TestLiveVolumeProjectionObservesWhileHoldingWriter(t *testing.T) {
	op, vmItem, vol, attached, database := volumeAttachFixture(t, model.VMStatusRunning)
	peer := volumeRemovalPeer(t, database)
	attach := &volumeAttachAuthority{
		result: jailer.VMVolumeResult{
			VMID: vmItem.ID, VolumeID: vol.ID, LaunchGeneration: attached.LaunchGeneration, Attached: true,
		},
		observations: []jailer.VMVolumeObservation{absentVolumeObservation(attached), attached, attached},
	}
	attach.beforeAck = func() {
		attach.beforeObserve = func() {
			attach.beforeObserve = nil
			// Simulate an already-dispatched detach trying to publish while attach observes root state.
			err := peer.Repos.Volume.DetachConfiguredVolume(t.Context(), vmItem.ID, vol.ID, nil)
			require.ErrorContains(t, err, "acquire configured volume writer")
		}
	}
	guest := &volumeReadyGuest{identity: model.PCIVolumeIdentity{
		Serial: attached.Serial, ExpectedBytes: attached.ExpectedBytes,
	}}
	require.NoError(t, op.attachVolumeToVM(t.Context(), vmItem, vol, attach, guest, nil, acceptVolumeAdmission))
	assertVolumeBinding(t, op, vmItem, vol, true)
}

func TestConfiguredVolumeRelaunchUsesWriterSelectionAndProtectsProjection(t *testing.T) {
	op, vmItem, vol, _, database := volumeAttachFixture(t, model.VMStatusStopped)
	peer := volumeRemovalPeer(t, database)
	ctx := t.Context()
	clean := *vmItem
	clean.VolumeIDs = nil
	require.NoError(t, op.Repos.VM.Upsert(ctx, &clean))
	require.NoError(
		t,
		peer.Repos.Volume.AttachConfiguredVolumes(ctx, vmItem.ID, []string{vol.ID}, acceptVolumeAdmission),
	)

	require.NoError(t, op.Repos.Volume.RelaunchConfiguredVM(ctx, vmItem.ID, func(
		ctx context.Context, status model.VMStatus, volumes []*model.VolumeItem,
	) (*model.VMItem, error) {
		require.Equal(t, model.VMStatusStopped, status)
		require.Len(t, volumes, 1)
		assert.Equal(t, vol.ID, volumes[0].ID)
		assert.Equal(t, vol.SizeBytes, volumes[0].SizeBytes)
		contender, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		err := peer.Repos.Volume.DetachConfiguredVolume(contender, vmItem.ID, vol.ID, func(context.Context) error {
			t.Error("configuration writer admitted detach before launch projection")
			return nil
		})
		require.Error(t, err)
		launched := clean
		launched.PID, launched.Status = 12345, model.VMStatusRunning
		return &launched, nil
	}, func(context.Context) error { return nil }))

	stored, err := op.Repos.VM.Get(ctx, vmItem.ID)
	require.NoError(t, err)
	assert.Equal(t, model.VMStatusRunning, stored.Status)
	assert.Equal(t, 12345, stored.PID)
	assert.Equal(t, []string{vol.ID}, []string(stored.VolumeIDs))
}
