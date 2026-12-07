package api

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/service/firewall"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func TestRootPolicyRemovalPreflightsAliasesAndPreservesEarlierAcknowledgements(t *testing.T) {
	const incarnation = "99999999-9999-4999-8999-999999999999"
	early := strings.Repeat("a", 64)
	late := strings.Repeat("b", 64)
	ambiguous := errs.New(errs.CodePolicyAmbiguous, "ambiguous policy identifier")
	var requests []firewall.PolicyRemovalRequest
	err := removeRootPolicySelections(t.Context(), []string{late, early, "b"},
		func(_ context.Context, request firewall.PolicyRemovalRequest) (firewall.PolicyRemovalResult, error) {
			requests = append(requests, request)
			switch request.PolicyID {
			case early:
				return firewall.PolicyRemovalResult{PolicyID: early, Incarnation: incarnation}, nil
			case late:
				return firewall.PolicyRemovalResult{PolicyID: late, Incarnation: incarnation}, nil
			case "b":
				if request.Inspect {
					return firewall.PolicyRemovalResult{PolicyID: late, Incarnation: incarnation}, nil
				}
				return firewall.PolicyRemovalResult{}, ambiguous
			default:
				t.Fatalf("unexpected selector %q", request.PolicyID)
				return firewall.PolicyRemovalResult{}, nil
			}
		})
	require.Equal(t, []firewall.PolicyRemovalRequest{
		{PolicyID: late, Inspect: true}, {PolicyID: early, Inspect: true}, {PolicyID: "b", Inspect: true},
		{PolicyID: early, MatchID: early, Incarnation: incarnation},
		{PolicyID: "b", MatchID: late, Incarnation: incarnation},
	}, requests)
	var batch *results.MutationBatchError
	require.ErrorAs(t, err, &batch)
	require.Equal(t, []results.MutationOutcome{
		{ID: early, Effect: results.MutationAcknowledged},
		{ID: late, Effect: results.MutationUnattempted, Err: ambiguous},
	}, batch.Outcomes)
}
