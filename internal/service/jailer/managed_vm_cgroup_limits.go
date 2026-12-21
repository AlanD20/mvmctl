package jailer

import (
	"context"
	"fmt"

	"mvmctl/internal/lib/model"
)

func validateManagedVMCgroupLimits(limits model.VMCgroupLimits) error {
	if err := limits.Validate(); err != nil {
		return instanceAtomicError(err.Error(), err)
	}
	return nil
}

func verifyManagedVMCgroupLimits(
	ctx context.Context,
	deps managedVMCgroupDeps,
	leafFD int,
	leaf managedVMCgroupIdentity,
	want model.VMCgroupLimits,
) error {
	cpuMax, err := readManagedVMCgroupCPUMax(ctx, deps, leafFD, leaf)
	if err != nil {
		return err
	}
	wantCPUMax := managedVMCgroupCPUMax{
		quotaMicros:  uint64(want.CPUQuotaMicros),
		periodMicros: uint64(want.CPUPeriodMicros),
	}
	if cpuMax != wantCPUMax {
		return managedVMCgroupLimitMismatch("cpu.max")
	}
	cpuWeight, err := readManagedVMCgroupCPUWeight(ctx, deps, leafFD, leaf)
	if err != nil {
		return err
	}
	if cpuWeight != uint64(want.CPUWeight) {
		return managedVMCgroupLimitMismatch("cpu.weight")
	}
	memoryHigh, err := readManagedVMCgroupMemoryHigh(ctx, deps, leafFD, leaf)
	if err != nil {
		return err
	}
	if memoryHigh != uint64(want.MemoryHighBytes) {
		return managedVMCgroupLimitMismatch("memory.high")
	}
	if err := requireManagedVMCgroupMemoryMaxUnlimited(ctx, deps, leafFD, leaf); err != nil {
		return err
	}
	swapMax, err := readManagedVMCgroupMemorySwapMax(ctx, deps, leafFD, leaf)
	if err != nil {
		return err
	}
	if swapMax != uint64(want.SwapMaxBytes) {
		return managedVMCgroupLimitMismatch("memory.swap.max")
	}
	pidsMax, err := readManagedVMCgroupPIDsMax(ctx, deps, leafFD, leaf)
	if err != nil {
		return err
	}
	if pidsMax != uint64(want.PIDsMax) {
		return managedVMCgroupLimitMismatch("pids.max")
	}
	return nil
}

func managedVMCgroupLimitMismatch(control string) error {
	return instanceAtomicError(fmt.Sprintf("%s control does not match launch intent", control), nil)
}
