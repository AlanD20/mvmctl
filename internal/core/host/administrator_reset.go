package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/hostadmission"
	"mvmctl/internal/service/jailer"
	"mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

// AdministratorReset restores recorded host changes only after every owner has
// cleaned its root-authoritative VM/network state. It never kills or removes VMs.
// CRITICAL: exclusive admission survives all guards, restoration, and receipts.
func AdministratorReset(ctx context.Context, operator AdministratorOperator) (returnErr error) {
	if os.Geteuid() != 0 || operator.uid == "" {
		return errs.New(errs.CodePrivilegeRequired, "administrator operator admission is required")
	}
	if err := verifyCanonicalSystemBinaryForSudoers(); err != nil {
		return err
	}
	admission, err := hostadmission.AcquireAdministrator(ctx)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = resetFailure(
			"release administrator admission",
			returnErr,
			admission.Release(context.WithoutCancel(ctx)),
		)
	}()
	dir, err := openAdministratorDirectory(ctx, []string{"var", "lib", "mvmctl", "host"}, -1)
	if err != nil {
		return resetFailure("open administrator state", err, nil)
	}
	defer func() { returnErr = resetFailure("close administrator state", returnErr, dir.Close()) }()
	journal, err := loadAdministratorJournal(dir)
	if err != nil {
		return resetFailure("read administrator journal", err, nil)
	}
	if journal == nil {
		return resetFailure("validate administrator journal",
			errs.New(errs.CodeHostResetFailed, "no root-owned administrator journal exists"), nil)
	}
	if err := recoverAdministratorStages(ctx, dir); err != nil {
		return resetFailure("recover unpublished administrator state", err, nil)
	}
	if journal.ResetState == "complete" {
		return resetFailure("disable completed reset admission", admission.Disable(ctx), nil)
	}
	if err := validateResetJournal(journal, operator); err != nil {
		return resetFailure("validate reset journal state", err, nil)
	}
	files, err := openResetFiles(ctx, journal)
	if err != nil {
		return resetFailure("admit reset files", err, nil)
	}
	defer func() { returnErr = resetFailure("close reset files", returnErr, files.close()) }()
	vmGuard, err := jailer.AcquireHostResetGuard(ctx)
	if err != nil {
		return resetFailure("acquire Jailer reset guard", err, nil)
	}
	defer func() {
		returnErr = resetFailure("release Jailer reset guard", returnErr, vmGuard.Release(context.WithoutCancel(ctx)))
	}()
	networkGuard, err := network.AcquireHostResetGuard(ctx)
	if err != nil {
		return resetFailure("acquire network and firewall reset guard", err, nil)
	}
	defer func() {
		returnErr = resetFailure("release network and firewall reset guard", returnErr,
			networkGuard.Release(context.WithoutCancel(ctx)))
	}()
	records, err := loadResetEnrollments(ctx, dir, journal)
	if err != nil {
		return resetFailure("read operator enrollments", err, nil)
	}
	if err := preflightResetGroup(ctx, journal, records); err != nil {
		return resetFailure("preflight operator group", err, nil)
	}
	if err := admission.Disable(ctx); err != nil {
		return resetFailure("disable operator admission", err, nil)
	}
	journal.ResetState = "restoring"
	if err := saveAdministratorJournal(context.WithoutCancel(ctx), dir, journal); err != nil {
		return resetFailure("persist reset intent", err, nil)
	}
	for journal.ResetStep < 4 {
		switch journal.ResetStep {
		case 0:
			err = files.restoreSysctl(ctx, journal)
		case 1:
			err = restoreResetMemberships(ctx, dir, journal, records)
		case 2:
			err = restoreResetGroup(ctx, journal)
		case 3:
			err = files.restoreSudoers(ctx, journal)
		}
		if err != nil {
			stage := [...]string{
				"restore sysctl",
				"restore operator memberships",
				"restore operator group",
				"restore sudoers",
			}
			return resetFailure(stage[journal.ResetStep], err, nil)
		}
		journal.ResetStep++
		if journal.ResetStep == 4 {
			journal.ResetState = "complete"
			journal.Initialized = false
		}
		if err := saveAdministratorJournal(context.WithoutCancel(ctx), dir, journal); err != nil {
			return resetFailure("persist reset progress", err, nil)
		}
	}
	return nil
}

func validateResetJournal(journal *administratorJournal, operator AdministratorOperator) error {
	if journal.Completed != 6 || journal.Pending || journal.GroupGID == nil {
		return errors.New("complete interrupted initialization before host reset")
	}
	if !journal.Initialized {
		initial := AdministratorOperator{name: journal.Operator, uid: journal.UID, gid: journal.GID}
		if journal.MemberExisted && !journal.GroupExisted {
			return errors.New("initial membership contradicts recorded group creation")
		}
		if journal.EnrollmentID == "" || !sameAdministratorOperator(initial, operator) {
			return errors.New("interrupted initialization requires the original operator and installation identity")
		}
	}
	return nil
}

func resetFailure(stage string, primary, cleanup error) error {
	if primary == nil && cleanup == nil {
		return nil
	}
	details := map[string]any{"journal_retained": true}
	for _, failure := range []error{primary, cleanup} {
		if domain := errs.AsDomainError(failure); domain != nil {
			for key, value := range domain.Details {
				details[key] = value
			}
		}
	}
	cause := primary
	if cause == nil {
		cause = cleanup
	}
	diagnostic := resetFailureCause(cause)
	if domain := errs.AsDomainError(primary); domain != nil && domain.Code == errs.CodeHostResetFailed {
		if retainedStage, ok := domain.Details["reset_failure_stage"].(string); ok {
			if retainedCause, ok := domain.Details["reset_failure_cause"].(string); ok {
				stage, diagnostic = retainedStage, retainedCause
			}
		}
	}
	details["reset_failure_stage"], details["reset_failure_cause"] = stage, diagnostic
	message := "restore recorded administrator host state: " + stage + ": " + diagnostic
	return errs.WrapMsg(errs.CodeHostResetFailed, message,
		errors.Join(primary, cleanup), errs.WithDetails(details))
}

func requireMarkerOnlyResetPolicy(content string) error {
	want := fmt.Sprintf("%%%s ALL=(root) NOPASSWD: %s %s *",
		infra.MVMUnixGroup, infra.SystemBinaryPath, infra.PrivilegedProtocolMarker)
	found := false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || (strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#include")) {
			continue
		}
		if line != want {
			return errors.New(
				"host reset requires the marker-only sudoers policy; transitional or unknown grants bypass admission",
			)
		}
		if found {
			return errors.New("duplicate managed sudoers grant")
		}
		found = true
	}
	if !found {
		return errors.New("managed marker-only sudoers grant is missing")
	}
	return nil
}

func loadResetEnrollments(
	ctx context.Context, dir *os.File, journal *administratorJournal,
) ([]*administratorEnrollment, error) {
	var records []*administratorEnrollment
	seenInitial := false
	interrupted := !journal.Initialized && journal.Completed == 6 && !journal.Pending && journal.EnrollmentID != ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == "lock" || name == "journal.json" || name == "admission.json" {
				continue
			}
			uid, found := strings.CutPrefix(name, "operator-")
			if !found || !strings.HasSuffix(uid, ".json") {
				return nil, errors.New("unexpected administrator state entry")
			}
			uid = strings.TrimSuffix(uid, ".json")
			record, err := readAdministratorEnrollment(dir, uid)
			if err != nil || record == nil {
				return nil, errors.Join(err, errors.New("operator enrollment disappeared or changed"))
			}
			if record.EnrollmentID != journal.EnrollmentID {
				if !record.Reverted {
					return nil, errors.New("unreverted enrollment belongs to another installation")
				}
				continue
			}
			if interrupted && record.UID != journal.UID {
				return nil, errors.New("unexpected additional enrollment during interrupted initialization")
			}
			if record.UID == journal.UID {
				if !record.matchesInitial(journal) || (!record.Completed && !interrupted) {
					return nil, errors.New("initial operator enrollment contradicts administrator journal")
				}
				seenInitial = true
			}
			if record.Reverted {
				if journal.ResetState == "" || journal.ResetStep < 1 {
					return nil, errors.New("operator enrollment was reverted before membership restoration")
				}
				continue
			}
			if journal.ResetStep > 1 {
				return nil, errors.New("operator enrollment is active after membership restoration")
			}
			records = append(records, record)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if !seenInitial {
		if !interrupted || journal.ResetStep > 1 {
			return nil, errors.New("initial operator enrollment receipt is missing")
		}
		// Global step two already committed the initial membership. Verification
		// can fail before the separate receipt exists. Use only the journal's
		// original identity and prior membership until rollback seals the receipt.
		records = append(records, &administratorEnrollment{
			Version: 1, Operator: journal.Operator, UID: journal.UID, GID: journal.GID,
			EnrollmentID: journal.EnrollmentID, MemberExisted: journal.MemberExisted, Completed: true,
		})
	}
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		account, err := user.LookupId(record.UID)
		if err != nil {
			return nil, err
		}
		if account.Uid != record.UID || account.Gid != record.GID || account.Username != record.Operator {
			return nil, errors.New("active enrollment account identity changed")
		}
	}
	slices.SortFunc(records, func(a, b *administratorEnrollment) int { return strings.Compare(a.UID, b.UID) })
	return records, nil
}

func resetGroupSnapshot(ctx context.Context) (string, []string, []string, error) {
	return readAdministratorGroupSnapshot(ctx, "")
}

func readAdministratorGroupSnapshot(
	ctx context.Context, addMember string,
) (gid string, members []string, primaries []string, returnErr error) {
	dir, err := openAdministratorDirectory(ctx, []string{"etc"}, -1)
	if err != nil {
		return "", nil, nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, dir.Close()) }()
	groups, err := readAdministratorFile(dir, "group", 0644)
	if err != nil {
		return "", nil, nil, err
	}
	if addMember != "" {
		if err := checkAdministratorGroupGrowth(len(groups), addMember); err != nil {
			return "", nil, nil, err
		}
	}
	for _, line := range strings.Split(string(groups), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 4 {
			return "", nil, nil, errors.New("invalid local group database")
		}
		if fields[0] != infra.MVMUnixGroup {
			continue
		}
		if gid != "" {
			return "", nil, nil, errors.New("duplicate local operator group")
		}
		value, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil || value == 0 || strconv.FormatUint(value, 10) != fields[2] {
			return "", nil, nil, errors.New("invalid operator group identity")
		}
		gid = fields[2]
		if fields[3] != "" {
			members = strings.Split(fields[3], ",")
		}
	}
	if gid == "" {
		return "", nil, nil, nil
	}
	for _, line := range strings.Split(string(groups), "\n") {
		fields := strings.SplitN(line, ":", 4)
		if len(fields) == 4 && fields[0] != infra.MVMUnixGroup && fields[2] == gid {
			return "", nil, nil, errors.New("operator group ID is shared by an unrelated local group")
		}
	}
	passwd, err := readAdministratorFile(dir, "passwd", 0644)
	if err != nil {
		return "", nil, nil, err
	}
	for _, line := range strings.Split(string(passwd), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 7 {
			return "", nil, nil, errors.New("invalid local account database")
		}
		if fields[3] == gid {
			primaries = append(primaries, fields[0])
		}
	}
	return gid, members, primaries, nil
}

func preflightResetGroup(ctx context.Context, journal *administratorJournal, records []*administratorEnrollment) error {
	gid, members, primaries, err := resetGroupSnapshot(ctx)
	if err != nil {
		return err
	}
	if gid == "" {
		if journal.ResetState == "restoring" && journal.ResetStep >= 2 && !journal.GroupExisted {
			return nil
		}
		return errors.New("recorded operator group is missing")
	}
	if gid != *journal.GroupGID {
		return errors.New("operator group identity changed after initialization")
	}
	if !journal.Initialized {
		if err := verifyAdministratorGroupLookups(gid); err != nil {
			return err
		}
		initial := AdministratorOperator{name: journal.Operator, uid: journal.UID, gid: journal.GID}
		member, err := requireAdministratorMembership(initial, journal)
		if err != nil {
			return err
		}
		local := slices.Contains(members, journal.Operator) || slices.Contains(primaries, journal.Operator)
		if local != member || (journal.ResetStep == 0 && !member) ||
			(len(records) == 0 && member != journal.MemberExisted) || (journal.MemberExisted && !member) {
			return errors.New("initial operator membership contradicts interrupted initialization")
		}
	}
	if journal.GroupExisted {
		return nil
	}
	if len(primaries) != 0 {
		return errors.New("created operator group now has primary users; refusing removal")
	}
	for _, member := range members {
		found := false
		for _, record := range records {
			if record.Operator == member && !record.MemberExisted {
				found = true
				break
			}
		}
		if !found {
			return errors.New("created operator group contains unrecorded membership")
		}
	}
	return nil
}

func restoreResetMemberships(
	ctx context.Context,
	dir *os.File,
	journal *administratorJournal,
	records []*administratorEnrollment,
) error {
	for _, record := range records {
		operator := AdministratorOperator{name: record.Operator, uid: record.UID, gid: record.GID}
		member, err := requireAdministratorMembership(operator, journal)
		if err != nil {
			return err
		}
		if member && !record.MemberExisted {
			if err := runAdministratorCommand(
				ctx,
				[]string{"/usr/bin/gpasswd", "-d", record.Operator, infra.MVMUnixGroup},
			); err != nil {
				return err
			}
		}
		if err := sealAdministratorGroup(ctx); err != nil {
			return err
		}
		record.Reverted = true
		if err := saveAdministratorEnrollment(context.WithoutCancel(ctx), dir, operator, record); err != nil {
			return err
		}
	}
	return nil
}

func restoreResetGroup(ctx context.Context, journal *administratorJournal) error {
	if journal.GroupExisted {
		return nil
	}
	gid, members, primaries, err := resetGroupSnapshot(ctx)
	if err != nil {
		return err
	}
	if gid != "" {
		if gid != *journal.GroupGID || len(members) != 0 || len(primaries) != 0 {
			return errors.New("created operator group identity or membership changed before removal")
		}
		if err := runAdministratorCommand(ctx, []string{"/usr/sbin/groupdel", infra.MVMUnixGroup}); err != nil {
			return err
		}
	}
	return sealAdministratorGroup(ctx)
}
