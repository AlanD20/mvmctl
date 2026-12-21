package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/cli/common"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

type delegationCLIRecorder struct {
	grant        inputs.FloatingIPDelegationGrantInput
	listed       []*model.FloatingIPDelegationItem
	revoked      string
	grantReceipt *model.FloatingIPDelegationItem
	grantErr     error
}

func (r *delegationCLIRecorder) FloatingIPDelegationGrant(_ context.Context,
	i inputs.FloatingIPDelegationGrantInput) (*model.FloatingIPDelegationItem, error) {
	r.grant = i
	if r.grantErr != nil {
		return r.grantReceipt, r.grantErr
	}
	return &model.FloatingIPDelegationItem{ID: "stored"}, nil
}
func (r *delegationCLIRecorder) FloatingIPDelegationList(context.Context,
	inputs.FloatingIPInput) ([]*model.FloatingIPDelegationItem, error) {
	return r.listed, nil
}
func (r *delegationCLIRecorder) FloatingIPDelegationGet(context.Context,
	inputs.FloatingIPDelegationInput) (*model.FloatingIPDelegationItem, error) {
	return &model.FloatingIPDelegationItem{}, nil
}
func (r *delegationCLIRecorder) FloatingIPDelegationRevoke(_ context.Context,
	i inputs.FloatingIPDelegationInput) (*model.FloatingIPDelegationItem, error) {
	r.revoked = i.ID
	return &model.FloatingIPDelegationItem{ID: i.ID}, nil
}

func TestFloatingIPDelegationCLIForwardsExplicitPermissionWithoutImplicitLease(t *testing.T) {
	recorder := &delegationCLIRecorder{}
	selected := "managed"
	command := newFloatingIPDelegationCmd(recorder, nil, &selected)
	command.SetArgs([]string{"grant", "vip", "--vm", "control-1", "--method", "renew", "--lease", "5s"})
	require.NoError(t, command.ExecuteContext(t.Context()))
	assert.Equal(t, "managed", recorder.grant.Network)
	assert.Equal(t, "vip", recorder.grant.Resource)
	assert.Equal(t, "control-1", recorder.grant.VM)
	assert.Equal(t, "renew", recorder.grant.Method)
	assert.Equal(t, "5s", recorder.grant.Lease)
	recorder = &delegationCLIRecorder{}
	command = newFloatingIPDelegationCmd(recorder, nil, &selected)
	command.SetArgs([]string{"grant", "vip", "--vm", "control-1", "--method", "associate"})
	require.NoError(t, command.ExecuteContext(t.Context()))
	assert.Empty(t, recorder.grant.Lease, "CLI must not invent an association lease")
}

func TestFloatingIPDelegationCLIReportsPartialWorkerFailureWithGrantReceipt(t *testing.T) {
	grant := model.FloatingIPDelegationItem{
		ID: "0123456789abcdef0123456789abcdef", Revision: 1, State: "active",
	}
	workerFailure := errs.New(errs.CodeNetworkError, "Guest Control worker reconciliation failed")
	recorder := &delegationCLIRecorder{grantReceipt: &grant, grantErr: workerFailure}
	selected := "managed"
	command := newFloatingIPDelegationCmd(recorder, nil, &selected)
	command.SilenceErrors, command.SilenceUsage = true, true
	command.SetArgs([]string{"grant", "vip", "--vm", "control-1", "--method", "inspect"})
	common.BeginOutput(true)
	t.Cleanup(func() { common.BeginOutput(false) })
	var output bytes.Buffer
	err := common.FinishOutput(&output, command.ExecuteContext(t.Context()))
	require.ErrorIs(t, err, workerFailure)
	var got struct {
		Status string                         `json:"status"`
		Data   model.FloatingIPDelegationItem `json:"data"`
		Error  *common.OutputError            `json:"error"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &got))
	assert.Equal(t, "partial", got.Status)
	if diff := cmp.Diff(grant, got.Data); diff != "" {
		t.Errorf("CLI grant receipt (-want +got):\n%s", diff)
	}
	require.NotNil(t, got.Error)
	assert.Equal(t, errs.CodeNetworkError, got.Error.Code)
}

func TestFloatingIPDelegationLongListShowsExactGrantID(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	recorder := &delegationCLIRecorder{listed: []*model.FloatingIPDelegationItem{{ID: id}}}
	selected := "managed"
	runList := func(args ...string) string {
		command := newFloatingIPDelegationCmd(recorder, nil, &selected)
		command.SetArgs(append([]string{"ls", "vip"}, args...))
		output, err := os.Create(filepath.Join(t.TempDir(), "output"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = output.Close() })
		original := os.Stdout
		os.Stdout = output
		defer func() { os.Stdout = original }()
		require.NoError(t, command.ExecuteContext(t.Context()))
		rendered, err := os.ReadFile(output.Name())
		require.NoError(t, err)
		return string(rendered)
	}
	short := runList()
	assert.Contains(t, short, id[:6])
	assert.NotContains(t, short, id)
	assert.Contains(t, runList("--long"), id)
}

func (r *delegationCLIRecorder) FloatingIPDelegationEnsure(context.Context,
	inputs.FloatingIPDelegationEnsureInput) (*model.FloatingIPDelegationItem, error) {
	return nil, nil
}
func (r *delegationCLIRecorder) FloatingIPDelegationRemoveOwned(context.Context,
	inputs.FloatingIPDelegationRemoveOwnedInput) (*model.FloatingIPDelegationItem, error) {
	return nil, nil
}
