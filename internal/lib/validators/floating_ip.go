package validators

import (
	"regexp"

	"mvmctl/pkg/errs"
)

var floatingIPIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// IsFloatingIPID identifies the spelling reserved for exact resource selection.
func IsFloatingIPID(selector string) bool {
	return floatingIPIDPattern.MatchString(selector)
}

// FloatingIPName validates a new reservation name.
func FloatingIPName(name string) error {
	if err := EntityName(name, "floating IP", 63); err != nil {
		return err
	}
	if IsFloatingIPID(name) {
		return errs.New(
			errs.CodeValidationFailed,
			"32 lowercase hexadecimal characters are reserved for floating-IP IDs",
		)
	}
	return nil
}
