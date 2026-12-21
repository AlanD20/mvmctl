package model_test

import (
	"database/sql/driver"
	"math"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
)

func TestNewVMCgroupLimits_DerivesDeterministicEnvelope(t *testing.T) {
	got, err := model.NewVMCgroupLimits(2, 512, model.VMCgroupPolicy{
		VMMHeadroomMiB: 128,
		CPUWeight:      100,
		PIDsMax:        256,
		SwapMaxBytes:   0,
	})
	require.NoError(t, err)
	want := model.VMCgroupLimits{
		PolicyVersion:      2,
		CPUQuotaMicros:     200000,
		CPUPeriodMicros:    100000,
		CPUWeight:          100,
		MemoryHighBytes:    640 * 1024 * 1024,
		MemoryMaxBytes:     0,
		MemoryMaxUnlimited: true,
		SwapMaxBytes:       0,
		PIDsMax:            256,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("derived cgroup limits mismatch (-want +got):\n%s", diff)
	}
}

func TestVMCgroupLimits_SQLRoundTrip(t *testing.T) {
	want, err := model.NewVMCgroupLimits(4, 1024, model.VMCgroupPolicy{
		VMMHeadroomMiB: 128, CPUWeight: 250, PIDsMax: 512, SwapMaxBytes: 0,
	})
	require.NoError(t, err)
	value, err := want.Value()
	require.NoError(t, err)
	encoded, ok := value.([]byte)
	require.True(t, ok)

	for name, source := range map[string]any{"bytes": encoded, "string": string(encoded)} {
		t.Run(name, func(t *testing.T) {
			var got model.VMCgroupLimits
			require.NoError(t, got.Scan(source))
			assert.Equal(t, want, got)
		})
	}

	var got model.VMCgroupLimits
	require.NoError(t, got.Scan(nil))
	assert.Equal(t, model.VMCgroupLimits{}, got)
	assert.Error(t, got.Scan(driver.Value(int64(1))))
}

func TestSnapshotExtraConfig_PreservesCgroupEnvelope(t *testing.T) {
	wantLimits, err := model.NewVMCgroupLimits(3, 768, model.VMCgroupPolicy{
		VMMHeadroomMiB: 128, CPUWeight: 100, PIDsMax: 256, SwapMaxBytes: 0,
	})
	require.NoError(t, err)
	want := model.SnapshotExtraConfig{BootArgs: "quiet", CgroupLimits: wantLimits}
	value, err := want.Value()
	require.NoError(t, err)

	var got model.SnapshotExtraConfig
	require.NoError(t, got.Scan(value))
	assert.Equal(t, want, got)
}

func TestNewVMCgroupLimitsChecksMemoryBeforeConvertingToBytes(t *testing.T) {
	const largestHeadroomMiB = math.MaxInt64/(1<<20) - 512
	policy := model.VMCgroupPolicy{CPUWeight: 100, PIDsMax: 256}
	noHeadroom, err := model.NewVMCgroupLimits(1, 512, policy)
	require.NoError(t, err)
	require.Equal(t, int64(512<<20), noHeadroom.MemoryHighBytes)
	require.True(t, noHeadroom.MemoryMaxUnlimited)
	require.Zero(t, noHeadroom.SwapMaxBytes)

	policy.VMMHeadroomMiB = largestHeadroomMiB
	largest, err := model.NewVMCgroupLimits(1, 512, policy)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64)&^int64((1<<20)-1), largest.MemoryHighBytes)

	for _, headroom := range []int64{largestHeadroomMiB + 1, math.MaxInt64, -1} {
		policy.VMMHeadroomMiB = headroom
		limits, err := model.NewVMCgroupLimits(1, 512, policy)
		require.Error(t, err, "headroom %d MiB", headroom)
		require.Equal(t, model.VMCgroupLimits{}, limits)
	}
}
