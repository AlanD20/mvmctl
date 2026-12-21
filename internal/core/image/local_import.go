package image

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/disk"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/provisioner"
	"mvmctl/pkg/errs"
)

// LocalImportOptions describe the resolved choices that affect a local LoopMount import.
type LocalImportOptions struct {
	Partition         int      `json:"partition"`
	DisabledDetectors []string `json:"disabled_detectors"`
	SkipOptimization  bool     `json:"skip_optimization"`
	SetDefault        bool     `json:"set_default"`
	ReplacesImageID   string   `json:"replaces_image_id,omitempty"`
}

// LocalImport carries the source admitted before extraction and the resolved declaration.
type LocalImport struct {
	spec             model.ImageSpec
	intent           localImportIntent
	standaloneSource bool
}

type localImportIntent struct {
	SourcePath string              `json:"source_path"`
	Source     stagedImageIdentity `json:"source"`
	Type       string              `json:"type"`
	Name       string              `json:"name"`
	Version    string              `json:"version"`
	Arch       string              `json:"arch"`
	Format     string              `json:"format"`
	Options    LocalImportOptions  `json:"options"`
}

type localImportRecovery struct {
	Intent           localImportIntent `json:"intent"`
	Timestamp        string            `json:"timestamp"`
	StandaloneSource bool              `json:"standalone_source"`
}

func (record *stagedImageRecovery) checkLocalSource() error {
	if record.LocalImport == nil {
		return nil
	}
	return record.LocalImport.Intent.checkSource()
}

// PrepareLocalImport admits the original local file before extraction or replay.
func PrepareLocalImport(ctx context.Context, spec model.ImageSpec, options LocalImportOptions) (*LocalImport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := filepath.EvalSymlinks(spec.Source)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "resolve local image import source", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "resolve local image import source", err)
	}
	source, err := localImportSourceIdentity(path)
	if err != nil {
		return nil, err
	}
	// Retained stages created before conversion checks must pass the same admission.
	switch spec.Format {
	case "vhd":
		err = disk.ValidateVHD(path, source.Size)
	case "vhdx":
		err = disk.ValidateVHDX(path, source.Size)
	}
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageFormatInvalid, err.Error(), err)
	}
	options.DisabledDetectors = slices.Clone(options.DisabledDetectors)
	slices.Sort(options.DisabledDetectors)
	options.DisabledDetectors = slices.Compact(options.DisabledDetectors)
	return &LocalImport{
		spec:             spec,
		standaloneSource: spec.Format != "qcow2" || qcow2SourceIsStandalone(path, source),
		intent: localImportIntent{
			SourcePath: path, Source: source, Type: spec.Type, Name: spec.Name,
			Version: spec.Version, Arch: spec.Arch, Format: spec.Format, Options: options,
		},
	}, nil
}

// QEMU reads both fields from the fixed QCOW2 header. Avoid opening backing or
// external data files via qemu-img info, which older releases can do.
func qcow2SourceIsStandalone(path string, source stagedImageIdentity) bool {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	before, err := stagedFileIdentity(file)
	if err != nil || before != source {
		return false
	}
	var header [104]byte
	n, err := io.ReadFull(file, header[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return false
	}
	after, err := stagedFileIdentity(file)
	if err != nil || after != before || n < 72 {
		return false
	}
	if string(header[:4]) != "QFI\xfb" || binary.BigEndian.Uint64(header[8:16]) != 0 {
		return false
	}
	switch binary.BigEndian.Uint32(header[4:8]) {
	case 2:
		return true
	case 3:
		const externalData = 1 << 2
		const knownIncompatibleFeatures = 1<<5 - 1
		const standaloneFeatures = uint64(knownIncompatibleFeatures &^ externalData)
		features := binary.BigEndian.Uint64(header[72:80])
		return n == len(header) && features&^standaloneFeatures == 0
	default:
		return false
	}
}

func localImportSourceIdentity(path string) (stagedImageIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return stagedImageIdentity{}, errs.WrapMsg(errs.CodeImageImportFailed, "inspect local image import source", err)
	}
	if !info.Mode().IsRegular() {
		return stagedImageIdentity{}, errs.New(
			errs.CodeImageImportFailed,
			"local image import source must be a regular file",
		)
	}
	return stagedInfoIdentity(info)
}

func (intent *localImportIntent) checkSource() error {
	current, err := localImportSourceIdentity(intent.SourcePath)
	if err != nil {
		return err
	}
	if current != intent.Source {
		return errs.New(errs.CodeImageImportFailed, "local image import source changed since admission")
	}
	return nil
}

func (intent *localImportIntent) matches(other localImportIntent) bool {
	return intent.SourcePath == other.SourcePath && intent.Source == other.Source &&
		intent.Type == other.Type && intent.Name == other.Name && intent.Version == other.Version &&
		intent.Arch == other.Arch && intent.Format == other.Format &&
		intent.Options.Partition == other.Options.Partition &&
		intent.Options.SkipOptimization == other.Options.SkipOptimization &&
		intent.Options.SetDefault == other.Options.SetDefault &&
		intent.Options.ReplacesImageID == other.Options.ReplacesImageID &&
		slices.Equal(intent.Options.DisabledDetectors, other.Options.DisabledDetectors)
}

// ExtractLocalImport extracts the admitted source and checks that it stayed unchanged.
func (s *Service) ExtractLocalImport(
	ctx context.Context, imageID, outputDir string, local *LocalImport,
) (string, error) {
	intent := &local.intent
	if err := intent.checkSource(); err != nil {
		return "", err
	}
	// Containers with external references keep their original converter pathname
	// and cannot resume. Standalone extraction reads only the admitted snapshot.
	sourcePath := local.spec.Source
	if local.standaloneSource {
		dir, err := os.MkdirTemp(infra.GetTempDir(), "local-import-*")
		if err != nil {
			return "", errs.WrapMsg(errs.CodeImageImportFailed, "create private local image input directory", err)
		}
		defer os.RemoveAll(dir)
		sourcePath = filepath.Join(dir, filepath.Base(intent.SourcePath))
		if err := intent.snapshotSource(ctx, sourcePath); err != nil {
			return "", err
		}
	}
	path, err := s.ExtractImage(ctx, sourcePath, imageID, outputDir, intent.Format,
		intent.Options.Partition, intent.Options.DisabledDetectors, provisioner.ProvisionerLoopMount)
	if err != nil {
		return "", err
	}
	if err := intent.checkSource(); err != nil {
		return "", err
	}
	return path, nil
}

func (intent *localImportIntent) snapshotSource(ctx context.Context, path string) (returnErr error) {
	source, err := os.OpenFile(intent.SourcePath, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return errs.WrapMsg(errs.CodeImageImportFailed, "open admitted local image input", err)
	}
	defer func() { returnErr = errors.Join(returnErr, source.Close()) }()
	before, err := stagedFileIdentity(source)
	if err != nil || before != intent.Source {
		return errs.WrapMsg(errs.CodeImageImportFailed, "opened local image input differs from admission", err)
	}
	target, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return errs.WrapMsg(errs.CodeImageImportFailed, "create private local image input snapshot", err)
	}
	copyErr := copyInspectionImage(ctx, source, target, before.Size)
	if err := errors.Join(copyErr, target.Close()); err != nil {
		return errs.WrapMsg(errs.CodeImageImportFailed, "copy admitted local image input", err)
	}
	after, err := stagedFileIdentity(source)
	if err != nil || before != after {
		return errs.WrapMsg(errs.CodeImageImportFailed, "local image input changed while taking its snapshot", err)
	}
	return nil
}

// OptimizeLocalImport records the local import binding before starting typed optimization.
func (s *Service) OptimizeLocalImport(
	ctx context.Context, imagePath, imageID, timestamp string, local *LocalImport, warnings []string,
) (*model.ImageItem, []string, error) {
	return s.optimizeImage(ctx, imagePath, imageID, &local.spec, timestamp, local.intent.Options.SkipOptimization,
		provisioner.ProvisionerLoopMount, warnings, imageInspectionOrdinary, local, nil)
}

// ResumeLocalImport replays only the admitted local import under its retained staging lock.
func (s *Service) ResumeLocalImport(
	ctx context.Context, imageID string, local *LocalImport, warnings []string,
) (*model.ImageItem, []string, error) {
	stage, err := s.openRetainedLocalImport(ctx, imageID, local)
	if err != nil {
		return nil, warnings, err
	}
	return s.optimizeImage(ctx, stage.sourcePath, imageID, &local.spec, stage.recovery.LocalImport.Timestamp,
		local.intent.Options.SkipOptimization, provisioner.ProvisionerLoopMount, warnings, imageInspectionOrdinary,
		local, stage)
}
