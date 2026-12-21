package instancerecord

import (
	"encoding/base64"
	"fmt"
	"math"
	"regexp"

	"mvmctl/internal/lib/model"
)

var hostBootIDPattern = regexp.MustCompile(
	`^[a-f0-9]{8}-[a-f0-9]{4}-[1-5][a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`,
)

// ValidHostBootID checks the canonical host boot ID used in instance authority.
func ValidHostBootID(id string) bool {
	return hostBootIDPattern.MatchString(id)
}

// DecodeCleaning admits the persisted cleaning checkpoint for the supplied VM binding.
// The absence proof separately verifies the held lock, boot change, and fixed cgroup.
func DecodeCleaning(raw []byte, owner uint32, vmID string) (Record, error) {
	record, err := Decode(raw)
	if err != nil {
		return Record{}, err
	}
	if owner == 0 || owner == math.MaxUint32 || record.OwnerUID != owner || record.VMID != vmID ||
		record.Lifecycle != Cleaning || (record.Retirement != RetirementNone && record.Retirement != RetirementPending) ||
		record.LaunchGeneration == 0 || record.CleanupGeneration != record.LaunchGeneration {
		return Record{}, fmt.Errorf("prior-boot root record binding is invalid")
	}
	if err := validateCleaningLaunch(record); err != nil {
		return Record{}, err
	}
	return record, nil
}

func validateCleaningLaunch(record Record) error {
	launch := record.Launch
	if launch.OwnerGID == 0 || launch.OwnerGID == math.MaxUint32 ||
		(record.NetworkPlacement != model.VMNetworkPlacementManaged &&
			record.NetworkPlacement != model.VMNetworkPlacementNetworkless) ||
		launch.NetworkPlacement != record.NetworkPlacement || launch.CacheLocator == "" ||
		!ValidHostBootID(launch.HostBootID) ||
		launch.PID <= 0 || launch.PID > math.MaxInt32 || launch.StartTimeTicks == 0 {
		return fmt.Errorf("prior-boot root record launch binding is invalid")
	}
	if launch.ExecutionIdentity.UID == 0 || launch.ExecutionIdentity.UID == math.MaxUint32 ||
		launch.ExecutionIdentity.UID == record.OwnerUID ||
		launch.ExecutionIdentity.GID == 0 || launch.ExecutionIdentity.GID == math.MaxUint32 {
		return fmt.Errorf("prior-boot root record execution binding is invalid")
	}
	if launch.SnapshotRestoreReceipt != "" &&
		(launch.SnapshotID == "" || len(launch.SnapshotRestoreReceipt) >
			base64.RawStdEncoding.EncodedLen(SnapshotRestoreReceiptMaxBytes)) {
		return fmt.Errorf("prior-boot root record snapshot receipt is invalid")
	}
	return nil
}
