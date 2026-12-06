package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"mvmctl/pkg/errs"
)

func parsePullSelector(cmd *cobra.Command, args []string, flagType, flagVersion string) (string, string, error) {
	if cmd.Flags().Changed("type") && strings.TrimSpace(flagType) == "" {
		return "", "", errs.New(errs.CodeValidationFailed, "--type requires a nonempty value")
	}
	if cmd.Flags().Changed("version") && strings.TrimSpace(flagVersion) == "" {
		return "", "", errs.New(errs.CodeValidationFailed, "--version requires a nonempty value")
	}
	if len(args) == 0 {
		if flagType == "" {
			return "", "", errs.New(errs.CodeValidationFailed, "specify a type with TYPE[:VERSION] or --type")
		}
		return flagType, flagVersion, nil
	}

	pullType, version, hasVersion := strings.Cut(args[0], ":")
	if strings.TrimSpace(pullType) == "" {
		return "", "", errs.New(errs.CodeValidationFailed, "selector type cannot be empty")
	}
	if flagType != "" && flagType != pullType {
		return "", "", errs.New(errs.CodeValidationFailed, "selector type conflicts with --type")
	}
	if !hasVersion {
		return pullType, flagVersion, nil
	}
	if strings.TrimSpace(version) == "" {
		return "", "", errs.New(errs.CodeValidationFailed, "selector version cannot be empty")
	}
	if flagVersion != "" && flagVersion != version {
		return "", "", errs.New(errs.CodeValidationFailed, "selector version conflicts with --version")
	}
	return pullType, version, nil
}
