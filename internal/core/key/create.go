package key

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// CreateKeypair generates a new SSH keypair.
func (s *Service) CreateKeypair(
	ctx context.Context,
	params *CreateParams,
	checkReferences KeyReferenceCheck,
) (*model.SSHKeyItem, error) {
	if err := os.MkdirAll(params.OutputDir, os.ModePerm); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}
	dir, err := lockKeysDirectory(ctx, s.keysDir)
	if err != nil {
		return nil, fmt.Errorf("lock managed key directory: %w", err)
	}
	if dir != nil {
		defer dir.Close()
	}
	absoluteOutput, err := filepath.Abs(params.OutputDir)
	if err != nil {
		return nil, err
	}
	request := keyPublicationRequest{
		Operation: "create", Name: params.Name, Algorithm: params.Algorithm, Bits: params.Bits,
		Comment: params.Comment, Source: absoluteOutput, Overwrite: params.Overwrite, Default: params.SetDefault,
	}
	if pending, err := s.resumeKeyPublication(ctx, dir, request, checkReferences); err != nil || pending != nil {
		return pending, err
	}
	existing, err := s.repo.GetByName(ctx, params.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !params.Overwrite {
		return nil, errs.AlreadyExists(errs.CodeKeyAlreadyExists, fmt.Sprintf("key %q already exists", params.Name))
	}
	if err := checkKeyReplacementReferences(ctx, checkReferences, existing); err != nil {
		return nil, err
	}
	if err := checkDependencies(); err != nil {
		return nil, err
	}
	if params.Managed {
		if dir == nil || filepath.Clean(params.OutputDir) != filepath.Clean(s.keysDir) {
			return nil, errs.New(errs.CodeKeyError, "managed key output directory is unavailable")
		}
		return s.createManagedPair(ctx, dir, params, request, existing)
	}

	privatePath := filepath.Join(params.OutputDir, params.Name)
	publicPath := privatePath + ".pub"
	if isManagedKey(existing) {
		if dir == nil || filepath.Clean(params.OutputDir) == filepath.Clean(s.keysDir) ||
			sameKeyFile(privatePath, filepath.Join(s.keysDir, params.Name)) ||
			sameKeyFile(publicPath, filepath.Join(s.keysDir, params.Name+".pub")) {
			return nil, errs.New(errs.CodeKeyError, "explicit output overlaps the existing managed key")
		}
	}
	if params.Overwrite {
		// Explicit output paths remain caller-owned.
		os.Remove(privatePath)
		os.Remove(publicPath)
	}
	content, err := generateKeypair(ctx, privatePath, publicPath, params.Comment, params.Algorithm, params.Bits)
	if err != nil {
		return nil, err
	}
	next, err := newKeyItem(params.Name, content, publicPath, &privatePath, params.SetDefault)
	if err != nil {
		return nil, err
	}
	if isManagedKey(existing) {
		return s.withKeyStage(ctx, dir, func(stage *os.File) (bool, *model.SSHKeyItem, error) {
			return s.stageKeyPublication(ctx, dir, stage, request, next, existing, false, false)
		})
	}
	return s.saveExternalKey(ctx, next, existing)
}

func (s *Service) createManagedPair(
	ctx context.Context,
	dir *os.File,
	params *CreateParams,
	request keyPublicationRequest,
	existing *model.SSHKeyItem,
) (*model.SSHKeyItem, error) {
	return s.withKeyStage(ctx, dir, func(stage *os.File) (bool, *model.SSHKeyItem, error) {
		privateStage := filepath.Join(keyDirectoryHandlePath(stage), "key")
		content, err := generateKeypair(
			ctx, privateStage, privateStage+".pub", params.Comment, params.Algorithm, params.Bits,
		)
		if err != nil {
			return false, nil, err
		}
		if err := verifyGeneratedKeypair(ctx, privateStage, content); err != nil {
			return false, nil, err
		}
		privatePath := filepath.Join(params.OutputDir, params.Name)
		next, err := newKeyItem(params.Name, content, privatePath+".pub", &privatePath, params.SetDefault)
		if err != nil {
			return false, nil, err
		}
		canonical, err := s.findKeyByFingerprint(ctx, next.ID)
		if err != nil {
			return false, nil, err
		}
		if canonical != nil && canonical.Name != next.Name {
			return false, nil, errs.New(errs.CodeKeyError, "generated key fingerprint already has a catalog owner")
		}
		return s.stageKeyPublication(ctx, dir, stage, request, next, existing, true, true)
	})
}

func verifyGeneratedKeypair(ctx context.Context, privatePath, content string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	privateBytes, err := os.ReadFile(privatePath)
	if err != nil {
		return err
	}
	privateKey, err := ssh.ParseRawPrivateKey(privateBytes)
	if err != nil {
		return fmt.Errorf("parse generated private key: %w", err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		return fmt.Errorf("load generated private key: %w", err)
	}
	publicKey, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(content))
	if err != nil {
		return fmt.Errorf("parse generated public key: %w", err)
	}
	if len(rest) != 0 || !bytes.Equal(publicKey.Marshal(), signer.PublicKey().Marshal()) {
		return fmt.Errorf("generated public and private keys do not match")
	}
	return nil
}

// Import imports a public key into the cache.
func (s *Service) Import(
	ctx context.Context,
	name, source, content string,
	overwrite, setDefault bool,
	checkReferences KeyReferenceCheck,
) (*model.SSHKeyItem, error) {
	dir, err := lockKeysDirectory(ctx, s.keysDir)
	if err != nil {
		return nil, fmt.Errorf("lock managed key directory: %w", err)
	}
	if dir == nil {
		return nil, errs.New(errs.CodeKeyError, "managed key directory is unavailable")
	}
	defer dir.Close()
	if filepath.Base(name+".pub") != name+".pub" {
		return nil, errs.New(errs.CodeKeyError, "invalid key name")
	}
	absoluteSource, err := filepath.Abs(source)
	if err != nil {
		return nil, err
	}
	request := keyPublicationRequest{
		Operation: "import", Name: name, Source: absoluteSource,
		Content: fmt.Sprintf("%x", sha256.Sum256([]byte(content))), Overwrite: overwrite, Default: setDefault,
	}
	if pending, err := s.resumeKeyPublication(ctx, dir, request, checkReferences); err != nil || pending != nil {
		return pending, err
	}
	existing, err := s.repo.GetByName(ctx, name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !overwrite {
		return nil, errs.AlreadyExists(errs.CodeKeyAlreadyExists, fmt.Sprintf("key %q already exists", name))
	}

	privatePath := strings.Replace(source, ".pub", "", 1)
	if strings.HasSuffix(source, ".pub") {
		privatePath = strings.TrimSuffix(source, ".pub")
	}
	var private *string
	if _, err := os.Stat(privatePath); err == nil && privatePath != source {
		private = &privatePath
	}
	next, err := newKeyItem(name, content, filepath.Join(s.keysDir, name+".pub"), private, setDefault)
	if err != nil {
		return nil, err
	}

	canonical, err := s.findKeyByFingerprint(ctx, next.ID)
	if err != nil {
		return nil, err
	}
	if canonical != nil && canonical.Name != name {
		if existing != nil {
			return nil, errs.AlreadyExists(errs.CodeKeyAlreadyExists,
				fmt.Sprintf("key fingerprint is already owned by %q", canonical.Name))
		}
		return s.reuseKeyOwner(ctx, dir, canonical, setDefault)
	}
	if sameKeyFile(source, filepath.Join(keyDirectoryHandlePath(dir), name+".pub")) {
		if isManagedKey(existing) {
			if err := s.verifyManagedEntries(ctx, dir, existing); err != nil {
				return nil, err
			}
			if existing.ID != next.ID {
				return nil, fmt.Errorf("imported public key differs from the managed catalog entry")
			}
			return s.reuseKeyOwner(ctx, dir, existing, setDefault)
		}
		currentContent, err := readPubKeyFile(filepath.Join(keyDirectoryHandlePath(dir), name+".pub"))
		if err != nil {
			return nil, err
		}
		if currentContent != content {
			return nil, fmt.Errorf("import source changed before catalog publication")
		}
		if existing != nil && existing.ID != next.ID {
			if err := checkKeyReplacementReferences(ctx, checkReferences, existing); err != nil {
				return nil, err
			}
		}
		return s.saveExternalKey(ctx, next, existing)
	}
	if err := checkKeyReplacementReferences(ctx, checkReferences, existing); err != nil {
		return nil, err
	}
	return s.withKeyStage(ctx, dir, func(stage *os.File) (bool, *model.SSHKeyItem, error) {
		path := filepath.Join(keyDirectoryHandlePath(stage), "key.pub")
		if err := os.WriteFile(path, []byte(content+"\n"), 0666); err != nil {
			return false, nil, err
		}
		return s.stageKeyPublication(ctx, dir, stage, request, next, existing, false, true)
	})
}

func (s *Service) findKeyByFingerprint(ctx context.Context, fingerprint string) (*model.SSHKeyItem, error) {
	keys, err := s.repo.FindByPrefix(ctx, fingerprint)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if k.ID == fingerprint {
			return k, nil
		}
	}
	return nil, nil
}

func (s *Service) reuseKeyOwner(
	ctx context.Context,
	dir *os.File,
	current *model.SSHKeyItem,
	setDefault bool,
) (*model.SSHKeyItem, error) {
	if err := s.verifyManagedEntries(ctx, dir, current); err != nil {
		return nil, err
	}
	if setDefault && !current.IsDefault {
		if err := s.repo.SetDefault(ctx, current.ID); err != nil {
			return nil, err
		}
		return s.repo.GetByName(ctx, current.Name)
	}
	return current, nil
}

func (s *Service) saveExternalKey(
	ctx context.Context,
	next, existing *model.SSHKeyItem,
) (*model.SSHKeyItem, error) {
	next.ManagedKeyIdentity = externalKeyIdentity
	if err := s.repo.Replace(ctx, existing, next); err != nil {
		return nil, fmt.Errorf("upsert key: %w", err)
	}
	return next, nil
}

func newKeyItem(name, content, public string, private *string, setDefault bool) (*model.SSHKeyItem, error) {
	fingerprint, err := computeFingerprint(content)
	if err != nil {
		return nil, err
	}
	alg, err := ParseAlgorithm(content)
	if err != nil {
		return nil, err
	}
	now := time.Now().Format(time.RFC3339)
	return &model.SSHKeyItem{
		ID: fingerprint, Name: name, Fingerprint: fingerprint, Algorithm: alg, Comment: ParseComment(content),
		PublicKeyPath: public, PrivateKeyPath: private, IsDefault: setDefault, IsPresent: true,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *Service) withKeyStage(
	ctx context.Context,
	dir *os.File,
	publish func(*os.File) (bool, *model.SSHKeyItem, error),
) (*model.SSHKeyItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := os.MkdirTemp(keyDirectoryHandlePath(dir), ".key-stage-")
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	stage := os.NewFile(uintptr(fd), path)
	defer stage.Close()
	sealed, item, err := publish(stage)
	if !sealed {
		os.RemoveAll(path)
	}
	return item, err
}
