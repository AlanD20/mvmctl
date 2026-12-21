package jailer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

func TestVMCgroupObserveRetainsActiveGenerationAndProcess(t *testing.T) {
	for _, name := range []string{"active process", "locator changes while sampling", "foreign caller"} {
		t.Run(name, func(t *testing.T) {
			record := testActiveInstanceRecord(false)
			runtime := newRuntimeStatusFixture(t, record)
			cgroup := newManagedVMCgroupTestFixture(t)
			limits := testManagedVMCgroupLimits()
			cgroup.addVMLeafWithLimits(record.vmID, limits)
			cgroup.setMembership(record.vmID, fmt.Sprintf("%d\n", record.launch.process.pid))
			addObservedCgroupUsageFiles(t, cgroup.vmLeafPath(record.vmID))

			vmLocked := false
			runtime.tree.onVMAcquire = func(context.Context, authorityfs.VMKey) { vmLocked = true }
			runtime.tree.onVMRelease = func(context.Context, authorityfs.VMKey) error {
				vmLocked = false
				return nil
			}
			deps := cgroup.deps()
			openAt2 := deps.openAt2
			deps.openAt2 = func(ctx context.Context, parent int, control string, how *unix.OpenHow) (int, error) {
				if control == "cpu.stat" {
					assert.True(t, vmLocked, "a restart must wait for the cgroup usage sample to finish")
					assert.Empty(t, runtime.pidCloses, "the admitted process pidfd must remain open during the sample")
					if name == "locator changes while sampling" {
						locator := record.launch.process
						locator.startTimeTicks++
						runtime.locators[locator.pid] = locator
					}
				}
				return openAt2(ctx, parent, control, how)
			}
			server := &VMCgroupObserveServer{
				authority: runtime.authority, recovery: runtime.recovery, identity: runtime.identity, deps: deps,
			}
			caller := RuntimeStatusCaller{UID: testAuthorityUID, GID: testAuthorityGID}
			if name == "foreign caller" {
				caller.UID++
			}
			got, err := server.Observe(
				t.Context(),
				caller,
				VMCgroupObserveRequest{VMID: record.vmID, Requested: limits},
			)
			assert.False(t, vmLocked, "observation must release its VM lock")
			if name == "foreign caller" {
				require.Error(t, err)
				domainErr := errs.AsDomainError(err)
				require.NotNil(t, domainErr)
				assert.Equal(t, errs.CodeUnauthorized, domainErr.Code)
				return
			}
			assert.Equal(t, []int{record.launch.process.pid}, runtime.pidCloses)
			if name == "locator changes while sampling" {
				require.Error(t, err)
				domainErr := errs.AsDomainError(err)
				require.NotNil(t, domainErr)
				assert.Equal(t, errs.CodeProcessError, domainErr.Code)
				assert.Equal(t, "unavailable", domainErr.Details["runtime_status"])
				return
			}

			require.NoError(t, err)
			want := model.VMCgroupState{
				Path:      filepath.Join("/sys/fs/cgroup/mvmctl", record.vmID),
				Requested: limits, Actual: &limits,
				Usage:  &model.VMCgroupUsage{CPUUsageMicros: 901, MemoryBytes: 4096, PIDsCurrent: 1},
				Status: model.VMCgroupEnforcementEnforced,
			}
			if diff := cmp.Diff(want, got.State); diff != "" {
				t.Errorf("active cgroup state (-want +got):\n%s", diff)
			}
		})
	}
}
