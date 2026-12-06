// Package cli — host configuration commands
package cli

import (
	"context"
	"fmt"
	"strings"

	"mvmctl/internal/infra"
	"mvmctl/pkg/api"

	"mvmctl/internal/cli/common"

	"github.com/spf13/cobra"
)

// abortIfVMsRunning exits with an error if any VMs are currently running.
func abortIfVMsRunning(ctx context.Context, hostAPI api.HostAPI) error {
	running, err := hostAPI.HostGetRunningVMs(ctx)
	if err != nil {
		return err
	}
	if len(running) > 0 {
		names := make([]string, 0, len(running))
		for _, v := range running {
			names = append(names, v.Name)
		}
		return fmt.Errorf("VMs still running: %s", strings.Join(names, ", "))
	}
	return nil
}

// NewHostCmd creates the host command and its subcommands.
func NewHostCmd(hostAPI api.HostAPI) *cobra.Command {
	cmd := newHostAdministratorCommands(nil)
	cmd.AddCommand(newHostStatusCmd(hostAPI), newHostInfoCmd(hostAPI), newHostCleanCmd(hostAPI))
	return cmd
}

func newHostStatusCmd(hostAPI api.HostAPI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show current host configuration state vs expected",
		RunE: func(cmd *cobra.Command, args []string) error {
			status, err := hostAPI.HostStatusCheck(cmd.Context())
			if err != nil {
				return err
			}

			if common.RecordResult(status) {
				return nil
			}

			rows := make([][]string, 0)

			kvmStatus, kvmDetail := "ok", "accessible"
			if !status.KVMOK {
				kvmStatus, kvmDetail = "FAIL", "not accessible"
			}
			rows = append(rows, []string{"/dev/kvm", kvmStatus, kvmDetail})

			binStatus, binDetail := "ok", "all found"
			if len(status.MissingBinaries) > 0 {
				binStatus, binDetail = "FAIL", fmt.Sprintf("missing: %s", strings.Join(status.MissingBinaries, ", "))
			}
			rows = append(rows, []string{"required binaries", binStatus, binDetail})

			fwdStatus, fwdDetail := "ok", fmt.Sprintf("value=%s", status.IPForward)
			if !status.IPForwardOK {
				fwdStatus = "off"
			}
			rows = append(rows, []string{"ip_forward", fwdStatus, fwdDetail})

			stateStatus, stateDetail := "none", "no snapshot"
			if status.State != nil {
				stateStatus = "saved"
				if status.State.InitializedAt != "" {
					stateDetail = common.Cli.FormatTimestamp(status.State.InitializedAt, "full")
				}
			}
			rows = append(rows, []string{"state snapshot", stateStatus, stateDetail})

			if r := status.Resources; r != nil {
				nestedOK := r.ModulesLoaded["kvm_intel"] || r.ModulesLoaded["kvm_amd"]
				nestedStatus, nestedDetail := "-", "not loaded"
				if nestedOK {
					nestedStatus, nestedDetail = "ok", "supported"
				}
				rows = append(rows, []string{"nested virt", nestedStatus, nestedDetail})

				kvmModStatus, kvmModDetail := "FAIL", "not loaded"
				if r.ModulesLoaded["kvm"] {
					kvmModStatus, kvmModDetail = "ok", "loaded"
				}
				rows = append(rows, []string{"kvm module", kvmModStatus, kvmModDetail})

				tunStatus, tunDetail := "FAIL", "not accessible"
				if r.DevNetTUNAccessible {
					tunStatus, tunDetail = "ok", "accessible"
				}
				rows = append(rows, []string{"/dev/net/tun", tunStatus, tunDetail})

				userKVMStatus, userKVMDetail := "-", "not member"
				if r.UserInKVMGroup {
					userKVMStatus, userKVMDetail = "ok", "member"
				}
				rows = append(rows, []string{"user in kvm group", userKVMStatus, userKVMDetail})
			}

			common.Cli.Table([]string{"Check", "Status", "Detail"}, rows)
			return nil
		},
	}

	return cmd
}

func newHostInfoCmd(hostAPI api.HostAPI) *cobra.Command {
	var refresh bool

	cmd := &cobra.Command{
		Use:   "info",
		Short: "Show host hardware, limits, and VM capacity projection",
		Long: `Show host hardware, limits, and VM capacity projection.

Displays detected CPU, memory, storage, kernel limits, current resource
usage, and a recommended maximum VM count based on available resources.

Use --refresh to re-detect hardware and limits before displaying.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var result any
			var err error
			if refresh {
				result, err = hostAPI.HostRefreshCapacity(cmd.Context())
			} else {
				result, err = hostAPI.HostInfo(cmd.Context())
			}

			if err != nil {
				return err
			}

			if result == nil {
				return fmt.Errorf("no host info available")
			}

			if common.RecordResult(result) {
				return nil
			}
			printHostInfo(result)

			return nil
		},
	}

	cmd.Flags().BoolVar(&refresh, "refresh", false, "Re-detect host hardware and limits")
	return cmd
}

func newHostCleanCmd(hostAPI api.HostAPI) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Remove all VM networking config (managed networks and firewall policy)",
		Long: fmt.Sprintf(
			`Remove all VM networking config (managed networks and firewall policy). Does not touch sysctl or group.

Sysctl settings, sudoers, and the '%s' group will NOT be affected.`,
			infra.MVMUnixGroup,
		),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := abortIfVMsRunning(cmd.Context(), hostAPI); err != nil {
				return err
			}

			if !force {
				common.Cli.Warning(
					"This will remove all VM networking: managed networks, firewall policy, and the default network configuration.",
				)
				common.Cli.Info(
					fmt.Sprintf(
						"Sysctl settings, sudoers, and the '%s' group will NOT be affected.",
						infra.MVMUnixGroup,
					),
				)
				common.Cli.Info("")
				proceed, pErr := common.Cli.PromptConfirm(cmd.Context(), "Proceed with host clean?", false)
				if pErr != nil {
					return pErr
				}
				if !proceed {
					common.Cli.Info("Aborted")
					return nil
				}
			}

			summary, err := hostAPI.HostClean(cmd.Context())
			if common.RecordResult(summary) {
				return err
			}
			if err != nil {
				return err
			}

			// Show per-item lines
			for _, item := range summary {
				if strings.HasPrefix(item, "Warning:") {
					remainder := strings.TrimSpace(item[len("Warning:"):])
					common.Cli.Warning(fmt.Sprintf("  %s", remainder))
				} else {
					common.Cli.Info(fmt.Sprintf("  %s", item))
				}
			}

			common.Cli.Success(fmt.Sprintf("Cleaned %d networking item(s)", len(summary)))
			return nil
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Skip confirmation")
	return cmd
}

// printHostInfo pretty-prints host info data.
func printHostInfo(item any) {
	common.Cli.PrintDictTree(common.Cli.ToMap(item), "Host Info")
}
