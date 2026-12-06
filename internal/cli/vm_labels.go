package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"mvmctl/internal/cli/common"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func newVMLabelsCmd(labelsAPI api.VMLabelsAPI) *cobra.Command {
	root := &cobra.Command{Use: "labels", Aliases: []string{"lbs"}, Short: "Inspect or edit VM labels"}
	root.AddCommand(&cobra.Command{
		Use:               "inspect <vm>",
		Short:             "Show a VM's labels and current revision",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeVMLabelTarget,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := labelsAPI.VMLabelInspect(cmd.Context(), inputs.VMLabelInput{VM: args[0]})
			if err != nil {
				return err
			}
			return printVMLabels(cmd, result)
		},
	})
	var revision uint64
	set := &cobra.Command{
		Use:               "set <vm> [key=value...]",
		Short:             "Replace all labels at the supplied revision",
		Long:              "Replace all VM labels. Use revision 0 for initial enrollment. Omit key=value arguments to clear labels.",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeVMLabelTarget,
		RunE: func(cmd *cobra.Command, args []string) error {
			labels, err := parseVMLabels(args[1:])
			if err != nil {
				return err
			}
			result, err := labelsAPI.VMLabelUpdate(cmd.Context(), inputs.VMLabelUpdateInput{
				VMLabelInput: inputs.VMLabelInput{VM: args[0]}, ExpectedRevision: revision, Labels: labels,
			})
			if err != nil {
				return err
			}
			return printVMLabels(cmd, result)
		},
	}
	set.Flags().Uint64Var(&revision, "revision", 0, "Expected label revision from labels inspect")
	_ = set.MarkFlagRequired("revision")
	root.AddCommand(set)
	root.AddCommand(
		newVMLabelEditCmd(labelsAPI, &cobra.Command{
			Use:   "add <vm> <key=value>...",
			Short: "Add missing labels without changing existing values",
		}),
		newVMLabelEditCmd(labelsAPI, &cobra.Command{
			Use:   "update <vm> <key=value>...",
			Short: "Change values for existing labels",
		}),
		newVMLabelEditCmd(labelsAPI, &cobra.Command{
			Use:     "rm <vm> <key>...",
			Aliases: []string{"remove", "del", "delete"},
			Short:   "Remove the specified labels",
		}),
	)
	return root
}

func newVMLabelEditCmd(labelsAPI api.VMLabelsAPI, command *cobra.Command) *cobra.Command {
	command.Args = cobra.MinimumNArgs(2)
	command.ValidArgsFunction = completeVMLabelTarget
	command.RunE = func(cmd *cobra.Command, args []string) error {
		action := cmd.Name()
		changes, err := parseVMLabelEdits(action, args[1:])
		if err != nil {
			return err
		}
		input := inputs.VMLabelInput{VM: args[0]}
		current, err := labelsAPI.VMLabelInspect(cmd.Context(), input)
		if err != nil {
			return err
		}
		if current.VMID == "" {
			return errs.New(errs.CodeVMStateInvalid, "VM label inspection returned no VM ID")
		}

		next, err := applyVMLabelEdits(action, current.Labels, changes)
		if err != nil {
			return err
		}
		if maps.Equal(next, current.Labels) {
			return printVMLabels(cmd, current)
		}
		result, err := labelsAPI.VMLabelUpdate(cmd.Context(), inputs.VMLabelUpdateInput{
			VMLabelInput:     input,
			ExpectedVMID:     current.VMID,
			ExpectedRevision: current.Revision,
			Labels:           next,
		})
		if err != nil {
			return err
		}
		return printVMLabels(cmd, result)
	}
	return command
}

func completeVMLabelTarget(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) != 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return completeVMNames(cmd, args, toComplete)
}

func parseVMLabelEdits(action string, args []string) (model.VMLabels, error) {
	if action != "rm" {
		labels, err := parseVMLabels(args)
		if err != nil {
			return nil, err
		}
		return labels, labels.Validate()
	}
	keys := make(model.VMLabels, len(args))
	for _, key := range args {
		if _, duplicate := keys[key]; duplicate {
			return nil, errs.New(errs.CodeValidationFailed, "duplicate VM label key")
		}
		// Removal operands identify keys only. Use a valid value to check the shared key grammar.
		if err := (model.VMLabels{key: "x"}).Validate(); err != nil {
			return nil, err
		}
		keys[key] = ""
	}
	return keys, nil
}

func applyVMLabelEdits(action string, current, changes model.VMLabels) (model.VMLabels, error) {
	next := make(model.VMLabels, len(current))
	maps.Copy(next, current)
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		value := changes[key]
		oldValue, exists := current[key]
		switch action {
		case "add":
			if exists && oldValue != value {
				return nil, errs.New(
					errs.CodeValidationFailed,
					fmt.Sprintf("VM label %q already has a different value", key),
				)
			}
			next[key] = value
		case "update":
			if !exists {
				return nil, errs.New(errs.CodeValidationFailed, fmt.Sprintf("VM label %q does not exist", key))
			}
			next[key] = value
		case "rm":
			delete(next, key)
		}
	}
	return next, next.Validate()
}

func parseVMLabels(args []string) (model.VMLabels, error) {
	labels := make(model.VMLabels)
	for _, argument := range args {
		key, value, found := strings.Cut(argument, "=")
		if !found {
			return nil, errs.New(errs.CodeValidationFailed, "VM labels must use key=value")
		}
		if _, duplicate := labels[key]; duplicate {
			return nil, errs.New(errs.CodeValidationFailed, "duplicate VM label key")
		}
		labels[key] = value
	}
	return labels, nil
}

func printVMLabels(cmd *cobra.Command, result results.VMLabels) error {
	if common.RecordResult(result) {
		return nil
	}
	output := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(output, "VM: %s\nRevision: %d\n", result.VMID, result.Revision); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(result.Labels)) {
		if _, err := fmt.Fprintf(output, "%s=%s\n", key, result.Labels[key]); err != nil {
			return err
		}
	}
	return nil
}
