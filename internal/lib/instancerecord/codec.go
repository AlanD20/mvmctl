package instancerecord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const maxInstanceJSONDepth = 4

type instanceJSONValueKind uint8

const (
	instanceJSONScalar instanceJSONValueKind = iota
	instanceJSONObject
	instanceJSONArray
)

type instanceJSONField struct {
	kind  instanceJSONValueKind
	child string
}

// Decode admits the current record schema with its exact lifecycle-dependent JSON shape.
func Decode(raw []byte) (Record, error) {
	if len(raw) == 0 {
		return Record{}, fmt.Errorf("instance authority record is empty")
	}
	if len(raw) > MaxSnapshotRecordBytes {
		return Record{}, fmt.Errorf("instance authority record exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var wire Record
	if err := decoder.Decode(&wire); err != nil {
		return Record{}, fmt.Errorf("decode instance authority record: %w", err)
	}
	if err := requireInstanceJSONEOF(decoder); err != nil {
		return Record{}, err
	}
	if wire.SchemaVersion != SchemaVersion {
		return Record{}, fmt.Errorf("unsupported instance authority schema")
	}
	if err := validateInstanceJSON(raw, wire); err != nil {
		return Record{}, err
	}
	if wire.TopologyCheckpoint != nil &&
		(wire.Retirement == RetirementComplete || !wire.TopologyCheckpoint.ValidFor(wire.LaunchGeneration, wire.Lifecycle)) {
		return Record{}, fmt.Errorf("invalid instance topology checkpoint")
	}
	var receipt string
	if wire.Launch != nil {
		receipt = wire.Launch.SnapshotRestoreReceipt
	}
	if wire.Launch != nil && wire.Launch.JailTree != nil &&
		(!wire.Launch.JailTree.Valid() || (wire.Active != nil && wire.Launch.JailTree.Directory == nil)) {
		return Record{}, fmt.Errorf("invalid instance jail tree receipt")
	}
	if wire.Launch != nil && wire.Launch.StartupRelay != nil {
		relay := wire.Launch.StartupRelay
		if wire.Launch.Relay.Kind != RelayPresent || relay.Kind != RelayPresent ||
			relay.Lifecycle == nil || *relay.Lifecycle != RelayRunning {
			return Record{}, fmt.Errorf("invalid instance startup relay receipt")
		}
	}
	if len(raw) > SizeLimit(receipt) {
		return Record{}, fmt.Errorf("instance authority record exceeds size limit")
	}
	return wire, nil
}

// CRITICAL: Persistent root authority is untrusted after storage tampering. The typed decoder cannot detect duplicate
// keys or distinguish every omitted zero-valued field, so this second pass enforces the exact lifecycle-specific shape.
func validateInstanceJSON(raw []byte, wire Record) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := scanInstanceJSONValue(decoder, "record", wire, 0); err != nil {
		return fmt.Errorf("decode strict instance authority record: %w", err)
	}
	return requireInstanceJSONEOF(decoder)
}

func scanInstanceJSONValue(
	decoder *json.Decoder,
	objectName string,
	wire Record,
	depth int,
) error {
	if depth > maxInstanceJSONDepth {
		return fmt.Errorf("JSON nesting exceeds %d levels", maxInstanceJSONDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return fmt.Errorf("object %q must be a JSON object", objectName)
	}
	expected, err := instanceJSONObjectFields(objectName, wire)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(expected))
	for decoder.More() {
		fieldToken, tokenErr := decoder.Token()
		if tokenErr != nil {
			return tokenErr
		}
		field, ok := fieldToken.(string)
		if !ok {
			return fmt.Errorf("object field is not a string")
		}
		spec, exists := expected[field]
		if !exists {
			return fmt.Errorf("unknown JSON field %q in object %q", field, objectName)
		}
		for existing := range seen {
			if strings.EqualFold(existing, field) {
				return fmt.Errorf("duplicate JSON field %q conflicts with %q", field, existing)
			}
		}
		seen[field] = struct{}{}
		switch spec.kind {
		case instanceJSONScalar:
			if err := scanInstanceJSONScalar(decoder); err != nil {
				return err
			}
		case instanceJSONObject:
			if err := scanInstanceJSONValue(decoder, spec.child, wire, depth+1); err != nil {
				return err
			}
		case instanceJSONArray:
			if err := scanInstanceJSONScalarArray(decoder, depth+1); err != nil {
				return err
			}
		default:
			return fmt.Errorf("JSON field %q has an invalid schema", field)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	if len(seen) != len(expected) {
		return fmt.Errorf("JSON object %q is missing required fields", objectName)
	}
	return nil
}

func instanceJSONObjectFields(
	objectName string,
	wire Record,
) (map[string]instanceJSONField, error) {
	switch objectName {
	case "record":
		return instanceRecordJSONFields(wire), nil
	case "launch":
		fields := instanceLaunchJSONFields()
		if wire.Launch != nil && wire.Launch.OutputIdentity != nil {
			fields["output_identity"] = instanceJSONField{kind: instanceJSONObject, child: "output_identity"}
		}
		if wire.Launch != nil && wire.Launch.SnapshotRestoreReceipt != "" {
			fields["snapshot_restore_receipt"] = instanceJSONField{kind: instanceJSONScalar}
		}
		if wire.Launch != nil && wire.Launch.JailTree != nil {
			fields["jail_tree"] = instanceJSONField{kind: instanceJSONObject, child: "jail_tree"}
		}
		if wire.Launch != nil && wire.Launch.StartupRelay != nil {
			fields["startup_relay"] = instanceJSONField{kind: instanceJSONObject, child: "startup_relay"}
		}
		return fields, nil
	case "startup_relay":
		return instanceRelayIdentityJSONFields(wire.Launch.StartupRelay), nil
	case "jail_tree":
		fields := instanceObjectJSONFields([]string{"token"}, map[string]string{"parent": "object_identity"})
		if wire.Launch != nil && wire.Launch.JailTree != nil && wire.Launch.JailTree.Directory != nil {
			fields["directory"] = instanceJSONField{kind: instanceJSONObject, child: "object_identity"}
		}
		return fields, nil
	case "output_identity":
		fields := map[string]instanceJSONField{"log": {kind: instanceJSONObject, child: "object_identity"}}
		if wire.Launch != nil && wire.Launch.OutputIdentity != nil && wire.Launch.OutputIdentity.Metrics != nil {
			fields["metrics"] = instanceJSONField{kind: instanceJSONObject, child: "object_identity"}
		}
		return fields, nil
	case "execution_identity":
		return instanceScalarJSONFields("uid", "gid"), nil
	case "launch_relay":
		return instanceLaunchRelayJSONFields(wire), nil
	case "managed_cache":
		return instanceObjectJSONFields(
			[]string{"device_major", "device_minor", "inode"},
			map[string]string{"mount_identity": "mount_identity"},
		), nil
	case "mount_identity":
		return instanceScalarJSONFields("kind", "id"), nil
	case "topology_checkpoint":
		return instanceScalarJSONFields("generation", "sha256"), nil
	case "release":
		return instanceScalarJSONFields("version", "architecture", "firecracker_sha256", "jailer_sha256"), nil
	case "active":
		return instanceActiveJSONFields(), nil
	case "credentials":
		return instanceScalarJSONFields("real", "effective", "saved", "filesystem"), nil
	case "object_identity":
		return instanceScalarJSONFields("device", "inode"), nil
	case "firecracker_executable":
		return instanceScalarJSONFields(
			"device", "inode", "size_bytes", "mode", "uid", "gid", "links", "manifest_sha256",
		), nil
	case "active_relay":
		if wire.Active == nil {
			return instanceRelayIdentityJSONFields(nil), nil
		}
		return instanceRelayIdentityJSONFields(&wire.Active.Relay), nil
	case "relay_executable":
		return instanceScalarJSONFields(
			"device", "inode", "size_bytes", "mode", "uid", "gid", "links", "sha256",
		), nil
	default:
		return nil, fmt.Errorf("unexpected object %q", objectName)
	}
}

func instanceRecordJSONFields(wire Record) map[string]instanceJSONField {
	result := instanceScalarJSONFields(
		"schema_version",
		"owner_uid",
		"vm_id",
		"network_placement",
		"lifecycle",
		"retirement",
		"launch_generation",
		"cleanup_generation",
	)
	if wire.TopologyCheckpoint != nil {
		result["topology_checkpoint"] = instanceJSONField{kind: instanceJSONObject, child: "topology_checkpoint"}
	}
	switch wire.Lifecycle {
	case Launching:
		result["launch"] = instanceJSONField{kind: instanceJSONObject, child: "launch"}
	case Active:
		result["launch"] = instanceJSONField{kind: instanceJSONObject, child: "launch"}
		result["active"] = instanceJSONField{kind: instanceJSONObject, child: "active"}
	case Cleaning:
		result["launch"] = instanceJSONField{kind: instanceJSONObject, child: "launch"}
		if wire.Active != nil {
			result["active"] = instanceJSONField{kind: instanceJSONObject, child: "active"}
		}
	case Cleaned:
		if wire.Retirement != RetirementComplete {
			result["stopped_release"] = instanceJSONField{kind: instanceJSONObject, child: "release"}
		}
	}
	return result
}

func instanceLaunchJSONFields() map[string]instanceJSONField {
	return instanceObjectJSONFields(
		[]string{
			"owner_gid",
			"network_placement",
			"host_boot_id",
			"pid",
			"start_time_ticks",
			"snapshot_id",
			"cache_locator",
		},
		map[string]string{
			"execution_identity": "execution_identity",
			"relay":              "launch_relay",
			"managed_cache":      "managed_cache",
			"release":            "release",
		},
	)
}

func instanceLaunchRelayJSONFields(wire Record) map[string]instanceJSONField {
	result := instanceScalarJSONFields("kind")
	if wire.Launch != nil && wire.Launch.Relay.Kind == RelayPresent {
		result["pid"] = instanceJSONField{kind: instanceJSONScalar}
		result["start_time_ticks"] = instanceJSONField{kind: instanceJSONScalar}
	}
	return result
}

func instanceActiveJSONFields() map[string]instanceJSONField {
	result := instanceObjectJSONFields(
		nil,
		map[string]string{
			"user_ids":        "credentials",
			"group_ids":       "credentials",
			"mount_namespace": "object_identity",
			"jail_root":       "object_identity",
			"executable":      "firecracker_executable",
			"relay":           "active_relay",
		},
	)
	result["supplementary_groups"] = instanceJSONField{kind: instanceJSONArray}
	return result
}

func instanceRelayIdentityJSONFields(relay *ActiveRelay) map[string]instanceJSONField {
	result := instanceScalarJSONFields("kind")
	if relay == nil || relay.Kind != RelayPresent {
		return result
	}
	result["lifecycle"] = instanceJSONField{kind: instanceJSONScalar}
	for field, child := range map[string]string{
		"user_ids":        "credentials",
		"group_ids":       "credentials",
		"mount_namespace": "object_identity",
		"root":            "object_identity",
		"executable":      "relay_executable",
	} {
		result[field] = instanceJSONField{kind: instanceJSONObject, child: child}
	}
	result["supplementary_groups"] = instanceJSONField{kind: instanceJSONArray}
	return result
}

func instanceObjectJSONFields(
	scalars []string,
	objects map[string]string,
) map[string]instanceJSONField {
	result := instanceScalarJSONFields(scalars...)
	for field, child := range objects {
		result[field] = instanceJSONField{kind: instanceJSONObject, child: child}
	}
	return result
}

func instanceScalarJSONFields(names ...string) map[string]instanceJSONField {
	result := make(map[string]instanceJSONField, len(names))
	for _, name := range names {
		result[name] = instanceJSONField{kind: instanceJSONScalar}
	}
	return result
}

func scanInstanceJSONScalarArray(decoder *json.Decoder, depth int) error {
	if depth > maxInstanceJSONDepth {
		return fmt.Errorf("JSON nesting exceeds %d levels", maxInstanceJSONDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '[' {
		return fmt.Errorf("expected JSON array")
	}
	for decoder.More() {
		if err := scanInstanceJSONScalar(decoder); err != nil {
			return err
		}
	}
	endToken, err := decoder.Token()
	if err != nil {
		return err
	}
	if endToken != json.Delim(']') {
		return fmt.Errorf("JSON array has an invalid terminator")
	}
	return nil
}

func scanInstanceJSONScalar(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if _, ok := token.(json.Delim); ok {
		return fmt.Errorf("unexpected nested JSON value")
	}
	if token == nil {
		return fmt.Errorf("null JSON value is not permitted")
	}
	return nil
}

func requireInstanceJSONEOF(decoder *json.Decoder) error {
	var trailing json.RawMessage
	err := decoder.Decode(&trailing)
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return fmt.Errorf("instance authority record contains trailing input")
	}
	return fmt.Errorf("decode trailing instance authority input: %w", err)
}
