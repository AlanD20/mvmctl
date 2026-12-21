package main

import (
	"bytes"
	"context"
	"io"
	"slices"

	"github.com/spf13/cobra"

	"mvmctl/internal/app"
	"mvmctl/internal/cli"
	"mvmctl/internal/cli/common"
	"mvmctl/pkg/errs"
)

func routeHostAdministrator(args []string) (action string, help bool) {
	if app.IsExactHostInstallSystemBinaryInvocation(args) {
		return "install-system", false
	}
	if len(args) == 3 && app.IsExactHostInstallSystemBinaryInvocation(args[:2]) &&
		(args[2] == "--help" || args[2] == "-h") {
		return "install-system", true
	}
	return cli.HostAdministratorInvocation(args)
}

func runHostAdministrator(
	ctx context.Context,
	args []string,
	entry func(context.Context, string, string, bool) (*app.HostAdministratorResult, error),
	out io.Writer,
) int {
	common.BeginOutput(false)
	var argumentErr error
	if slices.Contains(args, "--") {
		argumentErr = errs.New(errs.CodeValidationFailed, "unexpected host administrator argument separator")
	}
	root := cli.NewHostAdministratorRoot(func(cmd *cobra.Command, operator string, force bool) error {
		if argumentErr != nil {
			return argumentErr
		}
		structured, _ := cmd.Flags().GetBool("json")
		common.BeginOutput(structured)
		result, err := entry(cmd.Context(), cmd.Name(), operator, force)
		if result != nil && err != nil {
			common.RecordPartialResult(result)
		} else if !common.RecordResult(result) && err == nil {
			common.Cli.Success("host administration completed")
			if result != nil && result.UserAddedToGroup {
				common.Cli.Info("log out and back in to activate mvm group membership")
			}
		}
		return err
	})
	var help bytes.Buffer
	var helpErr error
	renderHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd.Flags().NArg() != 0 {
			helpErr = errs.New(errs.CodeValidationFailed, "unexpected host administrator arguments")
			return
		}
		renderHelp(cmd, args)
	})
	root.SetOut(&help)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	if err == nil {
		err = argumentErr
		if err == nil {
			err = helpErr
		}
	}
	structured, _ := root.PersistentFlags().GetBool("json")
	if structured {
		if !common.StructuredOutput() {
			common.BeginOutput(true)
		}
		if err == nil && help.Len() > 0 {
			common.RecordResult(struct {
				Text string `json:"text"`
			}{Text: help.String()})
		}
		if common.FinishOutput(out, err) != nil {
			return 1
		}
		return 0
	}
	if err != nil {
		if common.HandleErrors(func() error { return err })() != nil {
			return 1
		}
		return 0
	}
	if _, err := help.WriteTo(out); err != nil {
		return 1
	}
	return 0
}
