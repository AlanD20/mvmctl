"""Full-memory restore keeps guest state but inherits no floating-IP authority."""

import os
import re
import subprocess

import pytest

from tests.system.conftest import _json_success_data, _run_mvm
from tests.system.network.floating_ip_helpers import FloatingIPJourney
from tests.system.network.test_policies import _assert_tcp_peer, _tcp_data, _tcp_vm_binding

pytestmark = [
    pytest.mark.system, pytest.mark.domain_network, pytest.mark.requires_kvm,
    pytest.mark.requires_network, pytest.mark.slow, pytest.mark.tier2,
]


def _capture_request_id(capture):
    stderr = capture["stderr"]
    if isinstance(stderr, bytes):
        stderr = stderr.decode(errors="replace")
    prefix = "Snapshot request ID: "
    ids = [line.removeprefix(prefix) for line in (stderr or "").splitlines()
           if line.startswith(prefix)]
    assert len(ids) <= 1, ids
    if not ids:
        return None
    identifier = ids[0]
    assert re.fullmatch(r"[0-9a-f]{64}", identifier), identifier
    assert identifier not in capture["prior_ids"], identifier
    return identifier


def _capture_receipt(capture, item):
    source = capture["source"]
    assert (item["name"], item["source_vm_id"], item["source_vm_name"], item["network_id"]) == (
        capture["name"], source["id"], source["name"], source["network_id"],
    ), item
    identifier = item["id"]
    assert re.fullmatch(r"[0-9a-f]{64}", identifier), item
    assert identifier not in capture["prior_ids"], item
    request_id = _capture_request_id(capture)
    assert request_id is None or identifier == request_id, item
    fields = ("id", "name", "source_vm_id", "source_vm_name", "network_id", "created_at",
              "snapshot_dir", "memory_file", "state_file", "rootfs_file")
    assert all(isinstance(item[key], str) and item[key] for key in fields), item
    return {key: item[key] for key in fields}


def _restore_binding(restore, item):
    binding = _tcp_vm_binding(item)
    assert binding["name"] == restore["name"], binding
    assert binding["id"] not in restore["prior_ids"], binding
    assert all(binding[key] == value for key, value in restore["endpoint"].items()), binding
    return binding


def _matching_rows(runner, domain, name, identifier):
    # Include rows whose names could shadow an exact-ID removal selector.
    return [item for item in _tcp_data(runner, domain, "ls", kind=list)
            if item["name"] in (name, identifier) or item["id"] == identifier]


def _remove_restore(runner, restore):
    receipt = restore["receipt"]
    identifier = receipt["id"] if receipt is not None else None
    name = restore["name"]
    matches = _matching_rows(runner, "vm", name, identifier)
    assert len(matches) == 1, f"expected one public restore record for {name}: {matches}"
    observed = _restore_binding(restore, matches[0])
    assert receipt is None or observed == receipt, (receipt, observed)
    identifier = observed["id"]
    current = _matching_rows(runner, "vm", name, identifier)
    assert len(current) == 1 and _restore_binding(restore, current[0]) == observed, current
    restore["receipt"] = observed
    _run_mvm(runner, "vm", "rm", identifier, "--force", timeout=120)
    remaining = _matching_rows(runner, "vm", name, identifier)
    assert not remaining, remaining


def _remove_capture(runner, capture):
    receipt = capture["receipt"]
    identifier = receipt["id"] if receipt is not None else _capture_request_id(capture)
    name = capture["name"]
    matches = _matching_rows(runner, "snapshot", name, identifier)
    observed = None
    if matches:
        assert len(matches) == 1, matches
        observed = _capture_receipt(capture, matches[0])
        assert receipt is None or observed == receipt, (receipt, observed)
        identifier = observed["id"]
    assert identifier is not None, f"capture has no public record or request ID: {name}"
    current = _matching_rows(runner, "snapshot", name, identifier)
    if observed is not None:
        assert len(current) == 1 and _capture_receipt(capture, current[0]) == observed, current
    else:
        assert not current, current
    # The request ID can remove a protected capture whose caller projection was lost.
    _run_mvm(runner, "snapshot", "rm", identifier, "--force", timeout=120)
    remaining = _matching_rows(runner, "snapshot", name, identifier)
    assert not remaining, remaining


@pytest.fixture
def snapshot_journey(runner_vm):
    journey = FloatingIPJourney(runner_vm)
    attempts = {}
    try:
        yield journey, attempts
    finally:
        errors = []
        restore = attempts.get("restore")
        capture = attempts.get("capture")
        try:
            if restore is not None:
                _remove_restore(runner_vm, restore)
        except Exception as exc:
            errors.append(
                f"restore cleanup unresolved for VM {restore['name']} "
                f"from capture {restore['snapshot_id']}; capture retained: {exc}"
            )
        else:
            try:
                if capture is not None:
                    _remove_capture(runner_vm, capture)
            except Exception as exc:
                errors.append(f"capture cleanup unresolved for {capture['name']}: {exc}")
        try:
            journey.cleanup()
        except Exception as exc:
            errors.append(str(exc))
        assert not errors, "\n".join(errors)


@pytest.mark.timeout(900, method="signal")
def test_memory_restore_requires_fresh_current_incarnation_grants(snapshot_journey):
    assert os.getuid() > 0 and os.geteuid() == os.getuid(), (
        "run as the enrolled non-root qualification operator"
    )
    journey, attempts = snapshot_journey
    network = journey.network("snapshot")
    probe = journey.vm("probe", network)
    source = journey.vm("captured", network)
    resource = journey.resource(network, "service")
    log = journey.listener(source)
    journey.policy(probe, resource, "vm")
    grants = [journey.grant(source, resource, method)
              for method in ("inspect", "associate", "renew", "release")]
    initial = journey.control(source, resource)
    associated = journey.control(source, resource, "associate", initial["generation"])
    assert associated["ownership"] == "self" and associated["lease_remaining_ms"] > 0
    journey.flow(probe, source, log, resource["ipv4"], allowed=True)
    # Preserve a real address across memory restore. Guest hygiene must not be
    # sufficient to explain the denied packet: this changed label is unmanaged.
    stale = journey.stale_alias(source, resource)
    journey.flow(probe, source, log, resource["ipv4"], allowed=True)
    marker = f"snapshot-memory-{journey.suffix}"
    _run_mvm(journey.runner, "exec", source["binding"]["id"], "--user", "root", "--",
             f"printf '%s' '{marker}' > /root/fip-snapshot-marker && sync")
    capture_name = f"fip-capture-{journey.suffix}"
    snapshots = journey.before["snapshot"] + _tcp_data(journey.runner, "snapshot", "ls", kind=list)
    assert all(item["name"] != capture_name for item in snapshots), capture_name
    capture = attempts["capture"] = {
        "name": capture_name, "source": source["binding"], "stderr": None, "receipt": None,
        "prior_ids": {item["id"] for item in snapshots},
    }
    try:
        result = _run_mvm(journey.runner, "snapshot", "create", source["binding"]["id"],
                          "--name", capture_name, "--json", check=False, timeout=240)
    except subprocess.TimeoutExpired as exc:
        capture["stderr"] = exc.stderr
        raise
    capture["stderr"] = result.stderr
    assert result.returncode == 0, (result.stdout, result.stderr)
    captured = _json_success_data(result.stdout, dict)
    capture["receipt"] = _capture_receipt(capture, captured)
    snapshot_id = captured["id"]
    _assert_tcp_peer(journey.runner, source)
    journey.stale_alias(source, resource, previous=stale)
    journey.flow(probe, source, log, resource["ipv4"], allowed=True)

    # Managed full restore reuses its captured endpoint; simultaneous cloning is
    # unsupported. Retire the exact source, then admit an independently named VM.
    _run_mvm(journey.runner, "vm", "rm", source["binding"]["id"], "--force", timeout=120)
    assert all(vm["id"] != source["binding"]["id"] for vm in
               _tcp_data(journey.runner, "vm", "ls", kind=list))
    del journey.vms[source["binding"]["name"]]
    for grant in grants:
        retired = _tcp_data(journey.runner, "network", "floating-ip", "delegation", "inspect", grant["id"],
                            "--network", network["id"])
        assert retired["state"] == "revoked" and retired["revision"] > grant["revision"], retired
    name = f"fip-restored-{journey.suffix}"
    vms = journey.before["vm"] + _tcp_data(journey.runner, "vm", "ls", kind=list)
    assert all(item["name"] != name for item in vms), name
    # The CLI assigns the VM ID internally. Keep the exact attempted name and endpoint.
    restore = attempts["restore"] = {
        "name": name, "snapshot_id": snapshot_id, "receipt": None,
        "endpoint": {key: source["binding"][key] for key in ("network_id", "ipv4", "mac")},
        "prior_ids": {item["id"] for item in vms} | {source["binding"]["id"]},
    }
    restored_items = _json_success_data(_run_mvm(
        journey.runner, "snapshot", "restore", snapshot_id, name, "--resume", "--json", timeout=180,
    ).stdout, list)
    assert len(restored_items) == 1, restored_items
    binding = restore["receipt"] = _restore_binding(restore, restored_items[0])
    matches = _matching_rows(journey.runner, "vm", name, binding["id"])
    assert len(matches) == 1 and _tcp_vm_binding(matches[0]) == binding, matches
    current = matches[0]
    restored = {"binding": binding, "pid": current["pid"],
                "process_start_time": current["process_start_time"], "boot_id": source["boot_id"]}
    assert (restored["pid"], restored["process_start_time"]) != (source["pid"], source["process_start_time"])
    _assert_tcp_peer(journey.runner, restored)
    assert _run_mvm(journey.runner, "exec", binding["id"], "--user", "root", "--timeout", "30", "--",
                    "cat /proc/sys/kernel/random/boot_id").stdout.strip() == source["boot_id"]
    assert _run_mvm(journey.runner, "exec", binding["id"], "--user", "root", "--",
                    "cat /root/fip-snapshot-marker").stdout == marker
    journey.stale_alias(restored, resource, previous=stale)
    journey.control(restored, resource, "renew", associated["generation"], failure="unavailable")
    journey.flow(probe, restored, log, resource["ipv4"], allowed=False)
    journey.stale_alias(restored, resource, previous=stale)

    # New session setup first recovers guest-local receipts. Remove the exact
    # deliberately changed alias after the denied packet proof.
    journey.remove_stale_alias(restored, resource, stale)
    current_inspect = journey.grant(restored, resource, "inspect")
    assert current_inspect["id"] not in {grant["id"] for grant in grants}
    assert current_inspect["vm_id"] == binding["id"]
    assert current_inspect["boot_id"] == grants[0]["boot_id"], "runner boot must stay unchanged"
    observed = journey.control(restored, resource)
    assert observed["ownership"] == "unassociated" and observed["lease_remaining_ms"] == 0
    assert observed["generation"] > associated["generation"]
    journey.control(restored, resource, "associate", observed["generation"], failure="denied")
    journey.control(restored, resource, "renew", associated["generation"], failure="denied")
    journey.flow(probe, restored, log, resource["ipv4"], allowed=False)
    journey.alias(restored, resource, present=False)
    current_associate = journey.grant(restored, resource, "associate")
    assert current_associate["vm_id"] == current_inspect["vm_id"]
    assert current_associate["launch_generation"] == current_inspect["launch_generation"]
    assert current_associate["id"] not in {grant["id"] for grant in grants}
    active = journey.control(restored, resource, "associate", observed["generation"])
    assert active["ownership"] == "self" and active["generation"] > observed["generation"]
    assert active["lease_remaining_ms"] > 0
    journey.alias(restored, resource, present=True)
    journey.flow(probe, restored, log, resource["ipv4"], allowed=True)
