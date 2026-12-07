package vm_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/key"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/errs"
)

func TestLaunchRegistrationAndKeyRetirementShareTheWriter(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	vms := vm.NewRepository(database)
	keys := key.NewRepository(database)
	const fingerprint = "SHA256:selected"
	selected := &model.SSHKeyItem{
		ID: fingerprint, Fingerprint: fingerprint, Name: "operator",
		PublicKeyPath: "/keys/operator.pub", IsPresent: true,
	}
	item := &model.VMItem{
		ID: "selected-vm", Name: "selected-vm", NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID: "image", KernelID: "kernel", BinaryID: "binary", Status: model.VMStatusRunning,
		SSHKeys: []string{fingerprint},
	}
	require.NoError(t, keys.Upsert(ctx, selected))
	require.NoError(t, keys.Retire(ctx, selected, nil))
	replacement := *selected
	replacement.ID, replacement.Fingerprint = "SHA256:replacement", "SHA256:replacement"
	require.NoError(t, keys.Upsert(ctx, &replacement))
	err = vms.CreateLaunched(ctx, item, acceptLaunchProjection)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMSSHKeyNotFound, errs.AsDomainError(err).Code)
	got, err := vms.Get(ctx, item.ID)
	require.NoError(t, err)
	require.Nil(t, got)

	require.NoError(t, keys.Retire(ctx, &replacement, nil))
	require.NoError(t, keys.Upsert(ctx, selected))
	require.NoError(t, vms.CreateLaunched(ctx, item, acceptLaunchProjection))
	removedFiles := false
	err = keys.Retire(ctx, selected, func(context.Context) error {
		removedFiles = true
		return nil
	})
	require.ErrorContains(t, err, "key is used by VM(s): selected-vm")
	assert.False(t, removedFiles, "a late VM reference must protect managed files")
	current, err := keys.Get(ctx, fingerprint)
	require.NoError(t, err)
	require.NotNil(t, current)
}

func TestRepository_PersistsJailerBinaryID(t *testing.T) {
	ctx := context.Background()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	repo := vm.NewRepository(database)
	limits, err := model.NewVMCgroupLimits(2, 512, model.VMCgroupPolicy{
		VMMHeadroomMiB: 128, CPUWeight: 100, PIDsMax: 256, SwapMaxBytes: 0,
	})
	require.NoError(t, err)
	item := &model.VMItem{
		ID: "0123456789abcdef0123456789abcdef", Name: "persisted-jailer", Status: model.VMStatusStopped,
		IPv4: "10.0.0.2", MAC: "02:00:00:00:00:02", NetworkPlacement: model.VMNetworkPlacementManaged,
		NetworkID: "network-id", TapDevice: "tap-test",
		ImageID: "image-id", KernelID: "kernel-id", BinaryID: "firecracker-id", JailerBinaryID: "jailer-id",
		ConfigPath: "/tmp/config.json", CloudInitMode: "off",
		VCPUCount: 2, MemSizeMiB: 512, DiskSizeMiB: 1024, RootfsPath: "/tmp/rootfs", RootfsSuffix: ".ext4",
		CgroupLimits: limits,
		CreatedAt:    "2026-08-09T00:00:00Z", UpdatedAt: "2026-08-09T00:00:00Z",
	}

	require.NoError(t, repo.Upsert(ctx, item))
	got, err := repo.Get(ctx, item.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "firecracker-id", got.BinaryID)
	assert.Equal(t, "jailer-id", got.JailerBinaryID)
	assert.Equal(t, item.CgroupLimits, got.CgroupLimits)
	serialized, err := json.Marshal(got)
	require.NoError(t, err)
	var publicVM map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(serialized, &publicVM))
	assert.NotContains(t, publicVM, "api_socket_path")

	item.CgroupLimits, err = model.NewVMCgroupLimits(4, 1024, model.VMCgroupPolicy{
		VMMHeadroomMiB: 64, CPUWeight: 500, PIDsMax: 512, SwapMaxBytes: int64(os.Getpagesize()),
	})
	require.NoError(t, err)
	require.NoError(t, repo.Upsert(ctx, item))
	updated, err := repo.Get(ctx, item.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, item.CgroupLimits, updated.CgroupLimits)

	byJailer, err := repo.FindByBinaryID(ctx, "jailer-id")
	require.NoError(t, err)
	require.Len(t, byJailer, 1)
	assert.Equal(t, item.ID, byJailer[0].ID)
	byBoth, err := repo.GetByBinaryIDs(ctx, []string{"firecracker-id", "jailer-id"})
	require.NoError(t, err)
	require.Len(t, byBoth, 1)
	assert.Equal(t, item.ID, byBoth[0].ID)
}

// A networkless VM has a genuine absent FK, while a managed VM still requires a real network row.
func TestRepositoryPersistsClosedVMNetworkPlacement(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, `
		INSERT INTO images (id,type,version,name,arch,path,fs_type,original_size,minimum_rootfs_size_mib,pulled_at)
		VALUES ('img','alpine','1','img','x86_64','/img','ext4',1,1,CURRENT_TIMESTAMP);
		INSERT INTO kernels (id,name,base_name,version,arch,type,path)
		VALUES ('kernel','kernel','kernel','1','x86_64','firecracker','/kernel');
		INSERT INTO binaries (id,type,architecture,version,full_version,path)
		VALUES ('fc','firecracker','x86_64','1','1','/fc');
		INSERT INTO networks (id,name,subnet,bridge,ipv4_gateway)
		VALUES ('net','net','10.0.0.0/24','mvm-net','10.0.0.1');
	`)
	require.NoError(t, err)
	repo := vm.NewRepository(database)
	managed := &model.VMItem{
		ID: "managed", Name: "managed", Status: model.VMStatusStopped,
		NetworkPlacement: model.VMNetworkPlacementManaged, NetworkID: "net",
		IPv4: "10.0.0.2", MAC: "02:00:00:00:00:02", TapDevice: "tap-managed",
		ImageID: "img", KernelID: "kernel", BinaryID: "fc", CloudInitMode: "off",
		ConfigPath: "/config", RootfsPath: "/rootfs", RootfsSuffix: ".ext4",
		VCPUCount: 1, MemSizeMiB: 128, DiskSizeMiB: 64,
	}
	require.NoError(t, repo.Upsert(ctx, managed))
	storedManaged, err := repo.Get(ctx, managed.ID)
	require.NoError(t, err)
	require.NotNil(t, storedManaged)
	managedPlacement := struct {
		Placement model.VMNetworkPlacement
		NetworkID model.VMNetworkID
		IPv4      string
		MAC       string
		TAP       string
	}{storedManaged.NetworkPlacement, storedManaged.NetworkID, storedManaged.IPv4, storedManaged.MAC, storedManaged.TapDevice}
	wantManaged := struct {
		Placement model.VMNetworkPlacement
		NetworkID model.VMNetworkID
		IPv4      string
		MAC       string
		TAP       string
	}{model.VMNetworkPlacementManaged, "net", "10.0.0.2", "02:00:00:00:00:02", "tap-managed"}
	if diff := cmp.Diff(wantManaged, managedPlacement); diff != "" {
		t.Errorf("managed placement mismatch (-want +got):\n%s", diff)
	}

	networkless := *managed
	networkless.ID, networkless.Name = "networkless", "networkless"
	networkless.NetworkPlacement = model.VMNetworkPlacementNetworkless
	networkless.NetworkID, networkless.IPv4, networkless.MAC, networkless.TapDevice = "", "", "", ""
	require.NoError(t, repo.Upsert(ctx, &networkless))
	got, err := repo.Get(ctx, networkless.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	wantPlacement := struct {
		Placement model.VMNetworkPlacement
		NetworkID model.VMNetworkID
		IPv4      string
		MAC       string
		TAP       string
	}{model.VMNetworkPlacementNetworkless, "", "", "", ""}
	gotPlacement := struct {
		Placement model.VMNetworkPlacement
		NetworkID model.VMNetworkID
		IPv4      string
		MAC       string
		TAP       string
	}{got.NetworkPlacement, got.NetworkID, got.IPv4, got.MAC, got.TapDevice}
	if diff := cmp.Diff(wantPlacement, gotPlacement); diff != "" {
		t.Errorf("networkless placement mismatch (-want +got):\n%s", diff)
	}
	var storedNetworkID sql.NullString
	require.NoError(t, database.GetContext(ctx, &storedNetworkID,
		"SELECT network_id FROM vm_instances WHERE id = ?", networkless.ID))
	assert.False(t, storedNetworkID.Valid, "networkless placement must store SQL NULL, not a fabricated network ID")

	invalid := map[string]struct {
		base    *model.VMItem
		change  func(*model.VMItem)
		wantErr string
	}{
		"networkless_with_network": {&networkless, func(item *model.VMItem) { item.NetworkID = "net" }, "CHECK"},
		"networkless_with_ipv4":    {&networkless, func(item *model.VMItem) { item.IPv4 = "10.0.0.3" }, "CHECK"},
		"networkless_with_mac": {
			&networkless,
			func(item *model.VMItem) { item.MAC = "02:00:00:00:00:03" },
			"CHECK",
		},
		"networkless_with_tap": {
			&networkless,
			func(item *model.VMItem) { item.TapDevice = "tap-invalid" },
			"CHECK",
		},
		"networkless_with_nocloud_net": {
			&networkless,
			func(item *model.VMItem) { item.CloudInitMode = "net" },
			"CHECK",
		},
		"managed_without_network": {managed, func(item *model.VMItem) { item.NetworkID = "" }, "CHECK"},
		"managed_without_ipv4":    {managed, func(item *model.VMItem) { item.IPv4 = "" }, "CHECK"},
		"managed_without_mac":     {managed, func(item *model.VMItem) { item.MAC = "" }, "CHECK"},
		"managed_with_foreign_network": {managed,
			func(item *model.VMItem) { item.NetworkID = "foreign" }, "FOREIGN KEY"},
	}
	for name, tc := range invalid {
		t.Run(name, func(t *testing.T) {
			item := *tc.base
			item.ID, item.Name = name, name
			tc.change(&item)
			err := repo.Upsert(ctx, &item)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			stored, readErr := repo.Get(ctx, item.ID)
			require.NoError(t, readErr)
			assert.Nil(t, stored)
		})
	}
}

func TestRepositoryFindBySSHKeyIDMatchesExactStoredValue(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	repo := vm.NewRepository(database)
	item := &model.VMItem{
		ID: "vm-id", Name: "test-vm", Status: model.VMStatusStopped,
		NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID:          "image-id", KernelID: "kernel-id", BinaryID: "firecracker-id",
		ConfigPath: "/config", CloudInitMode: "off", VCPUCount: 1, MemSizeMiB: 128, DiskSizeMiB: 64,
		RootfsPath: "/rootfs", RootfsSuffix: ".ext4",
		SSHKeys: []string{"testXkey", `old"key`, "SHA256:Reference"},
	}
	require.NoError(t, repo.Upsert(ctx, item))

	for _, tc := range []struct {
		selector string
		wantIDs  []string
	}{
		{selector: "test_key"},
		{selector: "SHA256:reference"},
		{selector: `old"key`, wantIDs: []string{"vm-id"}},
		{selector: "SHA256:Reference", wantIDs: []string{"vm-id"}},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			rows, err := repo.FindBySSHKeyID(ctx, tc.selector)
			require.NoError(t, err)
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			assert.Equal(t, tc.wantIDs, ids)
		})
	}
}

func TestRepositoryDeleteReleasesOnlyOwnedVolumes(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	repo := vm.NewRepository(database)
	item := &model.VMItem{ID: "target", Name: "target", NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID: "image", KernelID: "kernel", BinaryID: "binary", VolumeIDs: []string{"reassigned"}}
	require.NoError(t, repo.Create(ctx, item))
	_, err = database.ExecContext(ctx, `INSERT INTO volumes
		(id, name, size_bytes, cache_type, path, status, vm_id)
		VALUES ('unlisted', 'unlisted', 1, 'unsafe', '/owned', 'attached', 'target'),
		       ('reassigned', 'reassigned', 1, 'unsafe', '/other', 'attached', 'other')`)
	require.NoError(t, err)

	require.NoError(t, repo.Delete(ctx, item.ID))

	type volumeState struct {
		ID     string         `db:"id"`
		Status string         `db:"status"`
		Owner  sql.NullString `db:"vm_id"`
	}
	var volumes []volumeState
	require.NoError(t, database.SelectContext(ctx, &volumes, "SELECT id, status, vm_id FROM volumes ORDER BY id"))
	if diff := cmp.Diff([]volumeState{
		{ID: "reassigned", Status: "attached", Owner: sql.NullString{String: "other", Valid: true}},
		{ID: "unlisted", Status: "available"},
	}, volumes); diff != "" {
		t.Errorf("volume ownership after VM removal (-want +got):\n%s", diff)
	}
}

func TestRepositoryRecordLaunchPreservesCurrentVolumesAndCannotRecreateVM(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	repo := vm.NewRepository(database)
	item := &model.VMItem{ID: "vm", Name: "vm", NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID: "image", KernelID: "kernel", BinaryID: "binary", VolumeIDs: []string{"current"}}
	require.NoError(t, repo.Create(ctx, item))
	staleLaunch := *item
	staleLaunch.VolumeIDs = []string{"removed"}
	staleLaunch.Status, staleLaunch.PID = model.VMStatusRunning, 1234
	require.NoError(t, repo.RecordLaunch(ctx, &staleLaunch, acceptLaunchProjection))
	current, err := repo.Get(ctx, item.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, item.VolumeIDs, current.VolumeIDs)
	assert.Equal(t, model.VMStatusRunning, current.Status)
	assert.Equal(t, 1234, current.PID)

	require.NoError(t, repo.Delete(ctx, item.ID))
	require.Error(t, repo.RecordLaunch(ctx, &staleLaunch, acceptLaunchProjection))
	current, err = repo.Get(ctx, item.ID)
	require.NoError(t, err)
	assert.Nil(t, current)
}

func acceptLaunchProjection(context.Context) error { return nil }

func TestDelayedLaunchProjectionPreservesReplacement(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	repo := vm.NewRepository(database)
	firstStart := int64(11)
	first := &model.VMItem{ID: "vm", Name: "vm", NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID: "image", KernelID: "kernel", BinaryID: "binary", PID: 1234,
		ProcessStartTime: &firstStart, Status: model.VMStatusRunning}
	require.NoError(t, repo.CreateLaunched(ctx, first, acceptLaunchProjection))
	require.NoError(t, repo.UpdateStatus(ctx, first.ID, model.VMStatusStopped))

	replacementStart := int64(22)
	replacement := *first
	replacement.PID, replacement.ProcessStartTime = 2345, &replacementStart
	require.NoError(t, repo.RecordLaunch(ctx, &replacement, acceptLaunchProjection))
	staleReceipt := errors.New("the launch receipt has been replaced at root")
	require.ErrorIs(t, repo.RecordLaunch(ctx, first, func(ctx context.Context) error {
		return staleReceipt
	}), staleReceipt)

	current, err := repo.Get(ctx, replacement.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, replacement.Status, current.Status)
	assert.Equal(t, replacement.PID, current.PID)
	assert.Equal(t, replacement.ProcessStartTime, current.ProcessStartTime)
}
