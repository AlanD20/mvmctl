package firewall

import (
	"bytes"
	"encoding/json"
	"strings"

	"mvmctl/pkg/errs"
)

// PolicyRemovalRequest selects an operator-owned grant by its full ID or a unique prefix.
// A batch preflight supplies a receipt so a replacement or a newly ambiguous prefix cannot be revoked.
type PolicyRemovalRequest struct {
	PolicyID    string `json:"policy_id"`
	MatchID     string `json:"match_id,omitempty"`
	Incarnation string `json:"incarnation,omitempty"`
	Inspect     bool   `json:"inspect,omitempty"`
}

// PolicyRemovalResult identifies the selected root policy and its immutable incarnation.
type PolicyRemovalResult struct {
	PolicyID    string `json:"policy_id"`
	Incarnation string `json:"incarnation"`
}

func (request PolicyRemovalRequest) Validate() error {
	prefix := request.PolicyID
	if len(prefix) == 0 || len(prefix) > 64 || !allCharacters(prefix, func(value byte) bool {
		return value >= '0' && value <= '9' || value >= 'a' && value <= 'f'
	}) {
		return errs.New(errs.CodeValidationFailed, "invalid policy removal identifier")
	}
	if request.MatchID != "" || request.Incarnation != "" {
		if request.Inspect || validateGenerationID(request.MatchID) != nil ||
			!strings.HasPrefix(request.MatchID, prefix) || !policyOwnershipPattern.MatchString(request.Incarnation) {
			return errs.New(errs.CodeValidationFailed, "invalid policy removal selection receipt")
		}
	}
	return nil
}

func (result PolicyRemovalResult) Validate(request PolicyRemovalRequest) error {
	if validateGenerationID(result.PolicyID) != nil || !strings.HasPrefix(result.PolicyID, request.PolicyID) ||
		!policyOwnershipPattern.MatchString(result.Incarnation) || request.MatchID != "" &&
		(result.PolicyID != request.MatchID || result.Incarnation != request.Incarnation) {
		return errs.New(errs.CodePolicySyncFailed, "root policy removal receipt differs from selection")
	}
	return nil
}

func selectPolicyRemoval[T inventoryPolicy](
	policies []T, ownerUID uint32, request PolicyRemovalRequest,
) (int, error) {
	index := -1
	for candidate, policy := range policies {
		if policy.inventoryOwner() != ownerUID || !strings.HasPrefix(policy.inventoryID(), request.PolicyID) {
			continue
		}
		if index != -1 {
			return -1, errs.New(
				errs.CodePolicyAmbiguous,
				"ambiguous policy identifier",
				errs.WithEntity(request.PolicyID),
			)
		}
		index = candidate
	}
	if index != -1 && request.MatchID != "" {
		policy := policies[index]
		if policy.inventoryID() != request.MatchID || policy.inventoryIncarnation() != request.Incarnation {
			return -1, policyOwnershipConflict()
		}
	}
	return index, nil
}

func policyRemovalReceipt[T inventoryPolicy](policy T) PolicyRemovalResult {
	return PolicyRemovalResult{PolicyID: policy.inventoryID(), Incarnation: policy.inventoryIncarnation()}
}

func selectedPolicyNotFound(request PolicyRemovalRequest) error {
	if request.MatchID != "" {
		return policyOwnershipConflict()
	}
	return errs.NotFound(errs.CodePolicyNotFound, "policy not found", errs.WithEntity(request.PolicyID))
}

func exactPolicyRemovalSuccessor(want, current Intent) (bool, error) {
	expected, err := json.Marshal(want)
	if err != nil {
		return false, err
	}
	actual, err := json.Marshal(current)
	return bytes.Equal(expected, actual), err
}
