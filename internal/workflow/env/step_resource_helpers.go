package env

import (
	"context"

	"gopkg.in/yaml.v3"

	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/errs"
)

// resourceStepRecord keeps declarations and their acquired identities together.
type resourceStepRecord struct {
	stepType string
	name     string
	deps     []string
	removes  []string
	specHash string
	record   model.ResourceState
}

func (s *resourceStepRecord) Type() string                   { return s.stepType }
func (s *resourceStepRecord) Name() string                   { return FormatStepName(s.stepType, s.name) }
func (s *resourceStepRecord) Dependencies() []string         { return append([]string(nil), s.deps...) }
func (s *resourceStepRecord) Removes() []string              { return append([]string(nil), s.removes...) }
func (s *resourceStepRecord) SpecHash() string               { return s.specHash }
func (s *resourceStepRecord) StateData() model.ResourceState { return s.record }

func newResourceStepRecord(stepType, name string, spec model.ResourceMap) (resourceStepRecord, []byte, error) {
	data, err := yaml.Marshal(spec)
	if err != nil {
		return resourceStepRecord{}, nil, err
	}
	hash := crypto.SHA256(data)
	return resourceStepRecord{stepType: stepType, name: name, deps: spec.GetStringList("depends_on"),
		removes: spec.GetStringList("removes"), specHash: hash,
		record: model.ResourceState{Spec: spec, Meta: model.ResourceMeta{SpecHash: hash}}}, data, nil
}

func (s *resourceStepRecord) restore(saved model.ResourceState) error {
	if saved.Output == nil {
		if saved.Meta.WasCreated {
			return resourceIdentityMismatch(s.Name())
		}
		return nil
	}
	if saved.Meta.SpecHash == "" || saved.Meta.SpecHash != s.specHash {
		return errs.New(
			errs.CodeValidationFailed,
			s.Name()+": declaration changed; restore the saved declaration or destroy the step before reapplying",
		)
	}
	s.record = saved
	return nil
}

func (s *resourceStepRecord) persist(ctx context.Context, write workflow.StateWriter) error {
	if err := write(ctx, s.record); err != nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			s.Name()+": failed to persist resource identity; preserve the state and retry",
			err,
		)
	}
	return nil
}

func resourceStepReference(state *workflow.SharedState, value, expectedType string) (string, error) {
	id, err := exactReference(state, value, expectedType)
	if err != nil {
		return "", err
	}
	if id != "" {
		return string(id), nil
	}
	return value, nil
}

func resourceIdentityMismatch(name string) error {
	return errs.New(
		errs.CodeValidationFailed,
		name+": saved resource identity is missing or replaced; refusing to adopt a replacement",
	)
}
