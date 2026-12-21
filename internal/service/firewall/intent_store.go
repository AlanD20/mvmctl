package firewall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"golang.org/x/sys/unix"
)

const (
	intentJournalSchema  = uint32(3)
	intentRecordName     = "intent.json"
	maxIntentRecordBytes = 16 * 1024 * 1024
	// The compact envelope carries the old generation record, a current binding and two empty Intent
	// values. The empty values and binding occupy less than one generation-record allocation.
	maxCompactIntentRecordBytes = maxIntentRecordBytes + 2*maxGenerationRecordBytes
)

// intentJournal retains both compiler inputs until the generation record determines the outcome.
// It never authorizes kernel mutation independently of that record and exact kernel observation.
type intentJournal struct {
	SchemaVersion uint32            `json:"schema_version"`
	BootID        string            `json:"boot_id"`
	HostNamespace NamespaceIdentity `json:"host_namespace"`
	Before        Intent            `json:"before"`
	Target        Intent            `json:"target"`
	PriorBoot     *priorBootIntent  `json:"prior_boot"`
}

// priorBootIntent makes the intent-then-authority reset recoverable across either file's rename.
// The old record is evidence for logical intent only and never permits a current kernel deletion.
type priorBootIntent struct {
	Record  generationRecordWire `json:"record"`
	Compact bool                 `json:"compact,omitempty"`
	Before  Intent               `json:"before"`
	Target  Intent               `json:"target"`
}

func decodeIntentJournal(raw []byte) (intentJournal, error) {
	journal, err := decodeIntentJournalWire(raw)
	if err != nil || journal.PriorBoot == nil || !journal.PriorBoot.Compact {
		return journal, err
	}
	dormant, err := priorBootDormantIntent(*journal.PriorBoot)
	if err != nil {
		return intentJournal{}, err
	}
	journal.Before, journal.Target = dormant, dormant
	return journal, nil
}

func decodeIntentJournalWire(raw []byte) (intentJournal, error) {
	var journal intentJournal
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&journal); err != nil {
		return intentJournal{}, generationAuthorityError("decode firewall intent journal", err, nil)
	}
	if journal.SchemaVersion != intentJournalSchema {
		return intentJournal{}, generationAuthorityError("unsupported firewall intent journal schema", nil, nil)
	}
	// CRITICAL: Only our exact canonical encoding is admitted. This also rejects duplicate keys,
	// case aliases, omitted fields, trailing input, and alternative scalar representations.
	canonical, err := encodeIntentJournal(journal)
	if err != nil || !bytes.Equal(raw, canonical) {
		return intentJournal{}, generationAuthorityError("firewall intent journal is not canonical", err, nil)
	}

	return journal, nil
}

func encodeIntentJournal(journal intentJournal) ([]byte, error) {
	if journal.SchemaVersion != intentJournalSchema {
		return nil, generationAuthorityError("new firewall intent requires the current schema", nil, nil)
	}
	limit := maxIntentRecordBytes
	if journal.PriorBoot != nil && journal.PriorBoot.Compact {
		// The old pair fits an ordinary journal. Check that bound separately from the compact rebind envelope.
		record := generationRecordFromWire(journal.PriorBoot.Record)
		if _, err := encodeGenerationRecord(record); err != nil {
			return nil, err
		}
		prior := intentJournal{
			SchemaVersion: intentJournalSchema,
			BootID:        record.binding.bootID,
			HostNamespace: NamespaceIdentity{
				Device: record.binding.namespace.device,
				Inode:  record.binding.namespace.inode,
			},
			Before: journal.PriorBoot.Before,
			Target: journal.PriorBoot.Target,
		}
		if err := validateIntentRecordSize(prior); err != nil {
			return nil, err
		}
		journal.Before, journal.Target = Intent{}, Intent{}
		limit = maxCompactIntentRecordBytes
	}
	raw, err := json.Marshal(journal)
	if err != nil || len(raw) > limit {
		return nil, generationAuthorityError("encode bounded firewall intent journal", err, nil)
	}
	return raw, nil
}

func validateIntentRecordSize(journal intentJournal) error {
	raw, err := json.Marshal(journal)
	if err != nil || len(raw) > maxIntentRecordBytes {
		return generationAuthorityError("encode bounded firewall intent journal", err, nil)
	}
	return nil
}

func inspectIntentFile(
	ctx context.Context, state *generationRecordStoreState, fd int,
) (generationRecordFileEvidence, error) {
	return inspectPolicyAuthorityFile(ctx, state, fd, maxCompactIntentRecordBytes)
}

func inspectPolicyAuthorityFile(
	ctx context.Context, state *generationRecordStoreState, fd int, maxBytes int64,
) (generationRecordFileEvidence, error) {
	var stat unix.Stat_t
	if err := state.deps.fstat(ctx, fd, &stat); err != nil {
		return generationRecordFileEvidence{}, generationAuthorityError(
			"inspect firewall policy authority file",
			err,
			nil,
		)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		stat.Uid != state.policy.expectedUID || stat.Gid != state.policy.expectedGID ||
		stat.Mode&07777 != generationRecordFileMode || stat.Size <= 0 || stat.Size > maxBytes {
		return generationRecordFileEvidence{}, generationAuthorityError(
			"firewall policy authority file metadata is unsafe",
			nil,
			nil,
		)
	}
	return generationRecordFileEvidence{
		device: uint64(stat.Dev), inode: stat.Ino, mode: stat.Mode, uid: stat.Uid, gid: stat.Gid,
		nlink: stat.Nlink, size: stat.Size, mtime: stat.Mtim, ctime: stat.Ctim,
	}, nil
}

// CALLER MUST HOLD: state.mu and the host-global firewall mutation lock.
func readIntentFile(
	ctx context.Context, state *generationRecordStoreState,
) (raw []byte, evidence generationRecordFileEvidence, found bool, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, evidence, false, err
	}
	fd, err := state.deps.openAt2(ctx, state.directory, intentRecordName, &unix.OpenHow{
		Flags: generationRecordReadFlags, Resolve: generationRecordManagedResolve,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil, evidence, false, nil
	}
	if err != nil {
		return nil, evidence, false, generationAuthorityError("open firewall intent journal", err, nil)
	}
	defer func() {
		returnErr = appendGenerationCleanupError(
			returnErr,
			"close firewall intent journal",
			state.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	before, err := inspectIntentFile(ctx, state, fd)
	if err != nil {
		return nil, evidence, false, err
	}
	raw, err = readStableGenerationRecord(ctx, state.deps, fd, before.size)
	if err != nil {
		return nil, evidence, false, err
	}
	after, err := inspectIntentFile(ctx, state, fd)
	if err != nil {
		return nil, evidence, false, err
	}
	if before != after {
		return nil, evidence, false, generationAuthorityError("firewall intent journal changed while reading", nil, nil)
	}
	return raw, after, true, nil
}

func (store *generationRecordStore) readIntent(
	ctx context.Context,
) (intentJournal, []byte, generationRecordFileEvidence, bool, error) {
	state := store.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return intentJournal{}, nil, generationRecordFileEvidence{}, false, generationAuthorityError(
			"firewall intent store is released",
			nil,
			nil,
		)
	}
	raw, evidence, found, err := readIntentFile(ctx, state)
	if err != nil || !found {
		return intentJournal{}, raw, evidence, found, err
	}
	journal, err := decodeIntentJournal(raw)
	return journal, raw, evidence, found, err
}

func (store *generationRecordStore) sealIntent(
	ctx context.Context, expected []byte, evidence generationRecordFileEvidence,
) error {
	state := store.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return generationAuthorityError("firewall intent store is released", nil, nil)
	}
	verify := func() error {
		raw, proof, found, err := readIntentFile(ctx, state)
		if err != nil {
			return err
		}
		if !found || proof != evidence || !bytes.Equal(raw, expected) {
			return generationAuthorityError("firewall intent changed while sealing", nil, nil)
		}
		return nil
	}
	if err := verify(); err != nil {
		return err
	}
	if err := state.syncPublication(ctx); err != nil {
		return err
	}
	return verify()
}

func (store *generationRecordStore) writeIntent(
	ctx context.Context,
	expected []byte,
	expectedEvidence generationRecordFileEvidence,
	journal intentJournal,
) (raw []byte, evidence generationRecordFileEvidence, returnErr error) {
	raw, err := encodeIntentJournal(journal)
	if err != nil {
		return nil, evidence, err
	}
	return store.writeEncodedIntent(ctx, expected, expectedEvidence, raw)
}

// writeEncodedIntent accepts the canonical output of encodeIntentJournal validated before side effects.
func (store *generationRecordStore) writeEncodedIntent(
	ctx context.Context,
	expected []byte,
	expectedEvidence generationRecordFileEvidence,
	raw []byte,
) (_ []byte, evidence generationRecordFileEvidence, returnErr error) {
	state := store.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return nil, evidence, generationAuthorityError("firewall intent store is released", nil, nil)
	}
	tempName, fd, err := createGenerationRecordTemp(ctx, state.deps, state.directory)
	if err != nil {
		return nil, evidence, err
	}
	open := true
	published := false
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		if open {
			returnErr = appendGenerationCleanupError(
				returnErr,
				"close incomplete firewall intent",
				state.deps.close(cleanupCtx, fd),
			)
		}
		if !published {
			returnErr = appendGenerationCleanupError(
				returnErr,
				"remove incomplete firewall intent",
				state.deps.unlinkAt(cleanupCtx, state.directory, tempName, 0),
			)
		}
	}()
	if err := writeAllGenerationRecord(ctx, state.deps, fd, raw); err != nil {
		return nil, evidence, err
	}
	if err := state.deps.fchown(ctx, fd, int(state.policy.expectedUID), int(state.policy.expectedGID)); err != nil {
		return nil, evidence, err
	}
	if err := state.deps.fchmod(ctx, fd, generationRecordFileMode); err != nil {
		return nil, evidence, err
	}
	before, err := inspectIntentFile(ctx, state, fd)
	if err != nil {
		return nil, evidence, err
	}
	if before.size != int64(len(raw)) {
		return nil, evidence, generationAuthorityError("firewall intent write is incomplete", nil, nil)
	}
	if err := state.deps.fsync(ctx, fd); err != nil {
		return nil, evidence, err
	}
	after, err := inspectIntentFile(ctx, state, fd)
	if err != nil {
		return nil, evidence, err
	}
	if before != after {
		return nil, evidence, generationAuthorityError("firewall intent changed before publish", nil, nil)
	}
	open = false
	if err := state.deps.close(context.WithoutCancel(ctx), fd); err != nil {
		return nil, evidence, err
	}
	current, currentEvidence, found, err := readIntentFile(ctx, state)
	if err != nil {
		return nil, evidence, err
	}
	if (expected == nil && found) ||
		(expected != nil && (!found || !bytes.Equal(current, expected) || currentEvidence != expectedEvidence)) {
		return nil, evidence, generationAuthorityError("firewall intent changed before publication", nil, nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, evidence, err
	}
	if expected == nil {
		err = state.deps.renameNoReplace(ctx, state.directory, tempName, state.directory, intentRecordName)
	} else {
		err = state.deps.renameReplace(ctx, state.directory, tempName, state.directory, intentRecordName)
	}
	if err != nil {
		return nil, evidence, generationAuthorityError("publish firewall intent journal", err, nil)
	}
	published = true
	cleanupCtx := context.WithoutCancel(ctx)
	if err := state.deps.fsync(cleanupCtx, state.directory); err != nil {
		return nil, evidence, annotateGenerationRecordReplacement(
			generationAuthorityError("sync firewall intent journal directory", err, nil),
			true,
		)
	}
	readback, proof, found, err := readIntentFile(cleanupCtx, state)
	if err != nil || !found || !bytes.Equal(raw, readback) {
		return nil, evidence, generationAuthorityError("firewall intent publication outcome is unknown", err, nil)
	}
	return raw, proof, nil
}
