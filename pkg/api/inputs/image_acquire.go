package inputs

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"mvmctl/internal/core/config"
	"mvmctl/internal/core/image"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/disk"
	"mvmctl/internal/lib/firecracker"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/pkg/errs"
)

// CLI_TO_INTERNAL_DETECTOR maps CLI detector names to internal detector codes.
var CLI_TO_INTERNAL_DETECTOR = map[string]string{
	"type":       "type_code",
	"label":      "label",
	"size":       "size",
	"filesystem": "filesystem",
}

// ImagePullInput holds options for pulling a remote image.
type ImagePullInput struct {
	Type              string   `json:"type"                         yaml:"type"`
	Name              *string  `json:"name,omitempty"               yaml:"name,omitempty"`
	Force             bool     `json:"force"                        yaml:"force"`
	SetDefault        bool     `json:"default"                      yaml:"default"`
	Version           string   `json:"version,omitempty"            yaml:"version,omitempty"`
	NoCache           bool     `json:"no_cache"                     yaml:"no_cache"`
	Partition         int      `json:"partition,omitempty"          yaml:"partition,omitempty"`
	SkipOptimization  bool     `json:"skip_optimization"            yaml:"skip_optimization"`
	DisabledDetectors []string `json:"disabled_detectors,omitempty" yaml:"disabled_detectors,omitempty"`
	OutputDir         string   `json:"output_dir,omitempty"`
}

// Validate checks that the image pull input is valid.
func (i *ImagePullInput) Validate() error {
	if i.Type == "" {
		return fmt.Errorf("image type is required")
	}
	if i.Partition < 0 {
		return fmt.Errorf("partition cannot be negative")
	}
	return nil
}

// Resolve resolves the pull input to a ResolvedImageAcquireInput.
// Sets arch, resolves disabled detectors, applies output directory default,
// then validates the resolved result.
func (i *ImagePullInput) Resolve(
	ctx context.Context,
	cfg *config.Service,
	repo image.Repository,
) (*ResolvedImageAcquireInput, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	// Arch always matches the host machine — not user-configurable
	arch := system.RuntimeArch()
	// Resolve disabled detectors from input
	disabled, err := resolveDisabledDetectors(i.DisabledDetectors)
	if err != nil {
		return nil, err
	}
	outputDir := i.OutputDir
	if outputDir == "" {
		outputDir = infra.GetImagesDir()
	}
	result := &ResolvedImageAcquireInput{
		Type:              i.Type,
		Name:              i.Name,
		Force:             i.Force,
		SetDefault:        i.SetDefault,
		Arch:              arch,
		Version:           i.Version,
		NoCache:           i.NoCache,
		Partition:         i.Partition,
		OutputDir:         outputDir,
		SkipOptimization:  i.SkipOptimization,
		DisabledDetectors: disabled,
	}
	if result.Arch == "" {
		return nil, errs.New(errs.CodeImageImportFailed, "arch is required", errs.WithClass(errs.ClassValidation))
	}
	if !firecracker.SupportsArch(result.Arch) {
		return nil, errs.New(errs.CodeImageImportFailed,
			fmt.Sprintf("unsupported arch: %s", result.Arch),
			errs.WithClass(errs.ClassValidation),
		)
	}
	return result, nil
}

// ImageImportInput holds options for importing a local image file.
type ImageImportInput struct {
	ExactSourceVMID   ExactResourceID `json:"-" yaml:"-"`
	Name              string          `json:"name"                          yaml:"name"`
	Source            string          `json:"source"                        yaml:"source"`
	Force             bool            `json:"force"                         yaml:"force"`
	Format            string          `json:"format,omitempty"              yaml:"format,omitempty"`
	SetDefault        bool            `json:"set_default"                   yaml:"set_default"`
	Version           string          `json:"version,omitempty"             yaml:"version,omitempty"`
	Partition         int             `json:"partition,omitempty"           yaml:"partition,omitempty"`
	SkipOptimization  bool            `json:"skip_optimization"             yaml:"skip_optimization"`
	DisabledDetectors []string        `json:"disabled_detectors,omitempty"  yaml:"disabled_detectors,omitempty"`
	ResumeID          string          `json:"resume_id,omitempty"           yaml:"resume_id,omitempty"`
}

// Validate checks that the image import input is valid.
func (i *ImageImportInput) Validate() error {
	if i.Name == "" {
		return fmt.Errorf("image name is required")
	}
	if err := i.ExactSourceVMID.validate(i.Source != ""); err != nil {
		return err
	}
	if i.Source == "" && i.ExactSourceVMID == "" {
		return fmt.Errorf("source is required")
	}
	if i.Partition < 0 {
		return fmt.Errorf("partition cannot be negative")
	}
	if i.ResumeID != "" {
		if _, err := hex.DecodeString(i.ResumeID); err != nil || len(i.ResumeID) != 64 ||
			i.ResumeID != strings.ToLower(i.ResumeID) {
			return errs.New(errs.CodeValidationFailed, "resume requires a full lowercase image ID")
		}
		if i.Force {
			return errs.New(errs.CodeValidationFailed, "resume cannot replace a registered image with force")
		}
	}
	return nil
}

// Resolve resolves the import input to a ResolvedImageAcquireInput.
// Sets arch, resolves format (config → auto-detect), resolves disabled
// detectors, then validates the resolved result.
func (i *ImageImportInput) Resolve(
	ctx context.Context,
	cfg *config.Service,
	repo image.Repository,
	vmRepo vm.Repository,
) (*ResolvedImageAcquireInput, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if i.ResumeID != "" {
		registered, err := repo.Get(ctx, i.ResumeID)
		if err != nil {
			return nil, err
		}
		if registered != nil {
			return nil, errs.New(
				errs.CodeValidationFailed,
				"image is already registered; inspect it instead of resuming",
			)
		}
	}

	// --- 1. Try VM resolution first — VM name supersedes local path ---
	source := i.Source
	var resolvedVM *model.VMItem
	if vmRepo != nil {
		vmItem, vmErr := resolveVMTarget(ctx, vmRepo, source, i.ExactSourceVMID)
		if vmErr == nil {
			resolvedVM = vmItem
		} else if i.ExactSourceVMID != "" {
			return nil, vmErr
		}
	}
	if i.ExactSourceVMID != "" && resolvedVM == nil {
		return nil, errs.NotFound(errs.CodeVMNotFound, string(i.ExactSourceVMID))
	}
	if resolvedVM != nil {
		if i.ResumeID != "" {
			return nil, errs.New(errs.CodeValidationFailed, "resume is supported only for retained local image imports")
		}
		source = resolvedVM.ID // Provenance only; root export selects the protected bytes.
		i.Format = "raw"
		i.SkipOptimization = true
		slog.Debug("Importing from VM", "vm", resolvedVM.Name)
	}

	// --- 2. If NOT a VM, validate source file exists ---
	if resolvedVM == nil {
		if _, err := os.Stat(source); os.IsNotExist(err) {
			return nil, errs.New(errs.CodeImageImportFailed,
				fmt.Sprintf("source not found: %s", source))
		}
	}

	// Arch always matches the host machine — not user-configurable
	arch := system.RuntimeArch()
	// Resolve disabled detectors
	disabled, err := resolveDisabledDetectors(i.DisabledDetectors)
	if err != nil {
		return nil, err
	}
	// Resolve format from config, fall back to auto-detection
	format := i.Format
	if format == "" {
		format, _ = cfg.GetString(ctx, "defaults.image", "import_format")
	}
	if format == "auto" {
		format = ""
	}
	// Extension-based auto-detect
	if format == "" {
		fname := strings.ToLower(filepath.Base(source))
		for _, ext := range infra.ImageImportExtensionOrder {
			if strings.HasSuffix(fname, ext) {
				if fmtVal, ok := infra.ImageImportFormatMap[ext]; ok {
					format = fmtVal
					break
				}
			}
		}
	}
	// Magic-byte fallback detection
	detected := ""
	if resolvedVM == nil {
		detected = disk.DetectImageFormat(source)
	}
	if detected != "" && format == "" {
		format = detected
	}
	result := &ResolvedImageAcquireInput{
		Type:              i.Name,
		Name:              &i.Name,
		Version:           i.Version,
		Arch:              arch,
		Source:            &source,
		Format:            format,
		OutputDir:         infra.GetImagesDir(),
		DisabledDetectors: disabled,
		Force:             i.Force,
		Partition:         i.Partition,
		SetDefault:        i.SetDefault,
		SkipOptimization:  i.SkipOptimization,
		FormatDetected:    detected,
		IsImported:        true,
		SourceVM:          resolvedVM,
	}
	if result.Arch == "" {
		return nil, errs.New(errs.CodeImageImportFailed, "arch is required", errs.WithClass(errs.ClassValidation))
	}
	if !firecracker.SupportsArch(result.Arch) {
		return nil, errs.New(errs.CodeImageImportFailed,
			fmt.Sprintf("unsupported arch: %s", result.Arch),
			errs.WithClass(errs.ClassValidation),
		)
	}
	return result, nil
}

// ResolvedImageAcquireInput specifies resolved image acquire input.
type ResolvedImageAcquireInput struct {
	Type              string
	Arch              string
	OutputDir         string
	Name              *string
	Source            *string
	Version           string // resolved version; "" means latest
	NoCache           bool
	Force             bool
	Format            string // resolved format; "" if unknown
	FormatDetected    string // auto-detected format ("" if none, for warning display)
	SetDefault        bool
	Partition         int // 0 = auto-detect
	SkipOptimization  bool
	IsImported        bool
	DisabledDetectors []string
	SourceVM          *model.VMItem
}

// resolveDisabledDetectors resolves disabled detector names to internal codes.
func resolveDisabledDetectors(detectors []string) ([]string, error) {
	var disabled []string
	for _, name := range detectors {
		if name == "all" {
			var all []string
			for _, v := range CLI_TO_INTERNAL_DETECTOR {
				all = append(all, v)
			}
			return all, nil
		}
		if internalName, ok := CLI_TO_INTERNAL_DETECTOR[name]; ok {
			disabled = append(disabled, internalName)
		} else {
			return nil, errs.New(
				errs.CodeImageImportFailed,
				"Unknown detector: "+name+". Valid: type,label,size,filesystem,all",
				errs.WithClass(errs.ClassValidation),
			)
		}
	}
	return disabled, nil
}
