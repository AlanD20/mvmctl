package firewall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"mvmctl/internal/lib/authorityfs"
)

// BeginNetworkRemovalRetry inspects an applying generation without replay. The caller must
// compare the durable removal plan and verify the exact pending firewall change before activation.
func BeginNetworkRemovalRetry(
	ctx context.Context, mutation *authorityfs.NetworkMutation, binding PolicyBinding, priorBoot, allowPristine bool,
) (*MutationLease, error) {
	return beginPolicyChange(ctx, mutation, binding, generationAdmission{
		committedOnly: true, inspectApplying: true, inspectPriorBoot: priorBoot, allowPristine: allowPristine,
	})
}

func (state *mutationLeaseState) loadPendingNetworkRemoval(ctx context.Context, record generationRecord) error {
	journal, raw, evidence, found, err := state.store.readIntent(ctx)
	if err != nil {
		return err
	}
	if !found || journal.BootID != state.binding.BootID || journal.HostNamespace != state.binding.HostNamespace {
		return generationAuthorityError("applying firewall removal intent binding differs", nil, nil)
	}
	before, err := journal.Before.compile()
	if err != nil {
		return err
	}
	target, err := journal.Target.compile()
	if err != nil {
		return err
	}
	if record.before == nil || record.target == nil || *record.before != generationRecordIdentityFromCompiled(before) ||
		*record.target != generationRecordIdentityFromCompiled(target) {
		return generationAuthorityError("applying firewall removal intent differs from the generation", nil, nil)
	}
	state.intent, state.compiled = journal.Before, before
	if beforeErr := verifyExactCommittedGeneration(ctx, state.network.kernel, before); beforeErr != nil {
		if targetErr := verifyExactCommittedGeneration(ctx, state.network.kernel, target); targetErr != nil {
			return generationAuthorityError(
				"pending removal kernel state is unknown",
				errors.Join(beforeErr, targetErr), nil,
			)
		}
		state.compiled = target
	}
	state.journalRaw, state.journalEvidence = raw, evidence
	state.pendingRemoval = &journal
	return nil
}

func (state *mutationLeaseState) verifyPendingNetworkRemoval(
	network NetworkIntent, bindings []FloatingIPBinding,
) error {
	journal := state.pendingRemoval
	if journal == nil {
		return nil
	}
	want, err := json.Marshal(journal.Target)
	if err != nil {
		return generationAuthorityError("encode pending firewall removal target", err, nil)
	}
	matches := func(candidate Intent) bool {
		raw, err := json.Marshal(candidate)
		return err == nil && bytes.Equal(raw, want)
	}
	if requireFloatingIPNetworkAbsent(journal.Before, network.NetworkID) == nil &&
		matches(networkRemovalTarget(journal.Before, network.NetworkID)) {
		return nil
	}
	for _, binding := range bindings {
		if slices.Contains(journal.Before.FloatingIPs, binding) &&
			matches(floatingIPRemovalTarget(journal.Before, binding.ID)) {
			return nil
		}
		fenced, err := state.floatingIPOwnershipIntent(binding, false)
		if err == nil && matches(fenced) {
			return nil
		}
	}
	return generationAuthorityError("pending firewall change differs from the admitted network removal", nil, nil)
}

func (state *mutationLeaseState) replayPendingNetworkRemoval(ctx context.Context) error {
	_, raw, evidence, found, err := state.store.readIntent(ctx)
	if err != nil {
		return err
	}
	if !found || evidence != state.journalEvidence || !bytes.Equal(raw, state.journalRaw) {
		return generationAuthorityError("applying firewall removal intent changed before replay", nil, nil)
	}
	if err := state.loadIntent(ctx, false); err != nil {
		return err
	}
	state.pendingRemoval = nil
	return nil
}
