package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

// NewHostAdministratorRoot exposes only administrator commands, without ordinary application initialization.
func NewHostAdministratorRoot(run func(*cobra.Command, string, bool) error) *cobra.Command {
	host := newHostAdministratorCommands(run)
	host.RunE = requireHostAdministratorCommand
	root := &cobra.Command{
		Use:           infra.CLIName,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE:          requireHostAdministratorCommand,
	}
	root.PersistentFlags().Bool("json", false, "Emit one structured JSON response")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return errs.WrapMsg(errs.CodeValidationFailed, "invalid host administrator flags", err)
	})
	root.AddCommand(host)
	// Cobra discovers the command before registering its default local help flag.
	root.InitDefaultHelpFlag()
	host.InitDefaultHelpFlag()
	root.SetHelpCommand(&cobra.Command{
		Use:  "help [command]",
		Args: cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			target, remaining, err := root.Find(args)
			if err != nil || target == nil || target.Parent() != host || len(remaining) != 0 {
				return errs.New(errs.CodeValidationFailed, "expected help for a host administrator command")
			}
			target.InitDefaultHelpFlag()
			return target.Help()
		},
	})
	return root
}

// newHostAdministratorCommands is shared with the ordinary CLI for help and discovery.
func newHostAdministratorCommands(run func(*cobra.Command, string, bool) error) *cobra.Command {
	host := &cobra.Command{
		Use:   "host",
		Short: "Host configuration",
		Long:  "Inspect host state and manage host configuration. Run administrator operations through sudo or direct root.",
	}
	install := &cobra.Command{
		Use:   "install-system",
		Short: "Install or upgrade the trusted system mvm binary",
		Long: fmt.Sprintf(`Install or upgrade the trusted system mvm binary at %s.

Run the trusted artifact you intend to install with sudo:
  sudo <trusted-mvm-binary> host install-system

Installation accepts no flags or arguments.`, infra.SystemBinaryPath),
		Args: cobra.NoArgs,
		// Installation still uses the exact pre-Cobra entry point.
		RunE: requireHostAdministratorCommand,
	}
	install.SetUsageTemplate(`Usage:
  {{.CommandPath}}

Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}
`)
	host.AddCommand(
		install,
		newHostAdministratorCommand("init", "Initialize the host and enroll an operator", run),
		newHostAdministratorCommand("reset", "Restore recorded host settings and disable admission", run),
	)
	return host
}

func newHostAdministratorCommand(action, summary string, run func(*cobra.Command, string, bool) error) *cobra.Command {
	var operators []string
	var force bool
	cmd := &cobra.Command{
		Use:   action,
		Short: summary,
		Long: summary + ". Run through sudo from the operator account, or specify --operator " +
			"when invoking directly as root.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return errs.WrapMsg(errs.CodeValidationFailed, "unexpected host administrator arguments", err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return requireHostAdministratorCommand(cmd, args)
			}
			var operator string
			if len(operators) > 1 || (len(operators) == 1 &&
				(operators[0] == "" || strings.HasPrefix(operators[0], "-"))) {
				return errs.New(errs.CodeValidationFailed, "--operator requires exactly one non-root account")
			}
			if len(operators) == 1 {
				operator = operators[0]
			}
			if action == "reset" && !force {
				return errs.New(errs.CodeValidationFailed, "host reset requires --force")
			}
			return run(cmd, operator, force)
		},
	}
	cmd.Flags().StringArrayVar(&operators, "operator", nil, "Non-root operator for a direct root invocation")
	if action == "reset" {
		cmd.Flags().BoolVarP(&force, "force", "f", false, "Confirm host reset")
	}
	return cmd
}

func requireHostAdministratorCommand(_ *cobra.Command, _ []string) error {
	return errs.New(errs.CodeValidationFailed, "expected a host administrator bootstrap command")
}
