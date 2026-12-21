package env

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/errs"
)

// InferStepType extracts the step type from a full step name.
// For steps named "type:name", returns "type". Falls back to "unknown".
// This is the canonical function; extractStepType in the api package delegates to it.
func InferStepType(stepName string) string {
	idx := strings.Index(stepName, ":")
	if idx > 0 {
		return stepName[:idx]
	}
	return "unknown"
}

// FormatStepName returns a display name for a step.
func FormatStepName(stepType, name string) string {
	return fmt.Sprintf("%s:%s", stepType, name)
}

// StateFromMap converts a model.ResourceMap to a typed state struct via YAML
// round-trip. This is used by step implementations to unmarshal persisted
// state back into a concrete state struct.
func StateFromMap[T any](m model.ResourceMap) *T {
	if m == nil {
		return nil
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		slog.Error("StateFromMap marshal failed", "error", err)
		return nil
	}
	var result T
	if err := yaml.Unmarshal(data, &result); err != nil {
		slog.Error("StateFromMap unmarshal failed", "error", err)
		return nil
	}
	return &result
}

// StructToMap converts a struct to model.ResourceMap via YAML round-trip.
// The returned map uses the yaml tags as keys.
func StructToMap(v any) model.ResourceMap {
	if v == nil {
		return nil
	}
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil
	}
	var m model.ResourceMap
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil
	}
	return m
}

// ResolveWorkflowID hashes spec paths and resolves exact workflow IDs or unique prefixes.
// An unmatched identifier is returned unchanged so the caller can report missing state.
func ResolveWorkflowID(specOrID string) (string, error) {
	if strings.TrimSpace(specOrID) == "" {
		return "", errs.New(errs.CodeValidationFailed, "workflow identifier or spec path is required")
	}
	if strings.ContainsAny(specOrID, `/\.`) {
		return crypto.WorkflowID(specOrID), nil
	}

	statesDir := infra.GetWorkflowsStateDir()
	info, err := os.Lstat(filepath.Join(statesDir, specOrID))
	if err == nil {
		if !info.IsDir() {
			return "", errs.New(
				errs.CodeValidationFailed,
				fmt.Sprintf("workflow state %q is not a directory", specOrID),
			)
		}
		return specOrID, nil
	}
	if !os.IsNotExist(err) {
		return "", errs.WrapMsg(errs.CodeInternal, "check exact workflow ID", err)
	}

	entries, err := os.ReadDir(statesDir)
	if os.IsNotExist(err) {
		return specOrID, nil
	}
	if err != nil {
		return "", errs.WrapMsg(errs.CodeInternal, "read workflow state directory", err)
	}

	var match string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			var finalizing bool
			name, finalizing = strings.CutPrefix(name, workflow.FinalizingStatePrefix)
			if !finalizing || !entry.Type().IsRegular() {
				continue
			}
			if name == specOrID {
				return name, nil
			}
		}
		if !strings.HasPrefix(name, specOrID) || name == match {
			continue
		}
		if match != "" {
			return "", errs.New(errs.CodeValidationFailed, fmt.Sprintf("workflow ID %q is ambiguous", specOrID))
		}
		match = name
	}
	if match != "" {
		return match, nil
	}
	return specOrID, nil
}

// BareStepName extracts the resource name from the full step name.
// For steps named "type:name", returns "name".
func BareStepName(stepName, stepType string) string {
	prefix := stepType + ":"
	if after, found := strings.CutPrefix(stepName, prefix); found && after != "" {
		return after
	}
	return stepName
}

// MergeEnv merges the given environment variables into the exec step's input.
// Existing keys are overwritten (CLI flags take precedence over spec defaults).
func (s *ExecStep) MergeEnv(kv map[string]string) {
	if len(kv) == 0 {
		return
	}
	if s.input.Env == nil {
		s.input.Env = make(map[string]string, len(kv))
	}
	for k, v := range kv {
		s.input.Env[k] = v
	}
}

// resolveDiffInput resolves specOrID to a spec file path and state directory.
// If specOrID matches a workflow ID (exact or prefix), the spec path is read
// from the saved state. Otherwise it's treated as a file path.
func resolveDiffInput(specOrID string) (specPath, stateDir string, err error) {
	wfID, err := ResolveWorkflowID(specOrID)
	if err != nil {
		return "", "", err
	}
	sd := infra.GetWorkflowsStateDirByID(wfID)

	if _, err := os.Stat(sd); err == nil {
		// Resolved as workflow ID — read saved spec path.
		if wfState, rErr := workflow.ReadWorkflowState(sd); rErr == nil && wfState != nil && wfState.SpecPath != "" {
			return wfState.SpecPath, sd, nil
		}
	}

	// Not a workflow ID — use as file path, no state dir.
	return specOrID, "", nil
}
