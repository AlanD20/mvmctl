// Package key provides SSH public key management.
// Layer: Core domain — never imports other core/* packages.
package key

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// Service provides stateless SSH key operations.
type Service struct {
	repo    Repository
	keysDir string
}

// NewService creates a KeyService.
func NewService(repo Repository, keysDir string) *Service {
	return &Service{
		repo:    repo,
		keysDir: keysDir,
	}
}

// CreateKeypair generates a new SSH keypair.
func (s *Service) CreateKeypair(ctx context.Context, params *CreateParams) (*model.SSHKeyItem, error) {
	if err := checkDependencies(); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(params.OutputDir, os.ModePerm); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}

	privateKeyPath := filepath.Join(params.OutputDir, params.Name)
	pubKeyPath := filepath.Join(params.OutputDir, params.Name+".pub")

	dir, err := lockKeysDirectory(ctx, s.keysDir)
	if err != nil {
		return nil, fmt.Errorf("lock managed key directory: %w", err)
	}
	if dir != nil {
		defer dir.Close()
	}
	existing, err := s.repo.GetByName(ctx, params.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !params.Overwrite {
		return nil, errs.New(errs.CodeKeyError,
			fmt.Sprintf("Key '%s' already exists in cache. Remove it first.", params.Name),
		)
	}

	comment := params.Comment
	if comment == "" {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "localhost"
		}
		comment = fmt.Sprintf("%s@%s", params.Name, hostname)
	}

	var pubContent string
	managedIdentity := externalKeyIdentity
	if params.Managed {
		if dir == nil || filepath.Clean(params.OutputDir) != filepath.Clean(s.keysDir) {
			return nil, errs.New(errs.CodeKeyError, "managed key output directory is unavailable")
		}
		pubContent, managedIdentity, err = s.generateManagedKeypair(ctx, dir, params, existing, comment)
	} else {
		if params.Overwrite {
			os.Remove(privateKeyPath)
			os.Remove(pubKeyPath)
		}
		pubContent, err = generateKeypair(ctx, privateKeyPath, pubKeyPath, comment, params.Algorithm, params.Bits)
	}
	if err != nil {
		return nil, err
	}

	fingerprint, err := computeFingerprint(pubContent)
	if err != nil {
		return nil, err
	}

	alg, err := ParseAlgorithm(pubContent)
	if err != nil {
		return nil, err
	}

	now := time.Now().Format(time.RFC3339)
	sshKey := &model.SSHKeyItem{
		ManagedKeyIdentity: managedIdentity,
		ID:                 fingerprint,
		Name:               params.Name,
		Fingerprint:        fingerprint,
		Algorithm:          alg,
		Comment:            ParseComment(pubContent),
		PrivateKeyPath:     &privateKeyPath,
		PublicKeyPath:      pubKeyPath,
		IsDefault:          params.SetDefault,
		IsPresent:          true,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	if existing != nil && existing.ID != sshKey.ID {
		if err := s.repo.Delete(ctx, existing.ID); err != nil {
			return nil, fmt.Errorf("replace existing key record: %w", err)
		}
	}
	if err := s.repo.Upsert(ctx, sshKey); err != nil {
		return nil, fmt.Errorf("upsert key: %w", err)
	}

	return sshKey, nil
}

// Import imports a public key into the cache.
func (s *Service) Import(
	ctx context.Context,
	name, pubKeyPath, pubKeyContent string,
	overwrite, setDefault bool,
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
	existing, err := s.repo.GetByName(ctx, name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !overwrite {
		return nil, errs.New(errs.CodeKeyError,
			fmt.Sprintf("Key '%s' already exists. Remove it first to replace.", name),
		)
	}
	pubPath := filepath.Join(s.keysDir, name+".pub")

	// Discover private key: same stem without .pub suffix
	privateKeyPath := strings.TrimSuffix(pubKeyPath, ".pub")
	if privateKeyPath == pubKeyPath {
		privateKeyPath = strings.Replace(pubKeyPath, ".pub", "", 1)
	}
	privateKeyExists := false
	if _, err := os.Stat(privateKeyPath); err == nil && privateKeyPath != pubKeyPath {
		privateKeyExists = true
	}

	fingerprint, err := computeFingerprint(pubKeyContent)
	if err != nil {
		return nil, err
	}

	alg, err := ParseAlgorithm(pubKeyContent)
	if err != nil {
		return nil, err
	}

	now := time.Now().Format(time.RFC3339)
	sshKey := &model.SSHKeyItem{
		ID:            fingerprint,
		Name:          name,
		Fingerprint:   fingerprint,
		Algorithm:     alg,
		Comment:       ParseComment(pubKeyContent),
		PublicKeyPath: pubPath,
		IsDefault:     setDefault,
		IsPresent:     true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if privateKeyExists {
		sshKey.PrivateKeyPath = &privateKeyPath
	}

	var previousIdentity string
	if existing != nil && existing.PublicKeyPath == pubPath {
		length := len(existing.ManagedKeyIdentity)
		if length == keyDigestLength || length == 2*keyDigestLength {
			previousIdentity = existing.ManagedKeyIdentity[length-keyDigestLength:]
		}
	}
	// An import already at its cache path is a caller-owned source file.
	if sameKeyFile(pubKeyPath, filepath.Join(keyDirectoryHandlePath(dir), name+".pub")) {
		if previousIdentity != "" {
			if _, err := verifyKeyEntry(ctx, dir, name+".pub", previousIdentity); err != nil {
				return nil, errs.WrapMsg(errs.CodeKeyError, fmt.Sprintf("verify imported public key: %v", err), err)
			}
		}
		sshKey.ManagedKeyIdentity = externalKeyIdentity
	} else {
		sshKey.ManagedKeyIdentity, err = writeImportedKey(ctx, dir, name+".pub", pubKeyContent, previousIdentity)
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeKeyError, fmt.Sprintf("write imported public key: %v", err), err)
		}
	}
	if existing != nil && existing.ID != sshKey.ID {
		if err := s.repo.Delete(ctx, existing.ID); err != nil {
			return nil, fmt.Errorf("replace existing key record: %w", err)
		}
	}
	if err := s.repo.Upsert(ctx, sshKey); err != nil {
		return nil, fmt.Errorf("upsert key: %w", err)
	}

	return sshKey, nil
}

// GetPubkey returns the public key content for a key.
func (s *Service) GetPubkey(ctx context.Context, entity any) (string, error) {
	switch e := entity.(type) {
	case *model.SSHKeyItem:
		return readPubKeyFile(e.PublicKeyPath)
	case string:
		resolver := NewResolver(s.repo)
		sshKey, err := resolver.Resolve(ctx, e)
		if err != nil {
			return "", err
		}
		return readPubKeyFile(sshKey.PublicKeyPath)
	default:
		return "", errs.New(errs.CodeKeyError, "Invalid key identifier")
	}
}

// GetPubkeys returns public key contents for multiple keys.
func (s *Service) GetPubkeys(ctx context.Context, keys any) ([]string, error) {
	switch k := keys.(type) {
	case []string:
		// Use ResolveMany to handle names, ID prefixes, and .pub file paths.
		resolver := NewResolver(s.repo)
		result, err := resolver.ResolveMany(ctx, k)
		if err != nil {
			return nil, err
		}
		if len(result.Errors) > 0 && len(result.Items) == 0 {
			return nil, errs.New(errs.CodeKeyError, result.Errors[0])
		}
		contents := make([]string, 0, len(result.Items))
		for _, key := range result.Items {
			content, err := readPubKeyFile(key.PublicKeyPath)
			if err != nil {
				return nil, err
			}
			contents = append(contents, content)
		}
		// If there were partial errors, log them but still return the content we have.
		for _, errMsg := range result.Errors {
			slog.Warn("SSH key resolution", "error", errMsg)
		}
		return contents, nil
	case []*model.SSHKeyItem:
		contents := make([]string, 0, len(k))
		for _, key := range k {
			content, err := readPubKeyFile(key.PublicKeyPath)
			if err != nil {
				return nil, err
			}
			contents = append(contents, content)
		}
		return contents, nil
	default:
		return nil, errs.New(errs.CodeKeyError, "invalid keys type: expected []string or []*SSHKeyItem")
	}
}

// List returns all keys in the cache, optionally verifying filesystem presence.
func (s *Service) List(ctx context.Context, verify bool) ([]*model.SSHKeyItem, error) {
	keys, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	if !verify {
		return keys, nil
	}

	var missingIDs []string
	for _, key := range keys {
		if _, err := os.Stat(key.PublicKeyPath); os.IsNotExist(err) {
			missingIDs = append(missingIDs, key.ID)
		}
	}

	if len(missingIDs) > 0 {
		if err := s.repo.UpdateManyIsPresent(ctx, missingIDs, false); err != nil {
			return nil, err
		}
		keys, err = s.repo.List(ctx)
		if err != nil {
			return nil, err
		}
	}

	return keys, nil
}

// SetDefaults sets multiple keys as default.
// Does NOT clear other defaults.
func (s *Service) SetDefaults(ctx context.Context, keys []*model.SSHKeyItem) error {
	for _, k := range keys {
		if err := s.repo.SetDefault(ctx, k.ID); err != nil {
			return err
		}
	}

	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = k.Name
	}
	slog.Info("Set default SSH keys", "names", strings.Join(names, ", "))
	return nil
}

// ClearDefaultKeys clears all default SSH keys.
func (s *Service) ClearDefaultKeys(ctx context.Context) error {
	slog.Info("Cleared default SSH keys")
	return s.repo.ClearDefaults(ctx)
}
