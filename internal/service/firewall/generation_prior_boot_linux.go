package firewall

import (
	"bytes"
	"context"
)

// retirePriorBootRecord retires old kernel authority only after observing an empty current namespace.
// CALLER MUST HOLD: the concrete network mutation lock and host-global firewall lock.
// CRITICAL: This path never applies an old generation or deletes a kernel object.
func (authority *productionGenerationNetworkAuthority) retirePriorBootRecord(
	ctx context.Context,
	store *generationRecordStore,
	binding generationRecordBinding,
	previous generationRecord,
	previousEvidence generationRecordFileEvidence,
) (generationRecord, generationRecordFileEvidence, error) {
	if _, err := authority.firewallGenerationNamespace(ctx); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	return retirePriorBootGeneration(ctx, authority.kernel, store, binding, previous, previousEvidence)
}

// A separate network hold is unnecessary for verified empty-namespace retirement by metadata operations.
func retirePriorBootGeneration(
	ctx context.Context, kernel generationKernelApplication, store *generationRecordStore,
	binding generationRecordBinding, previous generationRecord, previousEvidence generationRecordFileEvidence,
) (generationRecord, generationRecordFileEvidence, error) {
	plan, err := inspectPriorBootRetirement(ctx, kernel, store, binding, previous)
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	// Reseal a reopened reset journal before publishing current-boot authority.
	if _, _, err := store.writeIntent(ctx, plan.raw, plan.evidence, plan.reset); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	// CRITICAL: Recheck both tables immediately before rebinding the durable record to this boot.
	// A crash after the journal rename resumes only from its exact old-record transition evidence.
	if err := verifyExactCommittedGeneration(ctx, kernel, plan.empty); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	current, err := newCommittedGenerationRecord(binding, generationRecordIdentityFromCompiled(plan.empty))
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	proof, err := store.replace(ctx, previous, previousEvidence, current)
	if err != nil {
		return generationRecord{}, proof, err
	}
	return current, proof, nil
}

// Prior-boot admission can inspect the same dormant projection without rebinding anything.
type priorBootRetirementPlan struct {
	empty    compiledGeneration
	reset    intentJournal
	raw      []byte
	evidence generationRecordFileEvidence
}

func inspectPriorBootRetirement(
	ctx context.Context, kernel generationKernelApplication, store *generationRecordStore,
	binding generationRecordBinding, previous generationRecord,
) (priorBootRetirementPlan, error) {
	if err := validateGenerationRecord(previous); err != nil {
		return priorBootRetirementPlan{}, err
	}
	if previous.binding.bootID == binding.bootID {
		return priorBootRetirementPlan{}, generationAuthorityError(
			"same-boot firewall authority cannot be reset",
			nil,
			nil,
		)
	}
	empty, err := compileGeneration(generationIntent{})
	if err != nil {
		return priorBootRetirementPlan{}, err
	}
	if err := verifyExactCommittedGeneration(ctx, kernel, empty); err != nil {
		return priorBootRetirementPlan{}, err
	}
	journal, raw, evidence, found, err := store.readIntent(ctx)
	if err != nil {
		return priorBootRetirementPlan{}, err
	}
	if !found {
		if err := verifyBootstrapIntent(previous, empty, nil); err != nil {
			return priorBootRetirementPlan{}, generationAuthorityError(
				"prior-boot firewall intent journal is missing", err, nil,
			)
		}
		journal = initialIntentJournal(previous.binding)
	}
	currentNamespace := NamespaceIdentity{Device: binding.namespace.device, Inode: binding.namespace.inode}
	var prior priorBootIntent
	switch {
	case journal.BootID == previous.binding.bootID && journal.HostNamespace == (NamespaceIdentity{
		Device: previous.binding.namespace.device, Inode: previous.binding.namespace.inode,
	}):
		if previous.lifecycle == generationRecordBootstrapping {
			if err := verifyBootstrapIntent(previous, empty, raw); err != nil {
				return priorBootRetirementPlan{}, err
			}
		}
		prior = priorBootIntent{
			Record: generationRecordToWire(previous),
			Before: journal.Before,
			Target: journal.Target,
		}
		// A previously rebound journal already has one dormant desired intent. If it is
		// still the current committed empty generation, only Target supplies logical state.
		// Keep the same empty before identity without encoding a second dormant copy.
		if journal.PriorBoot != nil && journal.PriorBoot.Compact && previous.lifecycle == generationRecordCommitted &&
			previous.committed == generationRecordIdentityFromCompiled(empty) {
			prior.Before = Intent{}
		}
	case journal.PriorBoot != nil:
		prior = *journal.PriorBoot
		if !generationRecordsEqual(generationRecordFromWire(prior.Record), previous) {
			return priorBootRetirementPlan{}, generationAuthorityError(
				"prior-boot firewall transition record differs",
				nil,
				nil,
			)
		}
	default:
		return priorBootRetirementPlan{}, generationAuthorityError(
			"prior-boot firewall intent binding differs",
			nil,
			nil,
		)
	}
	dormant, err := priorBootDormantIntent(prior)
	if err != nil {
		return priorBootRetirementPlan{}, err
	}
	projection, err := dormant.compile()
	if err != nil {
		return priorBootRetirementPlan{}, err
	}
	if generationRecordIdentityFromCompiled(projection) != generationRecordIdentityFromCompiled(empty) {
		return priorBootRetirementPlan{}, generationAuthorityError(
			"prior-boot firewall intent retains active kernel projection",
			nil,
			nil,
		)
	}
	prior.Compact = true
	reset := intentJournal{
		SchemaVersion: intentJournalSchema, BootID: binding.bootID, HostNamespace: currentNamespace,
		Before: dormant, Target: dormant, PriorBoot: &prior,
	}
	if journal.BootID != previous.binding.bootID {
		journalBinding := generationRecordBinding{bootID: journal.BootID, namespace: generationNamespaceIdentity{
			device: journal.HostNamespace.Device, inode: journal.HostNamespace.Inode,
		}}
		if err := validateGenerationRecordBinding(journalBinding); err != nil {
			return priorBootRetirementPlan{}, err
		}
		expectedReset := reset
		expectedReset.BootID = journal.BootID
		expectedReset.HostNamespace = journal.HostNamespace
		// Reopen a legacy rebind only when its saved dormant and historical projections are exact.
		expectedPrior := prior
		expectedPrior.Compact = journal.PriorBoot.Compact
		expectedReset.PriorBoot = &expectedPrior
		canonical, encodeErr := encodeIntentJournal(expectedReset)
		if encodeErr != nil || !bytes.Equal(raw, canonical) {
			return priorBootRetirementPlan{}, generationAuthorityError(
				"prior-boot firewall transition intent differs",
				encodeErr,
				nil,
			)
		}
	}
	return priorBootRetirementPlan{
		empty: empty, reset: reset, raw: raw, evidence: evidence,
	}, nil
}

func priorBootDormantIntent(prior priorBootIntent) (Intent, error) {
	record := generationRecordFromWire(prior.Record)
	if err := validateGenerationRecord(record); err != nil {
		return Intent{}, err
	}
	dormant, err := selectGenerationIntent(record, prior.Before, prior.Target, historicalGenerationIdentity)
	if err != nil {
		return Intent{}, err
	}
	dormant.Endpoints = nil
	dormant.ActiveNetworks = nil
	return dormant, nil
}

func historicalGenerationIdentity(intent Intent) (generationRecordIdentity, error) {
	resolved, err := intent.resolveGenerationIntent()
	if err != nil {
		return generationRecordIdentity{}, err
	}
	compiled, err := compileGenerationProjection(resolved, false)
	if err != nil {
		return generationRecordIdentity{}, err
	}
	return generationRecordIdentityFromCompiled(compiled), nil
}

func selectPriorBootIntent(record generationRecord, beforeIntent, targetIntent Intent) (Intent, error) {
	return selectGenerationIntent(
		record,
		beforeIntent,
		targetIntent,
		func(intent Intent) (generationRecordIdentity, error) {
			compiled, err := intent.compile()
			if err != nil {
				return generationRecordIdentity{}, err
			}
			return generationRecordIdentityFromCompiled(compiled), nil
		},
	)
}

func selectGenerationIntent(
	record generationRecord, beforeIntent, targetIntent Intent,
	identity func(Intent) (generationRecordIdentity, error),
) (Intent, error) {
	beforeIdentity, err := identity(beforeIntent)
	if err != nil {
		return Intent{}, err
	}
	targetIdentity, err := identity(targetIntent)
	if err != nil {
		return Intent{}, err
	}
	switch record.lifecycle {
	case generationRecordBootstrapping:
		journal := initialIntentJournal(record.binding)
		journal.Before, journal.Target = beforeIntent, targetIntent
		raw, err := encodeIntentJournal(journal)
		if err != nil {
			return Intent{}, err
		}
		empty, err := compileGeneration(generationIntent{})
		if err != nil {
			return Intent{}, err
		}
		if err := verifyBootstrapIntent(record, empty, raw); err != nil {
			return Intent{}, err
		}
		return Intent{}, nil
	case generationRecordCommitted:
		if record.committed == targetIdentity {
			return targetIntent, nil
		}
		if record.committed == beforeIdentity {
			return beforeIntent, nil
		}
	case generationRecordApplying:
		if record.before != nil && record.target != nil && *record.before == beforeIdentity &&
			*record.target == targetIdentity {
			// The root applying record authorizes this desired transition. Reboot retires only its
			// kernel projection; the logical target remains the durable reconciliation intent.
			return targetIntent, nil
		}
	}
	return Intent{}, generationAuthorityError(
		"prior-boot firewall intent does not match generation authority",
		nil,
		nil,
	)
}
