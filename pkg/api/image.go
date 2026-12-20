// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mvmctl/internal/assets"
	"mvmctl/internal/core/image"
	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/infra/timinglog"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/download"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/provisioner"
	"mvmctl/internal/lib/system"
	jailersvc "mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ImageAPI defines the public interface for image operations.
type ImageAPI interface {
	ImagePullWithResult(
		context.Context,
		inputs.ImagePullInput,
		event.OnProgressCallback,
	) (*results.ImagePullResult, error)
	ImagePrune(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	ImagePull(
		ctx context.Context,
		input inputs.ImagePullInput,
		onProgress event.OnProgressCallback,
	) (*model.ImageItem, error)
	ImageImport(
		ctx context.Context,
		input inputs.ImageImportInput,
		onProgress event.OnProgressCallback,
	) (*model.ImageItem, error)
	ImageImportWithResult(
		context.Context,
		inputs.ImageImportInput,
		event.OnProgressCallback,
	) (*results.ImageImportResult, error)
	ImageWarm(
		ctx context.Context,
		input inputs.ImageInput,
		all bool,
		onProgress event.OnProgressCallback,
	) ([]string, error)
	ImageRemove(ctx context.Context, input inputs.ImageInput, force bool) *errs.BatchResult
	ImageListAll(
		ctx context.Context,
		remote bool,
		typeFilter string,
		noCache bool,
		onProgress event.OnProgressCallback,
	) ([]*model.ImageItem, []model.VersionInfo, error)
	ImageGet(ctx context.Context, input inputs.ImageInput) (*model.ImageItem, error)
	ImageInspect(ctx context.Context, input inputs.ImageInput) (*results.ImageInspect, error)
	ImageSetDefault(ctx context.Context, input inputs.ImageInput) error
}

// ImagePrune prunes unused images.
func (op *Operation) ImagePrune(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	return op.imagePrune(ctx, dryRun, includeAll, nil)
}

func (op *Operation) imagePrune(
	ctx context.Context, dryRun, includeAll bool, plannedSnapshots cacheSnapshotRetirements,
) ([]string, error) {
	allImages, err := op.Repos.Image.ListAll(ctx)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "list images", err)
	}
	defaultItem, err := op.Repos.Image.GetDefault(ctx)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "look up default image", err)
	}
	var defaultID string
	if defaultItem != nil {
		defaultID = defaultItem.ID
	}
	vms, snapshotRefs, err := op.imageReferences(ctx, allImages, plannedSnapshots)
	if err != nil {
		return nil, err
	}
	var removed []string
	var outcomes mutationOutcomes
	for _, img := range allImages {
		if snapshotRefs[img.ID] > 0 || (!includeAll && (img.ID == defaultID || len(vms[img.ID]) > 0)) {
			continue
		}
		if dryRun {
			if len(vms[img.ID]) == 0 {
				removed = append(removed, img.ID)
			}
			continue
		}
		selected := *img
		selected.VMs = vms[img.ID]
		hardRemoved, filesRetired, err := op.Repos.Image.RetireForPrune(ctx, &selected, includeAll, op.retireImageFiles)
		if err != nil {
			effect := results.MutationUnknown
			if filesRetired {
				effect = results.MutationAcknowledged
			}
			return removed, outcomes.failure(img.ID, effect, err)
		}
		if filesRetired {
			op.auditImageRemoval(img.ID)
			outcomes.record(img.ID, results.MutationAcknowledged, nil)
		}
		if hardRemoved {
			removed = append(removed, img.ID)
		}
	}
	return removed, nil
}

// ImagePull downloads an image with full orchestration.
func (op *Operation) ImagePull(
	ctx context.Context,
	input inputs.ImagePullInput,
	onProgress event.OnProgressCallback,
) (*model.ImageItem, error) {
	result, err := op.ImagePullWithResult(ctx, input, onProgress)
	if result == nil {
		return nil, err
	}
	return result.Image, err
}

// ImagePullWithResult distinguishes newly persisted images from cached reuse.
func (op *Operation) ImagePullWithResult(
	ctx context.Context,
	input inputs.ImagePullInput,
	onProgress event.OnProgressCallback,
) (*results.ImagePullResult, error) {
	// Resolve pull input (arch, output dir, validation)
	resolved, err := input.Resolve(ctx, op.Services.Config, op.Repos.Image)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImagePullFailed, fmt.Sprintf("Failed to resolve pull input: %v", err), err)
	}
	// Resolve cache TTL from settings
	cacheTTL := 0
	if !resolved.NoCache {
		cacheTTL, _ = op.Services.Config.GetInt(ctx, "defaults.image", "remote_list_cache_ttl")
	}
	// Load image types config from embedded assets
	rawYAML, err := assets.ReadFile("images.yaml")
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImagePullFailed, fmt.Sprintf("Failed to load images.yaml: %v", err), err)
	}
	imageTypesConfig, err := image.LoadImageTypesConfig(rawYAML)
	if err != nil {
		return nil, errs.WrapMsg(
			errs.CodeImagePullFailed,
			fmt.Sprintf("Failed to parse image types config: %v", err),
			err,
		)
	}
	// Determine CI version and ubuntu version:
	// For firecracker-s3 types, the user-specified version IS the CI version.
	// The ubuntu version is auto-discovered from the S3 listing.
	resolvedCIVersion := ""
	ciVersionFromInput := false
	if resolved.Version != "" {
		for _, cfg := range imageTypesConfig {
			if cfg.Type == resolved.Type && cfg.Resolver == "firecracker-s3" {
				v := resolved.Version
				if !strings.HasPrefix(v, "v") && !strings.HasPrefix(v, "V") {
					v = "v" + v
				}
				resolvedCIVersion = v
				ciVersionFromInput = true
				resolved.Version = "" // Auto-discover ubuntu version from S3 listing
				slog.Debug("Using firecracker-s3 version as CI version", "ci_version", v, "type", resolved.Type)
				break
			}
		}
	}
	if !ciVersionFromInput {
		resolvedCIVersion, err = op.resolveCIVersion(ctx)
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeImagePullFailed, err.Error(), err)
		}
	}
	// Resolve version spec (latest, partial, or exact) to concrete version
	resolvedVersion, err := op.Services.Image.ResolveVersion(
		ctx,
		resolved.Type,
		resolved.Version,
		resolved.Arch,
		resolvedCIVersion,
		imageTypesConfig,
	)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImagePullFailed, fmt.Sprintf("Failed to resolve image version: %v", err), err)
	}
	specs, err := image.GetSpecsFor(
		ctx,
		[]string{resolved.Type},
		resolvedVersion,
		resolved.Arch,
		cacheTTL,
		resolvedCIVersion,
		imageTypesConfig,
	)
	if err != nil {
		return nil, errs.WrapMsg(
			errs.CodeImagePullFailed,
			fmt.Sprintf("Failed to resolve spec for %s: %v", resolved.Type, err),
			err,
		)
	}
	if len(specs) == 0 {
		return nil, errs.New(
			errs.CodeImagePullFailed,
			fmt.Sprintf("No matching image spec for type=%q version=%q", resolved.Type, resolved.Version),
		)
	}
	spec := specs[0]
	tl := timinglog.Start("image_pull", "image_type", spec.Type, "image_version", spec.Version)
	defer tl.Complete()

	tl.Stage("resolve")

	// Early return check — look up by exact type + version, not just type.
	existing, _ := op.Repos.Image.GetByVersionAndType(ctx, spec.Version, spec.Type)
	if !input.Force && existing != nil {
		if existing.Path != "" {
			if _, err := os.Stat(existing.Path); err == nil {
				slog.Info("Image already exists", "path", existing.Path)
				if input.SetDefault {
					if err := op.Repos.Image.SetDefault(ctx, existing.ID); err != nil {
						return &results.ImagePullResult{Image: existing, DefaultPending: true},
							errs.WrapMsg(errs.CodeImagePullFailed, "failed to set default image", err)
					}
					existing.IsDefault = true
				}
				return &results.ImagePullResult{Image: existing, Created: false}, nil
			}
		}
	}

	timestamp := time.Now().Format(time.RFC3339)
	// Concurrent pulls must never publish to the same second-derived identity or filename.
	imageID := crypto.ImageID(fmt.Sprintf("%s:%s", spec.Type, spec.Version), spec.Source, timestamp+":"+crypto.UUIDV4())
	workDir, err := os.MkdirTemp(infra.GetTempDir(), "mvm-pull-*")
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImagePullFailed, fmt.Sprintf("Failed to create temp dir: %v", err), err)
	}
	defer os.RemoveAll(workDir)
	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "download", Status: "running", Message: "Downloading image...",
		})
	}
	progressBridge := event.FormatProgress(onProgress)
	downloadPath, err := op.Services.Image.DownloadImage(
		ctx,
		spec,
		imageID,
		workDir,
		input.Force,
		resolvedCIVersion,
		progressBridge,
	)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImagePullFailed, fmt.Sprintf("Download failed: %v", err), err)
	}
	tl.Stage("download")

	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "extract", Status: "running", Message: "Extracting image...",
		})
	}
	extractedPath, err := op.Services.Image.ExtractImage(
		ctx,
		downloadPath,
		imageID,
		workDir,
		spec.Format,
		input.Partition,
		input.DisabledDetectors,
		op.ProvisionerType,
	)
	if err != nil {
		// Catch RootPartitionDetectionError and TieDetectedError
		if isPartitionDetectionError(err) {
			return nil, errs.WrapMsg(errs.CodeImageAcquireFailed, err.Error(), err)
		}
		return nil, errs.WrapMsg(errs.CodeImageCorrupt, fmt.Sprintf("Extraction failed: %v", err), err)
	}
	tl.Stage("extract")

	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "optimize", Status: "running", Message: "Debloating and shrinking filesystem...",
		})
	}
	imageItem, _, err := op.Services.Image.OptimizeImage(
		ctx,
		extractedPath,
		imageID,
		spec,
		timestamp,
		input.SkipOptimization,
		op.ProvisionerType,
		nil,
	)
	if err != nil {
		if isPartitionDetectionError(err) {
			return nil, errs.WrapMsg(errs.CodeImageAcquireFailed, err.Error(), err)
		}
		return nil, errs.WrapMsg(errs.CodeImageCorrupt, fmt.Sprintf("Optimization failed: %v", err), err)
	}
	tl.Stage("optimize")

	imageItem.IsImported = false

	// Move compressed result to images dir
	if imageItem.Path != "" {
		src := imageItem.Path
		dst := filepath.Join(resolved.OutputDir, filepath.Base(src))
		os.MkdirAll(resolved.OutputDir, 0755)
		if dst != src {
			os.Remove(dst)
			if err := os.Rename(src, dst); err != nil {
				srcFile, openErr := os.Open(src)
				if openErr == nil {
					dstFile, createErr := os.Create(dst)
					if createErr == nil {
						_, copyErr := io.Copy(dstFile, srcFile)
						dstFile.Close()
						srcFile.Close()
						if copyErr == nil {
							os.Remove(src)
						}
					} else {
						srcFile.Close()
					}
				}
			}
			imageItem.Path = dst
		}
	}
	os.Remove(downloadPath)
	created, err := op.Repos.Image.SavePulled(ctx, imageItem)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImagePullFailed, "failed to save image", err)
	}
	if input.SetDefault || (existing != nil && existing.IsDefault) {
		if err := op.Repos.Image.SetDefault(ctx, imageItem.ID); err != nil {
			return &results.ImagePullResult{Image: imageItem, Created: created, DefaultPending: true},
				errs.WrapMsg(errs.CodeImagePullFailed, "failed to set default image", err)
		}
		imageItem.IsDefault = true
	}
	// Clean up old entry of the same version (existing is already looked up by version+type).
	if existing != nil && existing.ID != imageItem.ID {
		err := op.Services.Image.RemoveImageFiles(ctx, existing)
		if err == nil {
			err = op.Repos.Image.SoftDelete(ctx, existing.ID)
		}
		if err != nil {
			slog.Warn("Could not retire replaced image", "id", existing.ID, "error", err)
		}
	}
	tl.Stage("finalize")

	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "complete", Status: "complete", Message: "Image pull complete.",
		})
	}
	return &results.ImagePullResult{Image: imageItem, Created: created}, nil
}

// ImageImport imports a local image file while preserving the existing API shape.
func (op *Operation) ImageImport(
	ctx context.Context,
	input inputs.ImageImportInput,
	onProgress event.OnProgressCallback,
) (*model.ImageItem, error) {
	result, err := op.ImageImportWithResult(ctx, input, onProgress)
	if result == nil {
		return nil, err
	}
	return result.Image, err
}

// ImageImportWithResult distinguishes a new identity from reuse or replacement.
func (op *Operation) ImageImportWithResult(
	ctx context.Context,
	input inputs.ImageImportInput,
	onProgress event.OnProgressCallback,
) (_ *results.ImageImportResult, returnErr error) {
	if input.ResumeID != "" && op.ProvisionerType != provisioner.ProvisionerLoopMount {
		return nil, errs.New(errs.CodeValidationFailed, "retained local import resume requires the LoopMount backend")
	}
	// Resolve import input (arch, format, validation)
	resolved, err := input.Resolve(ctx, op.Services.Config, op.Repos.Image, op.Repos.VM)
	if err != nil {
		return nil, errs.WrapMsg(
			errs.CodeImageImportFailed,
			fmt.Sprintf("Failed to resolve import input: %v", err),
			err,
		)
	}
	// Preserve the pre-export live-input sync hint outside root lifecycle locks.
	// SQLite status chooses only this hint, never root source/state authority.
	if resolved.SourceVM != nil && resolved.SourceVM.Status == model.VMStatusRunning {
		slog.Debug("Syncing filesystem on source VM before import", "vm", resolved.SourceVM.Name)
		if client, err := op.vsockClient(ctx, resolved.SourceVM); err == nil {
			_, _ = client.Exec(ctx, "sync", "root", 30, nil, false)
			client.Teardown(ctx)
		} else {
			slog.Warn("Failed to connect to VM for sync before import", "vm", resolved.SourceVM.Name, "error", err)
		}
	}
	existing, err := op.Repos.Image.GetByVersionAndType(ctx, resolved.Version, resolved.Type)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "look up imported image", err)
	}
	// A resume must match the retained replacement ID under the staging lock,
	// even when the previous image is still available in the cache.
	if input.ResumeID == "" && !resolved.Force && existing != nil && existing.Path != "" {
		if _, err := os.Stat(existing.Path); err == nil {
			slog.Info("Image already exists", "path", existing.Path)
			if resolved.SetDefault {
				if err := op.Repos.Image.SetDefault(ctx, existing.ID); err != nil {
					return &results.ImageImportResult{Image: existing, DefaultPending: true},
						errs.WrapMsg(errs.CodeImageImportFailed, "failed to set default image", err)
				}
				existing.IsDefault = true
			}
			return &results.ImageImportResult{Image: existing, Created: false}, nil
		}
	}
	// Format detection warning
	var importWarnings []string
	if resolved.FormatDetected != "" && resolved.Format != resolved.FormatDetected {
		importWarnings = append(
			importWarnings,
			fmt.Sprintf(
				"Declared format '%s' does not match detected format '%s'",
				resolved.Format,
				resolved.FormatDetected,
			),
		)
	}
	spec := &model.ImageSpec{
		Type:    resolved.Type,
		Version: resolved.Version,
		Arch:    resolved.Arch,
		Source:  *resolved.Source,
		Format:  resolved.Format,
	}
	if resolved.Version != "" {
		spec.Name = resolved.Type + " " + resolved.Version
	} else {
		spec.Name = resolved.Type
	}
	tl := timinglog.Start("image_import", "image_type", resolved.Type)
	defer tl.Complete()

	timestamp := time.Now().Format(time.RFC3339)
	imageID := crypto.ImageID(fmt.Sprintf("%s:%s", spec.Type, spec.Version), spec.Source, timestamp+":"+crypto.UUIDV4())
	if input.ResumeID != "" {
		imageID = input.ResumeID
	}
	defer func() {
		if returnErr != nil && resolved.SourceVM == nil {
			returnErr = errs.WrapMsg(
				errs.CodeImageImportFailed,
				fmt.Sprintf("Local image import failed: %v", returnErr),
				returnErr,
				errs.WithDetails(map[string]any{"image_id": imageID}),
			)
		}
	}()
	sourcePath := *resolved.Source
	var local *image.LocalImport
	if resolved.SourceVM == nil && op.ProvisionerType == provisioner.ProvisionerLoopMount {
		options := image.LocalImportOptions{
			Partition:         resolved.Partition,
			DisabledDetectors: resolved.DisabledDetectors,
			SkipOptimization:  resolved.SkipOptimization,
			SetDefault:        resolved.SetDefault,
		}
		if existing != nil {
			options.ReplacesImageID = existing.ID
		}
		local, err = image.PrepareLocalImport(ctx, *spec, options)
		if err != nil {
			return nil, err
		}
	}
	var exportClient *jailersvc.VMRootfsExportClient
	var releasePending bool
	releaseRequest := jailersvc.VMRootfsExportReleaseRequest{ImageID: imageID}
	if resolved.SourceVM != nil {
		cacheRoot, err := infra.GetCacheDir()
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeImageImportFailed, "resolve VM export cache", err)
		}
		exportClient = jailersvc.NewVMRootfsExportClient()
		releasePending = true
		defer func() {
			if releasePending {
				_, releaseErr := releaseVMImageExport(context.WithoutCancel(ctx), exportClient, releaseRequest)
				returnErr = errors.Join(returnErr, releaseErr)
			}
		}()
		copy, err := exportClient.Export(ctx, jailersvc.VMRootfsExportRequest{
			VMID: resolved.SourceVM.ID, CacheRoot: cacheRoot, ImageID: imageID,
		})
		if err != nil {
			return nil, errs.WrapMsg(
				errs.CodeImageImportFailed,
				"VM image export failed",
				err,
				errs.WithDetails(map[string]any{"image_id": imageID}),
			)
		}
		sourcePath = copy.CopyPath()
	}
	if onProgress != nil {
		phase, message := "extract", "Extracting image..."
		if input.ResumeID != "" {
			phase, message = "resume", "Reopening retained image optimization..."
		}
		onProgress(event.Progress{
			Phase: phase, Status: "running", Message: message,
		})
	}
	var extractedPath string
	switch {
	case input.ResumeID != "":
		// Resume admits the retained extraction under the optimization lock below.
	case local != nil:
		extractedPath, err = op.Services.Image.ExtractLocalImport(ctx, imageID, resolved.OutputDir, local)
	case resolved.SourceVM != nil:
		extractedPath, err = op.Services.Image.ExtractVMRootfsImage(
			ctx,
			sourcePath,
			imageID,
			infra.GetImagesDir(),
			resolved.Partition,
			resolved.DisabledDetectors,
			op.ProvisionerType,
		)
	default:
		extractedPath, err = op.Services.Image.ExtractImage(
			ctx,
			sourcePath,
			imageID,
			infra.GetImagesDir(),
			resolved.Format,
			resolved.Partition,
			resolved.DisabledDetectors,
			op.ProvisionerType,
		)
	}
	if err != nil {
		if isPartitionDetectionError(err) {
			return nil, errs.WrapMsg(errs.CodeImageImportFailed, err.Error(), err)
		}
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, fmt.Sprintf("Extraction failed: %v", err), err)
	}
	if releasePending {
		if _, err := releaseVMImageExport(context.WithoutCancel(ctx), exportClient, releaseRequest); err != nil {
			return nil, err
		}
		releasePending = false
	}
	tl.Stage("extract")

	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "optimize", Status: "running", Message: "Debloating and shrinking filesystem...",
		})
	}
	var imageItem *model.ImageItem
	switch {
	case input.ResumeID != "":
		imageItem, _, err = op.Services.Image.ResumeLocalImport(ctx, imageID, local, importWarnings)
	case local != nil:
		imageItem, _, err = op.Services.Image.OptimizeLocalImport(
			ctx, extractedPath, imageID, timestamp, local, importWarnings,
		)
	case resolved.SourceVM != nil:
		imageItem, _, err = op.Services.Image.OptimizeVMRootfsImage(
			ctx, extractedPath, imageID, spec, timestamp, input.SkipOptimization, op.ProvisionerType, importWarnings,
		)
	default:
		imageItem, _, err = op.Services.Image.OptimizeImage(
			ctx, extractedPath, imageID, spec, timestamp, input.SkipOptimization, op.ProvisionerType, importWarnings,
		)
	}
	if err != nil {
		if isPartitionDetectionError(err) {
			return nil, errs.WrapMsg(errs.CodeImageImportFailed, err.Error(), err)
		}
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, fmt.Sprintf("Optimization failed: %v", err), err)
	}
	tl.Stage("optimize")

	imageItem.IsImported = true
	var created bool
	if input.ResumeID != "" {
		var priorID string
		if existing != nil {
			priorID = existing.ID
		}
		err = op.Repos.Image.SaveResumedImport(ctx, imageItem, priorID)
		created = err == nil
	} else {
		created, err = op.Repos.Image.SaveImported(ctx, imageItem)
	}
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "failed to save image", err)
	}
	if input.SetDefault || (existing != nil && existing.IsDefault) {
		if err := op.Repos.Image.SetDefault(ctx, imageItem.ID); err != nil {
			return &results.ImageImportResult{Image: imageItem, Created: created, DefaultPending: true},
				errs.WrapMsg(errs.CodeImageImportFailed, "failed to set default image", err)
		}
		imageItem.IsDefault = true
	}
	// Clean up old image files of the same version.
	if existing != nil && existing.Version == imageItem.Version && existing.ID != imageItem.ID {
		if err := op.retireReplacedImportedImage(ctx, existing); err != nil {
			slog.Warn("Could not retire replaced image", "id", existing.ID, "error", err)
		}
	}
	tl.Stage("finalize")

	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "complete", Status: "complete", Message: "Image import complete.",
		})
	}
	return &results.ImageImportResult{Image: imageItem, Created: created}, nil
}

// ImageWarm pre-decompresses images to ready pool for fast VM creation.
func (op *Operation) ImageWarm(
	ctx context.Context,
	input inputs.ImageInput,
	all bool,
	onProgress event.OnProgressCallback,
) ([]string, error) {
	var images []*model.ImageItem
	if all {
		var err error
		images, err = op.Repos.Image.ListAll(ctx)
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeDatabaseError, fmt.Sprintf("Failed to list images: %v", err), err)
		}
	} else {
		var resolveErr error
		images, resolveErr = input.Resolve(ctx, op.Repos.Image)
		if resolveErr != nil {
			return nil, errs.WrapMsg(
				errs.CodeImageNotFound,
				fmt.Sprintf("Image resolution failed: %v", resolveErr),
				resolveErr,
			)
		}
	}
	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "warm", Status: "running", Message: "Warming images...",
		})
	}
	warmed, err := op.Services.Image.EnsureCached(ctx, images)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageWarmFailed, fmt.Sprintf("Warming failed: %v", err), err)
	}
	if onProgress != nil {
		onProgress(event.Progress{
			Phase: "warm", Status: "complete", Message: "Warming complete.",
		})
	}
	for _, path := range warmed {
		slog.Info("Image warmed", "path", path)
	}
	return warmed, nil
}

// ImageRemove removes images by input.
func (op *Operation) ImageRemove(ctx context.Context, input inputs.ImageInput, force bool) *errs.BatchResult {
	if result := op.imageRemoveUnrecordedExport(ctx, input, force); result != nil {
		return result
	}
	results := make([]errs.OperationResult, 0)
	images, err := input.Resolve(ctx, op.Repos.Image)
	if err != nil {
		domain := errs.AsDomainError(err)
		if input.ExactID != "" && force && domain != nil && domain.Code == errs.CodeImageNotFound {
			if exportErr := releasePresentVMImageExport(ctx, string(input.ExactID)); exportErr != nil {
				err = errs.WrapMsg(errs.CodeImageImportFailed, "reconcile retained image export", exportErr)
			}
		}
		failure := errs.OperationResult{
			Status: "error", Code: string(errs.CodeImageNotFound),
			Message: fmt.Sprintf("Resolution failed: %v", err), Exception: err,
		}
		if input.ExactID != "" {
			failure.Item = string(input.ExactID)
			if domain := errs.AsDomainError(err); domain != nil {
				failure.Code = string(domain.Code)
			}
		}
		return &errs.BatchResult{Items: []errs.OperationResult{failure}}
	}
	vms, snapshotRefs, refErr := op.imageReferences(ctx, images, nil)
	for _, img := range images {
		if refErr != nil {
			results = append(results, imageRemovalError(img, refErr))
			continue
		}
		img.VMs = vms[img.ID]
		const imageInUse errs.Code = "image.in_use"
		if count := snapshotRefs[img.ID]; count > 0 {
			err := errs.New(imageInUse, fmt.Sprintf("Image '%s' is in use by %d snapshot(s)", img.ID, count))
			results = append(results, imageRemovalError(img, err))
			continue
		}
		if !force && len(img.VMs) > 0 {
			err := errs.New(imageInUse, fmt.Sprintf("Image '%s' is in use by %d VM(s)", img.ID, len(img.VMs)))
			results = append(results, imageRemovalError(img, err))
			continue
		}
		if err := releasePresentVMImageExport(ctx, img.ID); err != nil {
			results = append(results, imageRemovalError(img, err))
			continue
		}
		if err := op.Services.Image.RemoveImage(ctx, img, force); err != nil {
			results = append(results, imageRemovalError(img, err))
			continue
		}
		op.auditImageRemoval(img.ID)
		results = append(results, errs.OperationResult{
			Status: "success",
			Code:   "image.removed",
			Item:   img,
		})
	}
	return &errs.BatchResult{Items: results}
}

// ImageListAll returns images.
// When remote=false, returns ([]*model.ImageItem, nil, error).
// When remote=true, returns (nil, []model.VersionInfo, error).
// When type_filter is set and remote=true, only returns versions for that specific image type.
// no_cache bypasses cached version listings when remote=true.
func (op *Operation) ImageListAll(
	ctx context.Context,
	remote bool,
	typeFilter string,
	noCache bool,
	onProgress event.OnProgressCallback,
) ([]*model.ImageItem, []model.VersionInfo, error) {
	if remote {
		emitProgress(onProgress, "listing", "running", "Fetching remote images...")
		// Resolve ci_version from default firecracker binary
		resolvedCIVersion, err := op.resolveCIVersion(ctx)
		if err != nil {
			return nil, nil, err
		}
		// Resolve cache_ttl from settings
		cacheTTL := 0
		if !noCache {
			cacheTTL, _ = op.Services.Config.GetInt(ctx, "defaults.image", "remote_list_cache_ttl")
		}
		// Arch always matches the host machine — not user-configurable
		arch := system.RuntimeArch()
		// Load image types config from embedded assets
		rawYAML, err := assets.ReadFile("images.yaml")
		if err != nil {
			return nil, nil, fmt.Errorf("load images.yaml: %w", err)
		}
		imageTypesConfig, err := image.LoadImageTypesConfig(rawYAML)
		if err != nil {
			return nil, nil, fmt.Errorf("parse image types config: %w", err)
		}
		// Filter by type BEFORE resolving
		if typeFilter != "" {
			filtered := make([]download.ResolverConfig, 0)
			for _, cfg := range imageTypesConfig {
				if cfg.Type == typeFilter {
					filtered = append(filtered, cfg)
				}
			}
			imageTypesConfig = filtered
			if len(imageTypesConfig) == 0 {
				return nil, []model.VersionInfo{}, nil
			}
		}
		// Use ResolveVersions to get VersionInfo objects
		versionMap := image.ResolveVersions(ctx, imageTypesConfig, arch, cacheTTL, resolvedCIVersion)
		var versions []model.VersionInfo
		for _, vs := range versionMap {
			versions = append(versions, vs...)
		}
		// Mark locally cached images
		local, _ := op.Repos.Image.ListAll(ctx)
		localSet := make(map[string]bool, len(local))
		for _, l := range local {
			localSet[l.Type+":"+l.Version] = true
		}
		for i := range versions {
			if localSet[versions[i].Type+":"+versions[i].Version] {
				versions[i].IsPresent = true
			}
		}
		emitProgress(onProgress, "listing", "complete", fmt.Sprintf("Found %d remote image(s)", len(versions)))
		return nil, versions, nil
	}
	// Local images from DB
	items, err := op.Services.Image.ListAll(ctx, true, false)
	return items, nil, err
}

// ImageGet returns a single image by ID prefix or type.
func (op *Operation) ImageGet(ctx context.Context, input inputs.ImageInput) (*model.ImageItem, error) {
	images, err := input.Resolve(ctx, op.Repos.Image)
	if err != nil {
		return nil, err
	}
	if len(images) > 1 {
		return nil, fmt.Errorf("expected exactly one image identifier")
	}
	return images[0], nil
}

// ImageInspect returns grouped dict of an image.
func (op *Operation) ImageInspect(ctx context.Context, input inputs.ImageInput) (*results.ImageInspect, error) {
	img, err := op.ImageGet(ctx, input)
	if err != nil {
		return nil, err
	}
	return &results.ImageInspect{
		Image: results.ImageItemInfo{
			ID: img.ID, Name: img.Name, Type: img.Type,
			Arch: img.Arch, IsDefault: img.IsDefault, IsPresent: img.IsPresent,
		},
		Storage: results.ImageStorageInfo{
			Path: img.Path, FSType: img.FSType, FSUUID: img.FSUUID,
			CompressedSize: img.CompressedSize, OriginalSize: img.OriginalSize,
		},
		Compression: results.ImageCompressionInfo{
			Format: img.CompressedFormat, Ratio: img.CompressionRatio,
		},
		Requirements: results.ImageRequirementsInfo{
			MinRootfsSizeMiB: img.MinRootfsSizeMiB,
		},
		Timestamps: results.ImageTimestampsInfo{
			PulledAt: img.PulledAt, CreatedAt: img.CreatedAt, UpdatedAt: img.UpdatedAt,
		},
	}, nil
}

// ImageSetDefault sets an image as default.
func (op *Operation) ImageSetDefault(ctx context.Context, input inputs.ImageInput) error {
	images, err := input.Resolve(ctx, op.Repos.Image)
	if err != nil {
		return errs.WrapMsg(errs.CodeImageNotFound, fmt.Sprintf("Image not found: %v", err), err)
	}
	if len(images) > 1 {
		return errs.New(errs.CodeImageNotFound, "Expected exactly one image identifier")
	}
	img := images[0]
	if err := op.Repos.Image.SetDefault(ctx, img.ID); err != nil {
		if errs.IsNotFound(err) {
			return err
		}
		return errs.WrapMsg(errs.CodeImageError, fmt.Sprintf("Failed to set default: %v", err), err)
	}
	op.AuditLog.LogOperation("image.set_default", map[string]any{"id": img.ID}, "")
	return nil
}

// isPartitionDetectionError checks if an error is a RootPartitionDetectionError
// or TieDetectedError.
func isPartitionDetectionError(err error) bool {
	var de *errs.DomainError
	if !errors.As(err, &de) {
		return false
	}
	return de.Code == errs.CodeRootPartitionDetection || de.Code == errs.CodeTieDetected
}
