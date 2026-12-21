package key

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/crypto/ssh"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/pkg/errs"
)

// readPubKeyFile reads and validates a public key file.
func readPubKeyFile(path string) (string, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", errs.New(errs.CodeKeyError, fmt.Sprintf("Public key file not found: %s", path))
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", errs.New(errs.CodeKeyError, fmt.Sprintf("Failed to read public key file: %v", err))
	}
	trimmed := strings.TrimSpace(string(content))
	if trimmed == "" {
		return "", errs.New(errs.CodeKeyError, fmt.Sprintf("Public key file is empty: %s", path))
	}
	return trimmed, nil
}

// checkDependencies checks that ssh-keygen is available.
func checkDependencies() error {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		return errs.New(errs.CodeKeyDependencyMissing,
			"ssh-keygen is not installed. Install openssh-client (apt install openssh-client / brew install openssh).")
	}
	return nil
}

// ReadSelectedPublicKeys reads the exact selected keys for guest provisioning.
func ReadSelectedPublicKeys(ctx context.Context, keys []*model.SSHKeyItem) ([]string, error) {
	contents := make([]string, 0, len(keys))
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		content, err := readPubKeyFile(k.PublicKeyPath)
		if err != nil {
			return nil, err
		}
		public, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(content))
		if err != nil || len(rest) != 0 || strings.ContainsAny(content, "\r\n") ||
			ssh.FingerprintSHA256(public) != k.ID {
			return nil, errs.New(errs.CodeKeyError, "selected public key differs from its catalog fingerprint",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(k.ID))
		}
		contents = append(contents, content)
	}
	return contents, nil
}

// computeFingerprint computes SHA256 fingerprint from public key content:
//
//	base64 decode key bytes → SHA256 → base64 encode (no padding) → "SHA256:..."
func computeFingerprint(pubKeyContent string) (string, error) {
	parts := strings.Fields(pubKeyContent)
	if len(parts) < 2 {
		return "", errs.New(errs.CodeKeyError, "Invalid public key format")
	}
	keyBytes, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", errs.New(errs.CodeKeyError, "Invalid public key format")
	}
	digest := sha256.Sum256(keyBytes)
	fp := base64.StdEncoding.EncodeToString(digest[:])
	// Remove trailing padding
	fp = strings.TrimRight(fp, "=")
	return "SHA256:" + fp, nil
}

// IsPrivateKey checks if content contains a PEM-encoded private key header.
func IsPrivateKey(content string) bool {
	return strings.Contains(content, "-----BEGIN") && strings.Contains(content, "PRIVATE KEY-----")
}

// ValidAlgorithms is the set of supported SSH key generation algorithms.
var ValidAlgorithms = map[string]bool{"ed25519": true, "rsa": true, "ecdsa": true}

// ParseAlgorithm extracts the algorithm (first field) from SSH public key content.
func ParseAlgorithm(pubKeyContent string) (string, error) {
	parts := strings.Fields(pubKeyContent)
	if len(parts) == 0 {
		return "", errs.New(errs.CodeKeyError, "Invalid public key format")
	}
	return parts[0], nil
}

// ParseComment extracts the comment (third+ field) from SSH public key content.
func ParseComment(pubKeyContent string) string {
	trimmed := strings.TrimSpace(pubKeyContent)
	fields := strings.Fields(trimmed)
	if len(fields) < 3 {
		return ""
	}
	// Split into at most 3 fields, preserving whitespace in the comment.
	pos := 0
	for range 2 {
		for pos < len(trimmed) && !unicode.IsSpace(rune(trimmed[pos])) {
			pos++
		}
		for pos < len(trimmed) && unicode.IsSpace(rune(trimmed[pos])) {
			pos++
		}
	}
	return trimmed[pos:]
}

// CreateParams holds parameters for key generation.
type CreateParams struct {
	Managed    bool
	Name       string
	Algorithm  string
	Bits       int
	Comment    string
	OutputDir  string
	Overwrite  bool
	SetDefault bool
}

// generateKeypair generates an SSH key pair using ssh-keygen subprocess.
func generateKeypair(
	ctx context.Context,
	privateKeyPath, pubKeyPath, comment, algorithm string,
	bits int,
) (string, error) {
	args := []string{"-t", algorithm, "-f", privateKeyPath, "-N", "", "-C", comment}
	if algorithm == "rsa" {
		if bits <= 0 {
			bits = 4096
		}
		args = append(args, "-b", strconv.Itoa(bits))
	}
	result, err := system.DefaultRunner.Run(
		ctx,
		append([]string{"ssh-keygen"}, args...),
		system.RunCmdOpts{Check: true, Capture: true},
	)
	if err != nil {
		return "", errs.New(errs.CodeKeyError, fmt.Sprintf("ssh-keygen failed: %s", strings.TrimSpace(result.Stderr)))
	}

	pubContent, err := os.ReadFile(pubKeyPath)
	if err != nil {
		return "", errs.New(errs.CodeKeyError, fmt.Sprintf("Failed to read generated public key: %v", err))
	}
	return strings.TrimSpace(string(pubContent)), nil
}
