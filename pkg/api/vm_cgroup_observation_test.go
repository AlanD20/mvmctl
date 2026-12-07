package api

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

func TestInspectVMCgroupUsesReconciledStatus(t *testing.T) {
	const id = "00000000000000000000000000000001"
	limits := model.VMCgroupLimits{PolicyVersion: model.VMCgroupPolicyVersion, CPUWeight: 100}
	probeErr := errs.New(errs.CodeUnauthorized, "unable to verify current VM cgroup")
	tests := map[string]struct {
		status model.VMStatus
		pid    int
		err    error
		want   model.VMCgroupEnforcementStatus
	}{
		"running with absent PID mirror": {status: model.VMStatusRunning, want: model.VMCgroupEnforcementEnforced},
		"paused with stale PID mirror": {
			status: model.VMStatusPaused, pid: 2147483647, want: model.VMCgroupEnforcementEnforced,
		},
		"running with unavailable evidence": {
			status: model.VMStatusRunning, err: probeErr, want: model.VMCgroupEnforcementUnavailable,
		},
		"stopped with stale PID mirror": {
			status: model.VMStatusStopped, pid: 2147483647, want: model.VMCgroupEnforcementInactive,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			item := &model.VMItem{ID: id, PID: tc.pid, Status: tc.status, CgroupLimits: limits}
			want := model.VMCgroupState{
				Path: "/sys/fs/cgroup/mvmctl/" + id, Requested: limits, Status: tc.want,
			}
			if tc.want == model.VMCgroupEnforcementEnforced {
				want.Actual = &limits
				want.Usage = &model.VMCgroupUsage{CPUUsageMicros: 123}
			}
			if tc.err != nil {
				want.Mismatches = []string{tc.err.Error()}
			}
			got := inspectVMCgroup(t.Context(), item, func(
				_ context.Context, request jailer.VMCgroupObserveRequest,
			) (jailer.VMCgroupObserveResult, error) {
				if tc.want == model.VMCgroupEnforcementInactive {
					t.Fatal("inactive VM must not request a usage sample")
				}
				assert.Equal(t, id, request.VMID)
				if diff := cmp.Diff(limits, request.Requested); diff != "" {
					t.Errorf("requested resource intent (-want +got):\n%s", diff)
				}
				if tc.err != nil {
					return jailer.VMCgroupObserveResult{}, tc.err
				}
				return jailer.VMCgroupObserveResult{State: model.VMCgroupState{
					Path: "/sys/fs/cgroup/mvmctl/" + request.VMID, Requested: request.Requested,
					Status: model.VMCgroupEnforcementEnforced, Actual: &request.Requested,
					Usage: &model.VMCgroupUsage{CPUUsageMicros: 123},
				}}, nil
			})
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("inspected cgroup state (-want +got):\n%s", diff)
			}
		})
	}
}
