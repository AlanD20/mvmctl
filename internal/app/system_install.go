package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"mvmctl/internal/core/host"
	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

const (
	systemInstallPATH   = "/usr/sbin:/usr/bin:/sbin:/bin"
	systemInstallHOME   = "/root"
	systemInstallLocale = "C"
)

type systemInstallDeps struct {
	clearEnvironment    func()
	setEnvironment      func(string, string) error
	installSystemBinary func(context.Context) (bool, error)
}

// IsExactHostInstallSystemBinaryInvocation identifies the bootstrap that runs before Cobra.
func IsExactHostInstallSystemBinaryInvocation(args []string) bool {
	return len(args) == 2 && args[0] == "host" && args[1] == "install-system"
}

// RunHostInstallSystemBinary performs and reports the minimal administrator
// bootstrap without resolving user state or constructing the normal application.
func RunHostInstallSystemBinary(ctx context.Context, args []string) error {
	changed, err := hostInstallSystemBinary(ctx, args, systemInstallDeps{
		clearEnvironment:    os.Clearenv,
		setEnvironment:      os.Setenv,
		installSystemBinary: host.InstallSystemBinary,
	})
	reportHostInstallSystemBinary(changed, err)
	return err
}

func hostInstallSystemBinary(
	ctx context.Context,
	args []string,
	deps systemInstallDeps,
) (bool, error) {
	if !IsExactHostInstallSystemBinaryInvocation(args) {
		return false, errs.New(
			errs.CodeValidationFailed,
			"host install-system accepts no flags or arguments",
		)
	}
	if err := ctx.Err(); err != nil {
		return false, errs.WrapMsg(errs.CodeInternal, "system installation context ended", err)
	}
	if err := sanitizeSystemInstallEnvironment(deps); err != nil {
		return false, err
	}
	return deps.installSystemBinary(ctx)
}

func sanitizeSystemInstallEnvironment(deps systemInstallDeps) error {
	deps.clearEnvironment()
	fixedValues := [...]struct {
		key   string
		value string
	}{
		{key: "PATH", value: systemInstallPATH},
		{key: "HOME", value: systemInstallHOME},
		{key: "LANG", value: systemInstallLocale},
		{key: "LC_ALL", value: systemInstallLocale},
	}
	for _, entry := range fixedValues {
		if err := deps.setEnvironment(entry.key, entry.value); err != nil {
			return errs.WrapMsg(
				errs.CodeInternal,
				fmt.Sprintf("set fixed system installation environment %s", entry.key),
				err,
			)
		}
	}
	return nil
}

func reportHostInstallSystemBinary(changed bool, err error) {
	if err != nil {
		if !changed {
			return
		}
		durabilityUncertain := false
		if domainErr := errs.AsDomainError(err); domainErr != nil {
			durabilityUncertain, _ = domainErr.Details["durability_uncertain"].(bool)
		}
		if durabilityUncertain {
			slog.Warn(
				"system binary was replaced but directory durability could not be confirmed",
				"path", infra.SystemBinaryPath,
			)
			return
		}
		slog.Warn(
			"system binary was replaced but final completion checks failed",
			"path", infra.SystemBinaryPath,
		)
		return
	}
	if changed {
		slog.Info("installed trusted system binary", "path", infra.SystemBinaryPath)
		return
	}
	slog.Info("system binary already current", "path", infra.SystemBinaryPath)
}
