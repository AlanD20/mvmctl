package jailer

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/instancerecord"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

func TestSnapshotRestoreReceiptRequiresConfirmedExactResult(t *testing.T) {
	record := testActiveInstanceRecord(false)
	record.networkPlacement, record.launch.networkPlacement =
		model.VMNetworkPlacementNetworkless, model.VMNetworkPlacementNetworkless
	snapshotID, driveID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	record.launch.snapshotID = snapshotID
	request := VMSnapshotRestoreRequest{VMID: record.vmID, SnapshotID: snapshotID, RecoverOnly: true}
	_, err := readSnapshotRestoreReceipt(record, request)
	require.ErrorContains(t, err, "no matching confirmed active result")

	launch := launchReceipt(record)
	release := record.launch.release
	want := model.SnapshotRestoreResult{
		VMID: launch.VMID, PID: launch.PID, StartTimeTicks: launch.StartTimeTicks,
		LaunchGeneration: launch.LaunchGeneration,
		Configuration: model.SnapshotCaptureResult{
			SnapshotID: snapshotID, SourceVMID: strings.Repeat("c", 32), Mode: "disks", Paused: true,
			RootfsBytes: managedVMRootfsMinBytes, VCPUCount: 1, MemSizeMiB: 256,
			NetworkPlacement: record.networkPlacement, ReleaseVersion: release.version,
			ReleaseArchitecture: release.architecture, FirecrackerSHA256: release.firecrackerSHA256,
			JailerSHA256: release.jailerSHA256,
		},
		Volumes: []model.SnapshotRestoredVolume{{
			ID: crypto.VolumeID(record.vmID+"-"+driveID, snapshotID), GuestDriveID: driveID,
			Bytes: 4096, CacheType: model.CacheTypeWriteback,
		}},
	}
	record.launch.snapshotRestoreReceipt, err = encodeSnapshotRestoreReceipt(t.Context(), want)
	require.NoError(t, err)
	raw, err := encodeInstanceRecord(record)
	require.NoError(t, err)
	reopened, err := decodeInstanceRecord(raw)
	require.NoError(t, err)
	got, err := readSnapshotRestoreReceipt(reopened, request)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	cleaning, err := beginInstanceCleanup(testInstanceCaller(), reopened)
	require.NoError(t, err)
	raw, err = encodeInstanceRecord(cleaning)
	require.NoError(t, err)
	admitted, err := instancerecord.DecodeCleaning(raw, testAuthorityUID, record.vmID)
	require.NoError(t, err)
	assert.Equal(t, snapshotID, admitted.Launch.SnapshotID)
	assert.Equal(t, record.launch.snapshotRestoreReceipt, admitted.Launch.SnapshotRestoreReceipt)

	request.Resume = true
	_, err = readSnapshotRestoreReceipt(reopened, request)
	require.ErrorContains(t, err, "requested state")

	request.Resume = false
	reopened.launchGeneration++
	_, err = readSnapshotRestoreReceipt(reopened, request)
	require.ErrorContains(t, err, "no longer matches root authority")
}

func TestSnapshotCaptureOutcomeKeepsResumeEvidence(t *testing.T) {
	for _, outcome := range []string{snapshotResumeUnattempted, snapshotResumeUnknown, snapshotResumeConfirmed} {
		t.Run(outcome, func(t *testing.T) {
			failure := errors.New("capture completion did not synchronize")
			got := snapshotCaptureOutcomeError(snapshotCaptureProgress{
				SnapshotID: "capture", Stage: "complete", VMState: "unknown", Published: true, ResumeOutcome: outcome,
			}, failure)
			require.ErrorIs(t, got, failure)
			assert.Equal(t, outcome, errs.AsDomainError(got).Details["resume_outcome"])
		})
	}
}
