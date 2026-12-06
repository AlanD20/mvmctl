package inputs

import (
	"context"
	"fmt"
	"mvmctl/internal/core/config"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/vsock"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/pkg/errs"
)

// CPInput specifies c p input.
type CPInput struct {
	ExactSource *CPVMPath `json:"-" yaml:"-"`
	ExactDest   *CPVMPath `json:"-" yaml:"-"`
	Sources     []string  `json:"sources" yaml:"src"`
	Dest        string    `json:"dest"    yaml:"dest"`
	Force       bool      `json:"force"   yaml:"force"`
	NoSync      bool      `json:"no_sync" yaml:"no_sync"`
}

// CPVMPath couples an exact selected VM with the path inside its guest.
type CPVMPath struct {
	VMID ExactResourceID
	Path string
}

// ResolvedCPInfo holds resolved target VM info for a copy operation.
type ResolvedCPInfo struct {
	Identifier  string
	RemotePath  string
	IsDirectory *bool
	TotalBytes  *int64
	Vsock       *model.VsockConfigItem
}

// ResolvedCPInput specifies resolved c p input.
type ResolvedCPInput struct {
	Direction  string
	LocalPaths []string
	SrcInfo    *ResolvedCPInfo
	DstInfo    *ResolvedCPInfo
	Force      bool
	NoSync     bool
}

// Validate checks that the copy input has valid sources and destination.
func (i *CPInput) Validate() error {
	for _, endpoint := range []struct {
		exact      *CPVMPath
		hasLiteral bool
	}{{i.ExactSource, len(i.Sources) != 0}, {i.ExactDest, i.Dest != ""}} {
		if endpoint.exact == nil {
			continue
		}
		if endpoint.exact.VMID == "" || endpoint.exact.Path == "" {
			return errs.New(errs.CodeCPError, "an exact copy endpoint needs a VM ID and guest path")
		}
		if err := endpoint.exact.VMID.validate(endpoint.hasLiteral); err != nil {
			return err
		}
	}
	if len(i.Sources) == 0 && i.ExactSource == nil {
		return errs.New(errs.CodeCPError, "At least one source path is required")
	}
	if i.Dest == "" && i.ExactDest == nil {
		return errs.New(errs.CodeCPError, "A destination path is required")
	}
	return nil
}

// Resolve expands tilde paths and resolves VM identifiers to vsock config.
func (i *CPInput) Resolve(
	ctx context.Context,
	cfg *config.Service,
	vmRepo vm.Repository,
	vsockRepo vsock.Repository,
) (*ResolvedCPInput, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	sources := make([]string, len(i.Sources))
	for i, src := range i.Sources {
		sources[i] = system.ExpandTilde(src)
	}
	dstVM, dstPath := infra.ParseVMPath(i.Dest)
	var source string
	if len(sources) != 0 {
		source = sources[0]
	}
	srcVM, srcRemotePath := infra.ParseVMPath(source)
	var srcID, dstID ExactResourceID
	if i.ExactSource != nil {
		srcID, srcRemotePath = i.ExactSource.VMID, i.ExactSource.Path
	}
	if i.ExactDest != nil {
		dstID, dstPath = i.ExactDest.VMID, i.ExactDest.Path
	}
	remoteSrc := srcVM != "" || srcID != ""
	remoteDst := dstVM != "" || dstID != ""
	var (
		srcInfo, dstInfo *ResolvedCPInfo
		localPaths       []string
		direction        string
		err              error
	)
	// Determine direction.
	multiSource := len(sources) > 1
	switch {
	case multiSource && !remoteDst:
		return nil, errs.New(errs.CodeCPMultiSourceNoVMDest,
			"Multiple sources require a VM destination (use vm_name:/path format)")
	case multiSource || (!remoteSrc && remoteDst):
		direction = infra.DirectionHostToVM
		if multiSource {
			localPaths = sources
		} else {
			localPaths = []string{sources[0]}
		}
		dstInfo, err = resolveVMSide(ctx, dstVM, dstID, dstPath, vmRepo, vsockRepo)
		if err != nil {
			return nil, err
		}
	case remoteSrc && !remoteDst:
		direction = infra.DirectionVMToHost
		localPaths = []string{dstPath}
		srcInfo, err = resolveVMSide(ctx, srcVM, srcID, srcRemotePath, vmRepo, vsockRepo)
		if err != nil {
			return nil, err
		}
	case remoteSrc && remoteDst:
		direction = infra.DirectionVMToVM
		srcInfo, err = resolveVMSide(ctx, srcVM, srcID, srcRemotePath, vmRepo, vsockRepo)
		if err != nil {
			return nil, err
		}
		dstInfo, err = resolveVMSide(ctx, dstVM, dstID, dstPath, vmRepo, vsockRepo)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errs.New(errs.CodeCPNoVMSpecified,
			"At least one path must reference a VM (use vm_name:/path format)")
	}
	return &ResolvedCPInput{
		Direction:  direction,
		LocalPaths: localPaths,
		SrcInfo:    srcInfo,
		DstInfo:    dstInfo,
		Force:      i.Force,
		NoSync:     i.NoSync,
	}, nil
}

// resolveVMSide resolves a VM-side path to vsock connection config.
func resolveVMSide(
	ctx context.Context,
	vmIdent string,
	exactID ExactResourceID,
	remotePath string,
	vmRepo vm.Repository,
	vsockRepo vsock.Repository,
) (*ResolvedCPInfo, error) {
	vmEntity, err := resolveVMTarget(ctx, vmRepo, vmIdent, exactID)
	if exactID != "" {
		vmIdent = string(exactID)
	}
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeCPVMNotFound, fmt.Sprintf("could not resolve VM %q", vmIdent), err)
	}
	if vmEntity == nil {
		return nil, errs.NotFound(errs.CodeCPVMNotFound, fmt.Sprintf("VM %q not found", vmIdent))
	}
	vsockCfg, err := vsockRepo.GetByVMID(ctx, vmEntity.ID)
	if err != nil {
		return nil, errs.Wrap(errs.CodeCPResolveFailed, err)
	}
	if vsockCfg == nil {
		return nil, errs.New(
			errs.CodeCPError,
			fmt.Sprintf("VM '%s' has no vsock configuration — ensure vsock device is enabled", vmIdent),
		)
	}
	return &ResolvedCPInfo{
		Identifier: vmIdent,
		RemotePath: remotePath,
		Vsock:      vsockCfg,
	}, nil
}
