package host

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
)

func ensureAdministratorSysctl(
	ctx context.Context, journal *administratorJournal, pending bool,
) (_ *model.HostStateChangeItem, returnErr error) {
	dir, err := openAdministratorDirectory(ctx, []string{"etc", "sysctl.d"}, -1)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, dir.Close()) }()
	const name = "mvmctl.conf"
	const mode = 0644
	want := resetAppliedSysctl
	if !pending {
		_, err := readAndSealAdministratorFile(ctx, dir, name, mode, &want)
		return nil, err
	}
	data, err := readAdministratorFile(dir, name, mode)
	if err == nil && string(data) == want {
		_, err := readAndSealAdministratorFile(ctx, dir, name, mode, &want)
		return nil, err
	}
	if err == nil && (journal.OriginalSysctl == nil || string(data) != *journal.OriginalSysctl) ||
		errors.Is(err, unix.ENOENT) && journal.OriginalSysctl != nil {
		return nil, errors.New("managed forwarding configuration differs from the recorded original contents")
	}
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, err
	}
	if err := writeAdministratorFile(ctx, dir, name, []byte(want), mode); err != nil {
		return nil, err
	}
	return &model.HostStateChangeItem{
		Setting: "sysctl_persist_file", Mechanism: "file_create", AppliedValue: infra.DefaultSysctlConfPath,
	}, nil
}

func ensureAdministratorSudoers(
	ctx context.Context, journal *administratorJournal,
) (*model.HostStateChangeItem, error) {
	if journal.AppliedSudoers != GenerateSudoersContent(infra.MVMUnixGroup) {
		return nil, errors.New("recorded administrator sudoers policy differs from the installed policy")
	}
	changed, err := configureSudoers(ctx, sudoersConfigDeps{
		verifySystemBinary: verifyCanonicalSystemBinaryForSudoers,
		store:              realSudoersStoreDeps(),
		policy:             sudoersStorePolicy{rootPath: "/", uid: 0, gid: 0, requireExact: true},
	})
	if !changed {
		return nil, err
	}
	return &model.HostStateChangeItem{
		Setting: "sudoers_dropin", Mechanism: "file_create", AppliedValue: infra.SudoersDropInPath(),
	}, err
}
