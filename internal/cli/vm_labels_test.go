package cli

import (
	"bytes"
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
)

func TestLabelsAliasResolvesBothCommandGroups(t *testing.T) {
	previous := opRef
	t.Cleanup(func() { opRef = previous })
	root := NewRootCmd(&api.Operation{})
	for _, path := range [][]string{{"vm"}, {"policy", "traffic"}} {
		cmd, args, err := root.Find(append(path, "lbs"))
		require.NoError(t, err)
		assert.Empty(t, args)
		assert.Equal(t, "labels", cmd.Name())
	}
}

type recordingVMLabelsAPI struct {
	current     results.VMLabels
	inspections []inputs.VMLabelInput
	update      *inputs.VMLabelUpdateInput
}

func (api *recordingVMLabelsAPI) VMLabelInspect(
	_ context.Context,
	input inputs.VMLabelInput,
) (results.VMLabels, error) {
	api.inspections = append(api.inspections, input)
	return api.current, nil
}

func (api *recordingVMLabelsAPI) VMLabelUpdate(
	_ context.Context, input inputs.VMLabelUpdateInput,
) (results.VMLabels, error) {
	api.update = &input
	return results.VMLabels{
		VMID: api.current.VMID, Revision: input.ExpectedRevision + 1, Labels: input.Labels,
	}, nil
}

func TestVMLabelsSetRequiresRevisionAndRejectsDuplicateKeys(t *testing.T) {
	for _, arguments := range [][]string{
		{"set", "worker-1", "role=worker"},
		{"set", "worker-1", "role=worker", "role=controller", "--revision", "0"},
	} {
		api := &recordingVMLabelsAPI{}
		command := newVMLabelsCmd(api)
		command.SetArgs(arguments)
		require.Error(t, command.ExecuteContext(t.Context()))
		assert.Nil(t, api.update)
	}
}

func TestVMLabelsSetClearsLabelsAtExplicitRevision(t *testing.T) {
	api := &recordingVMLabelsAPI{}
	command := newVMLabelsCmd(api)
	command.SetArgs([]string{"set", "worker-1", "--revision", "4"})
	require.NoError(t, command.ExecuteContext(t.Context()))
	require.NotNil(t, api.update)
	assert.Equal(t, "worker-1", api.update.VM)
	assert.EqualValues(t, 4, api.update.ExpectedRevision)
	assert.Equal(t, model.VMLabels{}, api.update.Labels)
	assert.Empty(t, api.inspections)
	assert.Empty(t, api.update.ExpectedVMID)
}

func TestVMLabelEditsPreserveUntouchedKeysAndPinUpdate(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want model.VMLabels
	}{
		{
			"add new key alongside matching key",
			[]string{"add", "worker-1", "zone=a", "role=worker"},
			model.VMLabels{"cluster": "demo", "role": "worker", "zone": "a"},
		},
		{
			"update existing key",
			[]string{"update", "worker-1", "role=controller"},
			model.VMLabels{"cluster": "demo", "role": "controller"},
		},
		{
			"remove named keys using an alias",
			[]string{"delete", "worker-1", "role", "missing"},
			model.VMLabels{"cluster": "demo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := model.VMLabels{"cluster": "demo", "role": "worker"}
			api := &recordingVMLabelsAPI{
				current: results.VMLabels{
					VMID: "abcdef0123456789abcdef0123456789", Revision: 7, Labels: maps.Clone(original),
				},
			}
			command := newVMLabelsCmd(api)
			command.SetArgs(tt.args)
			require.NoError(t, command.ExecuteContext(t.Context()))
			assert.Equal(t, []inputs.VMLabelInput{{VM: "worker-1"}}, api.inspections)
			require.NotNil(t, api.update)
			assert.Equal(t, inputs.VMLabelUpdateInput{
				VMLabelInput:     inputs.VMLabelInput{VM: "worker-1"},
				ExpectedVMID:     api.current.VMID,
				ExpectedRevision: 7,
				Labels:           tt.want,
			}, *api.update)
			assert.Equal(t, original, api.current.Labels)
		})
	}
}

func TestVMLabelEditsSkipNoOpsAndRejectBatchesBeforeUpdate(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantError   string
		wantInspect int
		missingVMID bool
	}{
		{name: "identical add", args: []string{"add", "worker-1", "role=worker"}, wantInspect: 1},
		{name: "identical update", args: []string{"update", "worker-1", "role=worker"}, wantInspect: 1},
		{name: "remove absent key", args: []string{"rm", "worker-1", "absent"}, wantInspect: 1},
		{
			name:        "changed existing key cancels add batch",
			args:        []string{"add", "worker-1", "zone=a", "role=controller"},
			wantError:   "already has a different value",
			wantInspect: 1,
		},
		{
			name:        "missing key cancels update batch",
			args:        []string{"update", "worker-1", "role=controller", "zone=a"},
			wantError:   "does not exist",
			wantInspect: 1,
		},
		{
			name:        "unbound inspection cannot authorize an edit",
			args:        []string{"add", "worker-1", "zone=a"},
			wantError:   "returned no VM ID",
			wantInspect: 1,
			missingVMID: true,
		},
		{
			name:      "duplicate add key",
			args:      []string{"add", "worker-1", "zone=a", "zone=a"},
			wantError: "duplicate VM label key",
		},
		{
			name:      "duplicate removal key",
			args:      []string{"rm", "worker-1", "role", "role"},
			wantError: "duplicate VM label key",
		},
		{
			name:      "invalid value",
			args:      []string{"update", "worker-1", "role=Worker"},
			wantError: "VM label keys and values must be",
		},
		{
			name:      "invalid removal key",
			args:      []string{"rm", "worker-1", "role=worker"},
			wantError: "VM label keys and values must be",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := model.VMLabels{"role": "worker"}
			current := results.VMLabels{VMID: "vm-id", Revision: 7, Labels: maps.Clone(original)}
			if tt.missingVMID {
				current.VMID = ""
			}
			api := &recordingVMLabelsAPI{current: current}
			command := newVMLabelsCmd(api)
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetArgs(tt.args)
			err := command.ExecuteContext(t.Context())
			if tt.wantError == "" {
				require.NoError(t, err)
				assert.Equal(t, "VM: vm-id\nRevision: 7\nrole=worker\n", output.String())
			} else {
				require.ErrorContains(t, err, tt.wantError)
			}
			assert.Len(t, api.inspections, tt.wantInspect)
			assert.Nil(t, api.update)
			assert.Equal(t, original, api.current.Labels)
		})
	}
}
