package app

import (
	"context"
	"os"

	"mvmctl/internal/core/host"
	"mvmctl/pkg/errs"
)

// IsHostAdministratorInvocation reserves init/reset before ordinary initialization.
func IsHostAdministratorInvocation(args []string) bool {
	return reservesHostCommand(args, "init") || reservesHostCommand(args, "reset")
}

// HostAdministratorResult is the typed administrator setup outcome.
type HostAdministratorResult = host.AdministratorInitResult

// RunHostAdministrator executes only fixed administration from the reserved entry point.
func RunHostAdministrator(ctx context.Context, action, operator string, force bool) (*HostAdministratorResult, error) {
	if action != "init" && (action != "reset" || !force) {
		return nil, errs.New(errs.CodeValidationFailed, "invalid host administrator operation")
	}
	identity, err := host.ResolveAdministratorOperator(operator, action)
	if err != nil {
		return nil, err
	}
	if err := sanitizeSystemInstallEnvironment(systemInstallDeps{
		clearEnvironment: os.Clearenv,
		setEnvironment:   os.Setenv,
	}); err != nil {
		return nil, err
	}
	if action == "reset" {
		return nil, host.AdministratorReset(ctx, identity)
	}
	return host.AdministratorInit(ctx, identity)
}
