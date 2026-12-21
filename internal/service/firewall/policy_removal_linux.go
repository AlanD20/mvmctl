package firewall

import (
	"context"
	"slices"
)

// SelectLabelTrafficPolicy resolves or revokes an operator's selected label traffic intent.
func SelectLabelTrafficPolicy(
	ctx context.Context, ownerUID uint32, request PolicyRemovalRequest,
) (PolicyRemovalResult, error) {
	return selectOrRemovePolicy(ctx, ownerUID, request, 0, labelTrafficRemovalPolicies, withoutLabelTrafficPolicy)
}

func labelTrafficRemovalPolicies(intent Intent) []LabelTrafficPolicy {
	return intent.LabelTrafficPolicies
}

func withoutLabelTrafficPolicy(intent Intent, index int) Intent {
	intent.LabelTrafficPolicies = slices.Delete(slices.Clone(intent.LabelTrafficPolicies), index, index+1)
	return intent
}

// SelectVMExecPolicy resolves or revokes an operator's selected exec intent.
func SelectVMExecPolicy(
	ctx context.Context, ownerUID uint32, request PolicyRemovalRequest,
) (PolicyRemovalResult, error) {
	return selectOrRemovePolicy(ctx, ownerUID, request, ownerUID,
		func(intent Intent) []ExecPolicyIntent { return intent.ExecPolicies },
		func(intent Intent, index int) Intent {
			intent.ExecPolicies = slices.Delete(slices.Clone(intent.ExecPolicies), index, index+1)
			return intent
		})
}

func selectOrRemovePolicy[T inventoryPolicy](
	ctx context.Context, ownerUID uint32, request PolicyRemovalRequest, execOwner uint32,
	inventory func(Intent) []T, remove func(Intent, int) Intent,
) (PolicyRemovalResult, error) {
	if ownerUID == 0 {
		return PolicyRemovalResult{}, invalidGeneration("policy selection requires an authenticated owner")
	}
	if err := request.Validate(); err != nil {
		return PolicyRemovalResult{}, err
	}
	var result PolicyRemovalResult
	if request.Inspect {
		err := withCommittedLabelIntent(ctx, func(intent Intent) error {
			policies := inventory(intent)
			index, err := selectPolicyRemoval(policies, ownerUID, request)
			if err != nil {
				return err
			}
			if index == -1 {
				return selectedPolicyNotFound(request)
			}
			result = policyRemovalReceipt(policies[index])
			return nil
		})
		return result, err
	}
	err := withLogicalPolicyMutation(ctx, func(mutation *logicalPolicyMutation) error {
		var err error
		result, err = applySelectedPolicyRemoval(ctx, mutation, ownerUID, request, execOwner, inventory, remove)
		return err
	})
	return result, err
}

func applySelectedPolicyRemoval[T inventoryPolicy](
	ctx context.Context,
	mutation *logicalPolicyMutation,
	ownerUID uint32,
	request PolicyRemovalRequest,
	execOwner uint32,
	inventory func(Intent) []T,
	remove func(Intent, int) Intent,
) (PolicyRemovalResult, error) {
	policies := inventory(mutation.before)
	index, err := selectPolicyRemoval(policies, ownerUID, request)
	if err != nil {
		return PolicyRemovalResult{}, err
	}
	if index == -1 {
		if mutation.previous == nil {
			return PolicyRemovalResult{}, selectedPolicyNotFound(request)
		}
		previous := inventory(*mutation.previous)
		index, err := selectPolicyRemoval(previous, ownerUID, request)
		if err != nil || index == -1 {
			return PolicyRemovalResult{}, selectedPolicyNotFound(request)
		}
		removed, err := exactPolicyRemovalSuccessor(remove(*mutation.previous, index), mutation.before)
		if err != nil {
			return PolicyRemovalResult{}, err
		}
		if !removed {
			return PolicyRemovalResult{}, selectedPolicyNotFound(request)
		}
		if err := mutation.lease.state.sealRetainedRecord(ctx); err != nil {
			return PolicyRemovalResult{}, err
		}
		if err := verifyExactCommittedGeneration(ctx, mutation.kernel, mutation.compiled); err != nil {
			return PolicyRemovalResult{}, err
		}
		if execOwner != 0 {
			if err := mutation.recoverExecPolicyIndex(ctx, execOwner); err != nil {
				return PolicyRemovalResult{}, err
			}
		}
		return policyRemovalReceipt(previous[index]), nil
	}
	if execOwner != 0 {
		if err := mutation.recoverExecPolicyIndex(ctx, execOwner); err != nil {
			return PolicyRemovalResult{}, err
		}
	}
	if err := mutation.publishPolicyRemoval(ctx, remove(mutation.before, index), execOwner); err != nil {
		return PolicyRemovalResult{}, err
	}
	return policyRemovalReceipt(policies[index]), nil
}
