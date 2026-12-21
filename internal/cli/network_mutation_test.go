package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/cli"
	"mvmctl/internal/cli/common"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func TestNetworkSyncStructuredOutcomes(t *testing.T) {
	rootFailure := errs.New(errs.CodeNetworkError, "receiver did not acknowledge network",
		errs.WithClass(errs.ClassInternal), errs.WithEntity("network-b"),
		errs.WithDetails(map[string]any{"outcome_unknown": true}))
	wantError := &common.OutputError{
		Code: errs.CodeNetworkError, Class: errs.ClassInternal, Message: "receiver did not acknowledge network",
		Op: rootFailure.Op, Entity: "network-b", Details: map[string]any{"outcome_unknown": true},
	}
	counts := map[string]int{"verified": 1, "added": 0, "orphaned": 0}
	first := results.MutationOutcome{ID: "network-a", Effect: results.MutationAcknowledged}
	failed := results.MutationOutcome{ID: "network-b", Effect: results.MutationUnknown, Err: rootFailure}
	failedJSON := map[string]any{"id": "network-b", "effect": "unknown", "error": wantError}
	for _, tc := range []struct {
		name, status string
		result       map[string]map[string]int
		outcomes     []results.MutationOutcome
		wantData     any
	}{
		{
			name: "failure after acknowledgement", status: "partial",
			result: map[string]map[string]int{"network-a": counts}, outcomes: []results.MutationOutcome{first, failed},
			wantData: map[string]any{"items": []any{
				map[string]any{"id": "network-a", "effect": "acknowledged", "error": nil}, failedJSON,
			}},
		},
		{
			name: "first failure", status: "error", outcomes: []results.MutationOutcome{failed},
			wantData: map[string]any{"items": []any{failedJSON}},
		},
		{
			name: "confirmed absence before first failure", status: "error",
			outcomes: []results.MutationOutcome{{ID: "network-a", Effect: results.MutationAbsent}, failed},
			wantData: map[string]any{"items": []any{
				map[string]any{"id": "network-a", "effect": "already_absent", "error": nil}, failedJSON,
			}},
		},
		{
			name: "complete success", status: "success",
			result:   map[string]map[string]int{"network-a": counts, "network-b": counts},
			wantData: map[string]map[string]int{"network-a": counts, "network-b": counts},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			common.BeginOutput(true)
			t.Cleanup(func() { common.BeginOutput(false) })
			root := cli.NewNetworkCmd(&testutil.MockNetworkAPI{
				NetworkSyncFunc: func(context.Context, inputs.NetworkInput) (map[string]map[string]int, error) {
					if tc.outcomes == nil {
						return tc.result, nil
					}
					return tc.result, &results.MutationBatchError{Outcomes: tc.outcomes, Cause: rootFailure}
				},
			}, nil)
			root.SilenceErrors, root.SilenceUsage = true, true
			root.SetArgs([]string{"sync"})
			var output bytes.Buffer
			err := common.FinishOutput(&output, root.ExecuteContext(t.Context()))
			var expectedError *common.OutputError
			if tc.outcomes == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, rootFailure)
				expectedError = wantError
			}
			var got common.OutputEnvelope
			require.NoError(t, json.Unmarshal(output.Bytes(), &got))
			var data any
			wantData, err := json.Marshal(tc.wantData)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(wantData, &data))
			want := common.OutputEnvelope{SchemaVersion: 1, Status: tc.status, Data: data, Error: expectedError}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("network sync output mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
