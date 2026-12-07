package jailer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExecutionIdentityStoreRecoversOnlyPrivateUnpublishedStages(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		create  func(*testing.T, string, string)
		refused bool
	}{
		{
			name: "empty_stage_with_restricted_mode",
			create: func(t *testing.T, stage, _ string) {
				require.NoError(t, os.WriteFile(stage, nil, 0000))
			},
		},
		{
			name: "partial_stage",
			create: func(t *testing.T, stage, _ string) {
				require.NoError(t, os.WriteFile(stage, []byte(`{"schema":`), 0600))
			},
		},
		{
			name: "hard_link",
			create: func(t *testing.T, stage, canonical string) {
				require.NoError(t, os.Link(canonical, stage))
			},
			refused: true,
		},
		{
			name: "symlink",
			create: func(t *testing.T, stage, canonical string) {
				require.NoError(t, os.Symlink(canonical, stage))
			},
			refused: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			root := prepareInstanceAuthorityTestRoot(t)
			policy := testInstanceAuthorityPolicy(root)
			deps := realInstanceAuthorityDeps()
			store, err := openExecutionIdentityStoreWithDeps(ctx, deps, policy, true)
			require.NoError(t, err)
			name, err := executionIdentityAccountName(testVMID)
			require.NoError(t, err)
			uid, gid := uint32(2000), uint32(2001)
			retired := executionIdentityRecord{
				Schema: 1, OwnerUID: 1000, VMID: testVMID, Name: name, Nonce: strings.Repeat("b", 32),
				Phase: executionIdentityRetired, UID: &uid, GID: &gid,
			}
			require.NoError(t, store.write(ctx, retired, false))
			require.NoError(t, store.close(ctx))
			path := filepath.Join(root, "var/lib/mvmctl/execution-identities")
			canonical := filepath.Join(path, testVMID+".json")
			stage := filepath.Join(path, ".mvm-instance-"+strings.Repeat("a", 32)+".tmp")
			test.create(t, stage, canonical)

			reopened, err := openExecutionIdentityStoreWithDeps(ctx, deps, policy, false)
			if test.refused {
				require.Error(t, err)
				require.Nil(t, reopened)
				_, err = os.Lstat(stage)
				require.NoError(t, err)
			} else {
				require.NoError(t, err)
				defer func() { require.NoError(t, reopened.close(ctx)) }()
				record, found, err := reopened.read(ctx, testVMID)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, retired, record)
				require.NoFileExists(t, stage)
			}
			raw, err := os.ReadFile(canonical)
			require.NoError(t, err)
			got, err := decodeExecutionIdentityRecord(raw)
			require.NoError(t, err)
			require.Equal(t, retired, got)
		})
	}
}
