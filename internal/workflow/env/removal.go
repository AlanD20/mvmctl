package env

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

// validateExplicitRemovalDependencies runs after successful apply. A completed
// VM capture has independent backing, so its source is only an apply and teardown
// ordering dependency. Saved records outside this apply keep their existing fences.
func validateExplicitRemovalDependencies(
	resources []model.AppliedResource, applied []workflow.Step, targets map[string]bool,
) error {
	captureSources := make(map[string]string)
	for _, step := range applied {
		if capture, ok := step.(*ImageImportStep); ok && strings.HasPrefix(capture.input.Source, "@vm:") {
			captureSources[step.Name()] = strings.TrimPrefix(capture.input.Source, "@")
		}
	}
	for _, res := range resources {
		if targets[res.Name] {
			continue
		}
		switch res.Type {
		case "exec", "ssh", "copy", "ready":
			continue
		}
		// A declared endpoint can be reachable through another scheduling step.
		// Its retained resource still directly uses the endpoint.
		references, err := declaredStepReferences(res.Type, res.Name, res.State.Spec)
		if err != nil {
			return err
		}
		for _, dep := range slices.Concat(res.Dependencies, references) {
			if targets[dep] && dep != captureSources[res.Name] {
				return fmt.Errorf("cannot remove %s while dependent %s remains", dep, res.Name)
			}
		}
	}
	return nil
}

// removalDependencies projects the saved DAG onto the selected resources.
// Retained steps still order cleanup when they connect two selected resources.
func removalDependencies(resources []model.AppliedResource, targets map[string]bool) map[string][]string {
	saved := make(map[string][]string, len(resources))
	for _, resource := range resources {
		saved[resource.Name] = resource.Dependencies
	}
	selected := make(map[string][]string, len(targets))
	for _, resource := range resources {
		if !targets[resource.Name] {
			continue
		}
		seen := make(map[string]bool)
		pending := slices.Clone(resource.Dependencies)
		for i := 0; i < len(pending); i++ {
			name := pending[i]
			deps, exists := saved[name]
			if !exists || seen[name] {
				continue
			}
			seen[name] = true
			if targets[name] {
				selected[resource.Name] = append(selected[resource.Name], name)
				continue
			}
			pending = append(pending, deps...)
		}
	}
	return selected
}

// assetRemovalStep implements explicit removes for assets normally retained by Destroy.
type assetRemovalStep struct {
	workflow.Step
	op api.API
}

func (s *assetRemovalStep) Destroy(
	ctx context.Context,
	saved model.ResourceState,
	write workflow.StateWriter,
	progress event.OnProgressCallback,
) error {
	if !saved.Meta.WasCreated {
		return write(ctx, saved)
	}
	if s.Type() != "image" && s.Type() != "image_import" {
		return fmt.Errorf("%s does not support explicit removal", s.Name())
	}
	id := saved.Output.GetString("image_id")
	if id == "" {
		return fmt.Errorf("%s: saved image identity is missing", s.Name())
	}
	selection := inputs.ImageInput{ExactID: inputs.ExactResourceID(id), IncludeDeleted: true}
	result := s.op.ImageRemove(ctx, selection, true)
	if result == nil || len(result.Items) != 1 {
		return errs.New(errs.CodeInternal, "exact image removal returned no result")
	}
	receipt := result.Items[0]
	if err := receipt.ToError(); err != nil {
		if err.Code == errs.CodeImageNotFound {
			return write(ctx, saved)
		}
		return err
	}
	if !receipt.IsOK() {
		return errs.New(errs.CodeInternal, "exact image removal returned no completion status")
	}
	// A referenced image can be soft-deleted; keep reconciliation state until
	// the exact catalog record has been retired.
	_, err := s.op.ImageGet(ctx, selection)
	if err == nil {
		return errs.New(errs.CodeImageError, "exact image removal did not confirm absence")
	}
	if !errs.IsNotFound(err) {
		return err
	}
	return write(ctx, saved)
}
