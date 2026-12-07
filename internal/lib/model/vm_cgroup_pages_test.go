package model

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVMCgroupLimitsReadmitExactMemoryPagesOnTheDestination(t *testing.T) {
	limits := VMCgroupLimits{
		PolicyVersion: 2, CPUQuotaMicros: 100000, CPUPeriodMicros: 100000, CPUWeight: 100, PIDsMax: 256,
		MemoryHighBytes: 512 << 20, MemoryMaxUnlimited: true, SwapMaxBytes: 4096,
	}
	require.NoError(t, limits.validate(4096))
	require.ErrorContains(t, limits.validate(65536), "cgroup_swap_max_bytes")
	require.ErrorContains(t, limits.validate(65536), "65536")

	limits.SwapMaxBytes = 65536
	require.NoError(t, limits.validate(65536))
	limits.MemoryHighBytes += 4096
	require.NoError(t, limits.validate(4096))
	require.ErrorContains(t, limits.validate(65536), "memory.high")
}

func TestVMCgroupLimitsRejectTheKernelUnlimitedSentinelForFiniteControls(t *testing.T) {
	const pageSize = 4096
	const unlimited = (math.MaxInt64 / pageSize) * pageSize
	limits := VMCgroupLimits{
		PolicyVersion: 2, CPUQuotaMicros: 100000, CPUPeriodMicros: 100000, CPUWeight: 100, PIDsMax: 256,
		MemoryHighBytes: unlimited - pageSize, MemoryMaxUnlimited: true, SwapMaxBytes: unlimited - pageSize,
	}
	require.NoError(t, limits.validate(pageSize))
	limits.SwapMaxBytes = unlimited
	require.ErrorContains(t, limits.validate(pageSize), "cgroup_swap_max_bytes")
	limits.SwapMaxBytes = 0
	limits.MemoryHighBytes = unlimited
	require.ErrorContains(t, limits.validate(pageSize), "memory.high")
}
