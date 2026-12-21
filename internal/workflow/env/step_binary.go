package env

import (
	"context"
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

// BinaryState is the persisted state for a binary step.
type BinaryState struct {
	BinaryID string `yaml:"binary_id"`
}

// BinaryStep implements workflow.Step for pulling binaries (firecracker, jailer).
// Destroy is a no-op because binaries persist in the database.
type BinaryStep struct {
	stepType  string
	name      string
	deps      []string
	removes   []string
	specHash  string
	input     inputs.BinaryPullInput
	inputSpec model.ResourceMap
	op        api.BinaryAPI
	saved     *BinaryState
	meta      model.ResourceMeta
}

func (s *BinaryStep) Type() string { return s.stepType }

func (s *BinaryStep) Name() string { return FormatStepName(s.stepType, s.name) }

func (s *BinaryStep) Dependencies() []string { return s.deps }

func (s *BinaryStep) SpecHash() string  { return s.specHash }
func (s *BinaryStep) Removes() []string { return s.removes }

func (s *BinaryStep) Apply(
	ctx context.Context,
	state *workflow.SharedState,
	saved model.ResourceState,
	write workflow.StateWriter,
	onProgress event.OnProgressCallback,
) error {
	if s.op == nil {
		return fmt.Errorf("%s: operation not initialized (nil op)", s.Name())
	}

	// Recover WasCreated from saved meta.
	if saved.Output != nil {
		prior := StateFromMap[BinaryState](saved.Output)
		if prior == nil || prior.BinaryID == "" {
			return fmt.Errorf("%s: saved binary identity is invalid", s.Name())
		}
		if saved.Meta.SpecHash != s.specHash {
			return fmt.Errorf("%s: declaration changed; destroy saved state before changing the declaration", s.Name())
		}
		items, err := s.op.BinaryGet(ctx, inputs.BinaryInput{ExactID: inputs.ExactResourceID(prior.BinaryID)})
		if err != nil {
			return err
		}
		found := false
		for _, item := range items {
			if item != nil && item.ID == prior.BinaryID {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("%s: saved binary is missing", s.Name())
		}
		s.saved = prior
		s.meta = saved.Meta
		state.Set(s.Name(), prior)
		return write(ctx, s.StateData())
	}
	wasCreated := saved.Meta.WasCreated

	onProgress(event.Progress{Phase: s.Name(), Status: "running", Message: "checking if exists"})
	existingBinaries, getErr := s.op.BinaryGet(ctx, inputs.BinaryInput{Identifiers: []string{s.input.Type}})
	if getErr != nil && !errs.IsNotFound(getErr) {
		return errs.WrapMsg(
			errs.CodeDatabaseError,
			fmt.Sprintf("check binary %q: %v", s.input.Type, getErr),
			getErr,
		)
	}
	// Filter by version — the API returns all binaries matching the type.
	var existing *model.BinaryItem
	if getErr == nil {
		for _, b := range existingBinaries {
			if b != nil && b.Version == s.input.Version {
				existing = b
				break
			}
		}
	}
	if existing != nil {
		onProgress(event.Progress{Phase: s.Name(), Status: "running", Message: "already exists, skipping"})
		s.saved = &BinaryState{
			BinaryID: existing.ID,
		}
		s.meta = model.ResourceMeta{
			WasCreated: wasCreated,
			SpecHash:   s.specHash,
		}
		state.Set(s.Name(), s.saved)
		if err := write(ctx, s.StateData()); err != nil {
			return fmt.Errorf("persist step state after skip: %w", err)
		}
		return nil
	}

	onProgress(event.Progress{Phase: s.Name(), Status: "running", Message: "pulling binary"})
	// Wrap onProgress to inject step name into API-level progress events.
	stepProgress := func(e event.Progress) { e.Phase = s.Name(); onProgress(e) }
	binaries, err := s.op.BinaryPull(ctx, s.input, stepProgress)
	if err != nil {
		return err
	}
	if len(binaries) == 0 || binaries[0] == nil || binaries[0].ID == "" {
		return errs.New(errs.CodeInternal, fmt.Sprintf("binary pull returned no items for %q", s.input.Type))
	}

	s.saved = &BinaryState{
		BinaryID: binaries[0].ID,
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

func (s *BinaryStep) Destroy(
	ctx context.Context,
	saved model.ResourceState,
	write workflow.StateWriter,
	onProgress event.OnProgressCallback,
) error {
	if s.op == nil {
		return fmt.Errorf("%s: operation not initialized (nil op)", s.Name())
	}
	if s.saved == nil {
		if saved.Output != nil {
			s.saved = StateFromMap[BinaryState](saved.Output)
		}
		if s.saved == nil && saved.Spec != nil {
			s.saved = StateFromMap[BinaryState](saved.Spec)
		}
		s.meta = saved.Meta
	}
	// Binaries persist in the database — no teardown needed.
	if err := write(ctx, s.StateData()); err != nil {
		return fmt.Errorf("persist step state after destroy: %w", err)
	}
	return nil
}

func (s *BinaryStep) StateData() model.ResourceState {
	if s.saved == nil {
		return model.ResourceState{}
	}
	return model.ResourceState{
		Spec:   s.inputSpec,
		Output: StructToMap(s.saved),
		Meta:   s.meta,
	}
}

// NewBinaryStep creates a BinaryStep with the given API interface for testing.
// Only for use in tests.
func NewBinaryStep(op api.BinaryAPI, name string, input inputs.BinaryPullInput) *BinaryStep {
	return &BinaryStep{
		op:       op,
		name:     name,
		stepType: "binary",
		input:    input,
		specHash: crypto.SHA256([]byte(name)),
	}
}

func newBinaryStepFromSpec(
	stepType string,
	name string,
	spec model.ResourceMap,
	op api.API,
) (workflow.Step, error) {
	if op == nil {
		return nil, errors.New("operation not initialized")
	}

	data, err := yaml.Marshal(spec)
	if err != nil {
		return nil, err
	}

	var input inputs.BinaryPullInput
	if err := yaml.Unmarshal(data, &input); err != nil {
		return nil, err
	}

	return &BinaryStep{
		stepType:  stepType,
		name:      name,
		deps:      spec.GetStringList("depends_on"),
		removes:   spec.GetStringList("removes"),
		specHash:  crypto.SHA256(data),
		input:     input,
		inputSpec: spec,
		op:        op,
	}, nil
}

func newBinaryStepFromState(
	stepType string,
	name string,
	saved model.ResourceState,
	deps []string,
	op api.API,
) (workflow.Step, error) {
	if op == nil {
		return nil, errors.New("operation not initialized")
	}

	var bs *BinaryState
	if saved.Output != nil {
		bs = StateFromMap[BinaryState](saved.Output)
	}
	if bs == nil && saved.Spec != nil {
		bs = StateFromMap[BinaryState](saved.Spec)
	}
	return &BinaryStep{
		stepType: stepType,
		name:     name,
		deps:     deps,
		input: inputs.BinaryPullInput{
			Type: name,
		},
		op:    op,
		saved: bs,
		meta:  saved.Meta,
	}, nil
}
