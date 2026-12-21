package jailer

import (
	"math"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/instancerecord"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

const (
	testAuthorityUID = uint32(1000)
	testAuthorityGID = uint32(1001)
	testExecutionUID = uint32(2000)
	testExecutionGID = uint32(2001)
	testReleaseHash  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testJailerHash   = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	testRelayHash    = "1111111111111111111111111111111111111111111111111111111111111111"
)

func TestInstanceAuthorityDurableRootConstant(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/var/lib/mvmctl/instances", infra.JailerInstanceRoot)
}

func TestInstanceRecordCodecRoundTripsEverySchemaSevenShape(t *testing.T) {
	t.Parallel()

	launching := testLaunchingInstanceRecord()
	activeAbsent := testActiveInstanceRecord(false)
	activePresent := testActiveInstanceRecord(true)
	activeStopping := cloneInstanceRecord(activePresent)
	activeStopping.active.relay.lifecycle = instanceRelayStopping
	activeStopped := cloneInstanceRecord(activePresent)
	activeStopped.active.relay.lifecycle = instanceRelayStopped
	cleaningLaunch := launching
	cleaningLaunch.lifecycle = instanceLifecycleCleaning
	cleaningLaunch.cleanupGeneration = cleaningLaunch.launchGeneration
	cleaningActive := activePresent
	cleaningActive.lifecycle = instanceLifecycleCleaning
	cleaningActive.cleanupGeneration = cleaningActive.launchGeneration
	cleaned, err := completeInstanceCleanup(cleaningActive)
	require.NoError(t, err)

	tests := map[string]instanceRecord{
		"launching":             launching,
		"active_without_relay":  activeAbsent,
		"active_with_relay":     activePresent,
		"active_stopping_relay": activeStopping,
		"active_stopped_relay":  activeStopped,
		"cleaning_from_launch":  cleaningLaunch,
		"cleaning_from_active":  cleaningActive,
		"same_owner_tombstone":  cleaned,
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			raw, encodeErr := encodeInstanceRecord(want)
			require.NoError(t, encodeErr)
			assert.LessOrEqual(t, len(raw), maxInstanceRecordBytes)

			got, decodeErr := decodeInstanceRecord(raw)
			require.NoError(t, decodeErr)
			if diff := diffInstanceRecord(want, got); diff != "" {
				t.Errorf("instance record round trip mismatch (-want +got):\n%s", diff)
			}
			assert.NotContains(t, string(raw), "password")
			assert.NotContains(t, string(raw), "token")
			assert.NotContains(t, string(raw), "cgroup")
		})
	}
}

// A prior-boot proof reads the original launch binding after Jailer durably enters cleaning.
func TestInstanceWriterAdmitsPriorBootCleaning(t *testing.T) {
	t.Parallel()

	for name, previous := range map[string]instanceRecord{
		"launching":                 testLaunchingInstanceRecord(),
		"active_pending_retirement": testActiveInstanceRecord(true),
	} {
		t.Run(name, func(t *testing.T) {
			cleaning, err := beginInstanceCleanup(testInstanceCaller(), previous)
			require.NoError(t, err)
			if previous.lifecycle == instanceLifecycleActive {
				cleaning.retirement = instanceRetirementPending
			} else {
				cleaning.networkPlacement = model.VMNetworkPlacementNetworkless
				cleaning.launch.networkPlacement = model.VMNetworkPlacementNetworkless
			}
			raw, err := encodeInstanceRecord(cleaning)
			require.NoError(t, err)

			got, err := instancerecord.DecodeCleaning(raw, testAuthorityUID, previous.vmID)
			require.NoError(t, err)
			assert.Equal(t, previous.launch.hostBootID, got.Launch.HostBootID)
			assert.Equal(t, previous.launchGeneration, got.LaunchGeneration)
			assert.Equal(t, previous.launchGeneration, got.CleanupGeneration)
			assert.Equal(t, previous.active != nil, got.Active != nil)
			assert.Equal(t, cleaning.retirement, got.Retirement)
		})
	}
}

func TestInstanceTopologyCheckpointSurvivesRebootAndFailedRelaunch(t *testing.T) {
	t.Parallel()
	// Launch 2 stops before replacing the exact topology from launch 1.
	// The third attempt may preserve that same journal but cannot adopt another one.
	original := instancerecord.TopologyCheckpoint{Generation: 1, Digest: testReleaseHash}
	launching := testLaunchingInstanceRecord()
	launching.launchGeneration = 2
	launching.cleanupGeneration = 1
	launching.topologyCheckpoint = &original
	cleaning, err := beginInstanceCleanup(testInstanceCaller(), launching)
	require.NoError(t, err)
	raw, err := encodeInstanceRecord(cleaning)
	require.NoError(t, err)

	persisted, err := instancerecord.DecodeCleaning(raw, launching.ownerUID, launching.vmID)
	require.NoError(t, err)
	require.NotNil(t, persisted.TopologyCheckpoint)
	assert.Equal(t, original, *persisted.TopologyCheckpoint)
	recovered, err := decodeInstanceRecord(raw)
	require.NoError(t, err)
	require.True(t, recovered.hasUntouchedTopology(original))
	cleaned, err := completeInstanceCleanup(recovered)
	require.NoError(t, err)

	tests := map[string]struct {
		observed instancerecord.TopologyCheckpoint
		accepted bool
	}{
		"exact predecessor":      {observed: original, accepted: true},
		"missing":                {},
		"changed predecessor":    {observed: instancerecord.TopologyCheckpoint{Generation: 1, Digest: testJailerHash}},
		"incomplete predecessor": {observed: instancerecord.TopologyCheckpoint{Generation: 1}},
		"unexpected current":     {observed: instancerecord.TopologyCheckpoint{Generation: 2, Digest: testReleaseHash}},
		"unexpected newer":       {observed: instancerecord.TopologyCheckpoint{Generation: 3, Digest: testReleaseHash}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := admitLaunchTopologyCheckpoint(cleaned.vmID, &cleaned, tc.observed)
			if tc.accepted {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestJailTreeCreationReceiptSurvivesPriorBootAdmission(t *testing.T) {
	t.Parallel()
	for name, directory := range map[string]*instancerecord.ObjectIdentity{
		"reserved":            nil,
		"descriptor admitted": {Device: 17, Inode: 20},
	} {
		t.Run(name, func(t *testing.T) {
			launch := testLaunchingInstanceRecord()
			want := instancerecord.JailTree{
				Token: testReleaseHash, Parent: instancerecord.ObjectIdentity{Device: 17, Inode: 19},
				Directory: directory,
			}
			launch.launch.jailTree = &want
			cleaning, err := beginInstanceCleanup(testInstanceCaller(), launch)
			require.NoError(t, err)
			raw, err := encodeInstanceRecord(cleaning)
			require.NoError(t, err)

			priorBoot, err := instancerecord.DecodeCleaning(raw, launch.ownerUID, launch.vmID)
			require.NoError(t, err)
			require.Equal(t, launch.launchGeneration, priorBoot.LaunchGeneration)
			require.NotNil(t, priorBoot.Launch.JailTree)
			assert.Equal(t, want, *priorBoot.Launch.JailTree)
			reopened, err := decodeInstanceRecord(raw)
			require.NoError(t, err)
			require.NotNil(t, reopened.launch.jailTree)
			assert.Equal(t, want, *reopened.launch.jailTree)
		})
	}
}

func TestInstanceRecordCodecOmitsWrongLifecycleObjects(t *testing.T) {
	t.Parallel()

	launchingRaw, err := encodeInstanceRecord(testLaunchingInstanceRecord())
	require.NoError(t, err)
	assert.Contains(t, string(launchingRaw), `"launch":`)
	assert.NotContains(t, string(launchingRaw), `"active":`)
	assert.NotContains(t, string(launchingRaw), `"user_ids":`)
	assert.NotContains(t, string(launchingRaw), `"mount_namespace":`)
	assert.NotContains(t, string(launchingRaw), `"executable":`)

	cleaning := testActiveInstanceRecord(true)
	cleaning.lifecycle = instanceLifecycleCleaning
	cleaning.cleanupGeneration = cleaning.launchGeneration
	cleaned, err := completeInstanceCleanup(cleaning)
	require.NoError(t, err)
	cleanedRaw, err := encodeInstanceRecord(cleaned)
	require.NoError(t, err)
	assert.NotContains(t, string(cleanedRaw), `"launch":`)
	assert.NotContains(t, string(cleanedRaw), `"active":`)
	assert.NotContains(t, string(cleanedRaw), `"owner_gid":`)
	assert.Contains(t, string(cleanedRaw), `"network_placement":"managed"`)
	assert.NotContains(t, string(cleanedRaw), `"managed_cache":`)
	assert.NotContains(t, string(cleanedRaw), `"release":`)
	assert.NotContains(t, string(cleanedRaw), `"pid":`)
}

// Rationale: the durable root is attacker-controlled input after host storage tampering. Each malformed case pins one
// strict-schema boundary and must fail closed as an internal atomic-authority error rather than being defaulted.
func TestDecodeInstanceRecordRejectsMalformedSchemaSeven(t *testing.T) {
	t.Parallel()

	valid, err := encodeInstanceRecord(testActiveInstanceRecord(true))
	require.NoError(t, err)
	validText := string(valid)
	validLaunching := schemaSevenCanonicalJSON()["launching"]
	validCleaned := schemaSevenCanonicalJSON()["cleaned"]
	launchOffset := strings.LastIndex(validLaunching, `,"launch":`)
	require.Positive(t, launchOffset)
	activeOffset := strings.LastIndex(validText, `,"active":`)
	require.Positive(t, activeOffset)
	launchArray := validLaunching[:launchOffset] + `,"launch":[]}`
	activeArray := validText[:activeOffset] + `,"active":[]}`
	nullActive := validText[:activeOffset] + `,"active":null}`
	launchObjectOnCleaned := strings.Replace(validLaunching, `"lifecycle":"launching"`, `"lifecycle":"cleaned"`, 1)
	launchObjectOnCleaned = strings.Replace(
		launchObjectOnCleaned,
		`"cleanup_generation":0`,
		`"cleanup_generation":1`,
		1,
	)
	cleanedWithActive := validCleaned[:len(validCleaned)-1] + validText[activeOffset:]
	oldSchemaFour := strings.Replace(validText, `"schema_version":7`, `"schema_version":4`, 1)
	oldSchemaFour = strings.Replace(oldSchemaFour, `"network_placement":"managed",`, "", 1)
	activeRelayAbsentWithIdentity := strings.Replace(
		validText,
		`"relay":{"kind":"present","lifecycle":"running","user_ids":`,
		`"relay":{"kind":"absent","user_ids":`,
		1,
	)
	require.NotEqual(t, validText, activeRelayAbsentWithIdentity, "absent relay fixture must mutate the valid record")

	tests := map[string]string{
		"empty":                 "",
		"trailing":              validText + `{}`,
		"unknown_top_level":     strings.Replace(validText, `"vm_id":`, `"unknown":1,"vm_id":`, 1),
		"case_variant_field":    strings.Replace(validText, `"vm_id":`, `"VM_ID":`, 1),
		"duplicate_field":       strings.Replace(validText, `"vm_id":`, `"vm_id":"`+testVMID+`","vm_id":`, 1),
		"case_folded_duplicate": strings.Replace(validText, `"vm_id":`, `"VM_ID":"`+testVMID+`","vm_id":`, 1),
		"nested_unknown": strings.Replace(
			validText,
			`"managed_cache":{"device_major":`,
			`"managed_cache":{"unknown":1,"device_major":`,
			1,
		),
		"nested_duplicate": strings.Replace(
			validText,
			`"host_boot_id":`,
			`"host_boot_id":"123e4567-e89b-42d3-a456-426614174000","host_boot_id":`,
			1,
		),
		"missing_common_field":      strings.Replace(validText, `"cleanup_generation":0,`, "", 1),
		"missing_launch_field":      strings.Replace(validText, `"owner_gid":1001,`, "", 1),
		"missing_network_placement": strings.Replace(validText, `"network_placement":"managed",`, "", 1),
		"null_network_placement": strings.Replace(
			validText, `"network_placement":"managed"`, `"network_placement":null`, 1,
		),
		"unknown_network_placement": strings.Replace(
			validText, `"network_placement":"managed"`, `"network_placement":"unknown"`, 1,
		),
		"mismatched_launch_placement": strings.Replace(
			validText, `"owner_gid":1001,"network_placement":"managed"`,
			`"owner_gid":1001,"network_placement":"networkless"`, 1,
		),
		"missing_active_field":    strings.Replace(validText, `"supplementary_groups":[],`, "", 1),
		"missing_relay_lifecycle": strings.Replace(validText, `"lifecycle":"running",`, "", 1),
		"null_relay_lifecycle":    strings.Replace(validText, `"lifecycle":"running"`, `"lifecycle":null`, 1),
		"unknown_relay_lifecycle": strings.Replace(validText, `"lifecycle":"running"`, `"lifecycle":"unknown"`, 1),
		"missing_present_relay_locator": strings.Replace(
			validText,
			`"relay":{"kind":"present","pid":4343,"start_time_ticks":876543}`,
			`"relay":{"kind":"present","pid":4343}`,
			1,
		),
		"old_schema_one":          strings.Replace(validText, `"schema_version":7`, `"schema_version":1`, 1),
		"old_schema_two":          strings.Replace(validText, `"schema_version":7`, `"schema_version":2`, 1),
		"old_schema_three":        strings.Replace(validText, `"schema_version":7`, `"schema_version":3`, 1),
		"old_schema_four":         oldSchemaFour,
		"old_cleaned_schema_four": strings.Replace(validCleaned, `"schema_version":7`, `"schema_version":4`, 1),
		"old_schema_five":         strings.Replace(validText, `"schema_version":7`, `"schema_version":5`, 1),
		"old_schema_six":          strings.Replace(validText, `"schema_version":7`, `"schema_version":6`, 1),
		"unknown_schema":          strings.Replace(validText, `"schema_version":7`, `"schema_version":8`, 1),
		"missing_retirement":      strings.Replace(validText, `"retirement":"none",`, "", 1),
		"active_pending_removal":  strings.Replace(validText, `"retirement":"none"`, `"retirement":"pending"`, 1),
		"owner_uid_string":        strings.Replace(validText, `"owner_uid":1000`, `"owner_uid":"1000"`, 1),
		"owner_uid_negative":      strings.Replace(validText, `"owner_uid":1000`, `"owner_uid":-1`, 1),
		"owner_uid_fractional":    strings.Replace(validText, `"owner_uid":1000`, `"owner_uid":1000.5`, 1),
		"owner_uid_overflow":      strings.Replace(validText, `"owner_uid":1000`, `"owner_uid":4294967296`, 1),
		"lifecycle_number":        strings.Replace(validText, `"lifecycle":"active"`, `"lifecycle":1`, 1),
		"launch_array":            launchArray,
		"active_array":            activeArray,
		"launch_generation_zero":  strings.Replace(validText, `"launch_generation":1`, `"launch_generation":0`, 1),
		"cleanup_generation_mismatch": strings.Replace(
			validText,
			`"cleanup_generation":0`,
			`"cleanup_generation":1`,
			1,
		),
		"generation_numeric_overflow": strings.Replace(
			validText,
			`"launch_generation":1`,
			`"launch_generation":18446744073709551616`,
			1,
		),
		"old_registered_lifecycle": strings.Replace(
			validText,
			`"lifecycle":"active"`,
			`"lifecycle":"registered"`,
			1,
		),
		"active_object_during_launching": strings.Replace(
			validText,
			`"lifecycle":"active"`,
			`"lifecycle":"launching"`,
			1,
		),
		"launch_object_on_cleaned": launchObjectOnCleaned,
		"active_object_on_cleaned": cleanedWithActive,
		"null_active_object":       nullActive,
		"final_identity_in_launch": strings.Replace(
			validText,
			`"owner_gid":1001,`,
			`"owner_gid":1001,"user_ids":{"real":1000,"effective":1000,"saved":1000,"filesystem":1000},`,
			1,
		),
		"absent_relay_with_locator": strings.Replace(
			validText,
			`"relay":{"kind":"present","pid":4343,"start_time_ticks":876543}`,
			`"relay":{"kind":"absent","pid":4343,"start_time_ticks":876543}`,
			1,
		),
		"relay_pid_matches_firecracker": strings.Replace(
			validText,
			`"relay":{"kind":"present","pid":4343`,
			`"relay":{"kind":"present","pid":4242`,
			1,
		),
		"firecracker_pid_zero": strings.Replace(validText, `"pid":4242`, `"pid":0`, 1),
		"firecracker_pid_too_large": strings.Replace(
			validText,
			`"pid":4242`,
			`"pid":2147483648`,
			1,
		),
		"firecracker_start_zero": strings.Replace(
			validText,
			`"start_time_ticks":987654`,
			`"start_time_ticks":0`,
			1,
		),
		"present_relay_pid_zero": strings.Replace(validText, `"pid":4343`, `"pid":0`, 1),
		"present_relay_start_zero": strings.Replace(
			validText,
			`"start_time_ticks":876543`,
			`"start_time_ticks":0`,
			1,
		),
		"release_version_invalid": strings.Replace(validText, `"version":"1.16.0"`, `"version":"../1.16.0"`, 1),
		"release_architecture_invalid": strings.Replace(
			validText,
			`"architecture":"x86_64"`,
			`"architecture":"amd64"`,
			1,
		),
		"release_firecracker_digest_invalid": strings.Replace(
			validText,
			`"firecracker_sha256":"`+testReleaseHash+`"`,
			`"firecracker_sha256":"invalid"`,
			1,
		),
		"release_jailer_digest_invalid": strings.Replace(
			validText,
			`"jailer_sha256":"`+testJailerHash+`"`,
			`"jailer_sha256":"invalid"`,
			1,
		),
		"active_relay_absent_with_identity": activeRelayAbsentWithIdentity,
		"present_active_relay_missing_digest": strings.Replace(
			validText,
			`,"sha256":"`+testRelayHash+`"`,
			``,
			1,
		),
		"supplementary_groups_object": strings.Replace(
			validText,
			`"supplementary_groups":[]`,
			`"supplementary_groups":{}`,
			1,
		),
		"supplementary_groups_negative": strings.Replace(
			validText,
			`"supplementary_groups":[]`,
			`"supplementary_groups":[-1]`,
			1,
		),
		"supplementary_groups_fractional": strings.Replace(
			validText,
			`"supplementary_groups":[]`,
			`"supplementary_groups":[1.5]`,
			1,
		),
		"supplementary_groups_overflow": strings.Replace(
			validText,
			`"supplementary_groups":[]`,
			`"supplementary_groups":[4294967296]`,
			1,
		),
		"null_scalar": strings.Replace(validText, `"owner_uid":1000`, `"owner_uid":null`, 1),
	}

	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, decodeErr := decodeInstanceRecord([]byte(raw))
			require.Error(t, decodeErr)
			domainErr := errs.AsDomainError(decodeErr)
			require.NotNil(t, domainErr)
			assert.Equal(t, errs.CodeVMAtomicFailed, domainErr.Code)
			assert.Equal(t, errs.ClassInternal, domainErr.Class)
			assert.Empty(t, domainErr.Entity)
		})
	}
}

func TestDecodeInstanceRecordRejectsOversizedInput(t *testing.T) {
	t.Parallel()

	_, err := decodeInstanceRecord([]byte(strings.Repeat(" ", maxInstanceRecordBytes+1)))
	require.Error(t, err)
	domainErr := errs.AsDomainError(err)
	require.NotNil(t, domainErr)
	assert.Equal(t, errs.CodeVMAtomicFailed, domainErr.Code)
	assert.Equal(t, errs.ClassInternal, domainErr.Class)
	assert.Empty(t, domainErr.Entity)
}

func TestLaunchingTransitionRequiresExplicitNetworkPlacement(t *testing.T) {
	t.Parallel()

	tests := map[string]model.VMNetworkPlacement{
		"missing": "",
		"unknown": "other",
	}
	for name, placement := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			intent := testLaunchIntent(false)
			intent.networkPlacement = placement
			_, err := registerLaunchingInstanceRecord(
				testInstanceCaller(), intent, testLaunchProcessLocators(false), testReleaseIdentity(), nil,
			)
			require.Error(t, err)
			assert.Equal(t, errs.CodeValidationFailed, errs.AsDomainError(err).Code)
		})
	}
}

func TestNetworklessInstanceRecordRetainsExactPlacement(t *testing.T) {
	t.Parallel()

	intent := testLaunchIntent(false)
	intent.networkPlacement = model.VMNetworkPlacementNetworkless
	launching, err := registerLaunchingInstanceRecord(
		testInstanceCaller(), intent, testLaunchProcessLocators(false), testReleaseIdentity(), nil,
	)
	require.NoError(t, err)
	cleaning, err := beginInstanceCleanup(testInstanceCaller(), launching)
	require.NoError(t, err)
	cleaned, err := completeInstanceCleanup(cleaning)
	require.NoError(t, err)
	managedIntent := testLaunchIntent(false)
	_, err = registerLaunchingInstanceRecord(
		testInstanceCaller(), managedIntent, testLaunchProcessLocators(false), testReleaseIdentity(), &cleaned,
	)
	require.Error(t, err)
	assert.Equal(t, errs.CodeValidationFailed, errs.AsDomainError(err).Code)
	for name, record := range map[string]instanceRecord{
		"launching": launching,
		"cleaning":  cleaning,
		"cleaned":   cleaned,
	} {
		t.Run(name, func(t *testing.T) {
			raw, encodeErr := encodeInstanceRecord(record)
			require.NoError(t, encodeErr)
			decoded, decodeErr := decodeInstanceRecord(raw)
			require.NoError(t, decodeErr)
			if diff := diffInstanceRecord(record, decoded); diff != "" {
				t.Errorf("networkless authority round trip mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestEncodeInstanceRecordRejectsMissingManagedPlacement(t *testing.T) {
	t.Parallel()

	record := testLaunchingInstanceRecord()
	record.launch.networkPlacement = ""
	_, err := encodeInstanceRecord(record)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)
}

func TestInstanceLifecycleTransitionsPreserveOnlyStateAuthority(t *testing.T) {
	t.Parallel()

	caller := testInstanceCaller()
	intent := testLaunchIntent(false)

	launching, err := registerLaunchingInstanceRecord(
		caller,
		intent,
		testLaunchProcessLocators(false),
		testReleaseIdentity(),
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, instanceLifecycleLaunching, launching.lifecycle)
	assert.Equal(t, uint64(1), launching.launchGeneration)
	assert.Zero(t, launching.cleanupGeneration)
	require.NotNil(t, launching.launch)
	assert.Nil(t, launching.active)

	_, err = registerLaunchingInstanceRecord(
		caller, intent, testLaunchProcessLocators(false), testReleaseIdentity(), &launching,
	)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMAlreadyExists, errs.AsDomainError(err).Code)

	active, err := activateInstanceRecord(launching, testActiveIdentity(false))
	require.NoError(t, err)
	assert.Equal(t, instanceLifecycleActive, active.lifecycle)
	require.NotNil(t, active.active)

	cleaning, err := beginInstanceCleanup(caller, active)
	require.NoError(t, err)
	assert.Equal(t, instanceLifecycleCleaning, cleaning.lifecycle)
	assert.Equal(t, uint64(1), cleaning.cleanupGeneration)
	require.NotNil(t, cleaning.launch)
	require.NotNil(t, cleaning.active)

	retry, err := beginInstanceCleanup(caller, cleaning)
	require.NoError(t, err)
	if diff := diffInstanceRecord(cleaning, retry); diff != "" {
		t.Errorf("idempotent cleanup changed the record (-want +got):\n%s", diff)
	}

	cleaned, err := completeInstanceCleanup(cleaning)
	require.NoError(t, err)
	assert.Equal(t, instanceLifecycleCleaned, cleaned.lifecycle)
	assert.Equal(t, uint64(1), cleaned.launchGeneration)
	assert.Equal(t, uint64(1), cleaned.cleanupGeneration)
	assert.Nil(t, cleaned.launch)
	assert.Nil(t, cleaned.active)

	relaunched, err := registerLaunchingInstanceRecord(
		caller, testLaunchIntent(true), testLaunchProcessLocators(true), testReleaseIdentity(), &cleaned,
	)
	require.NoError(t, err)
	assert.Equal(t, instanceLifecycleLaunching, relaunched.lifecycle)
	assert.Equal(t, uint64(2), relaunched.launchGeneration)
	assert.Equal(t, uint64(1), relaunched.cleanupGeneration)
	require.NotNil(t, relaunched.launch)
	assert.Equal(t, testAuthorityGID, relaunched.launch.ownerGID)
}

func TestInstanceRelaunchRequiresBothRecordedBinaryDigests(t *testing.T) {
	t.Parallel()

	caller := testInstanceCaller()
	launching := testLaunchingInstanceRecord()
	cleaning, err := beginInstanceCleanup(caller, launching)
	require.NoError(t, err)
	stopped, err := completeInstanceCleanup(cleaning)
	require.NoError(t, err)
	raw, err := encodeInstanceRecord(stopped)
	require.NoError(t, err)
	persisted, err := decodeInstanceRecord(raw)
	require.NoError(t, err)
	tests := map[string]func(*releaseIdentity){
		"Firecracker": func(release *releaseIdentity) { release.firecrackerSHA256 = strings.Repeat("0", 64) },
		"Jailer":      func(release *releaseIdentity) { release.jailerSHA256 = strings.Repeat("0", 64) },
	}
	for name, modify := range tests {
		t.Run(name, func(t *testing.T) {
			admitted := launching.launch.release
			modify(&admitted)
			_, err := registerLaunchingInstanceRecord(
				caller, testLaunchIntent(false), testLaunchProcessLocators(false), admitted, &persisted,
			)
			require.ErrorContains(t, err, "release differs from recorded Firecracker and Jailer pair")
		})
	}
	admitted := launching.launch.release
	relaunched, err := registerLaunchingInstanceRecord(
		caller, testLaunchIntent(false), testLaunchProcessLocators(false), admitted, &persisted,
	)
	require.NoError(t, err)
	assert.Equal(t, admitted, relaunched.launch.release)
}

func TestInstanceLifecycleCanAbortBeforeActivation(t *testing.T) {
	t.Parallel()

	caller := testInstanceCaller()
	launching, err := registerLaunchingInstanceRecord(
		caller, testLaunchIntent(true), testLaunchProcessLocators(true), testReleaseIdentity(), nil,
	)
	require.NoError(t, err)

	cleaning, err := beginInstanceCleanup(caller, launching)
	require.NoError(t, err)
	assert.Equal(t, instanceLifecycleCleaning, cleaning.lifecycle)
	require.NotNil(t, cleaning.launch)
	assert.Nil(t, cleaning.active)
}

func TestInstanceLifecycleRejectsForeignCaller(t *testing.T) {
	t.Parallel()

	record := testLaunchingInstanceRecord()
	foreign := instanceCaller{uid: testAuthorityUID + 1, gid: testAuthorityGID}

	_, err := registerLaunchingInstanceRecord(
		foreign, testLaunchIntent(false), testLaunchProcessLocators(false), testReleaseIdentity(), &record,
	)
	require.Error(t, err)
	assert.Equal(t, errs.CodeUnauthorized, errs.AsDomainError(err).Code)
	assert.NotContains(t, err.Error(), "1000")

	_, err = beginInstanceCleanup(foreign, record)
	require.Error(t, err)
	assert.Equal(t, errs.CodeUnauthorized, errs.AsDomainError(err).Code)
}

func TestInstanceActivationRejectsIncompleteOrMismatchedFinalIdentity(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*instanceActiveIdentity){
		"nonempty_supplementary_groups": func(identity *instanceActiveIdentity) {
			identity.supplementaryGroups = []uint32{testAuthorityGID}
		},
		"wrong_firecracker_uid": func(identity *instanceActiveIdentity) {
			identity.userIDs.effective++
		},
		"wrong_firecracker_digest": func(identity *instanceActiveIdentity) {
			identity.executable.manifestSHA256 = testJailerHash
		},
		"relay_presence_mismatch": func(identity *instanceActiveIdentity) {
			identity.relay = instanceActiveRelay{kind: instanceRelayAbsent}
		},
		"relay_wrong_owner": func(identity *instanceActiveIdentity) {
			identity.relay.userIDs.saved++
		},
		"relay_nonempty_supplementary_groups": func(identity *instanceActiveIdentity) {
			identity.relay.supplementaryGroups = []uint32{testAuthorityGID}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			launching := testLaunchingInstanceRecordWithRelay(true)
			identity := testActiveIdentity(true)
			mutate(&identity)

			_, err := activateInstanceRecord(launching, identity)
			require.Error(t, err)
			assert.Equal(t, errs.CodeVMStateInvalid, errs.AsDomainError(err).Code)
		})
	}
}

func TestLaunchProcessLocatorsRejectRelaySharingFirecrackerPID(t *testing.T) {
	t.Parallel()

	processes := testLaunchProcessLocators(true)
	processes.relay.locator.pid = processes.process.pid
	_, err := registerLaunchingInstanceRecord(
		testInstanceCaller(), testLaunchIntent(true), processes, testReleaseIdentity(), nil,
	)
	require.Error(t, err)
	domainErr := errs.AsDomainError(err)
	require.NotNil(t, domainErr)
	assert.Equal(t, errs.CodeValidationFailed, domainErr.Code)
	assert.Equal(t, errs.ClassValidation, domainErr.Class)
}

func TestLaunchingTransitionRejectsInvalidPreparedReleaseAsAtomicFailure(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"whitespace":     "1.16.0 beta",
		"control":        "1.16.0\nroot",
		"dot_component":  "1.16..0",
		"path_component": "..",
		"punctuation":    "1.16.0!",
	}

	for name, version := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			release := testReleaseIdentity()
			release.version = version
			_, err := registerLaunchingInstanceRecord(
				testInstanceCaller(), testLaunchIntent(false), testLaunchProcessLocators(false), release, nil,
			)
			require.Error(t, err)
			assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)
		})
	}
}

func TestInstanceTransitionRejectsCorruptExistingRecord(t *testing.T) {
	t.Parallel()

	caller := testInstanceCaller()
	corrupt := testLaunchingInstanceRecord()
	corrupt.launchGeneration = 0

	_, err := registerLaunchingInstanceRecord(
		caller, testLaunchIntent(false), testLaunchProcessLocators(false), testReleaseIdentity(), &corrupt,
	)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)

	_, err = activateInstanceRecord(corrupt, testActiveIdentity(false))
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)

	_, err = beginInstanceCleanup(caller, corrupt)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)

	corrupt.lifecycle = instanceLifecycleCleaning
	_, err = completeInstanceCleanup(corrupt)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)
}

func TestInstanceRelaunchRejectsExhaustedGeneration(t *testing.T) {
	t.Parallel()

	cleaned := instanceRecord{
		schemaVersion:     instanceRecordSchemaVersion,
		ownerUID:          testAuthorityUID,
		vmID:              testVMID,
		networkPlacement:  model.VMNetworkPlacementManaged,
		lifecycle:         instanceLifecycleCleaned,
		stoppedRelease:    testReleaseIdentity(),
		retirement:        instanceRetirementNone,
		launchGeneration:  math.MaxUint64,
		cleanupGeneration: math.MaxUint64,
	}

	_, err := registerLaunchingInstanceRecord(
		testInstanceCaller(),
		testLaunchIntent(false),
		testLaunchProcessLocators(false),
		testReleaseIdentity(),
		&cleaned,
	)
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMStateInvalid, errs.AsDomainError(err).Code)
}

func testInstanceCaller() instanceCaller {
	return instanceCaller{uid: testAuthorityUID, gid: testAuthorityGID}
}

func testLaunchIntent(_ bool) launchIntent {
	return launchIntent{
		vmID:              testVMID,
		networkPlacement:  model.VMNetworkPlacementManaged,
		hostBootID:        "123e4567-e89b-42d3-a456-426614174000",
		cacheIdentity:     testManagedCacheIdentity(),
		cacheLocator:      managedCacheLocator{components: []string{"home", "caller", "mvmctl"}},
		executionIdentity: vmExecutionIdentity{uid: testExecutionUID, gid: testExecutionGID},
	}
}

func testLaunchProcessLocators(relayPresent bool) launchProcessLocators {
	relay := instanceLaunchRelay{kind: instanceRelayAbsent}
	if relayPresent {
		relay = instanceLaunchRelay{
			kind:    instanceRelayPresent,
			locator: instanceProcessLocator{pid: 4343, startTimeTicks: 876543},
		}
	}
	return launchProcessLocators{
		process: instanceProcessLocator{pid: 4242, startTimeTicks: 987654},
		relay:   relay,
	}
}

func testReleaseIdentity() releaseIdentity {
	return releaseIdentity{
		version:           "1.16.0",
		architecture:      "x86_64",
		firecrackerSHA256: testReleaseHash,
		jailerSHA256:      testJailerHash,
	}
}

func testActiveIdentity(relayPresent bool) instanceActiveIdentity {
	userIDs := processCredentialIdentity{
		real: testExecutionUID, effective: testExecutionUID,
		saved: testExecutionUID, filesystem: testExecutionUID,
	}
	groupIDs := processCredentialIdentity{
		real: testExecutionGID, effective: testExecutionGID,
		saved: testExecutionGID, filesystem: testExecutionGID,
	}
	identity := instanceActiveIdentity{
		userIDs:             userIDs,
		groupIDs:            groupIDs,
		supplementaryGroups: []uint32{},
		mountNamespace:      instanceObjectIdentity{device: 41, inode: 42},
		jailRoot:            instanceObjectIdentity{device: 43, inode: 44},
		executable: instanceFirecrackerExecutableIdentity{
			device: 45, inode: 46, sizeBytes: trustedReleaseExecutableMinBytes,
			mode: unix.S_IFREG | trustedReleaseStoreExecutableMode,
			uid:  0, gid: 0, links: 1, manifestSHA256: testReleaseHash,
		},
		relay: instanceActiveRelay{kind: instanceRelayAbsent},
	}
	if relayPresent {
		relayUserIDs := processCredentialIdentity{
			real: testAuthorityUID, effective: testAuthorityUID,
			saved: testAuthorityUID, filesystem: testAuthorityUID,
		}
		relayGroupIDs := processCredentialIdentity{
			real: testAuthorityGID, effective: testAuthorityGID,
			saved: testAuthorityGID, filesystem: testAuthorityGID,
		}
		identity.relay = instanceActiveRelay{
			kind:                instanceRelayPresent,
			lifecycle:           instanceRelayRunning,
			userIDs:             relayUserIDs,
			groupIDs:            relayGroupIDs,
			supplementaryGroups: []uint32{},
			mountNamespace:      instanceObjectIdentity{device: 51, inode: 52},
			root:                instanceObjectIdentity{device: 53, inode: 54},
			executable: instanceRelayExecutableIdentity{
				device: 55, inode: 56, sizeBytes: trustedReleaseExecutableMinBytes,
				mode: unix.S_IFREG | trustedReleaseStoreExecutableMode,
				uid:  0, gid: 0, links: 1, sha256: testRelayHash,
			},
		}
	}
	return identity
}

func testLaunchingInstanceRecord() instanceRecord {
	return testLaunchingInstanceRecordWithRelay(false)
}

func testLaunchingInstanceRecordWithRelay(relayPresent bool) instanceRecord {
	record, err := registerLaunchingInstanceRecord(
		testInstanceCaller(), testLaunchIntent(relayPresent), testLaunchProcessLocators(relayPresent),
		testReleaseIdentity(), nil,
	)
	if err != nil {
		panic(err)
	}
	return record
}

func testActiveInstanceRecord(relayPresent bool) instanceRecord {
	record, err := activateInstanceRecord(
		testLaunchingInstanceRecordWithRelay(relayPresent),
		testActiveIdentity(relayPresent),
	)
	if err != nil {
		panic(err)
	}
	return record
}

func testManagedCacheIdentity() managedCacheIdentity {
	return managedCacheIdentity{
		deviceMajor: 8,
		deviceMinor: 1,
		inode:       12345,
		mountID:     67890,
		mountIDKind: managedCacheMountIdentityUnique,
	}
}

func diffInstanceRecord(want, got instanceRecord) string {
	return cmp.Diff(
		want,
		got,
		cmp.AllowUnexported(
			instanceRecord{},
			instanceLaunchRecord{},
			instanceActiveIdentity{},
			instanceLaunchRelay{},
			instanceActiveRelay{},
			instanceProcessLocator{},
			processCredentialIdentity{},
			instanceObjectIdentity{},
			instanceFirecrackerExecutableIdentity{},
			instanceRelayExecutableIdentity{},
			managedCacheIdentity{},
			managedCacheLocator{},
			vmExecutionIdentity{},
			releaseIdentity{},
		),
	)
}
