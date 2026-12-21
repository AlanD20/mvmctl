package host

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/pkg/errs"
)

func TestAdministratorStageRecoveryPreservesUnknownEntries(t *testing.T) {
	for _, tc := range []struct {
		name string
		leaf string
	}{
		{name: "malformed stage name", leaf: ".host-manual-backup"},
		{name: "symlink with staged name", leaf: ".admission-" + strings.Repeat("a", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := openAdministratorFixture(t)
			path := filepath.Join(dir.Name(), tc.leaf)
			require.NoError(t, os.Symlink("original", path))

			require.Error(t, recoverAdministratorStages(t.Context(), dir))
			target, err := os.Readlink(path)
			require.NoError(t, err)
			assert.Equal(t, "original", target)
		})
	}
}

func TestAdministratorStageRecoveryBeforeReset(t *testing.T) {
	requireRootAdministratorFixture(t)
	dir := openAdministratorFixture(t)
	stages := []string{".host-" + strings.Repeat("1", 32), ".admission-" + strings.Repeat("2", 32)}
	for _, name := range stages {
		require.NoError(t, os.WriteFile(filepath.Join(dir.Name(), name), []byte(`{"version":`), 0600))
	}
	const canonical = "{\"version\":1,\"enabled\":false}\n"
	name := filepath.Join(dir.Name(), "admission.json")
	require.NoError(t, os.WriteFile(name, []byte(canonical), 0600))

	require.NoError(t, recoverAdministratorStages(t.Context(), dir))
	for _, name := range stages {
		_, err := os.Lstat(filepath.Join(dir.Name(), name))
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, canonical, string(data))

	// Missing is the only expected refusal. Unpublished files cannot appear as reset records.
	_, err = loadResetEnrollments(t.Context(), dir, &administratorJournal{UID: "51001"})
	require.EqualError(t, err, "initial operator enrollment receipt is missing")
}

func TestInitialOperatorInitRejectsContradictoryRollbackReceipt(t *testing.T) {
	requireRootAdministratorFixture(t)
	dir := openAdministratorFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir.Name(), "operator-51001.json"), []byte(`{
		"version":1,"operator":"mvm-initial","uid":"51001","gid":"51001","enrollment_id":"current",
		"member_existed":true,"completed":true
	}`), 0600))
	operator := AdministratorOperator{name: "mvm-initial", uid: "51001", gid: "51001"}
	journal := &administratorJournal{
		Operator: "mvm-initial", UID: "51001", GID: "51001", EnrollmentID: "current", MemberExisted: false,
	}
	_, err := enrollAdministratorOperator(t.Context(), dir, operator, journal, &AdministratorInitResult{})
	require.EqualError(t, err, "operator enrollment contradicts administrator journal")
	domain := errs.AsDomainError(err)
	require.NotNil(t, domain)
	assert.Equal(t, errs.CodeHostInitFailed, domain.Code)
}

func TestResetEnrollmentHistoryUsesExactRestorationPhase(t *testing.T) {
	requireRootAdministratorFixture(t)
	for _, tc := range []struct {
		name  string
		state string
		step  int
		err   string
	}{
		{name: "before reset", err: "operator enrollment was reverted before membership restoration"},
		{name: "sysctl step", state: "restoring", err: "operator enrollment was reverted before membership restoration"},
		{name: "membership step", state: "restoring", step: 1},
		{name: "after membership step", state: "restoring", step: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := openAdministratorFixture(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir.Name(), "operator-51001.json"), []byte(`{
				"version":1,"operator":"mvm-initial","uid":"51001","gid":"51001","enrollment_id":"current",
				"member_existed":false,"completed":true,"reverted":true
			}`), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir.Name(), "operator-51002.json"), []byte(`{
				"version":1,"operator":"mvm-former","uid":"51002","gid":"51002","enrollment_id":"previous",
				"member_existed":false,"completed":true,"reverted":true
			}`), 0600))
			records, err := loadResetEnrollments(t.Context(), dir, &administratorJournal{
				Operator: "mvm-initial", UID: "51001", GID: "51001", EnrollmentID: "current",
				ResetState: tc.state, ResetStep: tc.step,
			})
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, records, "reverted receipts may be audited but cannot authorize membership restoration")
		})
	}
}

func openAdministratorFixture(t *testing.T) *os.File {
	t.Helper()
	dir, err := os.Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, dir.Close()) })
	return dir
}

func requireRootAdministratorFixture(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("fixture requires root-owned files in the test temporary directory")
	}
}

func TestAdministratorAccountFilesHaveIndependentBounds(t *testing.T) {
	requireRootAdministratorFixture(t)
	dir := openAdministratorFixture(t)
	data := []byte(strings.Repeat("x", 65537))
	for _, name := range []string{"passwd", "group"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir.Name(), name)
			require.NoError(t, os.WriteFile(path, data, 0644))
			require.NoError(t, os.Chmod(path, 0644))
			got, err := readAndSealAdministratorFile(t.Context(), dir, name, 0644, nil)
			require.NoError(t, err)
			assert.Equal(t, data, got)
			require.NoError(t, os.Truncate(path, 4*1024*1024+1))
			_, err = readAdministratorFile(dir, name, 0644)
			require.Error(t, err)
		})
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir.Name(), "journal.json"), data, 0600))
	_, err := readAdministratorFile(dir, "journal.json", 0600)
	require.Error(t, err)
}

func TestAdministratorGroupGrowthReservesMembershipSpace(t *testing.T) {
	const size = 4*1024*1024 - 32
	require.NoError(t, checkAdministratorGroupGrowth(size, "alice"))
	require.Error(t, checkAdministratorGroupGrowth(size, strings.Repeat("a", 32)))
}

func TestInterruptedResetRequiresCommittedSetupAndOriginalOperator(t *testing.T) {
	operator := AdministratorOperator{name: "alice", uid: "51001", gid: "51002"}
	gid := "900"
	journal := administratorJournal{
		Operator: operator.name, UID: operator.uid, GID: operator.gid, GroupGID: &gid,
		Completed: 6, EnrollmentID: "current",
	}
	require.NoError(t, validateResetJournal(&journal, operator))
	other := operator
	other.uid = "51003"
	require.Error(t, validateResetJournal(&journal, other))
	journal.Completed = 5
	require.Error(t, validateResetJournal(&journal, operator))
	journal.Completed, journal.Pending = 6, true
	require.Error(t, validateResetJournal(&journal, operator))
	journal.Pending, journal.EnrollmentID = false, ""
	require.Error(t, validateResetJournal(&journal, operator))
}

func TestResetRecoversInitialMembershipOnlyBeforeReversionReceipt(t *testing.T) {
	account, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("need a non-root account for identity verification: %v", err)
	}
	gid := "900"
	journal := administratorJournal{
		Operator: account.Username, UID: account.Uid, GID: account.Gid, GroupGID: &gid,
		Completed: 6, EnrollmentID: "current", MemberExisted: true, GroupExisted: true,
	}
	load := func() ([]*administratorEnrollment, error) {
		return loadResetEnrollments(t.Context(), openAdministratorFixture(t), &journal)
	}
	records, err := load()
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.True(t, records[0].MemberExisted)
	assert.Equal(t, account.Uid, records[0].UID)
	assert.Equal(t, "current", records[0].EnrollmentID)

	journal.Initialized = true
	_, err = load()
	require.Error(t, err)
	journal.Initialized, journal.MemberExisted = false, false
	journal.ResetState, journal.ResetStep = "restoring", 1
	records, err = load()
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.False(t, records[0].MemberExisted)
	journal.ResetStep = 2
	_, err = load()
	require.Error(t, err)
}
