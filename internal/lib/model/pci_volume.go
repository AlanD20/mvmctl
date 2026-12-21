package model

import (
	"math"

	"mvmctl/pkg/errs"
)

// RawVolumeSectorBytes is the unit of Firecracker block capacity and Linux sysfs disk size.
const RawVolumeSectorBytes = 512

// ValidateRawVolumeCapacity requires complete sectors representable as a signed file extent.
func ValidateRawVolumeCapacity(bytes uint64) error {
	if bytes == 0 || bytes > math.MaxInt64 || bytes%RawVolumeSectorBytes != 0 {
		return errs.New(errs.CodeValidationFailed,
			"raw volume size must be a positive multiple of 512 bytes within the file size range")
	}
	return nil
}

// PCIVolumeIdentity identifies a guest disk by VMM-derived serial and capacity.
// Paths and PCI addresses are exclusively guest-discovered.
type PCIVolumeIdentity struct {
	Serial        string `json:"serial" db:"-"`
	ExpectedBytes uint64 `json:"expected_bytes" db:"-"`
}

// Validate admits Firecracker's decimal 20-byte disk identifier and sector capacity.
func (identity PCIVolumeIdentity) Validate() error {
	if identity.Serial == "" || len(identity.Serial) > 20 ||
		ValidateRawVolumeCapacity(identity.ExpectedBytes) != nil {
		return errs.New(errs.CodeValidationFailed, "guest volume identity is incomplete")
	}
	for _, digit := range identity.Serial {
		if digit < '0' || digit > '9' {
			return errs.New(errs.CodeValidationFailed, "guest volume serial is not decimal")
		}
	}
	return nil
}
