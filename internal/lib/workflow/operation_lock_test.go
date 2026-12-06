package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
)

func TestOperationLockSurvivesStateRemoval(t *testing.T) {
	const workflowID = "lock-held-through-destroy"
	const unrelatedID = "unrelated-workflow"
	stateDir := infra.GetWorkflowsStateDirByID(workflowID)
	require.NoError(t, WriteWorkflowState(stateDir, &model.WorkflowState{
		WorkflowID: workflowID, SpecPath: "/tmp/lock-test.yaml", SchemaVersion: "1.0",
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, err := AcquireOperationLock(ctx, workflowID)
	require.NoError(t, err)
	defer release()

	require.NoError(t, FinalizeEmptyWorkflowState(ctx, stateDir, workflowID, "1.0"))

	// A lock inside the removed state directory would no longer serialize contenders.
	contenderCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	contenderRelease, err := AcquireOperationLock(contenderCtx, workflowID)
	if contenderRelease != nil {
		contenderRelease()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)

	unrelatedRelease, err := AcquireOperationLock(ctx, unrelatedID)
	require.NoError(t, err, "an independently keyed workflow can proceed")
	defer unrelatedRelease()

	release()
	nextRelease, err := AcquireOperationLock(ctx, workflowID)
	require.NoError(t, err, "the cancelled waiter must not retain the lock")
	defer nextRelease()
}
