package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

const vmCreateCleanupTimeout = 30 * time.Second

type vmCreateCleanupStatus string

const (
	vmCreateCleaned            vmCreateCleanupStatus = "cleaned"
	vmCreateLocalCleanupFailed vmCreateCleanupStatus = "local_cleanup_failed"
	vmCreateCleanupUnconfirmed vmCreateCleanupStatus = "unconfirmed"
	vmCreateCleanupSkipped     vmCreateCleanupStatus = "skipped"
)

func vmCreateFailedCleanupStatus(rootClear bool) vmCreateCleanupStatus {
	if rootClear {
		return vmCreateLocalCleanupFailed
	}
	return vmCreateCleanupUnconfirmed
}

type vmCreateResult struct {
	idx           int
	vmID          string
	vm            *model.VMItem
	receipt       jailer.VMLaunchResult
	cleanup       vmCreateCleanupStatus
	mayUseNoCloud bool
	err           error
}

// These selectors describe attempted effects, not authority to remove resources.
type vmCreateFailure struct {
	VMID    string                `json:"vm_id"`
	Name    string                `json:"name"`
	Cleanup vmCreateCleanupStatus `json:"cleanup_status,omitempty"`
	Errors  []vmCreateCause       `json:"errors"`
}

type vmCreateRollback struct {
	VMID    string                `json:"vm_id"`
	Name    string                `json:"name"`
	Status  vmCreateCleanupStatus `json:"status"`
	Code    string                `json:"code"`
	Message string                `json:"message"`
	Errors  []vmCreateCause       `json:"errors,omitempty"`
}

// Match the structured error envelope without exposing DomainError.Err to JSON.
type vmCreateCause struct {
	Code    errs.Code      `json:"code"`
	Class   errs.Class     `json:"class"`
	Message string         `json:"message"`
	Op      string         `json:"op,omitempty"`
	Entity  string         `json:"entity,omitempty"`
	Details map[string]any `json:"details"`
}

type vmCreateOutcome struct {
	createdVMs       []*model.VMItem
	receipts         map[string]jailer.VMLaunchResult
	noCloudConsumers map[string]struct{}
	failures         []vmCreateFailure
	rollback         []vmCreateRollback
	causes           []error
	messages         []string
}

func collectVMCreateResults(
	names []string, results <-chan vmCreateResult, atomic bool, cancel context.CancelFunc,
) vmCreateOutcome {
	ordered := make([]vmCreateResult, len(names))
	primary := -1
	for range names {
		result := <-results
		ordered[result.idx] = result
		if atomic && primary == -1 && result.err != nil {
			primary = result.idx
			cancel()
		}
	}
	outcome := vmCreateOutcome{
		receipts:         make(map[string]jailer.VMLaunchResult),
		noCloudConsumers: make(map[string]struct{}),
	}
	if primary >= 0 {
		outcome.recordCreateCause(names[primary], ordered[primary].err)
	}
	for idx, result := range ordered {
		if result.err == nil || result.mayUseNoCloud {
			outcome.noCloudConsumers[result.vmID] = struct{}{}
		}
		if result.err == nil {
			outcome.createdVMs = append(outcome.createdVMs, result.vm)
			outcome.receipts[result.vmID] = result.receipt
			continue
		}
		outcome.failures = append(outcome.failures, vmCreateFailure{
			VMID: result.vmID, Name: names[idx], Cleanup: result.cleanup, Errors: vmCreateCauses(result.err),
		})
		if idx != primary {
			outcome.recordCreateCause(names[idx], result.err)
		}
	}
	return outcome
}

func (outcome *vmCreateOutcome) recordCreateCause(name string, err error) {
	outcome.causes = append(outcome.causes, err)
	outcome.messages = append(outcome.messages, fmt.Sprintf("%s: %v", name, err))
}

func (outcome *vmCreateOutcome) recordRollback(target *model.VMItem, result errs.OperationResult) {
	vm, ok := result.Item.(*model.VMItem)
	if !ok || vm == nil || vm.ID != target.ID {
		result = errs.OperationResult{
			Status:    string(errs.StatusError),
			Code:      string(errs.CodeVMAtomicFailed),
			Message:   "no cleanup acknowledgement for the exact VM",
			Exception: result.Exception,
		}
	}
	if result.IsError() {
		outcome.causes = append(outcome.causes, result.ToError())
	}
	status := vmCreateCleaned
	if result.Status != string(errs.StatusSuccess) {
		status = vmCreateFailedCleanupStatus(result.EffectAcknowledged)
	}
	outcome.rollback = append(outcome.rollback, vmCreateRollback{
		VMID: target.ID, Name: target.Name, Status: status,
		Code: result.Code, Message: result.Message, Errors: vmCreateCauses(result.Exception),
	})
	outcome.messages = append(outcome.messages,
		fmt.Sprintf("atomic rollback for VM %s (%s): %s", target.ID, status, result.Message))
	// Successful retirement, or root acknowledgement before a local failure,
	// proves this exact previously successful VM cannot consume the listener.
	if status == vmCreateCleaned || status == vmCreateLocalCleanupFailed {
		delete(outcome.noCloudConsumers, target.ID)
	}
}

func (outcome *vmCreateOutcome) finishNoCloudFailure(ctx context.Context, shutdown func(context.Context) error) {
	if len(outcome.noCloudConsumers) > 0 {
		ids := slices.Sorted(maps.Keys(outcome.noCloudConsumers))
		outcome.messages = append(outcome.messages, fmt.Sprintf(
			"NoCloud listener retained for VM IDs %s. Inspect affected VMs before retrying NET creation on this gateway",
			strings.Join(ids, ", "),
		))
		return
	}
	if err := shutdown(context.WithoutCancel(ctx)); err != nil {
		outcome.causes = append(outcome.causes, err)
		outcome.messages = append(outcome.messages, fmt.Sprintf("release unused NoCloud listener: %v", err))
	}
}

func (outcome vmCreateOutcome) failure(code errs.Code) *errs.DomainError {
	// A completed creation may subsequently receive an atomic rollback request.
	// These IDs assert neither current existence nor successful cleanup.
	createdIDs := make([]string, 0, len(outcome.createdVMs))
	for _, vm := range outcome.createdVMs {
		createdIDs = append(createdIDs, vm.ID)
	}
	details := map[string]any{"failed_vms": outcome.failures, "created_vm_ids": createdIDs}
	var retained []string
	for _, failure := range outcome.failures {
		switch failure.Cleanup {
		case vmCreateLocalCleanupFailed, vmCreateCleanupUnconfirmed, vmCreateCleanupSkipped:
			retained = append(retained, failure.VMID)
		}
	}
	if len(outcome.rollback) > 0 {
		details["rollback_vms"] = outcome.rollback
		for _, result := range outcome.rollback {
			if result.Status != vmCreateCleaned {
				retained = append(retained, result.VMID)
			}
		}
	}
	if len(retained) > 0 {
		slices.Sort(retained)
		details["retained_vm_ids"] = retained
		outcome.messages = append(outcome.messages,
			fmt.Sprintf("VM cleanup needs follow-up for IDs %s", strings.Join(retained, ", ")))
	}
	entity := ""
	if len(outcome.failures) == 1 {
		entity = outcome.failures[0].VMID
	}
	return errs.WrapMsg(code, strings.Join(outcome.messages, "; "), errors.Join(outcome.causes...),
		errs.WithClass(errs.ClassInternal), errs.WithEntity(entity), errs.WithDetails(details),
	)
}

// Walk both wrapper and joined branches: errors.As alone loses sibling recovery
// failures. Keep the actual chain separately in DomainError.Err for errors.Is/As.
func vmCreateCauses(err error) []vmCreateCause {
	var causes []vmCreateCause
	var visit func(error, bool)
	visit = func(current error, covered bool) {
		if current == nil {
			return
		}
		if domain, ok := current.(*errs.DomainError); ok {
			causes = append(causes, vmCreateCause{
				Code: domain.Code, Class: domain.Class, Message: domain.Message,
				Op: domain.Op, Entity: domain.Entity, Details: domain.Details,
			})
			covered = true
		}
		switch wrapped := current.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range wrapped.Unwrap() {
				visit(child, covered)
			}
		case interface{ Unwrap() error }:
			visit(wrapped.Unwrap(), covered)
		default:
			if !covered {
				causes = append(causes, vmCreateCause{
					Code: errs.CodeInternal, Class: errs.ClassInternal, Message: current.Error(),
				})
			}
		}
	}
	visit(err, false)
	return causes
}
