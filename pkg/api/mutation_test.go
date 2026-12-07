package api

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	networkservice "mvmctl/internal/service/network"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func TestSyncManagedNetworksRetainsAcknowledgementAcrossLocalFailure(t *testing.T) {
	localErr := errs.New(errs.CodeDatabaseError, "could not project network")
	items := []*model.NetworkItem{{ID: "one"}, {ID: "two"}, {ID: "three"}}
	var attempted []string
	completed, err := syncManagedNetworks(t.Context(), items,
		func(_ context.Context, item *model.NetworkItem) (networkservice.ManagedNetworkResult, error) {
			attempted = append(attempted, item.ID)
			receipt := networkservice.ManagedNetworkResult{NetworkID: item.ID}
			if item.ID == "two" {
				return receipt, localErr
			}
			return receipt, nil
		})
	require.ErrorIs(t, err, localErr)
	var batch *results.MutationBatchError
	require.ErrorAs(t, err, &batch)
	want := []results.MutationOutcome{
		{ID: "one", Effect: results.MutationAcknowledged},
		{ID: "two", Effect: results.MutationAcknowledged, Err: localErr},
	}
	if diff := cmp.Diff(want, batch.Outcomes, cmp.Comparer(sameMutationErrors)); diff != "" {
		t.Errorf("sync target outcome mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"one", "two"}, attempted); diff != "" {
		t.Errorf("mutation continued after failure (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]map[string]int{
		"one": {"verified": 1, "added": 0, "orphaned": 0},
	}, completed); diff != "" {
		t.Errorf("completed sync mismatch (-want +got):\n%s", diff)
	}
}

func TestPruneVMTargetsRetainsEachFailureAndContinues(t *testing.T) {
	rootErr := errs.New(errs.CodeVMCgroupCleanupFailed, "could not verify first VM cleanup", errs.WithEntity("id-a"))
	localErr := errs.New(errs.CodeDatabaseError, "could not update second VM projection", errs.WithEntity("id-b"))
	vmA := &model.VMItem{ID: "id-a", Name: "vm-a"}
	vmB := &model.VMItem{ID: "id-b", Name: "vm-b"}
	vmC := &model.VMItem{ID: "id-c", Name: "vm-c"}
	vmD := &model.VMItem{ID: "id-d", Name: "vm-d"}
	removed, outcomes, err := pruneVMTargets(t.Context(), []*model.VMItem{vmA, vmB, vmC, vmD}, false, true,
		func(_ context.Context, vm *model.VMItem) *errs.BatchResult {
			switch vm.Name {
			case "vm-a":
				return &errs.BatchResult{Items: []errs.OperationResult{
					{Status: "error", Item: vmA, Exception: rootErr},
				}}
			case "vm-b":
				return &errs.BatchResult{Items: []errs.OperationResult{
					{Status: "error", Item: vmB, EffectAcknowledged: true, Exception: localErr},
				}}
			case "vm-c":
				return &errs.BatchResult{Items: []errs.OperationResult{{Status: "success", Item: vmC}}}
			default:
				return &errs.BatchResult{Items: []errs.OperationResult{{Status: "skipped", Item: vmD}}}
			}
		})
	require.ErrorIs(t, err, rootErr)
	require.ErrorIs(t, err, localErr)
	if diff := cmp.Diff([]string{"vm-c"}, removed); diff != "" {
		t.Errorf("verified VM removals mismatch (-want +got):\n%s", diff)
	}
	want := mutationOutcomes{
		{ID: "id-a", Name: "vm-a", Effect: results.MutationUnknown, Err: rootErr},
		{ID: "id-b", Name: "vm-b", Effect: results.MutationAcknowledged, Err: localErr},
		{ID: "id-c", Name: "vm-c", Effect: results.MutationAcknowledged},
	}
	if diff := cmp.Diff(want, outcomes, cmp.Comparer(sameMutationErrors)); diff != "" {
		t.Errorf("VM prune target outcome mismatch (-want +got):\n%s", diff)
	}
	report := cachePruneReport{}
	report.collect("vm", removed, outcomes, err)
	pruned, pruneErr := report.failure(false, "VM prune failed before later cleanup")
	var domain *errs.DomainError
	require.ErrorAs(t, pruneErr, &domain)
	wantFailures := []results.CachePruneFailure{
		{
			Resource: "vm", TargetID: "id-a", Effect: results.MutationUnknown,
			Code: rootErr.Code, Class: rootErr.Class, Message: rootErr.Message, Op: rootErr.Op, Entity: "id-a",
		},
		{
			Resource: "vm", TargetID: "id-b", Effect: results.MutationAcknowledged,
			Code: localErr.Code, Class: localErr.Class, Message: localErr.Message, Op: localErr.Op, Entity: "id-b",
		},
	}
	if diff := cmp.Diff(wantFailures, domain.Details["failures"]); diff != "" {
		t.Errorf("cache failure details mismatch (-want +got):\n%s", diff)
	}
	wantPruned := model.PruneAllResult{
		PrunedIDs: []string{"vm-c", "vm-b"}, FailedIDs: []string{"vm-a", "vm-b"}, EffectAcknowledged: true,
	}
	if diff := cmp.Diff(wantPruned, *pruned); diff != "" {
		t.Errorf("cache prune response mismatch (-want +got):\n%s", diff)
	}
	op := &Operation{CacheDir: "/selected-cache"}
	wantClean := &model.CleanResult{PruneResult: wantPruned, CacheDir: "/selected-cache"}
	if diff := cmp.Diff(wantClean, op.cacheCleanResult(pruned)); diff != "" {
		t.Errorf("cache clean response mismatch (-want +got):\n%s", diff)
	}
}

func sameMutationErrors(a, b error) bool { return a == b }
