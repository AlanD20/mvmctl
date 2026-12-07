package inputs_test

import (
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestVMGuestInputsKeepSelectedEndpointIdentity(t *testing.T) {
	// A persisted ID and an ordinary name may use the same text.
	ctx := t.Context()
	vms := testutil.NewVMRepo()
	vsocks := testutil.NewVsockRepo()
	selectedID, otherID := strings.Repeat("a", 32), strings.Repeat("b", 32)
	require.NoError(t, vms.Upsert(ctx, &model.VMItem{ID: selectedID, Name: "selected"}))
	require.NoError(t, vms.Upsert(ctx, &model.VMItem{ID: otherID, Name: selectedID}))
	require.NoError(t, vsocks.Upsert(ctx, &model.VsockConfigItem{ID: "one", VmID: selectedID, Port: 10789}))
	require.NoError(t, vsocks.Upsert(ctx, &model.VsockConfigItem{ID: "two", VmID: otherID, Port: 10791}))

	for name, tc := range map[string]struct {
		exec inputs.ExecInput
		src  *inputs.CPVMPath
		dest *inputs.CPVMPath
		want [2]string
	}{
		"literal retains precedence": {
			exec: inputs.ExecInput{Identifier: selectedID, Command: "true"},
			want: [2]string{otherID, selectedID},
		},
		"exact ignores names in both positions": {
			exec: inputs.ExecInput{ExactVMID: inputs.ExactResourceID(selectedID), Command: "true"},
			src:  &inputs.CPVMPath{VMID: inputs.ExactResourceID(selectedID), Path: "/one"},
			dest: &inputs.CPVMPath{VMID: inputs.ExactResourceID(otherID), Path: "/two"},
			want: [2]string{selectedID, otherID},
		},
	} {
		t.Run(name, func(t *testing.T) {
			exec, err := tc.exec.Resolve(ctx, vms, vsocks)
			require.NoError(t, err)
			assert.Equal(t, tc.want[0], exec.VM.ID)
			assert.Equal(t, tc.want[0], exec.VsockItem.VmID)
			input := inputs.CPInput{
				Sources: []string{selectedID + ":/one"}, Dest: "selected:/two",
				ExactSource: tc.src, ExactDest: tc.dest,
			}
			if tc.src != nil {
				input.Sources, input.Dest = nil, ""
			}
			copy, err := input.Resolve(ctx, nil, vms, vsocks)
			require.NoError(t, err)
			want := [2][2]string{{tc.want[0], "/one"}, {tc.want[1], "/two"}}
			got := [2][2]string{{copy.SrcInfo.Vsock.VmID, copy.SrcInfo.RemotePath},
				{copy.DstInfo.Vsock.VmID, copy.DstInfo.RemotePath}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("copy endpoints mismatch (-want +got):\n%s", diff)
			}
		})
	}

	require.NoError(t, vms.Delete(ctx, selectedID))
	exec := inputs.ExecInput{ExactVMID: inputs.ExactResourceID(selectedID), Command: "true"}
	missing, err := exec.Resolve(ctx, vms, vsocks)
	require.Error(t, err)
	assert.Nil(t, missing)
	assert.Equal(t, errs.CodeVMNotFound, errs.AsDomainError(err).Code)

	copy := inputs.CPInput{
		Sources: []string{
			"host-path",
		},
		ExactDest: &inputs.CPVMPath{VMID: inputs.ExactResourceID(selectedID), Path: "/two"},
	}
	missingCopy, err := copy.Resolve(ctx, nil, vms, vsocks)
	require.Error(t, err)
	assert.Nil(t, missingCopy)
	assert.Equal(t, errs.CodeCPVMNotFound, errs.AsDomainError(err).Code)
}

func TestExactVMImageSourceCannotBecomeLocalFile(t *testing.T) {
	// An explicit VM reference must fail even when a host path uses the same text.
	t.Chdir(t.TempDir())
	id := strings.Repeat("c", 32)
	require.NoError(t, os.WriteFile(id, []byte("local image"), 0600))
	input := inputs.ImageImportInput{Name: "guest-image", ExactSourceVMID: inputs.ExactResourceID(id)}
	result, err := input.Resolve(t.Context(), nil, testutil.NewImageRepo(), testutil.NewVMRepo())
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, errs.CodeVMNotFound, errs.AsDomainError(err).Code)
}

func TestExactVMRemovalCanReconcileAbsentIDWithoutSelectingSameNamedGuest(t *testing.T) {
	const id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	repo := testutil.NewVMRepo()
	require.NoError(t, repo.Upsert(t.Context(), &model.VMItem{ID: "different", Name: id}))
	exact, err := inputs.NewExactVMRemovalInput(id, true)
	require.NoError(t, err)
	unrecorded, err := exact.ResolveUnrecordedRemoval(t.Context(), repo)
	require.NoError(t, err)
	assert.Equal(t, id, unrecorded)

	literal := inputs.VMInput{Identifiers: []string{id}, Force: true}
	unrecorded, err = literal.ResolveUnrecordedRemoval(t.Context(), repo)
	require.NoError(t, err)
	assert.Empty(t, unrecorded)
	selected, err := literal.ResolveOne(t.Context(), repo)
	require.NoError(t, err)
	assert.Equal(t, "different", selected.ID)
}
