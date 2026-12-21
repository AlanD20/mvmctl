package firewall

import (
	"bytes"
	"context"

	"mvmctl/internal/lib/authorityfs"
)

type productionGenerationNetworkAuthority struct {
	mutation *authorityfs.NetworkMutation
	kernel   *kernelObservationNamespaceLease
	identity generationNamespaceIdentity
}

func (authority *productionGenerationNetworkAuthority) firewallGenerationNamespace(
	ctx context.Context,
) (generationNamespaceIdentity, error) {
	if authority == nil || authority.mutation == nil || authority.kernel == nil {
		return generationNamespaceIdentity{}, generationAuthorityError(
			"network mutation authority is unavailable",
			nil,
			nil,
		)
	}
	if err := authority.mutation.Verify(ctx); err != nil {
		return generationNamespaceIdentity{}, preserveGenerationAuthorityError("verify network mutation lock", err)
	}
	return verifyPinnedGenerationNamespace(ctx, authority.kernel, authority.identity)
}

func verifyPinnedGenerationNamespace(
	ctx context.Context, kernel *kernelObservationNamespaceLease, expected generationNamespaceIdentity,
) (generationNamespaceIdentity, error) {
	state := kernel.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active || state.released {
		return generationNamespaceIdentity{}, generationAuthorityError(
			"host network namespace pin is released",
			nil,
			nil,
		)
	}
	identity, err := inspectKernelObservationNamespace(ctx, state.deps, state.fd)
	if err != nil {
		return generationNamespaceIdentity{}, err
	}
	if identity != expected {
		return generationNamespaceIdentity{}, generationAuthorityError(
			"host network namespace identity changed",
			nil,
			nil,
		)
	}
	return identity, nil
}

func (authority *productionGenerationNetworkAuthority) createInitialRecord(
	ctx context.Context,
	store *generationRecordStore,
	binding generationRecordBinding,
) (generationRecord, generationRecordFileEvidence, error) {
	if _, err := authority.firewallGenerationNamespace(ctx); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	return initializeEmptyGeneration(ctx, authority.kernel, store, binding)
}

func inspectPristineGeneration(
	ctx context.Context, kernel generationKernelApplication, store *generationRecordStore,
) (compiledGeneration, error) {
	_, _, _, found, err := store.readIntent(ctx)
	if err != nil {
		return compiledGeneration{}, err
	}
	if found {
		return compiledGeneration{}, invalidGeneration("firewall intent exists without a generation record")
	}
	empty, err := compileGeneration(generationIntent{})
	if err != nil {
		return compiledGeneration{}, err
	}
	if err := verifyExactCommittedGeneration(ctx, kernel, empty); err != nil {
		return compiledGeneration{}, err
	}
	return empty, nil
}

func initializeEmptyGeneration(
	ctx context.Context, kernel generationKernelApplication, store *generationRecordStore,
	binding generationRecordBinding,
) (generationRecord, generationRecordFileEvidence, error) {
	empty, err := inspectPristineGeneration(ctx, kernel, store)
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	record, err := newCommittedGenerationRecord(binding, generationRecordIdentityFromCompiled(empty))
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	record.lifecycle = generationRecordBootstrapping
	proof, err := store.create(ctx, record)
	if err != nil {
		return generationRecord{}, proof, err
	}
	return finishGenerationBootstrap(ctx, kernel, store, record, proof)
}

func initialIntentJournal(binding generationRecordBinding) intentJournal {
	return intentJournal{
		SchemaVersion: intentJournalSchema, BootID: binding.bootID,
		HostNamespace: NamespaceIdentity{Device: binding.namespace.device, Inode: binding.namespace.inode},
	}
}

func verifyBootstrapIntent(record generationRecord, empty compiledGeneration, raw []byte) error {
	if record.lifecycle != generationRecordBootstrapping ||
		record.committed != generationRecordIdentityFromCompiled(empty) {
		return invalidGeneration("firewall bootstrap requires the exact empty bootstrap record")
	}
	if raw == nil {
		return nil
	}
	encoded, err := encodeIntentJournal(initialIntentJournal(record.binding))
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, encoded) {
		return invalidGeneration("firewall bootstrap intent differs from the exact initial journal")
	}
	return nil
}

func finishGenerationBootstrap(
	ctx context.Context, kernel generationKernelApplication, store *generationRecordStore,
	record generationRecord, proof generationRecordFileEvidence,
) (generationRecord, generationRecordFileEvidence, error) {
	empty, err := compileGeneration(generationIntent{})
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	_, raw, evidence, _, err := store.readIntent(ctx)
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	if err := verifyBootstrapIntent(record, empty, raw); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	if err := verifyExactCommittedGeneration(ctx, kernel, empty); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	// CRITICAL: Seal the marker before publishing intent. A reopened marker might be visible
	// after a failed directory sync. The journal must be durable before committing the record.
	if err := store.sealGenerationRecord(ctx, record, proof); err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	if raw == nil {
		_, _, err = store.writeIntent(ctx, nil, generationRecordFileEvidence{}, initialIntentJournal(record.binding))
	} else {
		err = store.sealIntent(ctx, raw, evidence)
	}
	if err != nil {
		return generationRecord{}, generationRecordFileEvidence{}, err
	}
	committed := record
	committed.lifecycle = generationRecordCommitted
	evidence, err = store.replace(ctx, record, proof, committed)
	if err != nil {
		return generationRecord{}, evidence, err
	}
	return committed, evidence, nil
}
