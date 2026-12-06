package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
)

func TestTrafficPolicyCompletionUsesOnlyTheSelectedFamily(t *testing.T) {
	previous := opRef
	opRef = &api.Operation{}
	t.Cleanup(func() { opRef = previous })

	// The two network-to-floating-IP IDs share the entire displayed abbreviation.
	const sharedPrefix = "0123456789ab"
	networkFloating1 := sharedPrefix + strings.Repeat("c", 52)
	networkFloating2 := sharedPrefix + strings.Repeat("d", 52)
	vmFloating := strings.Repeat("f", 64)
	networkVM := strings.Repeat("a", 64)
	vmVM := strings.Repeat("b", 64)
	networkHost := strings.Repeat("c", 64)
	vmHost := strings.Repeat("d", 64)
	unavailable := errors.New("inventory unavailable")

	for name, tc := range map[string]struct {
		command           string
		flags             []string
		prefix            string
		args              []string
		vmHostUnavailable bool
		want              []string
	}{
		"network to VM": {
			command: "inspect", flags: []string{"--from-network"}, want: []string{networkVM},
		},
		"VM to VM": {
			command: "inspect", flags: []string{"--from-vm"}, want: []string{vmVM},
		},
		"network to host": {
			command: "rm", flags: []string{"--from-network", "--to-host"}, want: []string{networkHost},
		},
		"VM to host": {
			command: "rm", flags: []string{"--from-vm", "--to-host"}, want: []string{vmHost},
		},
		"network to floating IP with colliding IDs": {
			command: "inspect", flags: []string{"--from-network", "--to-floating-ip"},
			prefix: sharedPrefix, vmHostUnavailable: true, want: []string{networkFloating1, networkFloating2},
		},
		"long prefix for subsequent remove target": {
			command: "rm", flags: []string{"--from-network", "--to-floating-ip"},
			prefix: sharedPrefix + "d", args: []string{networkFloating1}, want: []string{networkFloating2},
		},
		"VM to floating IP": {
			command: "inspect", flags: []string{"--from-vm", "--to-floating-ip"},
			vmHostUnavailable: true, want: []string{vmFloating},
		},
		"selected inventory unavailable": {
			command: "rm", flags: []string{"--from-vm", "--to-host"}, vmHostUnavailable: true,
		},
		"missing source": {
			command: "inspect", flags: []string{"--to-floating-ip"},
		},
		"conflicting sources": {
			command: "rm", flags: []string{"--from-network", "--from-vm"},
		},
		"conflicting destinations": {
			command: "inspect", flags: []string{"--from-network", "--to-host", "--to-floating-ip"},
		},
		"inspect selector already entered": {
			command: "inspect", flags: []string{"--from-vm"}, args: []string{vmVM},
		},
	} {
		t.Run(name, func(t *testing.T) {
			policies := &testutil.MockPolicyAPI{
				NetworkToVMTrafficPolicyListFunc: func(context.Context) ([]*results.NetworkToVMTrafficPolicy, error) {
					return []*results.NetworkToVMTrafficPolicy{
						{NetworkToVMTrafficAllowIntent: model.NetworkToVMTrafficAllowIntent{ID: networkVM}},
					}, nil
				},
				VMToVMTrafficPolicyListFunc: func(context.Context) ([]*results.VMToVMTrafficPolicy, error) {
					return []*results.VMToVMTrafficPolicy{
						{VMToVMTrafficAllowIntent: model.VMToVMTrafficAllowIntent{ID: vmVM}},
					}, nil
				},
				NetworkToHostTrafficPolicyListFunc: func(context.Context) ([]*results.NetworkToHostTrafficPolicy, error) {
					return []*results.NetworkToHostTrafficPolicy{
						{NetworkToHostTrafficAllowIntent: model.NetworkToHostTrafficAllowIntent{ID: networkHost}},
					}, nil
				},
				VMToHostTrafficPolicyListFunc: func(context.Context) ([]*results.VMToHostTrafficPolicy, error) {
					if tc.vmHostUnavailable {
						return nil, unavailable
					}
					return []*results.VMToHostTrafficPolicy{
						{VMToHostTrafficAllowIntent: model.VMToHostTrafficAllowIntent{ID: vmHost}},
					}, nil
				},
				NetworkToFloatingIPTrafficPolicyListFunc: func(
					context.Context,
				) ([]*results.NetworkToFloatingIPTrafficPolicy, error) {
					return []*results.NetworkToFloatingIPTrafficPolicy{
						{
							NetworkToFloatingIPTrafficAllowIntent: model.NetworkToFloatingIPTrafficAllowIntent{
								ID: networkFloating1,
							},
						},
						{
							NetworkToFloatingIPTrafficAllowIntent: model.NetworkToFloatingIPTrafficAllowIntent{
								ID: networkFloating2,
							},
						},
					}, nil
				},
				VMToFloatingIPTrafficPolicyListFunc: func(
					context.Context,
				) ([]*results.VMToFloatingIPTrafficPolicy, error) {
					return []*results.VMToFloatingIPTrafficPolicy{
						{VMToFloatingIPTrafficAllowIntent: model.VMToFloatingIPTrafficAllowIntent{ID: vmFloating}},
					}, nil
				},
			}
			cmd, _, err := NewPolicyCmd(policies).Find([]string{"traffic", tc.command})
			require.NoError(t, err)
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.ParseFlags(tc.flags))
			got, directive := cmd.ValidArgsFunction(cmd, tc.args, tc.prefix)
			require.Equal(t, cobra.ShellCompDirectiveNoFileComp, directive)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("traffic policy suggestions (-want +got):\n%s", diff)
			}
		})
	}
}

type floatingIPCompletionInventory struct {
	api.FloatingIPAPI
	reservations map[string][]*model.FloatingIPItem
}

func (inventory floatingIPCompletionInventory) FloatingIPList(
	_ context.Context,
	input inputs.FloatingIPNetworkInput,
) ([]*model.FloatingIPItem, error) {
	return inventory.reservations[input.Network], nil
}

func TestFloatingIPInspectAndRemoveCompleteSelectedNetworkReservations(t *testing.T) {
	previous := opRef
	opRef = &api.Operation{}
	t.Cleanup(func() { opRef = previous })

	blueID := "123456789abcc1111111111111111111"
	defaultID := "123456789abcd1111111111111111111"
	inventory := floatingIPCompletionInventory{reservations: map[string][]*model.FloatingIPItem{
		"blue": {{Name: "web-blue", ID: blueID}},
		"":     {{Name: "web-default", ID: defaultID}},
	}}
	for name, tc := range map[string]struct {
		command string
		flags   []string
		prefix  string
		args    []string
		want    []string
	}{
		"inspect selected network names": {
			command: "inspect", flags: []string{"--network", "blue"}, prefix: "web-", want: []string{"web-blue"},
		},
		"remove selected network full IDs": {
			command: "rm", flags: []string{"-n", "blue"}, prefix: "123456789abcc", want: []string{blueID},
		},
		"inspect default network full IDs": {
			command: "inspect", prefix: "123456789abc", want: []string{defaultID},
		},
		"remove selector already entered": {
			command: "rm", flags: []string{"-n", "blue"}, args: []string{blueID},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cmd, _, err := NewFloatingIPCmd(inventory, nil).Find([]string{tc.command})
			require.NoError(t, err)
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.ParseFlags(tc.flags))
			got, directive := cmd.ValidArgsFunction(cmd, tc.args, tc.prefix)
			require.Equal(t, cobra.ShellCompDirectiveNoFileComp, directive)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("reservation suggestions (-want +got):\n%s", diff)
			}
		})
	}
}
