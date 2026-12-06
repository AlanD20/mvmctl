package host

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/user"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/hostadmission"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/pkg/errs"
)

// AdministratorInitResult is the closed result of administrator host setup.
type AdministratorInitResult struct {
	Changes          []*model.HostStateChangeItem `json:"changes"`
	UserAddedToGroup bool                         `json:"user_added_to_group"`
	SessionHasGroup  bool                         `json:"session_has_group"`
}

// AdministratorInit performs only compiled host mutations using root-owned
// journal authority. It never constructs a user database or recursively chowns a cache.
// CRITICAL: operator is admitted before environment sanitization by the early entry.
func AdministratorInit(
	ctx context.Context,
	operator AdministratorOperator,
) (result *AdministratorInitResult, returnErr error) {
	if os.Geteuid() != 0 || operator.uid == "" || operator.name == "" {
		return nil, errs.New(errs.CodePrivilegeRequired, "administrator operator admission is required")
	}
	if err := verifyCanonicalSystemBinaryForSudoers(); err != nil {
		return nil, err
	}
	admission, err := hostadmission.AcquireAdministrator(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = administratorCloseError(returnErr, admission.Release(context.WithoutCancel(ctx))) }()
	policyPresent, err := guardAdministratorSudo(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := openAdministratorDirectory(ctx, []string{"var", "lib", "mvmctl", "host"}, -1)
	if err != nil {
		return nil, administratorFailure("open root-owned administrator state", err)
	}
	defer func() { returnErr = administratorCloseError(returnErr, dir.Close()) }()
	journal, err := loadAdministratorJournal(dir)
	if err != nil {
		return nil, administratorFailure("read administrator journal", err)
	}
	if err := recoverAdministratorStages(ctx, dir); err != nil {
		return nil, administratorFailure("recover unpublished administrator state", err)
	}
	if journal != nil && journal.ResetState == "restoring" {
		return nil, errs.New(errs.CodeHostInitFailed, "complete the interrupted host reset before initializing")
	}
	if journal != nil {
		if err := validateSystemBinaryInstallSudoers(journal.AppliedSudoers); err != nil {
			return nil, errs.WrapMsg(errs.CodeHostInitFailed,
				"administrator journal records an incompatible sudoers policy; clean installation is required", err)
		}
	}
	if journal == nil || journal.ResetState == "complete" {
		journal, err = prepareAdministratorJournal(ctx, operator)
		if err != nil {
			return nil, administratorFailure("snapshot administrator state", err)
		}
		if err := saveAdministratorJournal(ctx, dir, journal); err != nil {
			return nil, administratorFailure("persist administrator pre-mutation state", err)
		}
	}
	result = &AdministratorInitResult{Changes: []*model.HostStateChangeItem{}}
	initial := AdministratorOperator{name: journal.Operator, uid: journal.UID, gid: journal.GID}
	if !sameAdministratorOperator(initial, operator) {
		if !journal.Initialized {
			return nil, incompleteInitialEnrollment()
		}
		record, err := loadAdministratorEnrollment(dir, initial)
		if err != nil {
			return result, administratorFailure("read initial operator enrollment", err)
		}
		if !record.activeFor(journal) || !record.Completed || record.MemberExisted != journal.MemberExisted {
			return result, incompleteInitialEnrollment()
		}
		member, err := requireAdministratorMembership(initial, journal)
		if err != nil || !member {
			return result, errors.Join(incompleteInitialEnrollment(), err)
		}
	}
	if !policyPresent {
		// Republishing the grant must not expose an older enabled gate before
		// the current host state and first enrollment have been verified.
		if err := admission.Disable(ctx); err != nil {
			return result, administratorFailure("disable admission before recovering sudoers", err)
		}
	}
	for journal.Completed < 6 {
		// A legacy pending intent can have no GID. Existing group state cannot supply
		// its identity. An independently restored absence can safely start again.
		if journal.Completed == 0 && journal.GroupGID == nil {
			gid, err := reserveAdministratorGroup(ctx)
			if err != nil {
				return result, administratorFailure("prepare exact operator group creation", err)
			}
			journal.GroupGID = &gid
		}
		journal.Pending = true
		if err := saveAdministratorJournal(ctx, dir, journal); err != nil {
			return result, administratorFailure("persist administrator mutation intent", err)
		}
		changes, err := applyAdministratorStep(ctx, operator, journal)
		result.Changes = append(result.Changes, changes...)
		if err != nil {
			return result, administratorFailure("apply administrator mutation", err)
		}
		journal.Completed++
		journal.Pending = false
		if err := saveAdministratorJournal(context.WithoutCancel(ctx), dir, journal); err != nil {
			return result, administratorFailure("persist administrator mutation outcome", err)
		}
	}
	if err := verifyAdministratorGroupAuthority(ctx, journal); err != nil {
		return result, administratorFailure("verify recorded operator group", err)
	}
	if err := ensureAdministratorEffects(ctx, journal, result); err != nil {
		return result, administratorFailure("verify current administrator host setup", err)
	}
	if err := ensureAdministratorJailerTree(ctx); err != nil {
		return result, administratorFailure("prepare fixed Jailer host tree", err)
	}
	result.UserAddedToGroup = !journal.Initialized && !journal.MemberExisted
	result, err = enrollAdministratorOperator(ctx, dir, operator, journal, result)
	if err != nil {
		return result, err
	}
	if !journal.Initialized {
		journal.Initialized = true
		if err := saveAdministratorJournal(context.WithoutCancel(ctx), dir, journal); err != nil {
			return result, administratorFailure("persist completed administrator enrollment", err)
		}
	}
	return result, admission.Enable(ctx)
}

func sameAdministratorOperator(a, b AdministratorOperator) bool {
	return a.name == b.name && a.uid == b.uid && a.gid == b.gid
}

func incompleteInitialEnrollment() error {
	return errs.New(errs.CodeHostInitFailed,
		"complete the original operator's host initialization before enrolling another account")
}

func prepareAdministratorJournal(ctx context.Context, operator AdministratorOperator) (*administratorJournal, error) {
	forward, err := GetIPForwardStatus(ctx)
	if err != nil {
		return nil, err
	}
	if forward != "0" && forward != "1" {
		return nil, errors.New("invalid current IPv4 forwarding value")
	}
	dir, err := openAdministratorDirectory(ctx, []string{"etc", "sysctl.d"}, -1)
	if err != nil {
		return nil, err
	}
	data, readErr := readAdministratorFile(dir, "mvmctl.conf", 0644)
	closeErr := dir.Close()
	if readErr != nil && !errors.Is(readErr, unix.ENOENT) {
		return nil, errors.Join(readErr, closeErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	var original *string
	if readErr == nil {
		value := string(data)
		original = &value
	}
	sudoersDir, err := openAdministratorDirectory(ctx, []string{"etc", "sudoers.d"}, -1)
	if err != nil {
		return nil, err
	}
	sudoersData, sudoersErr := readAdministratorFile(sudoersDir, "mvm", infra.SudoersPerm)
	sudoersCloseErr := sudoersDir.Close()
	if sudoersErr != nil && !errors.Is(sudoersErr, unix.ENOENT) {
		return nil, errors.Join(sudoersErr, sudoersCloseErr)
	}
	if sudoersCloseErr != nil {
		return nil, sudoersCloseErr
	}
	var originalSudoers *string
	if sudoersErr == nil {
		value := string(sudoersData)
		originalSudoers = &value
	}
	groupExisted, memberExisted, err := administratorMembership(operator, nil)
	if err != nil {
		return nil, err
	}
	var groupGID *string
	if groupExisted {
		group, err := user.LookupGroup(infra.MVMUnixGroup)
		if err != nil {
			return nil, err
		}
		gid := group.Gid
		groupGID = &gid
	}
	return &administratorJournal{
		Version: 2, Operator: operator.name, UID: operator.uid, GID: operator.gid, EnrollmentID: rand.Text(),
		OriginalForward: forward, OriginalSysctl: original, OriginalSudoers: originalSudoers,
		GroupExisted: groupExisted, MemberExisted: memberExisted, GroupGID: groupGID,
		AppliedSudoers: GenerateSudoersContent(infra.MVMUnixGroup),
	}, nil
}

func administratorMembership(operator AdministratorOperator, expectedGID *string) (bool, bool, error) {
	group, err := user.LookupGroup(infra.MVMUnixGroup)
	if err != nil {
		var unknown user.UnknownGroupError
		if errors.As(err, &unknown) {
			return false, false, nil
		}
		return false, false, err
	}
	if expectedGID != nil && group.Gid != *expectedGID {
		return false, false, errors.New("operator group identity changed")
	}
	account, err := user.LookupId(operator.uid)
	if err != nil {
		return false, false, err
	}
	if account.Username != operator.name || account.Gid != operator.gid {
		return false, false, errors.New("operator identity changed")
	}
	groups, err := account.GroupIds()
	if err != nil {
		return false, false, err
	}
	return true, slices.Contains(groups, group.Gid), nil
}

func applyAdministratorStep(
	ctx context.Context,
	operator AdministratorOperator,
	journal *administratorJournal,
) ([]*model.HostStateChangeItem, error) {
	switch journal.Completed {
	case 0:
		return ensureAdministratorGroup(ctx, journal)
	case 1:
		return ensureAdministratorMembership(ctx, operator, journal)
	case 2:
		change, err := EnableIPForward(ctx)
		return administratorChanges(change), err
	case 3:
		change, err := ensureAdministratorSysctl(ctx, journal, true)
		return administratorChanges(change), err
	case 4:
		changes, _, err := NewService(nil).EnsureKVMModules(ctx, "", 0)
		return changes, err
	case 5:
		change, err := ensureAdministratorSudoers(ctx, journal)
		return administratorChanges(change), err
	default:
		return nil, errors.New("unknown administrator mutation step")
	}
}

func administratorChanges(change *model.HostStateChangeItem) []*model.HostStateChangeItem {
	if change == nil {
		return nil
	}
	return []*model.HostStateChangeItem{change}
}

func ensureAdministratorEffects(
	ctx context.Context, journal *administratorJournal, result *AdministratorInitResult,
) error {
	change, err := ensureAdministratorSudoers(ctx, journal)
	result.Changes = append(result.Changes, administratorChanges(change)...)
	if err != nil {
		return err
	}
	if _, err := ensureAdministratorSysctl(ctx, journal, false); err != nil {
		return err
	}
	change, err = EnableIPForward(ctx)
	result.Changes = append(result.Changes, administratorChanges(change)...)
	if err != nil {
		return err
	}
	forward, err := GetIPForwardStatus(ctx)
	if err != nil || forward != "1" {
		return errors.Join(err, errors.New("live IPv4 forwarding is disabled after setup"))
	}
	if !CheckKVMAccess() {
		changes, _, err := NewService(nil).EnsureKVMModules(ctx, "", 0)
		result.Changes = append(result.Changes, changes...)
		if err != nil || !CheckKVMAccess() {
			return errors.Join(err, errors.New("KVM is unavailable after setup"))
		}
	}
	return nil
}

func runAdministratorCommand(ctx context.Context, argv []string) error {
	result, err := system.DefaultRunner.Run(ctx, argv, system.RunCmdOpts{
		Check: true, Capture: true, Timeout: 30 * time.Second,
		MaxStdoutBytes: 4096, MaxStderrBytes: 4096, ReplaceEnv: true,
		Env: map[string]string{"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "HOME": "/root", "LANG": "C", "LC_ALL": "C"},
	})
	if err != nil {
		return err
	}
	if result == nil || !result.Success() {
		return errors.New("administrator command did not succeed")
	}
	return nil
}

func guardAdministratorSudo(ctx context.Context) (present bool, returnErr error) {
	dir, err := openAdministratorDirectory(ctx, []string{"etc", "sudoers.d"}, -1)
	if err != nil {
		return false, err
	}
	defer func() { returnErr = errors.Join(returnErr, dir.Close()) }()
	data, err := readAdministratorFile(dir, "mvm", infra.SudoersPerm)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := validateSystemBinaryInstallSudoers(string(data)); err != nil {
		return false, err
	}
	if string(data) != GenerateSudoersContent(infra.MVMUnixGroup) {
		return false, errs.New(errs.CodePrivilegeSudoers, "managed sudoers policy differs from the exact installed rule")
	}
	return true, nil
}

func administratorFailure(operation string, cause error) error {
	details := map[string]any{"journal_retained": true}
	if domain := errs.AsDomainError(cause); domain != nil {
		for key, value := range domain.Details {
			details[key] = value
		}
	}
	return errs.WrapMsg(errs.CodeHostInitFailed, operation, cause, errs.WithDetails(details))
}

func administratorCloseError(primary, closeErr error) error {
	if closeErr == nil {
		return primary
	}
	return administratorFailure("close administrator state", errors.Join(primary, closeErr))
}
