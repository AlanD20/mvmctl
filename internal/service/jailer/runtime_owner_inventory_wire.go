package jailer

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
)

// RuntimeOwnerInventoryAction discovers only the authenticated caller's running VMs.
const RuntimeOwnerInventoryAction = "jailer-runtime-owner-inventory"

// This fits below both the wire array limit and the frame byte limit (35 bytes per canonical VM ID).
const runtimeOwnerInventoryPageSize = 1000

// RuntimeOwnerInventoryRequest starts at the beginning or resumes after a running VM in the same observed set.
type RuntimeOwnerInventoryRequest struct {
	AfterVMID string `json:"after_vm_id,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

// Validate requires both continuation fields or neither.
func (request RuntimeOwnerInventoryRequest) Validate() error {
	if request.AfterVMID == "" && request.Digest == "" {
		return nil
	}
	if !vmIDPattern.MatchString(request.AfterVMID) || !isCanonicalManagedResourceID(request.Digest, sha256.Size*2) {
		return instanceValidationError("runtime owner inventory continuation is invalid")
	}
	return nil
}

// RuntimeOwnerInventoryResult is one page of running IDs in canonical order.
// Every page requires a successful observation of all caller-owned runtime records.
type RuntimeOwnerInventoryResult struct {
	VMIDs  []string `json:"vm_ids"`
	Digest string   `json:"digest"`
	More   bool     `json:"more"`
}

// Validate requires a bounded, advancing page from the same running set.
// The client also checks the digest over the concatenated pages before returning the complete list.
func (result RuntimeOwnerInventoryResult) Validate(request RuntimeOwnerInventoryRequest) error {
	if result.VMIDs == nil || len(result.VMIDs) > runtimeOwnerInventoryPageSize ||
		result.More && len(result.VMIDs) != runtimeOwnerInventoryPageSize ||
		request.AfterVMID != "" && len(result.VMIDs) == 0 {
		return runtimeStatusUnavailableError("", "runtime owner inventory page is incomplete or oversized", nil)
	}
	if !isCanonicalManagedResourceID(result.Digest, sha256.Size*2) {
		return runtimeStatusUnavailableError("", "runtime owner inventory digest is invalid", nil)
	}
	if request.Digest != "" && result.Digest != request.Digest {
		return runtimeStatusUnavailableError("", "running VM inventory changed during observation; retry", nil)
	}
	previous := request.AfterVMID
	for _, id := range result.VMIDs {
		if !vmIDPattern.MatchString(id) || id <= previous {
			return runtimeStatusUnavailableError("", "runtime owner inventory IDs are not canonical and advancing", nil)
		}
		previous = id
	}
	return nil
}

// Canonical VM IDs have a fixed width, so their ordered concatenation has an unambiguous digest.
func runtimeOwnerInventoryDigest(ids []string) string {
	digest := sha256.New()
	for _, id := range ids {
		_, _ = io.WriteString(digest, id)
	}
	return hex.EncodeToString(digest.Sum(nil))
}
