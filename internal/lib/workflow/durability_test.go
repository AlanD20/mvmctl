package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
)

func TestWorkflowReplayWithholdsPendingClaimUntilDurable(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "workflows")
	dir := filepath.Join(parent, "my-env")
	const claim = "retained-claim"
	pending := model.ResourceState{
		Output: model.ResourceMap{"claim_id": claim},
		Meta:   model.ResourceMeta{WasCreated: true},
	}
	inventory := &model.WorkflowState{
		WorkflowID: "my-env", SpecPath: "/tmp/example.yaml", SchemaVersion: "1.0",
		Resources: []model.AppliedResource{{Name: "policy:edge", Type: "policy", State: pending}},
	}
	encoded, err := marshalState(inventory)
	require.NoError(t, err)
	inventory.ContentHash = crypto.SHA256(encoded)
	unavailable := errors.New("publication fsync unavailable")
	var effected []string
	step := &mockStep{
		name: "policy:edge", stepType: "policy",
		applyFn: func(ctx context.Context, _ *SharedState, saved model.ResourceState, write StateWriter,
			_ event.OnProgressCallback,
		) error {
			if saved.Output == nil {
				if err := write(ctx, pending); err != nil {
					return err
				}
				saved = pending
			}
			effected = append(effected, saved.Output.GetString("claim_id"))
			return nil
		},
	}
	pipeline, err := NewPipeline([]Step{step})
	require.NoError(t, err)

	failSync := func(file *os.File) error {
		if file.Name() == parent {
			return unavailable
		}
		return file.Sync()
	}
	first := func(_ context.Context, _ Step, _ model.ResourceState) error {
		return writeWorkflowState(dir, inventory, failSync)
	}
	ctx := t.Context()
	require.ErrorIs(t, pipeline.Execute(ctx, NewSharedState(), nil, nil, WithOnStepComplete(first)), unavailable)
	assert.Empty(t, effected)

	visible, err := ReadWorkflowState(dir)
	require.NoError(t, err)
	if diff := cmp.Diff(inventory, visible); diff != "" {
		t.Errorf("pending inventory after rename (-want +got):\n%s", diff)
	}

	replay := func(syncFile workflowSync) error {
		saved, err := readWorkflowState(dir, true, syncFile)
		if err != nil {
			return err
		}
		return pipeline.Execute(ctx, NewSharedState(), nil, saved.Resources)
	}
	require.ErrorIs(t, replay(failSync), unavailable)
	assert.Empty(t, effected)
	require.NoError(t, replay((*os.File).Sync))
	if diff := cmp.Diff([]string{claim}, effected); diff != "" {
		t.Errorf("replayed ownership effects (-want +got):\n%s", diff)
	}
}

func TestWorkflowFinalizationRetriesAfterDirectoryRemovalSyncFails(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "my-env")
	const schema = "1.0"
	inventory := &model.WorkflowState{
		WorkflowID: "my-env", SpecPath: "/tmp/example.yaml", SchemaVersion: schema,
		Resources: []model.AppliedResource{},
	}
	require.NoError(t, WriteWorkflowState(dir, inventory))

	unavailable := errors.New("removal fsync unavailable")
	failSync := func(file *os.File) error {
		if file.Name() == parent {
			if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
				return unavailable
			}
		}
		return file.Sync()
	}

	ctx := t.Context()
	err := finalizeEmptyWorkflowState(ctx, dir, inventory.WorkflowID, schema, failSync)
	require.ErrorIs(t, err, unavailable)
	assert.NoDirExists(t, dir)
	marker, err := readWorkflowStateFile(finalizingStatePath(dir), true, nil)
	require.NoError(t, err)
	if diff := cmp.Diff(inventory, marker); diff != "" {
		t.Errorf("retained empty inventory (-want +got):\n%s", diff)
	}

	finished, err := ResumeWorkflowStateFinalization(ctx, dir, inventory.WorkflowID, schema)
	require.NoError(t, err)
	assert.True(t, finished)
	assert.NoDirExists(t, dir)
	assert.NoFileExists(t, finalizingStatePath(dir))
}

func TestWorkflowFinalizationPreservesUnknownInventory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my-env")
	const schema = "1.0"
	inventory := &model.WorkflowState{
		WorkflowID: "my-env", SpecPath: "/tmp/example.yaml", SchemaVersion: schema,
		Resources: []model.AppliedResource{},
	}
	require.NoError(t, WriteWorkflowState(dir, inventory))
	unknown := filepath.Join(dir, "unknown")
	require.NoError(t, os.WriteFile(unknown, []byte("unrecognized inventory"), 0600))

	err := FinalizeEmptyWorkflowState(t.Context(), dir, inventory.WorkflowID, schema)
	require.ErrorContains(t, err, "unexpected workflow state entry")
	got, err := os.ReadFile(unknown)
	require.NoError(t, err)
	assert.Equal(t, "unrecognized inventory", string(got))
	saved, err := ReadWorkflowState(dir)
	require.NoError(t, err)
	if diff := cmp.Diff(inventory, saved); diff != "" {
		t.Errorf("preserved empty inventory (-want +got):\n%s", diff)
	}
}

func TestReadWorkflowStateDoesNotCreateMissingLock(t *testing.T) {
	dir := t.TempDir()
	inventory := &model.WorkflowState{
		WorkflowID: "my-env", SpecPath: "/tmp/example.yaml", SchemaVersion: "1.0",
		Resources: []model.AppliedResource{},
	}
	require.NoError(t, WriteWorkflowState(dir, inventory))
	lock := filepath.Join(dir, ".lock")
	require.NoError(t, os.Remove(lock))

	saved, err := ReadWorkflowState(dir)
	require.NoError(t, err)
	if diff := cmp.Diff(inventory, saved); diff != "" {
		t.Errorf("read-only inventory (-want +got):\n%s", diff)
	}
	assert.NoFileExists(t, lock)
}
