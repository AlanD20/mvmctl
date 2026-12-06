package network

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
)

func TestTrafficPolicyRequestsAcceptUnclaimedIncarnationOnlyForRemoval(t *testing.T) {
	const incarnation = "11111111-1111-4111-8111-111111111111"
	source, destination, networkID := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 64)

	type policyRequest interface {
		Validate() error
		ValidateRemoval() error
	}
	for family, makeRequest := range map[string]func(claim, instance string) policyRequest{
		"VM to VM": func(claim, instance string) policyRequest {
			return VMTrafficPolicyRequest{
				ClaimID: claim, Incarnation: instance, SourceVMID: source, DestinationVMID: destination,
				Protocol: model.TrafficProtocolTCP, PortStart: 443, PortEnd: 443,
			}
		},
		"network to VM": func(claim, instance string) policyRequest {
			return NetworkTrafficPolicyRequest{
				ClaimID: claim, Incarnation: instance, SourceNetworkID: networkID, DestinationVMID: destination,
				Protocol: model.TrafficProtocolTCP, PortStart: 443, PortEnd: 443,
			}
		},
		"VM to host": func(claim, instance string) policyRequest {
			return VMHostTrafficPolicyRequest{
				ClaimID: claim, Incarnation: instance, SourceVMID: source,
				Protocol: model.TrafficProtocolTCP, PortStart: 443, PortEnd: 443,
			}
		},
		"network to host": func(claim, instance string) policyRequest {
			return NetworkHostTrafficPolicyRequest{
				ClaimID: claim, Incarnation: instance, SourceNetworkID: networkID,
				Protocol: model.TrafficProtocolTCP, PortStart: 443, PortEnd: 443,
			}
		},
	} {
		t.Run(family, func(t *testing.T) {
			operator := makeRequest("", incarnation)
			require.NoError(t, operator.ValidateRemoval())
			require.Error(t, operator.Validate())
			require.Error(t, makeRequest("", "invalid").ValidateRemoval())
			require.NoError(t, makeRequest("22222222-2222-4222-8222-222222222222", "").ValidateRemoval())
		})
	}
}
