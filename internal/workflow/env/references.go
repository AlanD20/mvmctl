package env

import (
	"fmt"
	"slices"
	"strings"

	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

// vmSelectorForValidation supplies a valid placeholder to API input validation.
// The graph checks the original reference and Apply resolves its exact output.
func vmSelectorForValidation(selector string) (string, error) {
	if !strings.HasPrefix(selector, "@") {
		return selector, nil
	}
	name, vmReference := strings.CutPrefix(selector, "@vm:")
	if !vmReference || !validReferenceName(name) {
		return "", errs.New(errs.CodeValidationFailed, fmt.Sprintf("invalid @vm:step reference %q", selector))
	}
	return "reference", nil
}

func validReferenceName(name string) bool {
	return name != "" && !strings.ContainsAny(name, ":@ \t\r\n")
}

// exactReference leaves literal selectors to the owning API.
func exactReference(state *workflow.SharedState, selector string, kinds ...string) (inputs.ExactResourceID, error) {
	step, explicit := strings.CutPrefix(selector, "@")
	if !explicit {
		return "", nil
	}
	kind, _, _ := strings.Cut(step, ":")
	if !slices.Contains(kinds, kind) {
		return "", errs.New(errs.CodeValidationFailed, fmt.Sprintf("reference %q must select %s", selector,
			strings.Join(kinds, " or ")))
	}
	if state == nil {
		return "", errs.New(errs.CodeValidationFailed, "reference has no completed output: "+selector)
	}
	raw, ok := state.Get(step)
	if !ok {
		return "", errs.New(errs.CodeValidationFailed, "reference has no completed output: "+selector)
	}
	actualKind, id := resourceOutputIdentity(raw)
	if actualKind != kind || id == "" {
		return "", errs.New(errs.CodeValidationFailed, "reference has an invalid resource identity: "+selector)
	}
	return inputs.ExactResourceID(id), nil
}

func resourceOutputIdentity(raw any) (kind, id string) {
	switch output := raw.(type) {
	case *FloatingIPState:
		if output != nil {
			return "floating_ip", output.ResourceID
		}
	case *VMState:
		if output != nil {
			return "vm", output.VMID
		}
	case *NetworkState:
		if output != nil {
			return "network", output.NetworkID
		}
	case *VolumeState:
		if output != nil {
			return "volume", output.VolumeID
		}
	case *ImageState:
		if output != nil {
			return "image", output.ImageID
		}
	case *ImageImportState:
		if output != nil {
			return "image_import", output.ImageID
		}
	case *KernelState:
		if output != nil {
			return "kernel", output.KernelID
		}
	case *BinaryState:
		if output != nil {
			return "binary", output.BinaryID
		}
	case *KeyState:
		if output != nil {
			return "key", output.KeyID
		}
	}
	return "", ""
}

func resolveCopyReference(state *workflow.SharedState, path string) (*inputs.CPVMPath, error) {
	if !strings.HasPrefix(path, "@vm:") {
		return nil, nil
	}
	parts := strings.SplitN(path, ":", 3)
	if len(parts) != 3 || parts[2] == "" {
		return nil, fmt.Errorf("copy reference requires @vm:step:/path")
	}
	id, err := exactReference(state, parts[0]+":"+parts[1], "vm")
	if err != nil {
		return nil, err
	}
	return &inputs.CPVMPath{VMID: id, Path: parts[2]}, nil
}

func exactDependencySelections(
	state *workflow.SharedState, selectors []string, kind string,
) ([]inputs.VMDependencySelection, error) {
	var selections []inputs.VMDependencySelection
	for index, selector := range selectors {
		id, err := exactReference(state, selector, kind)
		if err != nil {
			return nil, err
		}
		if id != "" && selections == nil {
			selections = make([]inputs.VMDependencySelection, len(selectors))
			for prior, literal := range selectors[:index] {
				selections[prior].Selector = literal
			}
		}
		if selections != nil {
			if id != "" {
				selections[index].ExactID = id
			} else {
				selections[index].Selector = selector
			}
		}
	}
	return selections, nil
}
