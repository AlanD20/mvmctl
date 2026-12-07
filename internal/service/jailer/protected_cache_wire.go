package jailer

import "mvmctl/internal/lib/authorityfs"

// ProtectedCacheCleanAction retires only admitted empty protected parents in a selected cache.
const ProtectedCacheCleanAction = "jailer-protected-cache-clean"

// ProtectedCacheQuarantineDirectory is the fixed empty suffix removed by the ordinary caller.
const ProtectedCacheQuarantineDirectory = ".mvm-protected-retirement"

// ProtectedCacheCleanRequest binds a managed-cache locator to the caller's pinned directory.
type ProtectedCacheCleanRequest struct {
	CacheRoot        string                           `json:"cache_root"`
	ExpectedIdentity authorityfs.CacheCleanupIdentity `json:"expected_identity"`
}

// Validate requires the canonical managed-cache selector.
func (request ProtectedCacheCleanRequest) Validate() error {
	if !request.ExpectedIdentity.Valid() {
		return managedVMResourceValidationError("protected cache cleanup requires the pinned cache identity")
	}
	_, err := parseManagedCacheLocator(request.CacheRoot)
	return err
}

// ProtectedCacheCleanResult confirms store retirement; the caller removes the fixed empty quarantine.
type ProtectedCacheCleanResult struct {
	Cleaned bool `json:"cleaned"`
}

// Validate refuses an uncertain or incomplete cleanup acknowledgement.
func (result ProtectedCacheCleanResult) Validate() error {
	if !result.Cleaned {
		return managedVMResourceValidationError("protected cache cleanup is incomplete")
	}
	return nil
}
