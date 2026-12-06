package env

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/errs"
)

// --- Constants ---

const envStateSchemaVersion = "1.0"

// --- Apply ---

// Apply reads a YAML spec file, resolves it into a DAG of provisioning
// steps, and executes them in topological order. The result is persisted as
// a workflow state file in the cache directory.
//
// State data is collected per-step during execution via an
// onStepComplete callback, so even if execution fails partway through,
// the state from completed steps is persisted.
func Apply(
	ctx context.Context,
	op api.API,
	specPath string,
	onProgress event.OnProgressCallback,
	extraEnv map[string]string,
) (applyErr error) {
	if onProgress == nil {
		onProgress = func(event.Progress) {}
	}
	// Resolve YAML spec into steps.
	spec, steps, err := ResolveSpec(ctx, specPath, op)
	if err != nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("resolve env spec %s: %v", specPath, err),
			err,
		)
	}

	// Merge --env variables into exec steps. CLI values take precedence
	// over any env: declared in the spec itself.
	for i := range steps {
		if es, ok := steps[i].(*ExecStep); ok {
			es.MergeEnv(extraEnv)
		}
	}

	if len(steps) == 0 {
		return errs.New(errs.CodeValidationFailed, "env spec contains no resources")
	}

	// Build the pipeline.
	pipeline, err := workflow.NewPipeline(steps)
	if err != nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("build pipeline for %s: %v", specPath, err),
			err,
		)
	}

	wfID := crypto.WorkflowID(specPath)
	release, err := workflow.AcquireOperationLock(ctx, wfID)
	if err != nil {
		return errs.WrapMsg(errs.CodeInternal, fmt.Sprintf("env apply %s: %v", specPath, err), err)
	}
	defer release()
	stateDir := infra.GetWorkflowsStateDirByID(wfID)

	// Create shared state and run the pipeline.
	state := workflow.NewSharedState()

	// Read existing workflow state for re-apply detection.
	if _, err := workflow.ResumeWorkflowStateFinalization(ctx, stateDir, wfID, envStateSchemaVersion); err != nil {
		return fmt.Errorf("resume workflow finalization: %w", err)
	}
	var prevResources []model.AppliedResource
	prevState, rErr := workflow.LoadWorkflowStateForMutation(ctx, stateDir, wfID, envStateSchemaVersion)
	if rErr != nil && rErr != os.ErrNotExist {
		return fmt.Errorf("read previous workflow state: %w", rErr)
	}
	if rErr == nil && prevState != nil {
		prevResources = prevState.Resources
	}

	// Register a callback that persists state after each step's Apply.
	// Each step writes its own state immediately after a successful API call.
	var (
		mu        sync.Mutex
		resources = append([]model.AppliedResource(nil), prevResources...)
		createdAt string
	)
	if prevState != nil {
		createdAt = prevState.CreatedAt
	}

	onStepComplete := func(ctx context.Context, step workflow.Step, stateData model.ResourceState) error {
		mu.Lock()
		defer mu.Unlock()
		if createdAt == "" {
			createdAt = infra.Now()
		}
		filtered := resources[:0]
		for _, res := range resources {
			if res.Name != step.Name() {
				filtered = append(filtered, res)
			}
		}
		resources = append(filtered, model.AppliedResource{
			Name:         step.Name(),
			Type:         step.Type(),
			Dependencies: step.Dependencies(),
			State:        stateData,
		})
		wfState := &model.WorkflowState{
			WorkflowID:    wfID,
			SpecPath:      specPath,
			SchemaVersion: envStateSchemaVersion,
			CreatedAt:     createdAt,
			UpdatedAt:     infra.Now(),
			Resources:     resources,
		}
		if pErr := workflow.WriteWorkflowState(stateDir, wfState); pErr != nil {
			slog.Debug("failed to persist workflow state", "wf_id", wfID, "step", step.Name(), "error", pErr)
			return fmt.Errorf("persist workflow state after step %q: %w", step.Name(), pErr)
		}
		return nil
	}

	// Reject resource declaration changes before any step can produce effects.
	previous := make(map[string]model.ResourceState, len(prevResources))
	for _, r := range prevResources {
		if _, ok := previous[r.Name]; ok {
			return fmt.Errorf("duplicate saved resource %q", r.Name)
		}
		if _, ok := Registry[r.Type]; !ok || InferStepType(r.Name) != r.Type {
			return fmt.Errorf("invalid saved resource type for %q", r.Name)
		}
		if r.State.Output == nil {
			return fmt.Errorf("saved resource %q has no output; preserve state and recover its identity", r.Name)
		}
		previous[r.Name] = r.State
	}
	for _, step := range steps {
		switch step.Type() {
		case "exec", "ssh", "copy", "ready":
			continue
		}
		if saved, ok := previous[step.Name()]; ok && saved.Meta.SpecHash != step.SpecHash() {
			return fmt.Errorf(
				"%s: declaration changed; destroy the saved environment before changing resource declarations",
				step.Name(),
			)
		}
	}
	if spec.Ephemeral {
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if len(resources) == 0 {
				return
			}
			// Retry the latest in-memory ownership inventory before cleanup after a failed write.
			wfState := &model.WorkflowState{
				WorkflowID:    wfID,
				SpecPath:      specPath,
				SchemaVersion: envStateSchemaVersion,
				CreatedAt:     createdAt,
				UpdatedAt:     infra.Now(),
				Resources:     resources,
			}
			if persistErr := workflow.WriteWorkflowState(stateDir, wfState); persistErr != nil {
				applyErr = errors.Join(applyErr, fmt.Errorf("persist ephemeral cleanup inventory: %w", persistErr))
				return
			}
			applyErr = errors.Join(applyErr, destroyLocked(cleanupCtx, op, wfID, specPath, onProgress))
		}()
	}
	err = pipeline.Execute(ctx, state, onProgress, prevResources, workflow.WithOnStepComplete(onStepComplete))

	if err != nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("env apply %s failed: %v", specPath, err),
			err,
		)
	}

	// Removals use saved ownership and exact identity, never a display name.
	targets := map[string]bool{}
	for _, step := range steps {
		for _, target := range step.Removes() {
			targets[target] = true
		}
	}
	if len(targets) > 0 {
		var removalSteps []workflow.Step
		names := map[string]bool{}
		for _, res := range resources {
			if !targets[res.Name] {
				continue
			}
			factory, ok := Registry[res.Type]
			if !ok {
				return fmt.Errorf("unknown removal type %q", res.Type)
			}
			step, err := factory.FromState(res.Type, BareStepName(res.Name, res.Type), res.State, res.Dependencies, op)
			if err != nil {
				return err
			}
			if res.Type == "image" || res.Type == "image_import" {
				step = &assetRemovalStep{Step: step, op: op}
			}
			removalSteps = append(removalSteps, step)
			names[res.Name] = true
		}
		for _, res := range resources {
			if targets[res.Name] {
				continue
			}
			for _, dep := range res.Dependencies {
				if targets[dep] && res.Type != "exec" && res.Type != "ssh" && res.Type != "copy" &&
					res.Type != "ready" {
					return fmt.Errorf("cannot remove %s while dependent %s remains", dep, res.Name)
				}
			}
		}
		cleanup, err := workflow.NewDestroyPipeline(removalSteps, names)
		if err != nil {
			return err
		}
		removeState := func(ctx context.Context, step workflow.Step, data model.ResourceState) error {
			mu.Lock()
			defer mu.Unlock()
			filtered := make([]model.AppliedResource, 0, len(resources))
			for _, res := range resources {
				if res.Name != step.Name() {
					filtered = append(filtered, res)
				}
			}
			wfState := &model.WorkflowState{
				WorkflowID:    wfID,
				SpecPath:      specPath,
				SchemaVersion: envStateSchemaVersion,
				CreatedAt:     createdAt,
				UpdatedAt:     infra.Now(),
				Resources:     filtered,
			}
			if err := workflow.WriteWorkflowState(stateDir, wfState); err != nil {
				return err
			}
			resources = filtered
			return nil
		}
		if err := cleanup.Destroy(
			ctx,
			resources,
			onProgress,
			workflow.WithDestroyOnStepComplete(removeState),
		); err != nil {
			return err
		}
	}

	return nil
}

// --- Destroy ---

// Destroy tears down all resources created by a previous env apply.
// The identifier can be either a workflow ID (short hash) or a path to
// a spec file. If it's a path, the workflow ID is derived from it.
func Destroy(
	ctx context.Context,
	op api.API,
	specOrID string,
	onProgress event.OnProgressCallback,
) error {
	wfID, err := ResolveWorkflowID(specOrID)
	if err != nil {
		return err
	}
	release, err := workflow.AcquireOperationLock(ctx, wfID)
	if err != nil {
		return errs.WrapMsg(errs.CodeInternal, fmt.Sprintf("env destroy %s: %v", specOrID, err), err)
	}
	defer release()
	return destroyLocked(ctx, op, wfID, specOrID, onProgress)
}

// destroyLocked requires the caller to hold the operation lock for wfID.
func destroyLocked(
	ctx context.Context,
	op api.API,
	wfID string,
	specOrID string,
	onProgress event.OnProgressCallback,
) error {
	stateDir := infra.GetWorkflowsStateDirByID(wfID)

	finalized, err := workflow.ResumeWorkflowStateFinalization(ctx, stateDir, wfID, envStateSchemaVersion)
	if err != nil || finalized {
		return err
	}

	// Read and seal the saved inventory before using its ownership records.
	wfState, err := workflow.LoadWorkflowStateForMutation(ctx, stateDir, wfID, envStateSchemaVersion)
	if err != nil {
		if err == os.ErrNotExist {
			return errs.NotFound(
				errs.CodeValidationFailed,
				fmt.Sprintf("no saved workflow state found for %q", specOrID),
			)
		}
		return errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("read workflow state %s: %v", stateDir, err),
			err,
		)
	}

	// Reconstruct steps from saved resources.
	var steps []workflow.Step
	stepNames := make(map[string]bool)
	for _, res := range wfState.Resources {
		if stepNames[res.Name] || InferStepType(res.Name) != res.Type {
			return fmt.Errorf("invalid or duplicate saved step %q", res.Name)
		}
		factory, ok := Registry[res.Type]
		if !ok {
			return fmt.Errorf(
				"unknown saved step type %q; preserve state and recover its implementation before cleanup",
				res.Type,
			)
		}
		// Extract the bare name from the full step name (format: "type:name").
		bareName := BareStepName(res.Name, res.Type)

		step, err := factory.FromState(factory.StepType, bareName, res.State, res.Dependencies, op)
		if err != nil {
			return errs.WrapMsg(
				errs.CodeInternal,
				fmt.Sprintf("reconstruct step %q: %v", res.Name, err),
				err,
			)
		}
		steps = append(steps, step)
		stepNames[res.Name] = true
	}

	if len(steps) == 0 {
		return workflow.FinalizeEmptyWorkflowState(ctx, stateDir, wfID, envStateSchemaVersion)
	}

	// Build the destroy pipeline without dep validation.
	// Destroy is best-effort — resources may have been removed by mid-pipeline
	// removes, leaving stale deps in the state. We skip missing deps rather
	// than aborting.
	pipeline, err := workflow.NewDestroyPipeline(steps, stepNames)
	if err != nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("build destroy pipeline for %s: %v", specOrID, err),
			err,
		)
	}

	// Register a callback that persists state after each step's Destroy.
	// Each step removes itself from the accumulated resources list after a
	// successful destroy, so re-running destroy picks up from remaining steps.
	var (
		mu        sync.Mutex
		resources = wfState.Resources // copy the full list from saved state
	)

	onStepComplete := func(ctx context.Context, step workflow.Step, stateData model.ResourceState) error {
		mu.Lock()
		defer mu.Unlock()

		// Remove this step from the accumulated resources.
		filtered := make([]model.AppliedResource, 0, len(resources))
		for _, r := range resources {
			if r.Name != step.Name() {
				filtered = append(filtered, r)
			}
		}
		resources = filtered

		updatedState := &model.WorkflowState{
			WorkflowID:    wfID,
			SpecPath:      wfState.SpecPath,
			SchemaVersion: envStateSchemaVersion,
			CreatedAt:     wfState.CreatedAt,
			UpdatedAt:     infra.Now(),
			Resources:     resources,
		}
		if pErr := workflow.WriteWorkflowState(stateDir, updatedState); pErr != nil {
			slog.Debug(
				"failed to persist workflow state after destroy",
				"wf_id",
				wfID,
				"step",
				step.Name(),
				"error",
				pErr,
			)
			return fmt.Errorf("persist workflow state after destroy step %q: %w", step.Name(), pErr)
		}
		slog.Debug("workflow state persisted after destroy", "wf_id", wfID, "step", step.Name(), "dir", stateDir)
		return nil
	}

	if err := pipeline.Destroy(
		ctx,
		wfState.Resources,
		onProgress,
		workflow.WithDestroyOnStepComplete(onStepComplete),
	); err != nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("env destroy %s failed: %v", specOrID, err),
			err,
		)
	}

	// Remove the workflow state after all destroys succeed.
	if len(resources) > 0 {
		return nil
	}
	return workflow.FinalizeEmptyWorkflowState(ctx, stateDir, wfID, envStateSchemaVersion)
}

// --- List ---

// ListSummary is a summary of a saved workflow.
type ListSummary struct {
	WorkflowID string `json:"workflow_id"`
	SpecPath   string `json:"spec_path"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Resources  int    `json:"resources"`
}

// List lists all saved workflow states.
func List(ctx context.Context) ([]ListSummary, error) {
	statesDir := infra.GetWorkflowsStateDir()
	entries, err := os.ReadDir(statesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []ListSummary{}, nil
		}
		return nil, errs.WrapMsg(
			errs.CodeInternal,
			fmt.Sprintf("list env states: %v", err),
			err,
		)
	}

	summaries := make([]ListSummary, 0)
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if !entry.IsDir() {
			continue
		}
		wfID := entry.Name()
		wfState, err := workflow.ReadWorkflowState(filepath.Join(statesDir, wfID))
		if err != nil {
			slog.Debug("skipping unreadable workflow state", "id", wfID, "error", err)
			continue
		}
		summary := ListSummary{
			WorkflowID: wfID,
			SpecPath:   wfState.SpecPath,
			CreatedAt:  wfState.CreatedAt,
			UpdatedAt:  wfState.UpdatedAt,
			Resources:  len(wfState.Resources),
		}
		summaries = append(summaries, summary)
	}

	return summaries, nil
}

// --- Diff ---

// DiffResult holds the result of comparing a spec against a saved workflow state.
type DiffResult struct {
	// New contains step names present in the spec but not in the state.
	New []string `json:"new"`
	// Removed contains step names present in the state but not in the spec.
	Removed []string `json:"removed"`
	// Existing contains step names present in both the spec and the state
	// with unchanged spec hashes.
	Existing []string `json:"existing"`
	// Drifted contains step names present in both the spec and the state
	// but with different spec hashes (the spec has changed since last apply).
	Drifted []string `json:"drifted"`
}

// Diff compares the step names from a resolved spec against the step names
// from a saved workflow state and returns the set differences.
// specOrID is either a spec file path or a workflow ID (supports prefix matching).
// Drift detection compares spec hashes: if a step exists in both spec and state
// but the spec hash has changed, it is marked as "drifted".
func Diff(ctx context.Context, specOrID string) (*DiffResult, error) {
	// Determine spec path and state directory from the input.
	specPath, stateDir, err := resolveDiffInput(specOrID)
	if err != nil {
		return nil, err
	}

	// Resolve spec step names and hashes.
	_, steps, err := ResolveSpec(ctx, specPath, nil)
	if err != nil {
		return nil, err
	}

	type specEntry struct {
		hash string
	}
	specByName := make(map[string]specEntry, len(steps))
	for _, s := range steps {
		specByName[s.Name()] = specEntry{hash: s.SpecHash()}
	}

	// Read state step names and hashes from ResourceState.Meta.SpecHash.
	type stateEntry struct {
		hash string
	}
	stateByName := make(map[string]stateEntry)
	if stateDir != "" {
		wfState, rErr := workflow.ReadWorkflowState(stateDir)
		if rErr == nil && wfState != nil {
			for _, res := range wfState.Resources {
				stateByName[res.Name] = stateEntry{hash: res.State.Meta.SpecHash}
			}
		}
	}

	result := &DiffResult{}
	for name, spec := range specByName {
		if st, inState := stateByName[name]; inState {
			if spec.hash != "" && st.hash != "" && spec.hash != st.hash {
				result.Drifted = append(result.Drifted, name)
			} else {
				result.Existing = append(result.Existing, name)
			}
		} else {
			result.New = append(result.New, name)
		}
	}
	for name := range stateByName {
		if _, inSpec := specByName[name]; !inSpec {
			result.Removed = append(result.Removed, name)
		}
	}

	// Sort for deterministic output.
	sort.Strings(result.New)
	sort.Strings(result.Removed)
	sort.Strings(result.Existing)
	sort.Strings(result.Drifted)

	return result, nil
}
