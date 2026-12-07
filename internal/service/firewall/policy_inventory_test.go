package firewall

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/pkg/errs"
)

func TestLabelTrafficInventoryTraversesWireBoundary(t *testing.T) {
	policies := make([]LabelTrafficPolicy, 0, 9)
	for index := range 9 {
		owner := uint32(1000)
		if index == 8 {
			owner = 1001
		}
		policy := LabelTrafficPolicy{
			OwnerUID: owner, Source: inventoryTestSelector(index), Destination: inventoryTestSelector(100),
			Protocol: TCP, Ports: PortInterval{First: 1, Last: 1},
			Incarnation: "99999999-9999-4999-8999-999999999999",
		}
		var err error
		policy.ID, err = policy.identity()
		require.NoError(t, err)
		policies = append(policies, policy)
	}
	testPolicyInventoryWireBoundary(t, LabelTrafficPolicyListAction, policies)
}

func TestExecInventoryTraversesWireBoundary(t *testing.T) {
	policies := make([]ExecPolicyIntent, 0, 9)
	for index := range 9 {
		owner := uint32(1000)
		if index == 8 {
			owner = 1001
		}
		policy := ExecPolicyIntent{
			OwnerUID: owner, Source: inventoryTestSelector(index), Destination: inventoryTestSelector(100),
			TargetUser: "operator", Incarnation: "99999999-9999-4999-8999-999999999999",
		}
		var err error
		policy.ID, err = policy.identity()
		require.NoError(t, err)
		policies = append(policies, policy)
	}
	testPolicyInventoryWireBoundary(t, VMExecPolicyListAction, policies)
}

func inventoryTestSelector(index int) VMPolicyEndpoint {
	labels := make(model.VMLabelSelector, 32)
	for key := range 32 {
		labels[fmt.Sprintf("%03d%s", key, strings.Repeat("k", 60))] = fmt.Sprintf(
			"%03d%s",
			index,
			strings.Repeat("v", 60),
		)
	}
	return VMPolicyEndpoint{Labels: labels}
}

func testPolicyInventoryWireBoundary[T inventoryPolicy](t *testing.T, action string, inputs []T) {
	t.Helper()
	for _, size := range []int{7, 8} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			// Include the last, foreign-owner policy in both censuses.
			input := append(append([]T{}, inputs[:size]...), inputs[len(inputs)-1])
			owner := uint32(1000)
			allInOne := PolicyInventoryPage[T]{Policies: inputs[:size], Digest: strings.Repeat("a", 64)}
			err := privilegedwire.EncodeSuccess(t.Context(), io.Discard, action, allInOne)
			wantPages := 1
			if size == 7 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "exceeds 65536 bytes")
				wantPages = 2
			}
			pages := 0
			policies, err := ReadPolicyInventory(t.Context(), owner,
				func(ctx context.Context, request PolicyInventoryRequest) (PolicyInventoryPage[T], error) {
					pages++
					page, err := newPolicyInventoryPage(ctx, action, request, ownerPolicyInventory(input, owner))
					require.NoError(t, err)
					var response bytes.Buffer
					require.NoError(t, privilegedwire.EncodeSuccess(ctx, &response, action, page))
					decoded, err := privilegedwire.DecodeResponse[PolicyInventoryPage[T]](ctx, &response, action)
					require.NoError(t, err)
					return decoded.Result(), nil
				})
			require.NoError(t, err)
			require.ElementsMatch(t, inputs[:size], policies)
			require.Equal(t, wantPages, pages)
		})
	}
}

func TestExecInventoryRejectsChangedOrIncompletePages(t *testing.T) {
	input := make([]ExecPolicyIntent, 8)
	for index := range input {
		policy := ExecPolicyIntent{
			OwnerUID: 1000, Source: inventoryTestSelector(index), Destination: inventoryTestSelector(100),
			TargetUser: "operator", Incarnation: "99999999-9999-4999-8999-999999999999",
		}
		var err error
		policy.ID, err = policy.identity()
		require.NoError(t, err)
		input[index] = policy
	}
	snapshot := ownerPolicyInventory(input, 1000)
	for _, name := range []string{"revision change", "early terminal page", "non-advancing page"} {
		t.Run(name, func(t *testing.T) {
			var first PolicyInventoryPage[ExecPolicyIntent]
			policies, err := ReadPolicyInventory(
				t.Context(),
				1000,
				func(ctx context.Context, request PolicyInventoryRequest) (PolicyInventoryPage[ExecPolicyIntent], error) {
					if request.AfterID == "" {
						page, err := newPolicyInventoryPage(ctx, VMExecPolicyListAction, request, snapshot)
						require.NoError(t, err)
						require.True(t, page.More)
						first = page
						page.More = name != "early terminal page"
						return page, nil
					}
					if name == "non-advancing page" {
						return first, nil
					}
					current := append([]ExecPolicyIntent{}, snapshot...)
					current[len(current)-1].Incarnation = "88888888-8888-4888-8888-888888888888"
					return newPolicyInventoryPage(ctx, VMExecPolicyListAction, request, current)
				},
			)
			require.Nil(t, policies)
			var domain *errs.DomainError
			require.ErrorAs(t, err, &domain)
			require.Equal(t, errs.CodePolicyListFailed, domain.Code)
			if name == "revision change" {
				require.Equal(t, errs.ClassConflict, domain.Class)
			}
		})
	}
}
