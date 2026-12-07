package env

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"gopkg.in/yaml.v3"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

// CPState is the persisted state for a copy step.
type CPState struct {
	Source string `yaml:"source"`
}

// CopyStep implements workflow.Step for copying files to/from VMs.
// Destroy is a no-op because file copies are ephemeral.
type CopyStep struct {
	stepType  string
	name      string
	deps      []string
	removes   []string
	specHash  string
	input     inputs.CPInput
	inputSpec model.ResourceMap
	op        api.CPAPI
	saved     *CPState
	meta      model.ResourceMeta
}

func (s *CopyStep) Type() string { return s.stepType }

func (s *CopyStep) Name() string { return FormatStepName(s.stepType, s.name) }

func (s *CopyStep) Dependencies() []string { return s.deps }

func (s *CopyStep) SpecHash() string  { return s.specHash }
func (s *CopyStep) Removes() []string { return s.removes }

func (s *CopyStep) Apply(
	ctx context.Context,
	state *workflow.SharedState,
	saved model.ResourceState,
	write workflow.StateWriter,
	onProgress event.OnProgressCallback,
) error {
	// Copy commands are imperative — always execute on apply.
	// vsock reachability is guaranteed by the DAG (VM start step runs first).
	onProgress(event.Progress{Phase: s.Name(), Status: "running", Message: "copying files"})
	stepProgress := func(e event.Progress) { e.Phase = s.Name(); onProgress(e) }
	input := s.input
	for _, path := range input.Sources {
		endpoint, err := resolveCopyReference(state, path)
		if err != nil {
			return err
		}
		if endpoint != nil {
			if len(input.Sources) != 1 {
				return errs.New(errs.CodeCPError, "a VM source must be the only copy source")
			}
			input.ExactSource = endpoint
			input.Sources = nil
		}
	}
	var err error
	input.ExactDest, err = resolveCopyReference(state, input.Dest)
	if err != nil {
		return err
	}
	if input.ExactDest != nil {
		input.Dest = ""
	}
	result, err := s.op.CPCopy(ctx, input, event.FormatProgress(stepProgress))
	if err != nil {
		return err
	}
	if result == nil {
		return errs.New(errs.CodeInternal, "guest copy returned no result")
	}

	source := ""
	if len(s.input.Sources) > 0 {
		source = s.input.Sources[0]
	}
	s.saved = &CPState{
		Source: source,
	}
	s.meta = model.ResourceMeta{
		WasCreated: true,
		SpecHash:   s.specHash,
	}
	state.Set(s.Name(), s.saved)
	if err := write(ctx, s.StateData()); err != nil {
		return fmt.Errorf("persist step state: %w", err)
	}
	return nil
}

func (s *CopyStep) Destroy(
	ctx context.Context,
	saved model.ResourceState,
	write workflow.StateWriter,
	onProgress event.OnProgressCallback,
) error {
	if s.saved == nil {
		if saved.Output != nil {
			s.saved = StateFromMap[CPState](saved.Output)
		}
		if s.saved == nil && saved.Spec != nil {
			s.saved = StateFromMap[CPState](saved.Spec)
		}
		s.meta = saved.Meta
	}
	// File copies are ephemeral — no teardown needed.
	if err := write(ctx, s.StateData()); err != nil {
		return fmt.Errorf("persist step state after destroy: %w", err)
	}
	return nil
}

func (s *CopyStep) StateData() model.ResourceState {
	if s.saved == nil {
		return model.ResourceState{}
	}
	return model.ResourceState{
		Spec:   s.inputSpec,
		Output: StructToMap(s.saved),
		Meta:   s.meta,
	}
}

func newCopyStepFromSpec(
	stepType string,
	name string,
	spec model.ResourceMap,
	op api.API,
) (workflow.Step, error) {
	if op == nil {
		return nil, errors.New("operation not initialized")
	}
	// Normalize single-string src to a slice for proper YAML unmarshalling into []string.
	// YAML spec allows `src: ./mvm` as a convenience — marshal/unmarshal would fail
	// because a single string cannot be decoded into a []string field.
	norm := make(model.ResourceMap, len(spec))
	maps.Copy(norm, spec)
	if s := norm.GetString("src"); s != "" {
		norm["src"] = []any{s}
	}
	data, err := yaml.Marshal(norm)
	if err != nil {
		return nil, err
	}
	var input inputs.CPInput
	if err := yaml.Unmarshal(data, &input); err != nil {
		return nil, err
	}
	// Hash the original spec (not normalized) for drift detection.
	specData, _ := yaml.Marshal(spec)
	return &CopyStep{
		stepType:  stepType,
		name:      name,
		deps:      spec.GetStringList("depends_on"),
		removes:   spec.GetStringList("removes"),
		specHash:  crypto.SHA256(specData),
		input:     input,
		inputSpec: norm,
		op:        op,
	}, nil
}

func newCopyStepFromState(
	stepType string,
	name string,
	saved model.ResourceState,
	deps []string,
	op api.API,
) (workflow.Step, error) {
	if op == nil {
		return nil, errors.New("operation not initialized")
	}
	var cs *CPState
	if saved.Output != nil {
		cs = StateFromMap[CPState](saved.Output)
	}
	if cs == nil && saved.Spec != nil {
		cs = StateFromMap[CPState](saved.Spec)
	}
	return &CopyStep{
		stepType: stepType,
		name:     name,
		deps:     deps,
		op:       op,
		saved:    cs,
		meta:     saved.Meta,
	}, nil
}
