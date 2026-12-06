package env

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/workflow"
)

func TestEphemeralApplySerializesDestroyByPrefix(t *testing.T) {
	factory := noopFactory("network")
	factory.FromState = noopDestroyFactory("network").FromState
	replaceAndRestore(t, "network", factory)

	specPath := writeApplySpec(t, `version: "1"
ephemeral: true
network:
  fixture:
    subnet: 10.0.0.0/24
`)
	stateDir := infra.GetWorkflowsStateDirByID(crypto.WorkflowID(specPath))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cleanupStarted := make(chan struct{})
	resumeCleanup := make(chan struct{})
	finished := make(chan struct{})
	var applyErr error
	go func() {
		defer close(finished)
		applyErr = Apply(ctx, nil, specPath, func(progress event.Progress) {
			if progress.Phase == "network:fixture" && progress.Message == "destroying" {
				close(cleanupStarted)
				<-resumeCleanup
			}
		}, nil)
	}()
	defer func() {
		close(resumeCleanup)
		select {
		case <-finished:
			assert.NoError(t, applyErr)
			assert.NoDirExists(t, stateDir, "ephemeral teardown must remove saved state after completing")
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for ephemeral apply")
		}
	}()

	select {
	case <-cleanupStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for ephemeral teardown to start")
	}

	destroyCtx, stopDestroy := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stopDestroy()
	// The prefix must contend on the full workflow ID that apply is already holding.
	err := Destroy(destroyCtx, nil, crypto.WorkflowID(specPath)[:12], func(progress event.Progress) {
		t.Errorf("competing destroy emitted progress: %+v", progress)
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	state, err := workflow.ReadWorkflowState(stateDir)
	require.NoError(t, err)
	require.Len(t, state.Resources, 1)
	assert.Equal(t, "network:fixture", state.Resources[0].Name)
	assert.True(t, state.Resources[0].State.Meta.WasCreated)
	assert.Equal(t, "network:fixture", state.Resources[0].State.Output["fixture_id"])
}
