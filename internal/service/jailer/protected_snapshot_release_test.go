package jailer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

func TestReleaseSnapshotStoreExactAuthority(t *testing.T) {
	requireReleaseSnapshotRoot(t)
	tests := []struct {
		name       string
		edit       func(*releaseIdentity)
		state      string
		wantErr    error
		referenced bool
	}{
		{name: "full snapshot retains exact pair", state: "full", referenced: true},
		{name: "disk snapshot retains exact pair", referenced: true},
		{name: "held entry refuses", state: "held", wantErr: unix.EWOULDBLOCK},
		{name: "interrupted capture refuses", state: "interrupted", wantErr: unix.ENOENT},
		{name: "removed entry leaves no reference", state: "removed"},
		{name: "another version", edit: func(id *releaseIdentity) { id.version = "1.16.2" }},
		{name: "another architecture", edit: func(id *releaseIdentity) { id.architecture = "aarch64" }},
		{
			name: "other Firecracker bytes",
			edit: func(id *releaseIdentity) { id.firecrackerSHA256 = strings.Repeat("1", 64) },
		},
		{name: "other Jailer bytes", edit: func(id *releaseIdentity) { id.jailerSHA256 = strings.Repeat("1", 64) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := openProtectedBranchTestFD(t, t.TempDir())
			locks, err := openProtectedDirectory(t.Context(), root, protectedSnapshotLockDirectory, true, true)
			require.NoError(t, err)
			data, err := openProtectedDirectory(t.Context(), root, "snapshots", true, true)
			require.NoError(t, err)
			store := &protectedSnapshotStoreLease{fd: data, lockAuthorityFD: locks, retained: []int{root, locks, data}}
			t.Cleanup(func() { require.NoError(t, store.Release(context.Background())) })
			seedReleaseSnapshot(t, store, 1000, tc.state)
			id := snapshotTestRelease()
			if tc.edit != nil {
				tc.edit(&id)
			}
			err = requireProtectedSnapshotStoreReferencesAbsent(
				t.Context(), store, 1000, protectedSnapshotDependency{release: id},
			)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				return
			}
			if tc.referenced {
				assertReleaseSnapshotConflict(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestNetworkSnapshotCensusMatchesExactProtectedNetwork(t *testing.T) {
	requireReleaseSnapshotRoot(t)
	ctx := t.Context()
	policy := instanceAuthorityPolicy{rootPath: t.TempDir()}
	cachePolicy := managedCachePolicy{rootPath: policy.rootPath}
	_, store := newReleaseSnapshotCache(t, cachePolicy, 1000, "source", "snapshots")
	seedReleaseSnapshot(t, store, 1000, "")
	_, otherOwner := newReleaseSnapshotCache(t, cachePolicy, 1001, "other-owner", "snapshots")
	seedReleaseSnapshot(t, otherOwner, 1001, "")

	// No instance or caller snapshot rows exist; the immutable capture is the sole dependency.
	networkID := strings.Repeat("b", 64)
	err := requireNetworkSnapshotReferencesAbsent(ctx, policy, 1000, networkID)
	var domain *errs.DomainError
	require.ErrorAs(t, err, &domain)
	require.Equal(t, errs.CodeNetworkRemoveFailed, domain.Code)
	require.Equal(t, errs.ClassConflict, domain.Class)

	require.NoError(t, requireNetworkSnapshotReferencesAbsent(ctx, policy, 1000, strings.Repeat("a", 64)))
	require.NoError(t, removeSnapshotFromStore(ctx, store, strings.Repeat("f", 64)))
	assert.NoError(t, requireNetworkSnapshotReferencesAbsent(ctx, policy, 1000, networkID))
	assert.ErrorAs(t, requireNetworkSnapshotReferencesAbsent(ctx, policy, 1001, networkID), &domain)
}

func TestReleaseSnapshotCensusWithOfflineAnchors(t *testing.T) {
	requireReleaseSnapshotRoot(t)
	tests := []struct {
		name    string
		phase   string
		edit    func(*protectedBackingAnchor)
		wantErr string
	}{
		{name: "offline active cache refuses", wantErr: "open managed cache component offline"},
		{name: "offline incomplete retirement refuses", phase: "removing", wantErr: "retirement is incomplete"},
		{name: "offline valid terminal cache is skipped", phase: "removed"},
		{name: "offline terminal cache with missing quarantine refuses", phase: "removed",
			edit: func(record *protectedBackingAnchor) { record.Retirement.Quarantine = nil }, wantErr: "quarantine"},
		{
			name:    "offline terminal cache with changed lock authority refuses",
			phase:   "removed",
			edit:    func(record *protectedBackingAnchor) { record.SnapshotLocks.Inode++ },
			wantErr: "lock authority changed",
		},
		{name: "conflicting anchor identity refuses", phase: "removed",
			edit: func(record *protectedBackingAnchor) { record.Owner++ }, wantErr: "conflicts with recorded identity"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			anchorPath := filepath.Join(root, "var/lib/mvmctl/protected-backing/1000/1-2-3")
			require.NoError(t, os.MkdirAll(anchorPath, 0700))
			anchor := openProtectedBranchTestFD(t, anchorPath)
			t.Cleanup(func() { require.NoError(t, unix.Close(anchor)) })
			locks, err := openProtectedDirectory(t.Context(), anchor, protectedSnapshotLockDirectory, true, true)
			require.NoError(t, err)
			identity, err := protectedIdentity(locks)
			require.NoError(t, err)
			require.NoError(t, unix.Close(locks))
			record := protectedBackingAnchor{
				Version: protectedStoreLayoutVersion, Owner: 1000, OwnerGID: 1000, Locator: "/offline",
				Cache: protectedBackingCache{Major: 1, Minor: 2, Inode: 3}, Store: protectedBackingIdentity{Inode: 4},
				SnapshotLocks: identity,
			}
			if tc.phase != "" {
				record.Retirement = &protectedCacheRetirement{
					Phase: tc.phase, Quarantine: &protectedBackingIdentity{Inode: 5},
				}
			}
			if tc.edit != nil {
				tc.edit(&record)
			}
			require.NoError(t, writeProtectedRecord(t.Context(), anchor, "store.json", record))
			err = requireReleaseSnapshotReferencesAbsent(
				t.Context(),
				instanceAuthorityPolicy{rootPath: root},
				snapshotTestRelease(),
			)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestReleaseSnapshotCensusRequiresProofOfMissingRecord(t *testing.T) {
	requireReleaseSnapshotRoot(t)
	stub := filepath.Join(protectedBackingRootfs, strings.Repeat("a", 32))
	tests := []struct {
		leaf    string
		wantErr string
	}{
		{leaf: "lock"},
		{leaf: filepath.Join(stub, "lock")},
		{leaf: filepath.Join(stub, "record.json"), wantErr: "retains backing authority"},
		{leaf: "store.json.next", wantErr: "retains authority state"},
		{leaf: "snapshot-locks", wantErr: "retains authority state"},
	}
	for _, tc := range tests {
		t.Run(tc.leaf, func(t *testing.T) {
			root := t.TempDir()
			anchor := filepath.Join(root, "var/lib/mvmctl/protected-backing/1000/1-2-3")
			require.NoError(t, os.MkdirAll(filepath.Join(anchor, filepath.Dir(tc.leaf)), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(anchor, "store-use.lock"), nil, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(anchor, tc.leaf), nil, 0600))
			err := requireReleaseSnapshotReferencesAbsent(t.Context(), instanceAuthorityPolicy{rootPath: root},
				snapshotTestRelease())
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestReleaseSnapshotCensusCrossCache(t *testing.T) {
	requireReleaseSnapshotRoot(t)
	for _, state := range []string{"matches in another owner", "no branch", "missing prior branch", "replaced cache"} {
		t.Run(state, func(t *testing.T) {
			policy := managedCachePolicy{rootPath: t.TempDir(), trustedUID: 0}
			newReleaseSnapshotCache(t, policy, 1000, "first", "volume-removals")
			branch := "snapshots"
			if state == "no branch" {
				branch = "volume-removals"
			}
			cache, store := newReleaseSnapshotCache(t, policy, 1001, "second", branch)
			if branch == "snapshots" {
				entryState := ""
				if state == "missing prior branch" {
					entryState = "removed"
				}
				seedReleaseSnapshot(t, store, 1001, entryState)
			}
			if state == "missing prior branch" {
				path := filepath.Join(policy.rootPath, "second", protectedBackingDirectory, "snapshots")
				require.NoError(t, os.Remove(path))
			}
			if state == "replaced cache" {
				path := filepath.Join(policy.rootPath, "second")
				require.NoError(t, os.Rename(path, path+"-old"))
				require.NoError(t, os.Mkdir(path, 0700))
				require.NoError(t, os.Chown(path, int(cache.ownerUID), int(cache.ownerGID)))
			}
			err := requireReleaseSnapshotReferencesAbsent(
				t.Context(),
				instanceAuthorityPolicy{rootPath: policy.rootPath},
				snapshotTestRelease(),
			)
			switch state {
			case "matches in another owner":
				assertReleaseSnapshotConflict(t, err)
			case "missing prior branch":
				assert.ErrorContains(t, err, "branch is missing after use")
			case "replaced cache":
				assert.ErrorContains(t, err, "cache identity changed")
			default:
				assert.NoError(t, err)
			}
		})
	}
}

func requireReleaseSnapshotRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("snapshot metadata requires root within a disposable test environment")
	}
}

func snapshotTestRelease() releaseIdentity {
	return releaseIdentity{
		version: infra.QualifiedVMLaunchFirecrackerVersion, architecture: "x86_64",
		firecrackerSHA256: strings.Repeat("d", 64), jailerSHA256: strings.Repeat("e", 64),
	}
}

func assertReleaseSnapshotConflict(t *testing.T, err error) {
	t.Helper()
	var domain *errs.DomainError
	if assert.ErrorAs(t, err, &domain) {
		assert.Equal(t, errs.CodeVMStateInvalid, domain.Code)
		assert.Equal(t, errs.ClassConflict, domain.Class)
	}
}

func newReleaseSnapshotCache(
	t *testing.T, policy managedCachePolicy, owner uint32, leaf, branch string,
) (*managedCacheLease, *protectedSnapshotStoreLease) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(policy.rootPath, "var/lib/mvmctl"), 0700))
	path := filepath.Join(policy.rootPath, leaf)
	require.NoError(t, os.Mkdir(path, 0700))
	if err := os.Chown(path, int(owner), int(owner)); errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) {
		t.Skip("active cache fixture requires a disposable root environment with mapped operator identities")
	} else {
		require.NoError(t, err)
	}
	locator, err := parseManagedCacheLocator("/" + leaf)
	require.NoError(t, err)
	cache, err := pinManagedCache(
		t.Context(),
		realManagedCacheDeps(),
		policy,
		instanceCaller{uid: owner, gid: owner},
		locator,
	)
	require.NoError(t, err, "operator "+strconv.FormatUint(uint64(owner), 10))
	t.Cleanup(func() { require.NoError(t, cache.Release(context.Background())) })
	store, _, err := tryOpenProtectedStoreBranchAt(t.Context(), policy, cache, branch, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Release(context.Background())) })
	return cache, store
}

func seedReleaseSnapshot(t *testing.T, store *protectedSnapshotStoreLease, owner uint32, state string) {
	t.Helper()
	snapshotID := strings.Repeat("f", 64)
	entry, err := lockSnapshotStoreEntry(t.Context(), store, snapshotID, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, entry.Release(context.Background())) })
	if state == "held" {
		return
	}
	if state != "interrupted" {
		source := testManagedLaunchDeviceAuthority()
		source.OwnerUID = owner
		source.Release.Version = infra.QualifiedVMLaunchFirecrackerVersion
		source.Config.MachineConfig.MemSizeMiB = 128
		for _, binding := range []*protectedBackingBinding{&source.Rootfs, &source.KernelBacking} {
			binding.ownerUID = owner
			binding.cacheIdentity.inode = 11
			binding.identity = managedVMConfigStat{
				inode: 12, mode: unix.S_IFREG | 0400, nlink: 1, size: binding.bytes,
			}
		}
		record := snapshotCaptureRecord{Schema: 1, SnapshotID: snapshotID, OwnerUID: owner,
			Mode: "disks", Source: source, Artifacts: []snapshotArtifact{
				{Name: "rootfs.img", Bytes: source.Rootfs.bytes, Inode: 13, SHA256: strings.Repeat("1", 64)},
				{Name: "kernel", Bytes: source.KernelBacking.bytes, Inode: 14, SHA256: strings.Repeat("2", 64)},
			}}
		if state == "full" {
			record.Mode = "full"
			record.Artifacts = append(record.Artifacts,
				snapshotArtifact{Name: "memory", Bytes: 128 << 20, Inode: 15, SHA256: strings.Repeat("3", 64)},
				snapshotArtifact{Name: "vmstate", Bytes: 1, Inode: 16, SHA256: strings.Repeat("4", 64)})
		}
		require.NoError(t, entry.publish(t.Context(), record))
	}
	if state == "removed" {
		require.NoError(t, entry.remove(t.Context()))
	}
	require.NoError(t, entry.Release(t.Context()))
}

func TestReleaseSnapshotBranchAbsenceRequiresUnusedAuthority(t *testing.T) {
	requireReleaseSnapshotRoot(t)
	for _, state := range []string{"unused", "permanent locks", "missing store"} {
		t.Run(state, func(t *testing.T) {
			policy := managedCachePolicy{rootPath: t.TempDir(), trustedUID: 0}
			require.NoError(t, os.MkdirAll(filepath.Join(policy.rootPath, "var/lib/mvmctl"), 0700))
			path := filepath.Join(policy.rootPath, "cache")
			require.NoError(t, os.Mkdir(path, 0700))
			fd := openProtectedBranchTestFD(t, path)
			identity, err := protectedIdentity(fd)
			require.NoError(t, err)
			locator, err := parseManagedCacheLocator("/cache")
			require.NoError(t, err)
			cache := &managedCacheLease{cacheFD: fd, ownerUID: 1000, ownerGID: 1000, locator: locator,
				identity: managedCacheIdentity{deviceMajor: unix.Major(identity.Device),
					deviceMinor: unix.Minor(identity.Device), inode: identity.Inode},
				deps: realManagedCacheDeps(), configDeps: realManagedFirecrackerConfigDeps(), retained: []int{fd}}
			t.Cleanup(func() { require.NoError(t, cache.Release(context.Background())) })
			branch := "volume-removals"
			if state == "permanent locks" {
				branch = "snapshots"
			}
			store, _, err := tryOpenProtectedStoreBranchAt(t.Context(), policy, cache, branch, true)
			require.NoError(t, err)
			if state == "permanent locks" {
				seedReleaseSnapshot(t, store, 1000, "removed")
				require.NoError(t, os.Remove(filepath.Join(path, protectedBackingDirectory, "snapshots")))
			}
			require.NoError(t, store.Release(t.Context()))
			if state == "missing store" {
				storePath := filepath.Join(path, protectedBackingDirectory)
				require.NoError(t, os.Rename(storePath, storePath+"-offline"))
			}
			_, _, err = tryOpenProtectedStoreBranchAt(t.Context(), policy, cache, "snapshots", false)
			switch state {
			case "unused":
				assert.ErrorIs(t, err, errProtectedSnapshotBranchAbsent)
			case "permanent locks":
				assert.ErrorContains(t, err, "branch is missing after use")
			default:
				assert.ErrorIs(t, err, unix.ENOENT)
				assert.NotErrorIs(t, err, errProtectedSnapshotBranchAbsent)
			}
		})
	}
}
