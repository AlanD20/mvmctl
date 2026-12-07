package env

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
)

// ImageImportState is the persisted state for an image import step.
type ImageImportState ImageState

// ImageImportStep implements workflow.Step for importing local images.
// Destroy is a no-op because images persist in the database.
type ImageImportStep struct {
	stepType  string
	name      string
	deps      []string
	removes   []string
	specHash  string
	input     inputs.ImageImportInput
	inputSpec model.ResourceMap
	op        api.ImageAPI
	saved     *ImageImportState
	meta      model.ResourceMeta
}

func (s *ImageImportStep) Type() string { return s.stepType }

func (s *ImageImportStep) Name() string { return FormatStepName(s.stepType, s.name) }

func (s *ImageImportStep) Dependencies() []string { return s.deps }

func (s *ImageImportStep) SpecHash() string  { return s.specHash }
func (s *ImageImportStep) Removes() []string { return s.removes }

func (s *ImageImportStep) Apply(
	ctx context.Context,
	state *workflow.SharedState,
	saved model.ResourceState,
	write workflow.StateWriter,
	onProgress event.OnProgressCallback,
) error {
	if s.op == nil {
		return fmt.Errorf("%s: operation not initialized (nil op)", s.Name())
	}

	if saved.Output != nil {
		prior := StateFromMap[ImageImportState](saved.Output)
		if prior == nil || prior.ImageID == "" {
			return fmt.Errorf("%s: saved image identity is invalid", s.Name())
		}
		if saved.Meta.SpecHash != s.specHash {
			return fmt.Errorf("%s: declaration changed; destroy saved state before changing the declaration", s.Name())
		}
		item, err := s.op.ImageGet(ctx, inputs.ImageInput{ExactID: inputs.ExactResourceID(prior.ImageID)})
		if err != nil {
			return err
		}
		if item == nil || item.ID != prior.ImageID {
			return fmt.Errorf("%s: saved image is missing", s.Name())
		}
		s.saved = prior
		s.meta = saved.Meta
		if err := write(ctx, s.StateData()); err != nil {
			return err
		}
		if err := finishImageDefault(ctx, s.op, write, s.StateData(), (*ImageState)(s.saved), item); err != nil {
			return err
		}
		state.Set(s.Name(), s.saved)
		return nil
	}
	onProgress(event.Progress{Phase: s.Name(), Status: "running", Message: "importing image"})
	// Wrap onProgress to inject step name into API-level progress events.
	stepProgress := func(e event.Progress) { e.Phase = s.Name(); onProgress(e) }
	input := s.input
	input.SetDefault = false
	var err error
	if strings.HasPrefix(input.Source, "@vm:") {
		input.ExactSourceVMID, err = exactReference(state, input.Source, "vm")
		if err != nil {
			return err
		}
		input.Source = ""
	}
	result, err := s.op.ImageImportWithResult(ctx, input, stepProgress)
	if result == nil || result.Image == nil || result.Image.ID == "" {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: image import returned no result", s.Name())
	}

	s.saved = &ImageImportState{
		ImageID:        result.Image.ID,
		DefaultPending: s.input.SetDefault || result.DefaultPending,
	}
	s.meta = model.ResourceMeta{
		WasCreated: result.Created,
		SpecHash:   s.specHash,
	}
	// Keep ownership available even when acquisition returns an incomplete effect.
	if writeErr := write(context.WithoutCancel(ctx), s.StateData()); writeErr != nil {
		return errors.Join(err, fmt.Errorf("persist step state: %w", writeErr))
	}
	if err != nil {
		return err
	}
	if err := finishImageDefault(ctx, s.op, write, s.StateData(), (*ImageState)(s.saved), result.Image); err != nil {
		return err
	}
	state.Set(s.Name(), s.saved)
	return nil
}

func (s *ImageImportStep) Destroy(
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
			s.saved = StateFromMap[ImageImportState](saved.Output)
		}
		if s.saved == nil && saved.Spec != nil {
			s.saved = StateFromMap[ImageImportState](saved.Spec)
		}
		s.meta = saved.Meta
	}

	// Images persist in the database — no teardown needed.

	if err := write(ctx, s.StateData()); err != nil {
		return fmt.Errorf("persist step state after destroy: %w", err)
	}
	return nil
}

func (s *ImageImportStep) StateData() model.ResourceState {
	if s.saved == nil {
		return model.ResourceState{}
	}
	return model.ResourceState{
		Spec:   s.inputSpec,
		Output: StructToMap(s.saved),
		Meta:   s.meta,
	}
}

// NewImageImportStep creates an ImageImportStep with the given API interface for testing.
// Only for use in tests.
func NewImageImportStep(op api.ImageAPI, name string, input inputs.ImageImportInput) *ImageImportStep {
	return &ImageImportStep{
		op:       op,
		name:     name,
		stepType: "image_import",
		input:    input,
		specHash: crypto.SHA256([]byte(name)),
	}
}

func newImageImportStepFromSpec(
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

	var input inputs.ImageImportInput
	if err := yaml.Unmarshal(data, &input); err != nil {
		return nil, err
	}
	// Resource name: spec "name" overrides step name.
	if input.Name == "" {
		input.Name = name
	}
	return &ImageImportStep{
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

func newImageImportStepFromState(
	stepType string,
	name string,
	saved model.ResourceState,
	deps []string,
	op api.API,
) (workflow.Step, error) {
	if op == nil {
		return nil, errors.New("operation not initialized")
	}

	var is *ImageImportState
	if saved.Output != nil {
		is = StateFromMap[ImageImportState](saved.Output)
	}
	if is == nil && saved.Spec != nil {
		is = StateFromMap[ImageImportState](saved.Spec)
	}
	return &ImageImportStep{
		stepType: stepType,
		name:     name,
		deps:     deps,
		op:       op,
		saved:    is,
		meta:     saved.Meta,
	}, nil
}
