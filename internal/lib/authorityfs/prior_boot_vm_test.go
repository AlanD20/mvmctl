package authorityfs

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/instancerecord"
)

// This record is written in the production schema-7 shape independently of
// Jailer's encoder, so a writer and reader cannot share the same field bug.
const priorBootSchemaSevenCleaning = `{"schema_version":7,"owner_uid":1000,` +
	`"vm_id":"0123456789abcdef0123456789abcdef","network_placement":"managed",` +
	`"lifecycle":"cleaning","retirement":"none","launch_generation":1,"cleanup_generation":1,"launch":{` +
	`"owner_gid":1001,"network_placement":"managed","execution_identity":{"uid":2000,"gid":2001},` +
	`"snapshot_id":"","cache_locator":"/home/caller/mvmctl",` +
	`"host_boot_id":"123e4567-e89b-42d3-a456-426614174001","pid":4242,"start_time_ticks":987654,` +
	`"relay":{"kind":"absent"},"managed_cache":{"device_major":8,"device_minor":1,"inode":12345,` +
	`"mount_identity":{"kind":"unique","id":67890}},` +
	`"release":{"version":"1.16.0","architecture":"x86_64",` +
	`"firecracker_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",` +
	`"jailer_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}}`

// A child chroots into real root-owned scratch so the actual fixed-path reader is
// tested without a path hook or changes to the host's retained instance authority.
func TestReadPriorBootRecordSharedStateBase(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned prior-boot record admission requires root")
	}
	const fixtureMarker = "MVM_TEST_PRIOR_BOOT_RECORD_ROOT"
	for name, tc := range map[string]struct {
		baseMode        os.FileMode
		instancesMode   os.FileMode
		recordMode      os.FileMode
		refused         bool
		mountCrossing   bool
		snapshotReceipt bool
	}{
		"safe_shared_base":         {baseMode: 0755, instancesMode: 0700, recordMode: 0600},
		"large_snapshot_receipt":   {baseMode: 0755, instancesMode: 0700, recordMode: 0600, snapshotReceipt: true},
		"writable_shared_base":     {baseMode: 0777, instancesMode: 0700, recordMode: 0600, refused: true},
		"nonprivate_instances":     {baseMode: 0700, instancesMode: 0755, recordMode: 0600, refused: true},
		"nonprivate_record":        {baseMode: 0700, instancesMode: 0700, recordMode: 0644, refused: true},
		"instances_mount_crossing": {baseMode: 0700, instancesMode: 0700, recordMode: 0600, mountCrossing: true},
	} {
		t.Run(name, func(t *testing.T) {
			if root := os.Getenv(fixtureMarker); root != "" {
				if tc.mountCrossing {
					// The child starts in its own mount namespace; propagation is
					// private before mounting anything, so no host mount is changed.
					require.NoError(t, unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""))
					instances := filepath.Join(root, "var/lib/mvmctl/instances")
					require.NoError(t, unix.Mount("tmpfs", instances, "tmpfs",
						unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC, "size=1m,mode=700"))
					require.NoError(t, os.Mkdir(filepath.Join(instances, "1000"), 0700))
					require.NoError(t, os.WriteFile(filepath.Join(instances,
						"1000/0123456789abcdef0123456789abcdef.json"), []byte(priorBootSchemaSevenCleaning), 0600))
				}
				require.NoError(t, unix.Chroot(root))
				require.NoError(t, os.Chdir("/"))
				key, err := NewVMKey("0123456789abcdef0123456789abcdef")
				require.NoError(t, err)
				got, err := readPriorBootRecord(t.Context(), 1000, key)
				if tc.mountCrossing {
					assert.ErrorIs(t, err, unix.EXDEV)
					return
				}
				if tc.refused {
					assert.ErrorContains(t, err, "metadata is not admitted")
					return
				}
				if !assert.NoError(t, err) {
					return
				}
				assert.Equal(t, "0123456789abcdef0123456789abcdef", got.VMID)
				assert.Equal(t, instancerecord.Cleaning, got.Lifecycle)
				assert.Equal(t, uint64(1), got.CleanupGeneration)
				return
			}
			root := t.TempDir()
			instances := filepath.Join(root, "var/lib/mvmctl/instances")
			require.NoError(t, os.MkdirAll(filepath.Join(instances, "1000"), 0700))
			require.NoError(t, os.Chmod(filepath.Dir(instances), tc.baseMode))
			require.NoError(t, os.Chmod(instances, tc.instancesMode))
			recordPath := filepath.Join(instances, "1000/0123456789abcdef0123456789abcdef.json")
			raw := priorBootSchemaSevenCleaning
			if tc.snapshotReceipt {
				raw = priorBootSnapshotFixture(strings.Repeat("A", instancerecord.MaxRecordBytes))
				require.Greater(t, len(raw), instancerecord.MaxRecordBytes)
			}
			require.NoError(t, os.WriteFile(recordPath, []byte(raw), tc.recordMode))
			require.NoError(t, os.Chmod(recordPath, tc.recordMode))
			command := exec.CommandContext(t.Context(), os.Args[0],
				"-test.run=^TestReadPriorBootRecordSharedStateBase$/^"+name+"$", "-test.v")
			command.Env = append(os.Environ(), fixtureMarker+"="+root)
			if tc.mountCrossing {
				command.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS}
			}
			output, err := command.CombinedOutput()
			assert.NoError(t, err, "%s", output)
		})
	}
}

func TestDecodePriorBootSchemaSevenCleaning(t *testing.T) {
	t.Parallel()
	key, err := NewVMKey("0123456789abcdef0123456789abcdef")
	require.NoError(t, err)

	withOutputs := strings.Replace(priorBootSchemaSevenCleaning,
		`"snapshot_id":""`,
		`"snapshot_id":"","output_identity":{"log":{"device":71,"inode":72},`+
			`"metrics":{"device":73,"inode":74}}`, 1)
	for name, tc := range map[string]struct {
		raw       string
		placement string
		outputs   bool
	}{
		"cleaning_from_managed_launch": {raw: priorBootSchemaSevenCleaning, placement: "managed"},
		"cleaning_from_networkless_launch": {
			raw: strings.ReplaceAll(priorBootSchemaSevenCleaning, `"network_placement":"managed"`,
				`"network_placement":"networkless"`),
			placement: "networkless",
		},
		"cleaning_with_output_identity": {raw: withOutputs, placement: "managed", outputs: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := instancerecord.DecodeCleaning([]byte(tc.raw), 1000, key.value)
			require.NoError(t, err)
			assert.Equal(t, uint32(7), got.SchemaVersion)
			assert.Equal(t, uint32(1000), got.OwnerUID)
			assert.Equal(t, key.value, got.VMID)
			assert.Equal(t, tc.placement, string(got.NetworkPlacement))
			assert.Equal(t, tc.placement, string(got.Launch.NetworkPlacement))
			assert.Equal(t, instancerecord.Cleaning, got.Lifecycle)
			assert.Equal(t, uint64(1), got.LaunchGeneration)
			assert.Equal(t, uint64(1), got.CleanupGeneration)
			assert.Equal(t, "123e4567-e89b-42d3-a456-426614174001", got.Launch.HostBootID)
			assert.Equal(t, "/home/caller/mvmctl", got.Launch.CacheLocator)
			assert.Equal(t, instancerecord.ExecutionIdentity{UID: 2000, GID: 2001}, got.Launch.ExecutionIdentity)
			if tc.outputs {
				require.NotNil(t, got.Launch.OutputIdentity)
				assert.Equal(t, instancerecord.ObjectIdentity{Device: 71, Inode: 72}, got.Launch.OutputIdentity.Log)
				assert.Equal(
					t,
					&instancerecord.ObjectIdentity{Device: 73, Inode: 74},
					got.Launch.OutputIdentity.Metrics,
				)
			} else {
				assert.Nil(t, got.Launch.OutputIdentity)
			}
			assert.Nil(t, got.Active)
		})
	}
}

func TestDecodePriorBootSchemaSevenCleaningFromActive(t *testing.T) {
	t.Parallel()
	key, err := NewVMKey("0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	const active = `{"user_ids":{"real":2000,"effective":2000,"saved":2000,"filesystem":2000},` +
		`"group_ids":{"real":2001,"effective":2001,"saved":2001,"filesystem":2001},` +
		`"supplementary_groups":[],"mount_namespace":{"device":41,"inode":42},` +
		`"jail_root":{"device":43,"inode":44},` +
		`"executable":{"device":45,"inode":46,"size_bytes":120,"mode":33261,"uid":0,"gid":0,"links":1,` +
		`"manifest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},` +
		`"relay":{"kind":"absent"}}`
	const presentRelay = `{"kind":"present","lifecycle":"running",` +
		`"user_ids":{"real":1000,"effective":1000,"saved":1000,"filesystem":1000},` +
		`"group_ids":{"real":1001,"effective":1001,"saved":1001,"filesystem":1001},` +
		`"supplementary_groups":[],"mount_namespace":{"device":51,"inode":52},` +
		`"root":{"device":53,"inode":54},` +
		`"executable":{"device":55,"inode":56,"size_bytes":120,"mode":33261,"uid":0,"gid":0,"links":1,` +
		`"sha256":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}}`
	for _, lifecycle := range []string{"absent", "running", "stopping", "stopped"} {
		t.Run(lifecycle, func(t *testing.T) {
			launchRaw, activeRaw := priorBootSchemaSevenCleaning, active
			if lifecycle != "absent" {
				launchRaw = strings.Replace(launchRaw, `"relay":{"kind":"absent"}`,
					`"relay":{"kind":"present","pid":4243,"start_time_ticks":987655}`, 1)
				relayRaw := strings.Replace(presentRelay, `"lifecycle":"running"`,
					`"lifecycle":"`+lifecycle+`"`, 1)
				activeRaw = strings.Replace(activeRaw, `{"kind":"absent"}`, relayRaw, 1)
			}
			raw := strings.TrimSuffix(launchRaw, "}") + `,"active":` + activeRaw + "}"
			got, err := instancerecord.DecodeCleaning([]byte(raw), 1000, key.value)
			require.NoError(t, err)
			assert.Equal(t, uint32(7), got.SchemaVersion)
			require.NotNil(t, got.Active)
			assert.Equal(t, instancerecord.ObjectIdentity{Device: 43, Inode: 44}, got.Active.JailRoot)
			if lifecycle == "absent" {
				assert.Nil(t, got.Active.Relay.Lifecycle)
				return
			}
			require.NotNil(t, got.Active.Relay.Lifecycle)
			assert.Equal(t, lifecycle, string(*got.Active.Relay.Lifecycle))
		})
	}
}

func TestDecodePriorBootRecordRejectsInvalidBinding(t *testing.T) {
	t.Parallel()
	key, err := NewVMKey("0123456789abcdef0123456789abcdef")
	require.NoError(t, err)

	tests := map[string]string{
		"legacy_schema": strings.Replace(priorBootSchemaSevenCleaning, `"schema_version":7`, `"schema_version":6`, 1),
		"future_schema": strings.Replace(priorBootSchemaSevenCleaning, `"schema_version":7`, `"schema_version":8`, 1),
		"wrong_owner":   strings.Replace(priorBootSchemaSevenCleaning, `"owner_uid":1000`, `"owner_uid":2000`, 1),
		"wrong_vm": strings.Replace(priorBootSchemaSevenCleaning,
			`"0123456789abcdef0123456789abcdef"`, `"0123456789abcdef0123456789abcdee"`, 1),
		"wrong_generation": strings.Replace(priorBootSchemaSevenCleaning, `"cleanup_generation":1`,
			`"cleanup_generation":2`, 1),
		"not_cleaning": strings.Replace(
			priorBootSchemaSevenCleaning,
			`"lifecycle":"cleaning"`,
			`"lifecycle":"launching"`,
			1,
		),
		"missing_retirement": strings.Replace(priorBootSchemaSevenCleaning, `"retirement":"none",`, "", 1),
		"unknown_retirement": strings.Replace(
			priorBootSchemaSevenCleaning,
			`"retirement":"none"`,
			`"retirement":"unknown"`,
			1,
		),
		"completed_retirement": strings.Replace(priorBootSchemaSevenCleaning,
			`"retirement":"none"`, `"retirement":"complete"`, 1),
		"unexpected_stopped_release": strings.Replace(priorBootSchemaSevenCleaning, `"launch":`,
			`"stopped_release":{},"launch":`, 1),
		"unknown_nested_field": strings.Replace(priorBootSchemaSevenCleaning, `"execution_identity":{"uid":`,
			`"execution_identity":{"future":1,"uid":`, 1),
		"null_nested_object": strings.Replace(
			priorBootSchemaSevenCleaning,
			`"execution_identity":{"uid":2000,"gid":2001}`,
			`"execution_identity":null`,
			1,
		),
		"bad_boot_id": strings.Replace(priorBootSchemaSevenCleaning, `123e4567-e89b-42d3-a456-426614174001`,
			`00000000-0000-0000-0000-000000000000`, 1),
		"unknown_record_field": strings.Replace(priorBootSchemaSevenCleaning, `"lifecycle":"cleaning"`,
			`"future":1,"lifecycle":"cleaning"`, 1),
		"unknown_launch_field": strings.Replace(priorBootSchemaSevenCleaning, `"cache_locator":`,
			`"future":1,"cache_locator":`, 1),
		"placement_mismatch": strings.Replace(priorBootSchemaSevenCleaning,
			`"owner_gid":1001,"network_placement":"managed"`,
			`"owner_gid":1001,"network_placement":"networkless"`, 1),
		"missing_execution_identity": strings.Replace(priorBootSchemaSevenCleaning,
			`"execution_identity":{"uid":2000,"gid":2001},`, "", 1),
		"missing_cache_locator": strings.Replace(priorBootSchemaSevenCleaning,
			`"cache_locator":"/home/caller/mvmctl",`, "", 1),
		"duplicate_boot_id": strings.Replace(priorBootSchemaSevenCleaning, `"host_boot_id":`,
			`"host_boot_id":"123e4567-e89b-42d3-a456-426614174002","host_boot_id":`, 1),
		"case_folded_field": strings.Replace(priorBootSchemaSevenCleaning, `"host_boot_id":`, `"HOST_BOOT_ID":`, 1),
		"trailing_value":    priorBootSchemaSevenCleaning + ` {}`,
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := instancerecord.DecodeCleaning([]byte(raw), 1000, key.value)
			assert.Error(t, err)
		})
	}
}

func TestDecodePriorBootSnapshotReceiptBounds(t *testing.T) {
	t.Parallel()
	key, err := NewVMKey("0123456789abcdef0123456789abcdef")
	require.NoError(t, err)

	maxReceipt := base64.RawStdEncoding.EncodedLen(instancerecord.SnapshotRestoreReceiptMaxBytes)
	withReceipt := priorBootSnapshotFixture(strings.Repeat("A", maxReceipt))
	got, err := instancerecord.DecodeCleaning([]byte(withReceipt), 1000, key.value)
	require.NoError(t, err)
	assert.Len(t, got.Launch.SnapshotRestoreReceipt, maxReceipt)

	for name, raw := range map[string]string{
		"record_too_large_without_receipt": priorBootSchemaSevenCleaning + strings.Repeat(" ", instancerecord.MaxRecordBytes),
		"receipt_too_large":                priorBootSnapshotFixture(strings.Repeat("A", maxReceipt+1)),
		"record_too_large_with_receipt":    withReceipt + strings.Repeat(" ", instancerecord.MaxSnapshotRecordBytes-len(withReceipt)+1),
		"receipt_without_snapshot":         strings.Replace(withReceipt, strings.Repeat("a", 64), "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := instancerecord.DecodeCleaning([]byte(raw), 1000, key.value)
			assert.Error(t, err)
		})
	}
}

func priorBootSnapshotFixture(receipt string) string {
	return strings.Replace(priorBootSchemaSevenCleaning, `"snapshot_id":""`,
		`"snapshot_id":"`+strings.Repeat("a", 64)+`","snapshot_restore_receipt":"`+receipt+`"`, 1)
}
