package host

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdministratorGroupUsesConfiguredRangeAndReplaysExactCreation(t *testing.T) {
	ctx := context.Background()
	minimum, maximum, err := parseAdministratorSystemGroupRange("SYS_GID_MIN 2400\nGID_MIN 2403 # regular groups\n")
	require.NoError(t, err)
	require.Equal(t, uint64(2400), minimum)
	require.Equal(t, uint64(2402), maximum)
	gid, err := chooseAdministratorGroupID(ctx, minimum, maximum, map[string]bool{"2400": true},
		func(gid string) (bool, error) { return gid != "2401", nil })
	require.NoError(t, err)
	require.Equal(t, "2402", gid)

	var localGID, nssGID string
	var creates, seals int
	directoryFailure := errors.New("interrupted group database sync")
	effects := administratorGroupCreation{
		snapshot: func(context.Context) (string, []string, []string, error) { return localGID, nil, nil, nil },
		checkAvailable: func(_ context.Context, gid string) error {
			if gid == nssGID {
				return errors.New("reserved GID is occupied")
			}
			return nil
		},
		checkIdentity: func(gid string) error {
			if gid != nssGID {
				return errors.New("local and NSS group IDs differ")
			}
			return nil
		},
		create: func(_ context.Context, gid string) error {
			creates++
			localGID, nssGID = gid, gid
			return nil
		},
		seal: func(context.Context) error {
			seals++
			return directoryFailure
		},
	}

	changes, err := reconcileAdministratorGroup(ctx, gid, effects)
	require.ErrorIs(t, err, directoryFailure)
	require.Len(t, changes, 1)
	assert.Equal(t, "group:mvm", changes[0].Setting)
	assert.Equal(t, "2402", localGID)
	assert.Equal(t, "2402", nssGID)

	directoryFailure = nil
	changes, err = reconcileAdministratorGroup(ctx, gid, effects)
	require.NoError(t, err)
	assert.Empty(t, changes)
	assert.Equal(t, 1, creates)
	assert.Equal(t, 2, seals)

	for _, tc := range []struct {
		name     string
		localGID string
		nssGID   string
	}{
		{name: "same name with a different GID", localGID: "2422", nssGID: "2422"},
		{name: "same local GID with a different NSS owner", localGID: "2402", nssGID: "2422"},
		{name: "expected GID occupied before creation", nssGID: "2402"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localGID, nssGID = tc.localGID, tc.nssGID
			changes, err := reconcileAdministratorGroup(ctx, gid, effects)
			require.Error(t, err)
			assert.Empty(t, changes)
			assert.Equal(t, tc.localGID, localGID)
			assert.Equal(t, tc.nssGID, nssGID)
			assert.Equal(t, 1, creates)
			assert.Equal(t, 2, seals)
		})
	}
}
