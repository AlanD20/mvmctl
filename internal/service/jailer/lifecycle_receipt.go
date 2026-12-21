package jailer

import (
	"strconv"

	"mvmctl/pkg/errs"
)

func launchReceipt(record instanceRecord) VMLaunchResult {
	return VMLaunchResult{
		VMID: record.vmID, LaunchGeneration: record.launchGeneration,
		PID: record.launch.process.pid, StartTimeTicks: record.launch.process.startTimeTicks,
	}
}

// A cleaned tombstone retains its generation but has no process locator.
func requireLaunchReceipt(record instanceRecord, receipt VMLaunchResult) error {
	if record.vmID != receipt.VMID || record.launchGeneration != receipt.LaunchGeneration ||
		(record.launch != nil && launchReceipt(record) != receipt) {
		return instanceStateError(receipt.VMID, "VM launch receipt no longer matches root authority")
	}
	return nil
}

// WithLaunchFailureReceipt preserves admitted identity in an authenticated launch failure.
func WithLaunchFailureReceipt(err error, launch VMLaunchResult) error {
	if launch.validateVM(launch.VMID) != nil {
		return err
	}
	domain := errs.AsDomainError(err)
	code := errs.CodeFirecrackerSpawnError
	message := "admitted VM launch failed"
	details := make(map[string]any)
	if domain != nil {
		code, message = domain.Code, domain.Message
		for key, value := range domain.Details {
			details[key] = value
		}
	}
	details["launch_generation"] = strconv.FormatUint(launch.LaunchGeneration, 10)
	details["launch_pid"] = strconv.Itoa(launch.PID)
	details["launch_start_time_ticks"] = strconv.FormatUint(launch.StartTimeTicks, 10)
	options := []errs.ErrorOption{errs.WithEntity(launch.VMID), errs.WithDetails(details)}
	if domain != nil {
		options = append(options, errs.WithClass(domain.Class))
	}
	return errs.WrapMsg(code, message, err, options...)
}

// LaunchReceiptFromError recovers only a complete identity from the named root failure.
func LaunchReceiptFromError(err error, vmID string) VMLaunchResult {
	failure := errs.AsDomainError(err)
	if failure == nil || failure.Entity != vmID {
		return VMLaunchResult{}
	}
	generation, _ := failure.Details["launch_generation"].(string)
	pid, _ := failure.Details["launch_pid"].(string)
	ticks, _ := failure.Details["launch_start_time_ticks"].(string)
	launchGeneration, generationErr := strconv.ParseUint(generation, 10, 64)
	processID, pidErr := strconv.Atoi(pid)
	startTimeTicks, ticksErr := strconv.ParseUint(ticks, 10, 64)
	launch := VMLaunchResult{
		VMID: vmID, LaunchGeneration: launchGeneration, PID: processID, StartTimeTicks: startTimeTicks,
	}
	if generationErr != nil || pidErr != nil || ticksErr != nil || launch.validateVM(vmID) != nil {
		return VMLaunchResult{}
	}
	return launch
}
