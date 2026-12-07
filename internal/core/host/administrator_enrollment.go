package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

type administratorEnrollment struct {
	Version       int    `json:"version"`
	Operator      string `json:"operator"`
	UID           string `json:"uid"`
	GID           string `json:"gid"`
	EnrollmentID  string `json:"enrollment_id,omitempty"`
	MemberExisted bool   `json:"member_existed"`
	Completed     bool   `json:"completed"`
	Reverted      bool   `json:"reverted,omitempty"`
}

// CALLER MUST HOLD: the global administrator journal lock, including during the
// membership mutation. Each account keeps its own durable pre-enrollment state.
func enrollAdministratorOperator(
	ctx context.Context,
	dir *os.File,
	operator AdministratorOperator,
	journal *administratorJournal,
	result *AdministratorInitResult,
) (*AdministratorInitResult, error) {
	record, err := readAdministratorEnrollment(dir, operator.uid)
	if err != nil {
		return result, administratorFailure("read operator enrollment", err)
	}
	if record != nil {
		if !record.Reverted && (!record.activeFor(journal) || !record.belongsTo(operator)) {
			return result, errs.New(errs.CodeHostInitFailed, "operator enrollment identity changed")
		}
		if record.EnrollmentID == journal.EnrollmentID &&
			(record.Reverted || operator.uid == journal.UID && !record.matchesInitial(journal)) {
			return result, errs.New(errs.CodeHostInitFailed, "operator enrollment contradicts administrator journal")
		}
	}
	memberExists, err := requireAdministratorMembership(operator, journal)
	if err != nil {
		return result, administratorFailure("read operator membership", err)
	}
	if !record.activeFor(journal) {
		priorMembership := memberExists
		if journal.UID == operator.uid {
			if journal.Operator != operator.name || journal.GID != operator.gid {
				return result, errs.New(errs.CodeHostInitFailed, "initial operator identity changed")
			}
			// The first operator was enrolled by the global transaction. Preserve
			// its original membership even after a crash before this record existed.
			priorMembership = journal.MemberExisted
		}
		record = &administratorEnrollment{
			Version: 1, Operator: operator.name, UID: operator.uid, GID: operator.gid,
			EnrollmentID: journal.EnrollmentID, MemberExisted: priorMembership,
		}
		if err := saveAdministratorEnrollment(ctx, dir, operator, record); err != nil {
			return result, administratorFailure("persist operator enrollment intent", err)
		}
	}
	if !memberExists {
		if record.Completed {
			record.Completed = false
			if err := saveAdministratorEnrollment(ctx, dir, operator, record); err != nil {
				return result, administratorFailure("persist renewed operator enrollment intent", err)
			}
		}
		changes, err := ensureAdministratorMembership(ctx, operator, journal)
		result.Changes = append(result.Changes, changes...)
		if err != nil {
			return result, administratorFailure("enroll operator", err)
		}
		result.UserAddedToGroup = true
	}
	if !record.Completed {
		if memberExists {
			if err := sealAdministratorGroup(ctx); err != nil {
				return result, administratorFailure("seal observed operator membership", err)
			}
		}
		record.Completed = true
		if err := saveAdministratorEnrollment(context.WithoutCancel(ctx), dir, operator, record); err != nil {
			return result, administratorFailure("persist operator enrollment outcome", err)
		}
	}
	return result, nil
}

func administratorEnrollmentName(operator AdministratorOperator) (string, error) {
	if !validAdministratorID(operator.uid) {
		return "", errors.New("operator enrollment requires a canonical non-root UID")
	}
	return "operator-" + operator.uid + ".json", nil
}

func (record *administratorEnrollment) activeFor(journal *administratorJournal) bool {
	return record != nil && !record.Reverted && record.EnrollmentID == journal.EnrollmentID
}

func (record *administratorEnrollment) belongsTo(operator AdministratorOperator) bool {
	return record.UID == operator.uid && record.GID == operator.gid && record.Operator == operator.name
}

func (record *administratorEnrollment) matchesInitial(journal *administratorJournal) bool {
	initial := AdministratorOperator{name: journal.Operator, uid: journal.UID, gid: journal.GID}
	return record != nil && record.EnrollmentID == journal.EnrollmentID && record.belongsTo(initial) &&
		record.MemberExisted == journal.MemberExisted
}

func readAdministratorEnrollment(dir *os.File, uid string) (*administratorEnrollment, error) {
	name, err := administratorEnrollmentName(AdministratorOperator{uid: uid})
	if err != nil {
		return nil, err
	}
	data, err := readAdministratorFile(dir, name, 0600)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var wire struct {
		Version       int    `json:"version"`
		Operator      string `json:"operator"`
		UID           string `json:"uid"`
		GID           string `json:"gid"`
		EnrollmentID  string `json:"enrollment_id,omitempty"`
		MemberExisted *bool  `json:"member_existed"`
		Completed     *bool  `json:"completed"`
		Reverted      bool   `json:"reverted,omitempty"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing operator enrollment data")
	}
	if wire.Version != 1 || wire.UID != uid || !validAdministratorID(wire.GID) ||
		!validAdministratorName(wire.Operator) ||
		wire.MemberExisted == nil || wire.Completed == nil {
		return nil, errors.New("operator enrollment identity mismatch")
	}
	return &administratorEnrollment{
		Version: wire.Version, Operator: wire.Operator, UID: wire.UID, GID: wire.GID,
		EnrollmentID: wire.EnrollmentID, MemberExisted: *wire.MemberExisted, Completed: *wire.Completed,
		Reverted: wire.Reverted,
	}, nil
}

func validAdministratorName(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && !strings.ContainsAny(name, ":/\x00\n\r\t ")
}

func saveAdministratorEnrollment(
	ctx context.Context,
	dir *os.File,
	operator AdministratorOperator,
	record *administratorEnrollment,
) error {
	name, err := administratorEnrollmentName(operator)
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeAdministratorFile(ctx, dir, name, data, 0600)
}
