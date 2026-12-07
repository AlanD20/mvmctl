package firewall

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"

	"mvmctl/internal/lib/crypto"
	"mvmctl/pkg/errs"
)

// EnsureLabelTrafficPolicy updates the authenticated operator's policy inventory.
// A selector can only match the operator's admitted endpoints.
func EnsureLabelTrafficPolicy(
	ctx context.Context, ownerUID uint32, source, destination VMPolicyEndpoint,
	transport Protocol, ports PortInterval, claim, expected string,
) (policy LabelTrafficPolicy, receipt PolicyReceipt, err error) {
	policy = LabelTrafficPolicy{
		OwnerUID: ownerUID, Source: source, Destination: destination, Protocol: transport, Ports: ports,
		ClaimID: claim, Incarnation: crypto.UUIDV4(),
	}
	if ownerUID == 0 || !validPolicyOwnership(claim, policy.Incarnation) ||
		!validPolicyOwnership("", expected) || (expected != "" && claim == "") {
		return LabelTrafficPolicy{}, PolicyReceipt{}, invalidGeneration(
			"invalid label traffic policy request ownership",
		)
	}
	policy.ID, err = policy.identity()
	if err != nil {
		return LabelTrafficPolicy{}, PolicyReceipt{}, err
	}
	if err := requirePolicyInventoryRepresentable(ctx, LabelTrafficPolicyListAction, policy); err != nil {
		return LabelTrafficPolicy{}, PolicyReceipt{}, err
	}
	err = withLogicalPolicyMutation(ctx, func(mutation *logicalPolicyMutation) error {
		for _, existing := range mutation.before.LabelTrafficPolicies {
			if existing.ID != policy.ID {
				continue
			}
			if existing.OwnerUID != ownerUID ||
				(expected != "" && existing.Incarnation != expected) {
				return policyOwnershipConflict()
			}
			policy = existing
			return verifyExactCommittedGeneration(ctx, mutation.kernel, mutation.compiled)
		}
		if expected != "" {
			return policyOwnershipConflict()
		}
		target := cloneIntent(mutation.before)
		target.LabelTrafficPolicies = append(target.LabelTrafficPolicies, policy)
		return mutation.publish(ctx, target, 0)
	})
	if err != nil {
		return LabelTrafficPolicy{}, PolicyReceipt{}, err
	}
	return policy, PolicyReceipt{
		Incarnation: policy.Incarnation, ClaimID: policy.ClaimID,
		WasCreated: claim != "" && policy.ClaimID == claim,
	}, nil
}

// RemoveLabelTrafficPolicy removes the exact rule instance when a workflow supplies its claim.
func RemoveLabelTrafficPolicy(ctx context.Context, ownerUID uint32, policyID, claim, expected string) error {
	if ownerUID == 0 || validateGenerationID(policyID) != nil || !validPolicyOwnership("", expected) ||
		(claim != "" && !policyOwnershipPattern.MatchString(claim)) {
		return invalidGeneration("invalid label traffic policy removal ownership")
	}
	return withLogicalPolicyMutation(ctx, func(mutation *logicalPolicyMutation) error {
		return mutation.removeLabelTrafficPolicy(ctx, ownerUID, policyID, claim, expected, false)
	})
}

// RemoveLabelTrafficPolicyByID selects and revokes an exact grant of the authenticated operator.
func RemoveLabelTrafficPolicyByID(ctx context.Context, ownerUID uint32, policyID string) error {
	if ownerUID == 0 || validateGenerationID(policyID) != nil {
		return invalidGeneration("invalid exact label traffic policy removal identity")
	}
	return withLogicalPolicyMutation(ctx, func(mutation *logicalPolicyMutation) error {
		return mutation.removeLabelTrafficPolicy(ctx, ownerUID, policyID, "", "", true)
	})
}

func (mutation *logicalPolicyMutation) removeLabelTrafficPolicy(
	ctx context.Context, ownerUID uint32, policyID, claim, expected string, requireMatch bool,
) error {
	for index, policy := range mutation.before.LabelTrafficPolicies {
		if policy.ID != policyID || policy.OwnerUID != ownerUID {
			continue
		}
		if (claim != "" && policy.ClaimID != claim) || (expected != "" && policy.Incarnation != expected) {
			return policyOwnershipConflict()
		}
		target := cloneIntent(mutation.before)
		target.LabelTrafficPolicies = slices.Delete(target.LabelTrafficPolicies, index, index+1)
		return mutation.publish(ctx, target, 0)
	}
	if requireMatch {
		removed, err := mutation.provesLabelTrafficRemoval(ownerUID, policyID)
		if err != nil {
			return err
		}
		if !removed {
			return errs.NotFound(errs.CodePolicyNotFound, "label traffic policy not found", errs.WithEntity(policyID))
		}
		// The committed rename may have survived a failed directory sync. Seal it before acknowledging replay.
		if err := mutation.lease.state.sealRetainedRecord(ctx); err != nil {
			return err
		}
	}
	return verifyExactCommittedGeneration(ctx, mutation.kernel, mutation.compiled)
}

func (mutation *logicalPolicyMutation) provesLabelTrafficRemoval(ownerUID uint32, policyID string) (bool, error) {
	if mutation.previous == nil {
		return false, nil
	}
	for index, policy := range mutation.previous.LabelTrafficPolicies {
		if policy.ID != policyID || policy.OwnerUID != ownerUID {
			continue
		}
		// Compare the entire successor, so VM retirement or a different logical edit cannot supply a receipt.
		target := *mutation.previous
		target.LabelTrafficPolicies = slices.Delete(slices.Clone(target.LabelTrafficPolicies), index, index+1)
		expected, err := json.Marshal(target)
		if err != nil {
			return false, err
		}
		current, err := json.Marshal(mutation.before)
		return bytes.Equal(expected, current), err
	}
	return false, nil
}

func (intent *Intent) removeLabelTrafficForVM(ownerUID uint32, vmID string) {
	intent.LabelTrafficPolicies = slices.DeleteFunc(intent.LabelTrafficPolicies, func(policy LabelTrafficPolicy) bool {
		return policy.OwnerUID == ownerUID && (policy.Source.VMID == vmID || policy.Destination.VMID == vmID)
	})
}

// ListLabelTrafficPolicies returns one page from the authenticated operator's committed view.
func ListLabelTrafficPolicies(
	ctx context.Context, ownerUID uint32, request PolicyInventoryRequest,
) (PolicyInventoryPage[LabelTrafficPolicy], error) {
	var zero PolicyInventoryPage[LabelTrafficPolicy]
	if ownerUID == 0 {
		return zero, invalidGeneration("policy listing requires an authenticated owner")
	}
	if err := request.Validate(); err != nil {
		return zero, err
	}
	var policies []LabelTrafficPolicy
	if err := withCommittedLabelIntent(ctx, func(intent Intent) error {
		policies = ownerPolicyInventory(intent.LabelTrafficPolicies, ownerUID)
		return nil
	}); err != nil {
		return zero, err
	}
	return newPolicyInventoryPage(ctx, LabelTrafficPolicyListAction, request, policies)
}
