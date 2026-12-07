package validators

import (
	"fmt"

	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

// VMExecVsockPort admits zero (no explicit port) or a concrete ordinary-exec port.
func VMExecVsockPort(port int) error {
	if port < 0 || port > 65535 {
		return errs.New(errs.CodeValidationFailed, "vsock_port must be between 0 and 65535")
	}
	if port == infra.GuestControlVsockPort {
		return errs.New(errs.CodeValidationFailed,
			fmt.Sprintf("vsock_port %d is reserved for Guest Control", port))
	}
	return nil
}
