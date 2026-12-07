# Root-Owned Single-Binary Privileged Dispatch

**Status:** Accepted; source integrated; candidate-bound installed qualification checkpoint accepted, with documented limits
**Date:** 2026-08-20
**Last Updated:** 2026-10-16 (candidate-bound qualification status)

The [coverage checkpoint](../../tests/system/COVERAGE_MATRIX.md) records the accepted 528/528 mixed-source evidence
join. Dated foundation and partial-pass notes below remain historical; they are not the current release verdict.
Unlisted fault scenarios, aarch64 runtime, and final release approval remain outside that checkpoint.

**See also:** [ADR-0002: Single Go Binary Architecture](0002-single-go-binary-architecture.md),
[ADR-0005: Sudo Privilege Architecture](0005-sudo-privilege-architecture.md),
[ADR-0015: Jailer Is the Canonical Firecracker Launcher](0015-jailer-canonical-launcher.md), and
[ADR-0017: Per-VM Network Namespaces and Typed Connectivity Policies](0017-per-vm-network-namespaces-and-typed-policies.md)

## Context

mvmctl is a Go CLI whose user-facing commands and subprocess services are compiled into one release artifact. The CLI
is intended to run as an unprivileged user while a small set of VM, filesystem, network, firewall, cgroup, and Jailer
operations require root.

The existing installation contract puts `mvm` at user-owned `~/.local/bin/mvm` and generates a passwordless sudoers
entry for that path with wildcard arguments. A member of the `mvm` group can replace the executable and then ask sudo to
run the replacement as root. Root ownership checks performed later by Jailer cannot repair a compromised executable
boundary.

The existing sudoers policy also grants raw argument access to host tools such as `ip`, `iptables`, `nft`, `modprobe`,
and `sysctl`. Those tools expose substantially more host authority than the named mvmctl operations that need them. The
policy therefore does not provide the targeted access claimed by ADR-0005.

Introducing a separately compiled privileged helper would provide a small executable trust boundary, but it would break
the project's single-binary product contract. A safe design must retain one artifact without allowing the ordinary CLI
initialization path or caller-controlled program bytes to execute as root.

## Decision

### One root-owned system installation

Manually built and release-script artifacts are installed at `/usr/local/bin/mvm` as `root:root`, mode `0755`. The
directory chain must be root-owned and not group/world writable. `/usr/bin/mvm` is reserved for a future installation
owned by a distribution package manager.

Normal users execute `/usr/local/bin/mvm` without sudo. The file contains both the public CLI and the internal privileged
dispatcher, preserving one release artifact and one installed executable. Replacing or upgrading the system executable
is an explicit administrator action; a normal user update cannot overwrite it.

Development builds may exist elsewhere, but they are never sudo targets. A development build that needs privileged
operations calls the compatible system installation and fails closed on a privileged-protocol mismatch.

### Administrator bootstrap and system-binary replacement

System installation is selected by the exact `host install-system` command before `app.Initialize()`, Cobra, signal
setup, user configuration, the user database, cache resolution, logging configuration, or service construction. The
bootstrap route clears the inherited environment, installs only fixed root-safe values, and then atomically copies the
running image to `/usr/local/bin/mvm`. Installation takes no flags or extra arguments.

A minimal Cobra command tree serves administrator help before `app.Initialize()`. It shares command definitions for
`host init`, `host reset`, and `host install-system` with the ordinary command tree used for help and discovery.
`mvm help host ACTION` and `mvm host ACTION --help` render the same usage for these actions and exit.

The installer cannot prove whether an already-root process reached it through password-authenticated administrator sudo
or an unintended passwordless rule. It therefore inspects the project-managed sudoers drop-in before touching the
executable and refuses unrecognized active syntax. On a clean host, an administrator runs
`sudo <trusted-mvm-binary> host install-system` and then runs `sudo /usr/local/bin/mvm host init`. Installation is not an
implicit side effect of `host init`.

v0.3.0 does not use this installer to convert, adopt, or preserve a pre-v0.3 installation. Operators must remove the old
managed sudoers rule and clean the old runtime/state layout in an authenticated administrator session before installing
v0.3.0. Later replacement of an already-v0.3-compatible system binary remains an explicit administrator action and
must fail closed when the privileged protocol is incompatible.

Replacing the executable is descriptor-relative, no-follow, temporary-file plus file fsync plus rename plus directory
fsync. Failures after rename report that replacement occurred and whether directory durability is uncertain. A normal
`self-update` may update a user-owned artifact, but it refuses to overwrite the system installation and prints the
administrator bootstrap instruction.

Implementation note (2026-09-13): `ConfigureSudoers` verifies the canonical system executable before admitting the
fixed root-owned directory chain and bounded one-link `0440` policy. It checks required tools, sends generated bytes
to `/usr/sbin/visudo -c -f -` through the standard runner with a 15-second timeout, bounded output, and a fixed
environment, then publishes a descriptor-relative candidate by file fsync, atomic rename, and directory fsync.
Failures preserve replacement, uncertain durability, and cleanup evidence. Existing transitional grants remain exact;
this does not enable the marker-only policy or complete administrator init/reset.

### Host administration admission and reset

Administrator mutation and operator dispatch share the fixed root-owned host journal lock.
Operator requests retain a shared admission lease, check the durable enabled state, and recheck
operator authorization after acquiring that lease. The lease covers dispatch and cleanup, including
retained sessions. Administrator init/reset takes the exclusive lease; acquisition is cancellable
and bounded. Initialization enables admission only after completing the journaled setup.

Reset must retain the Jailer global inventory guard, then the network/global firewall guard, and
prove every owner's managed runtime state cleaned or absent before disabling admission and restoring
the recorded host state. It does not force-stop VMs. Queued requests cannot proceed on their earlier
authorization after reset; they must acquire shared admission and observe the disabled state.
Incomplete rollback retains disabled admission and its journal for explicit administrator retry.

Restoration compares exact recorded group identity, membership, applied sudoers bytes, and managed
settings; it preserves administrator changes rather than treating the old snapshot as unconditional
overwrite authority. Marker-only sudoers is a reset prerequisite: transitional raw-command grants
can bypass dispatcher admission and therefore cannot establish global quiescence. Missing or
malformed admission state refuses operator requests; only explicit administrator initialization can
publish enabled state. This is an implementation contract, not a completed qualification claim.

### Early privileged dispatch

`cmd/mvm/main.go` recognizes one reserved, versioned privileged marker before signal setup, `app.Initialize()`, Cobra,
user configuration, the user database, logging configuration, or plugin/service discovery. Once selected, this path can
only enter the privileged dispatcher; it cannot return to or invoke an ordinary CLI command.

The dispatcher:

- requires effective UID 0 and derives the invoking identity from sudo's trusted execution context;
- verifies the system executable and its directory chain are root-owned and not group/world writable;
- verifies that the invoking user is currently authorized by the `mvm` group;
- sanitizes its environment and uses absolute paths for root-side subprocesses;
- accepts only a versioned, bounded, typed request for a named operation;
- rejects unknown actions, extra arguments or fields, invalid identifiers, unsupported versions, and unchecked paths;
- never accepts raw commands, arbitrary argv, shell fragments, raw firewall syntax, or raw cgroup key/value input.

The sudoers entry may contain a wildcard after the reserved marker because operation arguments vary, but that wildcard
can reach only the early dispatcher. It cannot select the public CLI. The dispatcher remains the authoritative
allowlist, and every handler performs exact argument-count and type checks before side effects.

Synchronous actions return one bounded, versioned response envelope on their control channel. Success payloads are
action-specific. Failures preserve the original `DomainError` code, class, entity, and bounded partial-state details so
the normal-user client can make safe retry and recovery decisions. Logs and subprocess exit status are diagnostic only;
they never replace the structured result or turn a malformed/missing response into a generic successful operation.

The control channel is one full-duplex Unix stream socket duplicated onto file descriptor 0 across `sudo -n`. File
descriptor 0 is control-only and is marked close-on-exec before any handler can launch a descendant. Standard output and
standard error are never parsed as authority. VM console input/output must use a separate typed relay owned by the launch
implementation; it cannot reuse the control channel. Using descriptor 0 avoids sudo policy for inherited descriptors,
while the socketpair permits the client to upload a bounded release archive and receive an early rejection concurrently.
Root requires descriptor 0 to be an `AF_UNIX` `SOCK_STREAM` socket and requires its Linux `SO_PEERCRED` UID/GID to match
the authenticated sudo caller. The peer PID is positive and audit-only; it is not an authorization identity. The
production receiver owns `os.Stdin` directly and accepts no alternate reader or descriptor from its entry point.

The transport always executes exactly
`/usr/bin/sudo -n -- /usr/local/bin/mvm __mvm_privileged_v1 <fixed-action>`. It never uses `PATH`, `os.Executable`, the
current user binary, a caller-supplied executable/argv/environment/cwd/timeout, or a root-EUID bypass; the receiver
requires authenticated non-root sudo identity. `internal/lib/system` provides one concrete transport rather than
extending the generic command runner. Each capability package owns a minimal private `Exchange` interface and named
typed public methods; no public generic privileged call/action/decoder hook is introduced. Hermetic tests inject private
process dependencies and use a dedicated fake exchanger without extending `CommandRunner`, `RunCmdOpts`, `SpawnConfig`,
or the existing `FakeRunner`.

Each request starts with fixed `MVMREQ01` magic, a network-order 32-bit JSON-header length, and a network-order 64-bit
payload length. The strict header is at most 64 KiB and contains schema version 1, the action repeated from argv, and the
action-specific body. The action is 1 through 64 ASCII bytes, starts with an ASCII alphanumeric byte, and thereafter
contains only ASCII alphanumeric bytes, `.`, `_`, or `-`; the caller and receiver enforce the same grammar. The repeated
action must match. Only release install may carry a payload: either zero bytes or an exact stream of at most 128 MiB.
The caller half-closes its write side after the declared bytes, and root requires EOF so truncation or trailing bytes
fail closed before extraction, canonical publication, or promotion of unadmitted bytes. Anonymous staging may occur
while the declared stream is read. Zero-payload operations require EOF before effects.
Authentication, framing, and header failures may return an early error without draining an advertised payload; the
concurrent client treats the resulting uploader `EPIPE` as expected once it has a valid response. The request-header
read deadline is a fixed five seconds, and the release-install archive-payload read deadline is a fixed five minutes.
Each uses the earlier current context deadline when one exists. These are non-configurable security policy; the
receiver reads no second request and does not accept a caller-selected timeout.

Each response starts with fixed `MVMRES01` magic and a network-order 32-bit JSON length followed by at most 64 KiB of
strict schema-version-1 JSON. It contains the matching action, a closed `success` or `error` status, and exactly one typed
result or error. Error envelopes carry code, stable string class, message, operation, entity, and normalized details;
they never serialize wrapped causes, stacks, stderr, or arbitrary Go values. Wire details permit only bounded booleans,
strings, signed integers, and string arrays. Unsupported details are omitted visibly. Root half-closes the control
socket's write side after the complete frame, so the client can validate response EOF independently of process exit. An
error response delivered after all effects and cleanup exits successfully at the process layer. The codec returns a
decoded success/error outcome separately from protocol failure, so a valid root `DomainError` cannot be mistaken for a
malformed frame. A start failure has known no-effect status; any started process with a missing, malformed, truncated,
mismatched, oversized, or non-EOF response returns `CodeProcessError` with `process_started: true` and
`outcome_unknown: true`.

Every success or error response establishes its fixed five-second absolute write deadline immediately before delivery
and uses the earlier current context deadline when one exists. A valid long-running effect therefore does not consume
the response-write budget. Final error-envelope delivery computes that absolute deadline before applying
`context.WithoutCancel`; it never gains a fresh or unbounded interval after cancellation is detached. The
request-header, archive-payload, and response-write limits are compiled, non-configurable security policy.

The receiver rejects an initially nonblocking fd 0. Response writes do not depend on mutable shared file-status flags:
they use raw `SendmsgN` with `MSG_DONTWAIT|MSG_NOSIGNAL` and bounded `POLLOUT` waits against the already-established
absolute deadline. A duplicate descriptor changing `O_NONBLOCK` after admission therefore cannot bypass the deadline,
turn a full peer buffer into an immediate unclassified failure, or deliver `SIGPIPE` to the root process.

The transport returns bounded raw response bytes only together with an explicit indication that actual socket EOF was
observed; copying a complete-looking prefix into an in-memory reader cannot fabricate authority. The named capability
client decodes an EOF-qualified response with a non-cancelled context and lets either a valid success or valid remote
`DomainError` win over upload `EPIPE`, non-zero exit, or later reap diagnostics. Without one valid envelope, a pre-start
failure reports `process_started: false, outcome_unknown: false`; every post-start failure reports both values as true.

### Retained VM-exec authority-sidecar exception

The implemented and registered `jailer-vm-exec-session` action is the sole leased-lifetime exception to the
ordinary request/response rule above. It still uses the exact system binary, marker, action switch, sudo invocation,
and fd-0 AF_UNIX control socket. It handles one relay lease and exits; it is not a helper binary, daemon, generic
privileged channel, or second protocol listener. File descriptor 0 remains control-only. No `ExtraFiles`, `sudo -C`,
sudoers extension, environment input, caller path, raw command, or generic operation is permitted.

The normal `pkg/api` process opens and authenticates the existing source Firecracker connection. Only after it has read
the strict source request, resolved the exact destination, and allowed the directional policy does it start this action.
The initial closed request names the exact source/destination VM IDs and attaches exactly one source connection duplicate
with `SCM_RIGHTS` on the first request byte. After root pair admission, the normal process performs only the destination
Firecracker UDS `CONNECT` handshake, and a closed second phase attaches exactly one destination connection duplicate.
Every ancillary receive uses `MSG_CMSG_CLOEXEC`, rejects truncation and missing, extra, unknown, duplicate, or late
control messages, and proves one connected non-listening AF_UNIX stream. The action accepts no socket path, agent token,
target user, command, policy material, or response payload.

Root binds each live connection to its exact retained Firecracker record with `SO_PEERCRED`, `SO_PEERPIDFD`, PID/start
identity, complete active-process verification, and final liveness. Socket metadata proves the Firecracker peer, not
the selected guest port; the normal process's independent `SourceSession` token/bootstrap handshake proves the source
agent endpoint. Root reserves the exact active pair at the compiled host-global ceiling of eight, retains the
pair/capacity lease and both connection duplicates, and returns ready only after both FD proofs pass. Only after that
ready response may the normal process send the destination's token-and-command-bearing `DestinationRequest`; the
destination agent validates it before any effect.

The action-specific, closed, versioned session frames are bounded independently of ordinary `MVMRES01`; they cannot be
selected by another action. Explicit release, control EOF, caller crash, setup failure, or the absolute
`CLOCK_BOOTTIME` relay-stop deadline shuts down the shared connection descriptions and performs cancellation-detached
reverse cleanup before the child exits. The capacity record's four-second terminal/cleanup grace never extends
execution. A malformed or missing final outcome after process start remains outcome-unknown, and no retained authority
is inferred from process exit alone.

This exception preserves the ordinary transport unchanged for every other action. Production dispatch constructs the
retained server from the exact active-pair, global-capacity, Firecracker-peer, and absolute-stop authorities and
registers only `jailer-vm-exec-session`. The caller UID/GID passed to that server derives exclusively from the
authenticated control peer identity and never from request fields. Each source or destination descriptor remains an
opaque handler-owned capability, pinned and immutable through its sole synchronous binder call.

Authenticated failures that occur after control-channel structural admission but before action dispatch use the
action-specific `MVMXSES1` terminal failure, not ordinary `MVMRES01`, and do not drain request input. After dispatch,
the retained handler is the sole response and cleanup owner: it shuts down destination then source, releases the stop,
then releases destination/source peer pidfds before capacity, followed by process capabilities, active leases, and
pair roots. The registered action still has no API-owned relay listener/consumer; it receives no policy or relay
payload, and registration alone does not create a positive VM-to-VM path.

Receiver integration landed in two audit-friendly increments before any release action is registered. The first
increment admits only fd 0, sets and verifies close-on-exec, validates blocking `AF_UNIX`/`SOCK_STREAM` and
`SO_PEERCRED`, emits bounded early error envelopes only after structural channel admission and when a valid version-1
argv action is available, completes the response frame before `SHUT_WR`, and removes the obsolete standalone
EOF-delimited JSON decoder. A rejected closed action is not drained. The second increment adds closed, typed
trusted-release install/remove request and result values plus directly tested handlers. Install alone may consume its
declared payload through Jailer-owned exact-length and EOF admission; zero-payload install and remove require EOF before
their effects. Both handlers remained unregistered until the named Jailer client capability and its response-authority
tests completed in slice 6; they are now exact entries in the central switch.

### Implemented trusted-release handlers

Slice 5b implements the approved contract without registering either action. The two exact compiled internal actions
are `jailer-release-install` and `jailer-release-remove`. Their constants and all shared closed values live in
`internal/service/jailer`; they are exported only across Go's repository-local `internal` boundary and are not public
CLI or `pkg/api` interfaces. The closed shape is:

```go
const (
    TrustedReleaseInstallAction = "jailer-release-install"
    TrustedReleaseRemoveAction  = "jailer-release-remove"
)

type ReleaseSlot struct {
    Version      string `json:"version"`
    Architecture string `json:"architecture"`
}

type TrustedReleaseInstallRequest struct {
    Slot             ReleaseSlot `json:"slot"`
    AllowReplacement bool        `json:"allow_replacement"`
}

type TrustedReleaseRemoveRequest struct {
    Slot ReleaseSlot `json:"slot"`
}

type TrustedReleaseInstallOutcome string

const (
    TrustedReleaseInstalled TrustedReleaseInstallOutcome = "installed"
    TrustedReleaseReplaced  TrustedReleaseInstallOutcome = "replaced"
    TrustedReleaseUnchanged TrustedReleaseInstallOutcome = "unchanged"
)

type TrustedReleaseExecutableResult struct {
    SHA256    string `json:"sha256"`
    SizeBytes uint64 `json:"size_bytes"`
}

type TrustedReleaseInstallResult struct {
    Outcome       TrustedReleaseInstallOutcome   `json:"outcome"`
    Slot          ReleaseSlot                    `json:"slot"`
    ArchiveSHA256 string                         `json:"archive_sha256"`
    Firecracker   TrustedReleaseExecutableResult `json:"firecracker"`
    Jailer        TrustedReleaseExecutableResult `json:"jailer"`
}

type TrustedReleaseRemoveResult struct {
    Removed bool `json:"removed"`
}
```

The names, JSON fields, value domains, and action strings above are fixed. No request or result carries a path, URL,
caller hash, force flag, reference override, generic action, reader, or decoder field. The sole stream seam is:

```go
func (server *TrustedReleaseServer) Install(
    ctx context.Context,
    request TrustedReleaseInstallRequest,
    payload io.Reader,
    payloadLength uint64,
) (TrustedReleaseInstallResult, error)
```

The privileged adapter supplies one private deadline-aware raw-socket reader. Zero payload requires EOF before
`Install(ctx, request, nil, 0)`. Nonzero payload streams once through `Install`; existing Jailer archive-stage receive
exclusively owns declared-length and EOF admission. Anonymous staging may occur during the read, but no extraction,
canonical publication, or promotion of unadmitted bytes occurs before exact EOF. There is no 128 MiB buffer, second
stage, `io.LimitReader`, reusable reader interface, or replay.

One concrete `jailer.TrustedReleaseServer` owns the private `releaseAuthority` and exposes only named `Install` and
`Remove` methods. Privileged imports Jailer; the named Jailer client imports only `internal/lib/system` and
`internal/lib/privilegedwire`, never privileged. The server maps `AllowReplacement` to the existing closed intent and
converts only the fully re-admitted private manifest result into the exact result above. The
privileged package owns framing, deadlines, response delivery, and private exact install/remove function dependencies
for direct handler tests. There is no action registry, generic server interface, generic dispatcher, or decoder hook.

Each registered handler owns exactly one response transaction. Zero-payload install and remove require EOF before the
named effect. Nonzero install invokes `Install` once with the private stream; Jailer owns stream/EOF admission and no
canonical effect occurs before admission succeeds. The handler then emits exactly one typed success result or preserved
`DomainError` followed by `SHUT_WR`. Dispatch distinguishes an unhandled action from a handler-owned response failure,
so outer `run` never writes a second frame.

Each request reader carries the original operation context and one absolute deadline. It uses raw
`Recvmsg(MSG_DONTWAIT)` plus `POLLIN`, never `os.File.Read`, `SO_RCVTIMEO`, or mutable `O_NONBLOCK`. With cancellable
context, polling wakes and rechecks context at a compiled maximum 100 ms interval; uncancellable context may wait to the
absolute deadline. No individual cancellable poll waits longer than 100 ms, so cancellation never waits for the full
read deadline. The five-second header deadline starts immediately before decode. Nonzero install gets a separate
five-minute reader deadline after header decode for stream/EOF admission. Zero install/remove retain the header deadline
for EOF. The original context reaches Jailer; after EOF, the payload deadline does not constrain extraction/publication.
Install permits at most 128 MiB, remove permits zero, and the endpoint is never closed.

The response deadline is established immediately before each success or error delivery, not when the process or
receiver invocation starts. Final error delivery computes that deadline before `context.WithoutCancel` and retains the
earlier context deadline. The original `DomainError`, class, code, entity, and bounded postcommit details are preserved;
a response contains exactly one result or one error. Before success encode, require a valid three-value outcome, valid
slot exactly matching the request, lowercase 64-character archive/executable hashes, policy-valid executable sizes, and
exact nested values. The typed client repeats this semantic validation after decode. Remove Boolean is already closed.
Normal SQLite projection and postcommit retry acceptance belong to slice 7, not these handlers.

Focused L1 tests cover strict fields, types, nulls, duplicates, case conflicts, action mismatch, magic, schema,
truncation, and oversize; install zero/nonzero/oversize/truncated/trailing payloads; remove payload/trailing input; both
read deadlines, blocked-header/payload cancellation, and post-admission status mutation; zero/remove effects after EOF;
nonzero install once with publication only after Jailer admits EOF; all outcomes/remove Booleans; invalid fake effect
results; preserved `DomainError` details; response short writes, errors, half-close, and no double frame. The central
switch now registers only the two exact trusted-release actions; unknown actions remain rejected without reading.

### Authorization roles

The root-owned executable establishes code integrity. The `mvm` Unix group remains the authorization role for
passwordless privileged VM operations. Ordinary non-privileged commands do not require group membership.

Membership in `mvm` authorizes management of mvmctl-owned VM infrastructure; it does not authorize arbitrary host root
commands. The sudoers drop-in grants only the reserved privileged entry point of the root-owned system executable. It
does not grant the public CLI or raw `ip`, `iptables`, `iptables-restore`, `iptables-save`, `nft`, `modprobe`, or `sysctl`
commands.

`host init`, system-binary installation/replacement, group membership changes, sudoers changes, and `host reset` modify the
authorization boundary itself. They remain explicit administrator operations under the administrator's normal sudo
policy and are not exposed through the `mvm` group's passwordless dispatcher.

The approved administrator `host init` flow must support authenticated sudo and direct root with an explicit non-root
operator. A direct-root session must not guess that operator from a home/cache path or enroll root as the operator.
Selection, enrollment, early administrator dispatch, and root-owned mutation journaling remain implementation work.

The binary is never setuid and is not assigned broad Linux file capabilities.

### Typed privileged operation catalog

The initial dispatcher contains only the following named capabilities. Public callers retain domain-specific typed
methods; there is no generic privileged-operation interface.

| Capability | Allowed effect | Required binding |
|---|---|---|
| Trusted release install/remove | Verify and atomically manage an exact Firecracker/Jailer release pair | Fixed origin, version, architecture, root release manifest, active references |
| VM launch/abort/cleanup/reconcile | Create and recover one Jailer process, chroot, cgroup, and private mount namespace | Invoking UID, VM ID, exact release, root instance record, per-VM lock |
| Snapshot expose/remove | Mount one validated snapshot directory in the registered VM namespace | Invoking UID, VM ID, snapshot ID, pinned source/target descriptors |
| Volume expose/remove | Mount one validated volume at one typed drive ID in the registered VM namespace | Invoking UID, VM ID, volume/drive ID, pinned source/target descriptors |
| Image provision | Execute the existing typed provision operations inside one pinned managed image/rootfs | Invoking UID, managed resource identity, pinned root descriptor, bounded operation list |
| Bridge/TAP lifecycle | Create, configure, or remove an mvmctl-owned bridge or TAP | Invoking UID, network/VM identity, validated interface/address model |
| Neighbor invalidation | Delete only the dynamic guest-IPv4 neighbor on the registered managed bridge before host-veth exposure | Invoking UID, VM/endpoint identity, registered network, exact bridge and host namespace ([ADR-0021](0021-exact-managed-neighbor-invalidation.md)) |
| Firewall inspect/reconcile/teardown | Render and atomically apply the complete typed mvmctl ruleset | Invoking UID, typed firewall models, fixed mvmctl tables/chains/comments |
| Retained VM-exec session | Retain and peer-bind one exact source/destination connection pair under capacity and absolute-stop authority | Authenticated caller UID/GID, exact active VM identities and launch generations, pidfd-bound Firecracker peers |

Cgroup preparation and removal are part of VM launch/abort/cleanup rather than a public generic cgroup operation. Module
loading and sysctl mutation are administrator-owned host initialization steps, not operator dispatcher capabilities.

Adding a new privileged capability requires a new typed method, abuse cases, ADR-0016 review, and sudo threat-model
review. “Extensible for future use” is not a reason to add a generic action.

### Module placement and dependency direction

The privileged boundary follows the repository's existing service-subprocess architecture and does not create a second
application architecture:

| Package/file | Responsibility | Must not do |
|---|---|---|
| `cmd/mvm/main.go` | Detect the reserved marker and enter privileged dispatch before normal initialization | Parse domain requests, perform side effects, initialize the public CLI |
| `internal/service/privileged/` | Versioned envelope, bounded parsing, invoking identity, executable verification, and fixed action dispatch | Import `pkg/api`, `internal/cli`, or any `internal/core/*`; expose generic command execution or raw effect paths |
| `internal/service/jailer/` | Typed release, launch, namespace mount, cgroup, process, and cleanup handlers plus normal-user client calls | Orchestrate other core domains or trust user paths after validation |
| `internal/service/loopmount/` | Existing typed provisioning protocol and confined rootfs operations | Accept arbitrary host roots or unrelated unmount/PID targets |
| `internal/service/network/` | Typed root-side bridge, TAP, address, route, and neighbor mutations | Accept raw `ip` argv or own network business orchestration |
| `internal/service/firewall/` | Typed root-side firewall inspection and atomic managed-ruleset application | Accept raw nftables/iptables text from the caller |
| `internal/lib/authorityfs/` | Fixed descriptor-relative root-only ephemeral authority tree and closed named capability families | Import services, core domains, API, or CLI; expose raw paths/descriptors or generic lock names |
| `internal/lib/model/` | Shared typed request/value models used across boundaries | Import services, core domains, API, or CLI |
| `internal/lib/system/` | Subprocess transport and low-level process helpers | Become a generic privileged-operation API or render domain commands |
| `internal/core/{domain}/` | Existing domain logic and typed backend interfaces | Import another core domain or perform cross-domain orchestration |
| `pkg/api/` | Sole cross-core orchestration and public input validation | Implement root-side handlers or bypass typed service methods |

The central dispatcher performs only fixed routing and security-boundary checks. Actual effects remain in
capability-specific service packages and files. Each public client method keeps a domain name and shape, such as
`jailer.Launch`, `jailer.Cleanup`, `network.EnsureTap`, and `firewall.Reconcile`; there is no public
`ApplyOperations([]Operation)` or `RunCommand([]string)` method.

Where an existing leaf package needs privileged effects, it defines the smallest typed interface in the owning layer and
receives a concrete service client through construction. Leaf packages do not gain imports of `pkg/api`, `internal/cli`,
or core domains. The one existing loopmount service import exception is not generalized without a separate architecture
review.

Normal API `Input.Validate`/`Resolve` remains the caller-facing validation layer. Because the privileged dispatcher
receives data from an untrusted process, it independently enforces authorization, ownership, bounds, path confinement,
and system-damage invariants. These are receiver trust-boundary checks, not duplicated business validation.

### Implemented LoopMount client/protocol and rootfs-authority foundations

Task 13 now has a named normal-user client and closed protocol types for exactly three intended capabilities:
`ProvisionVM`, `InspectImage`, and `OptimizeImage`. The corresponding fixed action strings are
`loopmount-provision-vm`, `loopmount-inspect-image`, and `loopmount-optimize-image`. The client uses a private minimal
exchange seam and exposes no generic privileged call, decoder, executable, argv, command, shell, effect path, mount
target, or arbitrary operation list.

VM provisioning carries a canonical managed-cache locator, fixed-format VM ID, admitted rootfs size, closed filesystem,
and a typed plan. Image inspection and optimization carry the same namespace locator plus a fixed-format image ID,
admitted image size, closed filesystem, and, for optimization, a typed plan. VM resize is grow-only relative to the
admitted rootfs size, and a returned size must equal the requested resize or remain exactly unchanged when no resize was
requested. Image conversion is closed to ext4, and image shrink results cannot grow. Guest usernames are at most 32
bytes; SSH input is capped at 64 keys, 16 KiB per key, and 48 KiB total; agent tokens are canonical UUIDv4 values; and
agent ports are 1 through 65,535. Rootfs sizes are 128 MiB through 16 TiB, image sizes are 1 byte through 16 TiB, and
each result counter is at most 1,048,576. These validations are protocol admission only and do not make the cache
locator or resource identifiers root authority.

The client accepts a decoded success or remote `DomainError` only when the process actually started and the transport
observed authenticated socket EOF. A valid remote error preserves its code, class, entity, message, and bounded details
over later diagnostics. Every non-authoritative transport outcome uses `CodeProcessError`/`ClassInternal` with the fixed
action and stable `process_started` / `outcome_unknown` details: both false before start and both true after start.

The private receiver-side rootfs authority accepts the authenticated non-root caller out of band and treats the cache
locator only as a namespace hint. It pins `/` and each canonical cache component with retained descriptors, permits
mount crossing only during cache discovery, enforces the closed local-filesystem policy on the caller-owned cache root,
and records device, inode, and typed unique/legacy/unavailable mount identity. All resource descendants use
beneath/no-symlink/no-magic-link/no-cross-mount resolution. The receiver derives only these fixed selections:

| Operation | Rootfs leaf | Descriptor access |
|---|---|---|
| Provision VM | `vms/<vm-id>/rootfs.img` | Read-write |
| Inspect image | `images/staging/<image-id>/rootfs.img` | Read-only |
| Optimize image | `images/staging/<image-id>/rootfs.img` | Read-write |

Every fixed resource descendant directory is caller-owned with required owner access and no unsafe write or special
modes. The rootfs is a caller-owned one-link regular file with owner read/write, no group/world write, no execute or
special bits, and an exact size inside the protocol's hard VM or image bounds. Two synchronized metadata observations
bind device, inode, type, mode, UID, GID, link count, and size. The private lease retains the complete chain and the image
staging descriptor, exposes no path or generic descriptor accessor, and closes every descriptor in reverse order
through checked, cancellation-independent cleanup while preserving the primary `DomainError`. Deterministic
real-filesystem tests exchange every caller-owned cache/resource ancestor and leaf immediately before and after its
open; a request can only fail closed or retain the originally admitted rootfs, never the attacker object.

The private `Server` transaction foundation depends on exactly three narrow seams. `rootfsEffects`
contains exactly the named `ProvisionVM` and `InspectImage` methods, the private `imageOptimizeEffects` contains only
`OptimizeImage`, and `rootfsResourceLocks` contains only
`Acquire(context.Context, Caller, rootfsSelection) (rootfsResourceLockLease, error)`. A private service adapter now
implements the lock seam through the separate `authorityfs` LoopMount UID and canonical VM/image lock capabilities.
Provisioning and inspection validate the rootfs effect seam, while optimization validates only its separate effect
seam; every action also validates the shared rootfs authority and resource-lock dependencies. The production
composition root constructs only the concrete `ProvisionVM` and `InspectImage` adapters, binds the exact embedded-agent
accessor, and registers their exact handlers in the early privileged switch. Optimization remains unconstructed.

Each operation validates its closed request and authenticated caller before acquiring authority. It then acquires the
resource-lock lease, admits the fixed rootfs, invokes the named effect, validates the request-bound result, and unwinds
the action-specific effect cleanup lease, rootfs lease, and resource-lock lease in that exact order. Every cleanup uses
`context.WithoutCancel`. A partial lock acquisition that returns both a lease and an error still releases that lease
exactly once. Cleanup errors add bounded action-specific details without changing the primary `DomainError` code,
class, entity, operation, message, or existing details.

Effect code cannot supply generic mutation booleans or an arbitrary details map. VM provisioning has closed
`unchanged`, `modified`, `modified durability uncertain`, and `outcome unknown` states; image inspection has only
`unchanged` and `outcome unknown`; image optimization has closed unchanged, modified, image-replaced, corresponding
durability-uncertain, and outcome-unknown states. The coordinator derives the exact Boolean error details
`rootfs_modified`, `image_replaced`, `durability_uncertain`, and `outcome_unknown`. A missing, invalid, uncertain, or
otherwise non-success state fails closed even when result fields look valid, and every post-effect result is validated
against the admitted request before publication.

A VM resize replay may observe either the exact request's pre-grow rootfs size or its exact nonzero target size. The
rootfs authority admits only those two stable values, rejects any unrelated third size before effect invocation, and
records the actually observed size on the private rootfs lease delivered to `rootfsEffects.ProvisionVM`. The implemented
adapter uses it to distinguish a first grow from an already-converged replay without reopening a path or trusting
caller-reported post-effect state.

The accepted effect seam keeps `rootfsEffects.ProvisionVM` and `rootfsEffects.InspectImage` separate from the private
`imageOptimizeEffects` seam containing only `OptimizeImage`. Production constructs and registers only the provision
and inspect handlers. The optimize seam has no production implementation, construction, receiver handler, or
dispatcher registration and cannot gain them until durable shrink and image-replacement replay authority exists.

LoopMount operations serialize through exclusive, root-owned advisory locks at exactly:

```text
/run/mvmctl/                                      root:root 0711
└── authority/                                    root:root 0700
    └── <authenticated-uid>/                      root:root 0700
        └── loopmount/                            root:root 0700
            ├── vm-<32-lowercase-hex>.lock        root:root 0600
            └── image-<64-lowercase-hex>.lock     root:root 0600
```

The lock key is only authenticated UID, resource family, and canonical resource ID. Cache locator, admitted or target
size, filesystem, action, and plan are excluded. `InspectImage` and future `OptimizeImage` therefore contend on the same
image lock. Lock files are created descriptor-relatively beneath pinned directories with no-follow, beneath, and
no-cross-mount resolution. Every component is rechecked for exact type, owner, mode, link count where applicable, and
stable device/inode identity. Lock files are never unlinked during the boot: replacement could split exclusion across
old and new inodes. A lease performs checked, idempotent unlock and close under `context.WithoutCancel`, preserving a
primary `DomainError` and bounding cleanup details.

This lock layout depends on the shared privileged authority layout. The cycle-free `internal/lib/authorityfs` leaf
module now creates or admits exact `root:root` mode-`0711` `/run/mvmctl` and exact `root:root` mode-`0700`
`/run/mvmctl/authority`. Jailer index, release, UID, and VM-lock authority uses the module's closed Jailer family. The
implemented separate LoopMount family pins only the authenticated nonzero UID and fixed `loopmount` directory and
admits only canonical 32-lowercase-hex VM keys or 64-lowercase-hex image keys. It creates or verifies empty one-link
`root:root` mode-`0600` files, acquires exclusive advisory locks without unlinking them during the boot, and permits
unrelated canonical resources on one capability to acquire concurrently. The capability and acquired locks retain
pointer-held lifecycle state and perform checked idempotent cancellation-independent release exactly once, caching the
first cleanup result instead of retrying a potentially reused descriptor.

The private LoopMount service adapter derives the lock family and key only from the closed `rootfsSelection` and opens
the authority for the authenticated caller UID. Provisioning uses the VM key; inspection and future optimization use
the same image-key path. It retains a partially opened authority or acquired lock for coordinator cleanup, maps
cancellation/deadline acquisition failures as retryable `DomainError` values, and releases the lock before the parent
authority. Review corrected parent-capability serialization so one contended key cannot block acquisition of an
unrelated resource through the same capability. Focused L1 evidence covers the fixed hierarchy and key grammar,
unsafe-object rejection without repair, concurrent creation, creation and sync faults, same-resource contention,
cancellation, independent-resource concurrency, partial acquisition, error mapping, release ordering, copied leases,
and inactive capabilities. LoopMount does not import Jailer or duplicate the pathname initializer.

Each effect runs in the short-lived privileged receiver's new private mount namespace. It makes propagation recursively
private before attaching anything. The admitted `rootfsFD` is passed directly to loop-control ioctls with partition scan
and autoclear enabled; inspection also configures the loop device read-only. Namespace setup, loop configuration,
partition-device admission, mount/unmount, descriptor-relative guest-tree access, truncate, fsync, syncfs, and detach
use direct Linux syscalls. No caller path is reopened or passed to a child, and no `/proc/self/fd` or
`/proc/<pid>/fd` passthrough is constructed. Kernel-derived loop-device names and the root-owned private mountpoint are
the only paths a fixed host filesystem tool may receive.

The external host-tool allowlist is closed to read-only filesystem probing plus `e2fsck`, `resize2fs`, and `btrfs` for
their named filesystem grow operations. Each invocation uses a fixed executable and argv under the dispatcher's cleared
environment. No shell, `chroot`, guest executable, arbitrary operation, `losetup`, `mount`, `umount`, PID scan or kill,
or `/tmp` workspace is permitted. A tool that may have started a mutation but lacks authoritative completion makes the
effect outcome unknown.

The private mount-source selection policy consumes only pathless receiver-derived block identities and
filesystem probes. It accepts at most 16 partition probes. A raw source is accepted only when there are no partitions
and its filesystem exactly matches the closed request. Otherwise exactly one partition must match. Invalid identities
or filesystem values, reused or duplicate block identities, duplicate or out-of-range partition numbers,
raw-plus-partition ambiguity, and missing or multiple matches fail closed.

The implemented receiver derives partition candidates only from fixed `/sys/class/block`, bounds directory admission
to 65,536 entries and 16 partitions, retains exact device capabilities, and proves stable partition membership before
selection. Filesystem probing invokes only fixed `/usr/bin/blkid`, or fixed `/usr/sbin/blkid` when the first path is
absent, with a fixed argv/environment, a five-second cap with any earlier caller deadline winning, 32-byte stdout and
512-byte stderr ceilings, exact accepted exit states, and pre/post block-identity revalidation. A present but invalid
primary executable fails closed; neither `PATH` lookup nor a caller-selected executable is admitted. The selected
source is pointer-bound to that exact probe and exposes no path or descriptor accessor.

The private loop-device kernel contract admits only the fixed `/dev/loop-control` path with exact character-device
major `10` and minor `237`. It derives `/dev/loop<N>` only when `N` is a 20-bit index from `0` through `2^20-1`, then
requires the opened candidate to be a block device with major `7` and minor exactly `N`. Its `unix.LoopConfig` contains
the exact admitted rootfs descriptor and only `LO_FLAGS_AUTOCLEAR|LO_FLAGS_PARTSCAN`, with `LO_FLAGS_READ_ONLY` added
only for read-only access. Every offset, size limit, name, encryption value, block-size override, and legacy setup field
remains zero, and direct I/O is not enabled. Invalid descriptors, access modes, indices, or device identities fail
closed through the private LoopMount `DomainError` path with no usable result.

The implemented package-private attach capability opens only fixed `/dev/loop-control` and derived `/dev/loop<N>`
leaves with `O_RDWR|O_CLOEXEC|O_NOFOLLOW`, then uses `fstat` to recheck their exact identities. It obtains each candidate
with `LOOP_CTL_GET_FREE` and retries only configure-time `EBUSY`, with a hard limit of 16 attempts. It passes the pure
contract's exact admitted rootfs descriptor and access mode to one atomic `LOOP_CONFIGURE`. Configure failure closes
the candidate without issuing `LOOP_CLR_FD`, because another process may have won the free-device race.

A successful attach returns only a private lease, never a path or descriptor accessor. Its checked, idempotent release
uses `LOOP_CLR_FD` and closes the loop descriptor under `context.WithoutCancel`; `LO_FLAGS_AUTOCLEAR` remains receiver-
crash safety. If configuration succeeds but closing the loop-control descriptor fails, attachment returns both the
configured lease and the close error so the caller retains cleanup authority.

The implemented read-only image-inspection adapter locks its OS thread, unshares a private mount namespace,
makes propagation private, and mounts only the exact selected source at fixed `/run/mvmctl/rootfs` with
`ro,nosuid,nodev,noexec`. The inspection-only backing descriptor also uses `O_NOATIME` so loop reads do not invalidate
the before/after statx comparison merely by recording access. It revalidates source, mountpoint, filesystem, mount
table, and backing-image identity; reads
only bounded no-symlink/no-cross-mount `etc/os-release` or `usr/lib/os-release`; and unwinds root, mount, source,
partitions, loop, mountpoint, and image authority in reverse. `unchanged` requires the final admitted/statx snapshot to
remain stable and cleanup to succeed; uncertainty is `outcome_unknown`, with the primary `DomainError` preserved and
cleanup evidence bounded. The short-lived privileged receiver exits rather than returning its unshared OS thread to the
Go runtime. Live-kernel qualification and public/backend activation remain future work. The implemented grow effect
supports a raw
filesystem or a partition whose already-admitted capacity reaches the target; rewriting MBR or GPT is outside this
capability.

Provisioning writes only receiver-generated, fixed-purpose content through the mounted-root descriptor. The accepted
first subset is hostname and hosts content, DNS content, SSH keys and sudo policy for root or an already-existing parsed
guest account, fixed SSH service content, the embedded mvm agent and its fixed service/token content, and a bounded
fstab rewrite. Reads and replacements are bounded, no-follow, descriptor-relative, and durably synced. Service
enablement or key generation that requires guest code is deferred to guest boot; root never executes it on the host.
`InspectImage` mounts read-only with `nosuid`, `nodev`, and `noexec`, and reads only bounded fixed OS-release leaves.

A grow admitted at the old size truncates the retained descriptor to the exact target, syncs it, then grows the admitted
ext-family filesystem through fixed `e2fsck`/`resize2fs` or Btrfs through fixed `btrfs filesystem resize`, with
ext4/Btrfs convergence evidence. Grow-tool execution has a five-minute cap, with any earlier caller deadline winning. A
replay admitted at the target never truncates again: it probes filesystem
capacity and either reports convergence or completes the interrupted filesystem grow. Any third backing-file size is
rejected by the existing authority before effects. Fixed-content writes are idempotent, so the same request converges
after a crash without a caller-path reopen.

Before mutation, failure state is `unchanged`. A known mutation followed by leaf, directory, filesystem, unmount,
detach, and backing-file durability is `modified`. Failure to prove final durability after a known mutation is
`modified durability uncertain`. A possibly started mutating tool or otherwise non-authoritative mutation boundary is
`outcome unknown`. Effect cleanup precedes rootfs-lease and lock release and is cancellation-independent. Private mount
namespace teardown and loop autoclear contain a receiver crash; cleanup never guesses a host mount or kills a process.

The adapter persists the canonical agent token only at root-owned mode-`0600` `/etc/mvmctl/agent.token` beneath a
root-owned mode-`0700` `/etc/mvmctl`, and enables exactly one admitted init system: systemd through `sysinit.target`, or
OpenRC through its default runlevel. The latter historical runlevel choice is superseded by
[ADR-0024](0024-early-openrc-agent-startup.md), which accepts early boot activation without changing
the authentication or confined provisioning boundary; implementation and qualification remain separately recorded.
The initial subset deliberately does not preserve missing-user creation, cloud-init directory
copying without its own pinned capability, package-manager or deblob commands, recursive guest cleanup, guest host-key
generation, arbitrary file/copy/command operations, custom shells, partition-table growth, shrink, conversion, or image
replacement. These are public-cutover blockers, not permission to silently drop behavior. An explicit scope decision
must either accept each user-visible reduction or defer cutover until a safe typed replacement exists.

The user selected feature preservation for the resumed implementation pass: missing-account creation,
cloud-init injection, and automatic deblob require closed typed replacements, not removal or an
already-existing-account requirement. Guest account databases and bounded cleanup/configuration
operations use the admitted root descriptor. Cloud-init seed input requires its own pinned fixed-leaf
capability. Operations that inherently execute guest code, such as distribution key initialization,
may be installed as fixed receiver-generated guest-boot actions; they never execute on the host.
Queuing a guest-boot action is not evidence it has run. Arbitrary guest commands, caller scripts,
unbounded recursive traversal, and host-path copy interfaces remain excluded. This decision does
not claim the corresponding implementations have been verified.

This section records the implemented authority, selection-policy, inspection, provisioning, and private receiver path,
not public LoopMount backend behavior. The shared cycle-free authority module has separate Jailer and LoopMount
capability families, the private LoopMount service adapter implements the coordinator's canonical resource-lock seam,
the deterministic mount-source policy remains pathless, and the pure loop contract, attach/release capability, bounded
partition/probe admission, and read-only inspection and `ProvisionVM` adapters are implemented. Production constructs
the provision/inspect server and registers only `loopmount-provision-vm` and `loopmount-inspect-image`; the public
backend path still uses `mvm run provision`, raw wire operations and sudo, arbitrary unmount, and PID-killing cleanup.
No live-kernel qualification or public backend cutover follows from handler registration. The legacy `Provisioner`,
`Op`, path protocol, and cleanup functions must not be wrapped by the new adapter.

The preceding paragraph records the state at that implementation checkpoint, not the current 0.3.0 source. The later
public backend cutover removed `mvm run provision` and raw fallback; current behavior is described in `CONTEXT.md`.

### Release trust

The caller supplies a validated release version and architecture and may stream an exact-length bounded archive body for
cache efficiency. Privileged release code constructs the permitted Firecracker release and checksum URLs and obtains the
checksum independently from the fixed official origin with a dedicated bounded HTTPS-only client and proxies disabled.
It hashes the complete archive body against that checksum before parsing it. If no body is supplied, root uses the fixed
archive-fetch contract below. Root never opens a caller path or accepts a caller URL or checksum. The normal-user client
may read `MVM_ASSET_MIRROR`, but those streamed bytes are transport, never release authority.

Extraction reads the anonymous root-owned archive stage with bounded compressed/decompressed input and validates the
complete reviewed archive contract below before publishing any path. Only the exact Firecracker/Jailer pair is copied
to private root-owned staging descriptors. Their ELF class and machine must match the selected architecture without
executing downloaded code. The pair and strict root-owned release manifest are fsynced and atomically renamed into the
trusted store only after the complete archive and both executables pass admission. A referenced release cannot be
force-replaced.

ELF admission reads exactly the first 64 bytes of each extracted binary and performs no executable handoff. It requires
the ELF magic, ELF64 class, little-endian encoding, current ident/object versions, System V ABI version 0 with zero ident
padding, `ET_DYN`, a non-zero entry point, a 64-byte ELF header, program headers beginning at byte 64 with 56-byte
entries, and 1 through 64 program headers. Admission also receives the exact full-file size, enforces the 120-byte
through 64 MiB executable policy, and requires the complete declared program-header table to fit within that size. The
machine is exactly `EM_X86_64` (62) for `x86_64` or `EM_AARCH64` (183) for `aarch64`. A future upstream format change
fails closed until this reviewed policy and its tests are updated.

If upstream provides a stable verifiable signature or provenance mechanism, mvmctl should adopt it. Until then, the
fixed HTTPS origin and independently fetched checksum are an explicit supply-chain limitation, not a signature claim.

The receiver derives the source identity from the canonical release slot; none of these values are request fields. The
naming follows Firecracker's
[official binary-installation contract](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md#getting-a-firecracker-binary).
For version `<version>` without a leading `v` and architecture `<architecture>` in `x86_64|aarch64`, the fixed
derivation is:

| Value | Receiver-derived form |
|---|---|
| Official origin | `https://github.com/firecracker-microvm/firecracker/releases/download` |
| Release tag | `v<version>` |
| Archive | `firecracker-v<version>-<architecture>.tgz` |
| Checksum sidecar | `firecracker-v<version>-<architecture>.tgz.sha256.txt` |
| Archive root | `release-v<version>-<architecture>` |
| Firecracker member | `release-v<version>-<architecture>/firecracker-v<version>-<architecture>` |
| Jailer member | `release-v<version>-<architecture>/jailer-v<version>-<architecture>` |
| Trusted-store leaves | `firecracker`, `jailer`, and `manifest.json` |

This table freezes source construction and the two extracted member identities. It does not claim that those are the
only members in the upstream archive: the complete reviewed allowlist and format contract follow, and Task 6 must
enforce them before extraction is accepted. A packaging change must update the reviewed contract and tests; it must not
fall back to basename matching, caller-selected member names, or permissive extraction.

The v0.3 archive parser accepts only the separately audited x86_64 releases `1.10.1`, `1.14.2`, `1.14.3`, `1.14.4`,
`1.15.0`, `1.15.1`, `1.16.0`, `1.16.1`, `1.16.2`, and `1.17.0`. Source derivation and ELF admission also understand
`aarch64`, but that does not authorize an aarch64 archive: the available asset mirror contains no aarch64 release
archive, so extraction for that architecture fails closed until an architecture-specific member and format audit updates this decision and its
tests. Versions outside the exact audited x86_64 set likewise fail closed rather than assuming that a nearby release
uses the same packaging.

Archive admission is distinct from VM launch support. The v0.3.0 lifecycle admits only a matching
Firecracker/Jailer `1.17.0` pair for create, start, reboot, and restore. The authenticated launch request and the
unprivileged pair resolver reject another selected version before Jailer execution; audited older archives remain
available for explicit binary-management operations. Jailer `1.16.0` rejected the launcher's
`/proc/self/ns/net` handle as a symbolic-link loop; the upstream
[1.16.1 changelog](https://github.com/firecracker-microvm/firecracker/blob/main/CHANGELOG.md#1161) records the
reversal of that no-follow behavior.

Historical 1.16.2 decision: the user approved replacing the earlier 1.16.1 launch pin with 1.16.2 after
installed-candidate pause/resume QA reproduced the upstream vsock RX-gate defect while the guest and agent remained
alive. The
[1.16.2 release notes](https://github.com/firecracker-microvm/firecracker/releases/tag/v1.16.2) record its fix and a
snapshot-format change incompatible in both directions with 1.16.0/1.16.1. Fresh snapshots are required; older captured
release identities are not rewritten and no snapshot conversion is provided. The official x86_64 archive digest is
`32e3cdcd4081f91fe2b024a266f57dcb3b4e5fec5033e0cb22467ad7f7820bda`; its inspected 24 regular-file members match
the names, modes and ELF admission shape below, but its raw tar encoding differs as specified below. Runtime
qualification remains a separate release gate.

Approved update policy (2026-10-10): select the newest stable official Firecracker release and its exactly matching
Jailer release. The official [latest release](https://github.com/firecracker-microvm/firecracker/releases/latest)
resolved to [v1.17.0](https://github.com/firecracker-microvm/firecracker/releases/tag/v1.17.0) when checked on
2026-10-10, and the user approved that exact pair. Each update requires inspection of the authentic upstream archive,
a release-specific closed archive profile and member/ELF admission, review of launch/device/snapshot contracts, and
installed-candidate runtime qualification before release. A version bump does not inherit older qualification or
authorize archive repacking, a mixed Firecracker/Jailer pair, or unchecked runtime auto-update. Unsupported release
and architecture profiles fail closed. Snapshot release identities remain exact; this update supplies no snapshot
conversion or permission to rewrite older captured identities.

The authentic 1.17.0 x86_64 archive inspected on 2026-10-10 is 7,464,385 compressed bytes with SHA-256
`06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558`, matching the official sidecar and release asset
digest. Its exact 24-member set and modes match the contract below. Its 24,606,720-byte tar stream and maximum member
size of 3,676,680 bytes remain within the existing 32 MiB tar and 8 MiB member limits. Firecracker is 3,676,680 bytes
with SHA-256 `99ad0f5cd0514a88aad0e9ae8cfdb3cc3b4ab9d190e1194602406c786b5de7a5`; Jailer is 2,243,000 bytes with
SHA-256 `65ef226e96f0ceda55ba643f445801ef2cc0ea667ef67cad8ac4f406c9c8434f`. Both selected executable headers match the
existing ELF64/little-endian/x86_64 `ET_DYN` shape; complete production ELF admission remains an import gate.
The inspection establishes the reviewed archive profile; production
import and runtime qualification remain separate gates. Per-member alignment padding was not independently checked
by this inspection and remains subject to the existing production zero-padding checks.

For an accepted version, let `<root>` be `release-v<version>-x86_64` and `<binary>` be
`v<version>-x86_64`. The logical archive contains exactly 24 regular-file members, in any order, with this exact set:

- `<root>/{SHA256SUMS,LICENSE,THIRD-PARTY,NOTICE}`;
- `<root>/firecracker_spec-v<version>.yaml` and `<root>/seccomp-filter-<binary>.json`;
- `<root>/{firecracker,jailer,cpu-template-helper,rebase-snap,seccompiler-bin,snapshot-editor}-<binary>`, plus the
  corresponding exact `.debug` member for each tool; and
- six CPU-template leaves `<root>/<template>-v<version>.json`, where `<template>` is exactly one of
  `c3`, `t2a`, `t2`, `t2s`, `v1n1`, and `t2cl` for `1.10.1`, or exactly one of `C3`, `T2A`, `T2`, `T2S`, `V1N1`, and
  `T2CL` for the audited `1.14.2`, `1.14.3`, `1.14.4`, `1.15.0`, `1.15.1`, `1.16.0`, `1.16.1`, `1.16.2`, and `1.17.0`
  releases.

The six non-debug tool binaries are exact mode `0755`. Every other logical member, including every `.debug` member, is
exact mode `0644`. Member order, archive uid/gid, and archive mtime are not authority. Every logical member is a GNU
regular-file header with an empty prefix and link name; device fields follow the release-specific profile below.
Its final full member name is at most 63 bytes.
Traversal, absolute or non-exact names, missing or duplicate members, alternate modes, and any directory, symbolic link,
hard link, device, FIFO, sparse, or other type are rejected.

The older audited mirrored archives report as POSIX pax interchange archives at the logical layer. Their reviewed raw
representation is stricter: each logical regular-file header is immediately preceded by exactly one GNU local-PAX header named
`././@PaxHeader`. Its payload uses canonical POSIX records of the form `<decimal-length> <key>=<value>\n`, contains
exactly one `mtime` key and at most one each of `uid` and `gid`, and contains no other or duplicate key. `mtime` is a
canonical decimal seconds value with a decimal fraction; `uid` and `gid`, when present, are canonical unsigned decimal
integers. These metadata values are parsed only to constrain the format and are never used as ownership, mode, or time
authority. Any malformed record length or value, global PAX header, GNU long-name/long-link header, or other extension
header is rejected.

The separately audited 1.16.2 x86_64 archive instead uses exactly 24 plain GNU regular-file headers, with no PAX or
other extension headers. The authentic 1.17.0 x86_64 archive was separately inspected and uses that same closed profile.
Their magic/version bytes are exactly `75 73 74 61 72 20 20 00` (`ustar`, two spaces, NUL),
and both eight-byte device fields are exactly seven ASCII zeroes followed by NUL. All bytes from offset 345 through
the end of each header are zero. The UID metadata is the sole numeric exception: its positive eight-byte GNU
base-256 encoding represents publisher UID `14133424`, above the seven-octal-digit range. Admit this encoding only
for exact 1.16.2 and 1.17.0 UID metadata, with the marker byte exactly `0x80`, the next three bytes zero, and the remaining
unsigned 32-bit value above `2097151`; representable UID values retain canonical octal encoding. It never sets extracted-file
ownership. Negative, overflowing, or unnecessarily base-256-encoded values remain rejected. All other numeric fields
retain the canonical octal encoding, and strings, checksum,
member names, modes, content bounds and ELF validation retain their existing strict checks. Select this profile only
from the exact admitted release identity; older releases still require their local-PAX profile, and neither profile
accepts mixed or alternate encodings. Real 1.16.2 imports exposed both header-profile and UID-encoding differences,
demonstrating why adding a member allowlist alone is insufficient and why archive repacking is not an acceptable
workaround.

The gzip body contains exactly one member and no trailing compressed bytes. The decompressed tar stream is at most
32 MiB; the audited archives are 20,049,920 through 24,606,720 bytes. Each logical member is at most 8 MiB; the audited
maximum is 3,676,680 bytes. The logical count is exactly 24, while the compressed-body limit remains 128 MiB and the
selected-executable and manifest limits remain independently enforced. In the older local-PAX profile, mode, uid, gid,
size, and mtime use canonical octal encoding and unused device-major/minor fields are entirely NUL-filled. That profile
rejects non-octal/base-256 encoding and any non-NUL device field, including octal zero. The exact 1.16.2/1.17.0
plain-GNU profile uses the separately constrained UID and device encodings above; mode, gid, size and mtime remain octal-only. Both
profiles require the canonical six-octal-digit/NUL/space checksum form and a valid checksum. After the final logical
member, the stream contains exactly two all-zero tar end blocks followed only by
all-zero padding through gzip EOF. Non-zero padding, decompressed overflow, truncation, concatenated gzip members,
compressed trailing bytes, and any bytes outside this closed structure fail admission.

Validation is set-based and duplicate-sensitive, not order-sensitive. Only the exact Firecracker and Jailer members
are copied into private root-owned staging descriptors, and no executable, manifest, version directory, or other trusted
store path is published until the parser has consumed and validated the complete archive and both staged executables
have passed the closed ELF policy.

Checksum authority uses a dedicated client rather than the ordinary downloader. It performs one retrieval attempt of
the derived sidecar URL with a 15-second total deadline, 5-second dial/TLS/header timeouts, a 16 KiB response-header
limit, transport compression disabled, TLS 1.2 or newer, no proxy function, no response cache, and at most one redirect.
The client disables HTTP/2 and uses fresh HTTP/1 connections because Go's HTTP/2 transport may internally retry
bodyless GETs, which would violate the one-retrieval-attempt contract.
That redirect must remain HTTPS, contain no user information or fragment, and target exactly
`release-assets.githubusercontent.com`.
The response must be HTTP 200 and no more than 256 bytes whether or not it declares a content length. The accepted body
is exactly `<64 lowercase hexadecimal characters><two ASCII spaces><derived archive name><LF>`. Missing or additional
lines, CRLF, alternate filenames, uppercase digests, GNU binary markers, and other whitespace are rejected.

Zero-payload install uses a separate root-origin archive client. It revalidates the complete receiver-derived source
before constructing the request and performs one retrieval attempt and redirect chain: one initial HTTPS GET plus at
most one redirect GET, with no retry. The client disables HTTP/2 and uses fresh HTTP/1 connections because Go's HTTP/2
transport may retry bodyless GETs internally, which would violate the no-retry contract. Its dedicated transport uses
TLS 1.2 or newer, no proxy, cache, compression, or keepalive path, at most one live connection, 5-second dial,
TLS-handshake, and response-header timeouts, a 16 KiB response-header limit, and a fixed five-minute maximum further
bounded by the caller context and its deadline. It applies only fixed `Accept: application/octet-stream`,
`Accept-Encoding: identity`,
`Cache-Control: no-store`, and `User-Agent: mvmctl-trusted-release/1` headers.

At most one redirect is accepted. The redirect must remain HTTPS and target the exact host
`release-assets.githubusercontent.com` without a port, user information, or fragment. Its opaque signed query is
permitted because GitHub derives it; none of its fields become mvmctl authority. The redirected request is stripped of
all inherited headers and receives only the same fixed safe headers, with no authorization or cookie header.

The archive response must be HTTP 200 and expose one effective validated `Content-Length` from 1 byte through 128 MiB
after Go `net/http` processing. `net/http` rejects malformed or conflicting duplicates and deduplicates identical
duplicates; mvmctl rejects a missing or chunked length, any still-exposed multiple values, and any zero, negative, or
out-of-range effective value before the anonymous archive stage is mutated. No raw HTTP parser is required. The
checked response body is streamed exactly once and directly into the already-created root-owned
anonymous stage. The existing exact-length positioned-write, digest, EOF-probe, file-fsync, stable-metadata, and
zero-offset admission compares those bytes with the independently fetched checksum. Once stage receive begins, any
stream, digest, EOF, fsync, or stable-metadata failure poisons that stage, so only checked `Release` remains valid. A
response-body close failure after otherwise successful receive also poisons the stage and prevents parsing. Body close
is checked on every path. Root creates no temporary path, in-memory copy, replay stream, ordinary-downloader request,
or asset-mirror access for this path.

The fixed `manifest.json` leaf uses schema version 1 and is at most 4 KiB. Its closed JSON schema contains exactly the
canonical release slot, the archive SHA-256 digest, and separate Firecracker and Jailer objects containing a SHA-256
digest and `size_bytes`. All digests are exactly 64 lowercase hexadecimal characters. Each executable size is between
120 bytes (one complete ELF64 header and one program header) and 64 MiB. The audited x86_64 releases use no
more than 3,676,680 bytes for either selected executable, so the upper bound leaves substantial growth room while
preventing a corrupt root manifest from authorizing an unbounded verification pass. An upstream executable exceeding
the bound fails closed until the policy is reviewed; the bound is architecture-neutral and does not substitute for the
still-required aarch64 archive-member audit.

Historical 1.16.2 manifest example:

```json
{
  "schema_version": 1,
  "release": {"version": "1.16.2", "architecture": "x86_64"},
  "archive_sha256": "<lowercase-sha256>",
  "firecracker": {"sha256": "<lowercase-sha256>", "size_bytes": 3527456},
  "jailer": {"sha256": "<lowercase-sha256>", "size_bytes": 2181264}
}
```

Decoding rejects unknown, missing, duplicate, case-conflicting, trailing, wrongly typed, oversized, or out-of-policy
values. The executable hashes in a successfully decoded manifest are the sole source of the release identity supplied
to instance registration; the unprivileged request never supplies them.

Trusted-store traversal starts at a pinned `/` descriptor and opens every fixed component with `O_NOFOLLOW` relative to
its retained parent. `/`, `/var`, `/var/lib`, and the existing shared `/var/lib/mvmctl` state base must be directories
owned by UID 0 without group or world write access. Existing shared-base metadata is admitted unchanged; the private
`binaries`, architecture, and version directories are exactly `root:root` mode `0700`.
`firecracker` and `jailer` are one-link root-owned regular files of mode `0755`; `manifest.json` is a one-link
root-owned regular file of mode `0600`. A missing architecture or version directory is an ordinary binary-not-found
result. Once the version directory exists, a missing or unsafe fixed leaf is an incomplete/corrupt trusted release and
fails as `binary.untrusted`, never as an absent release. Reads retain the version-directory descriptor, open each leaf
once, compare pre/post-read descriptor identity and metadata, and do not reconstruct a pathname.

Write-side store preparation never creates `/`, `/var`, or `/var/lib`. It may create only the fixed `mvmctl` and
`binaries` components relative to their already pinned parents. A component created by this call is explicitly set to
`root:root 0700`; an `EEXIST` result is treated as a concurrent creation and verified without changing its metadata.
Admission distinguishes the shared `mvmctl` base from the private `binaries` directory using the respective ownership
and mode rules above. After a newly observed component is admitted, both that directory and its parent are fsynced
before traversal continues. Symlink, replacement, unsafe metadata, cancellation, and durability failures close all
acquired descriptors in reverse order and fail closed. This foundation creates no architecture/version slot and writes
no archive or executable bytes.

Archive staging uses an anonymous regular file created on the pinned trusted-store filesystem with
`O_TMPFILE|O_EXCL|O_RDWR|O_CLOEXEC` relative to the `binaries` descriptor. It has no pathname and cannot later be linked
into the namespace. The descriptor must be `root:root`, exact mode `0600`, link count zero, and initially empty before it
can receive bytes. A filesystem without these anonymous-file semantics fails closed; there is no fallback to `/tmp`, a
visible random pathname, a replayable second stream, or a large in-memory archive. The stage is a private checked lease
and is not itself an installed release or executable authority.

Caller-supplied archive admission is a single-use transition on that stage. The declared body is 1 byte through
128 MiB; zero bytes select the separate root-fetch path and never represent an empty archive. Admission uses a fixed
32 KiB buffer and monotonically positioned writes so the descriptor offset remains zero. It consumes exactly the
declared bytes, hashes those same bytes once, and requires stream EOF with a one-byte probe; truncation, trailing data,
or disagreement with the independently fetched digest fails as untrusted input. Acceptance requires file `fsync`,
stable descriptor identity, exact post-write size and metadata, and an unchanged zero offset. Once stream consumption
starts, any failure poisons the stage and only checked release remains valid; failed bytes cannot be retried or parsed.

Executable admission opens the fixed `firecracker` and `jailer` leaves with `O_NOFOLLOW|O_NONBLOCK` relative to that
retained version-directory descriptor. The nonblocking open prevents an unsafe special-file leaf from stalling root
before type admission. Each descriptor must identify a one-link `root:root` regular file of exact mode `0755`, with a
size equal to its manifest entry and within the hard executable bound. Verification uses bounded positioned reads from
offset zero with a fixed 32 KiB buffer: it hashes exactly the declared bytes, captures the first 64 bytes for the closed
ELF policy, and probes the next byte so truncation and growth fail closed. Positioned reads leave the descriptor offset
unchanged. A second descriptor stat must match device, inode, type and mode, link count, owner and group, size,
modification time, and change time from the first stat. The service retains those same verified descriptors for the
later launch handoff; it never validates one pathname and executes a reopened pathname. Failure to admit `jailer`
closes an already admitted `firecracker`, and cleanup preserves the primary domain error while reporting any close
failure.

Installed-release preparation acquires the canonical release-slot lease before opening the trusted store or resolving
`manifest.json`. One private prepared value then owns that lease, the pinned store and version directory, the verified
manifest-derived release identity, and the exact admitted executable descriptors. Preparation failure releases acquired
resources in strict reverse order; successful release closes executables, version traversal, store traversal, and only
then the release-slot lease. Cleanup always uses a cancellation-independent context and preserves the primary domain
error while joining cleanup diagnostics. This slice exposes only preparation and checked release. Launch registration
remains deferred until the process-identity work can transfer the release lease and executable ownership together.

Trusted-release publication is one descriptor-relative directory transaction under that same release-slot lease. A
verified and fsynced architecture directory may remain empty after a failed or interrupted install; it is safe managed
structure, not an installed release. A candidate directory is exact `root:root` mode `0700` and uses the reserved,
slot-scoped name `.mvm-release-<slot-digest>-<nonce>.tmp`, where `<slot-digest>` is the 64-character lowercase SHA-256
used by the release-slot lock and `<nonce>` is 32 lowercase hexadecimal characters from 16 cryptographically random
bytes. The candidate contains only the fixed `firecracker`, `jailer`, and `manifest.json` leaves. Both finalized
anonymous executables are linked into it descriptor-relatively; the strict manifest is encoded, positioned-written,
and fsynced in an anonymous root-owned mode-`0600` descriptor without accepting a pathname. Production links each
anonymous object with descriptor-to-descriptor `linkat(..., AT_EMPTY_PATH)`; `/proc/self/fd` linkage exists only in
tests and is not a production authority path. Each linked file, the candidate directory, and the architecture directory
are fsynced in that order before commit. Every writable staging descriptor is checked closed before the complete exact
three-leaf candidate is re-admitted through its retained directory descriptor by the same manifest/executable read path
used for installed releases.

An install's `allow replacement` intent is permission, not a replace-only mode. An absent canonical slot installs
normally with or without that permission. An existing canonical version directory must contain exactly the three fixed
leaves and pass the shared strict manifest, full-file hash, and ELF admission before its canonical manifest may be
compared with a candidate. An exact canonical-manifest match is idempotent and reports unchanged with or without
replacement permission. It does not scan instance references because the release authority bytes and identity do not
change. A different existing release may be replaced only when the request explicitly allows replacement, the current
manifest and both executable leaves pass complete installed-release admission, and
`requireUnreferenced(current.releaseIdentity())` succeeds while the slot lease remains held. An unreadable, incomplete,
or corrupt installed slot always fails closed; replacement is not a repair bypass.

The private install result has one closed outcome: `installed`, `replaced`, or `unchanged`. It also carries the exact
release slot, archive digest, and executable digests and sizes from the fully re-admitted strict manifest. The manifest
metadata is the single source; the contract requires no redundant stored identity, and identity may be derived when
needed. The normal-user process consumes returned metadata and never reopens the root-owned mode-`0700` store.

Any precommit error returns a zero result. After an absent-install or replacement commit, the corresponding outcome and
metadata remain returned with any postcommit error. An unchanged result becomes authoritative only after the transaction
and its candidate cleanup complete; a candidate cleanup failure before that point returns a zero result and requires
retry. A later outer slot-lease release failure retains `unchanged` and its manifest metadata alongside the error.

An absent install commits with descriptor-relative `renameat2(RENAME_NOREPLACE)` from the reserved candidate name to
the canonical version leaf. A replacement commits with descriptor-relative `renameat2(RENAME_EXCHANGE)`, which moves
the old complete version directory to the reserved candidate name. Lack of either kernel operation is a host-capability
failure; there is no plain-rename, copy, per-file, or other non-atomic fallback. Successful rename/exchange is the
observable commit point. Any later error preserves the primary `DomainError` and adds `release_installed=true` or
`release_replaced=true`. Failure to fsync the architecture directory after that commit also adds
`durability_uncertain=true`; code never attempts to roll back a visible committed release. The successful absent rename
transitions the candidate capability to installed state before the post-commit parent fsync, and all later cleanup is
close-only so it cannot unlink canonical release leaves.

After a replacement commit and successful architecture-directory fsync, retirement unlinks only the three fixed leaves
through the retained old-directory descriptor, fsyncs that directory, removes the reserved directory, and fsyncs the
architecture directory again. Failure before the old directory is removed adds `retired_release_retained=true` and
does not disturb the new installed release. Failure of the final architecture fsync adds `durability_uncertain=true`.
Cancellation after commit follows the same state-reporting and cancellation-independent cleanup rules.

Before staging a new candidate, recovery under the same active release-slot lease scans only names with that slot's
exact reserved prefix. It requires the complete reserved-name grammar, opens each matching directory and leaf without
following links, and admits every matching candidate before the first unlink. A removable candidate is an exact
managed directory containing a subset of the three fixed leaves, each a root-owned regular file with its fixed mode,
one hard link, and bounded size. Any malformed matching name, unexpected entry, type, owner, mode, link count, size, or
unreadable state fails closed before cleanup and leaves every candidate for operator inspection.

Once cleanup begins it is cancellation-independent and resumable. For each admitted candidate, recovery unlinks only
the fixed leaves in a deterministic order, fsyncs the candidate directory, removes the now-empty directory, and fsyncs
the architecture directory. Admission records each reserved directory's device and inode. Recovery reopens its exact
reserved name and rechecks that binding immediately before the first leaf unlink and again before `rmdir`; a replaced
name is never deleted. A final architecture-directory fsync also runs when no candidate remains, allowing a retry to
confirm a prior removal whose final durability report failed. Recovery never recursively removes content. This covers
pre-commit candidates, post-exchange retired directories, and post-removal remnants without treating arbitrary
architecture-directory entries as disposable.

Atomic removal is a separate private transaction with this intentionally narrow interface:

```go
func (authority *releaseAuthority) removeInstalled(
    ctx context.Context,
    slot releaseSlot,
) (removed bool, err error)
```

The method accepts only a validated release slot. It accepts no path, URL, digest, force flag, reference bypass, or
generic operation. It acquires that slot's release lease before opening the store and retains the lease through final
cleanup and fsync. Read traversal is existing-only and never creates the store, architecture, or version directory. A
safely absent store or architecture is idempotent unchanged and performs no reference scan. Unsafe or unreadable state
fails closed.

Within an existing architecture, removal inspects the canonical name before recovery mutates any reserved remnant. If
the canonical version is safely absent, it runs matching-remnant recovery under the same lease and then returns
unchanged without a reference scan. If the canonical version exists, it must first contain exactly `manifest.json`,
`jailer`, and `firecracker`, pass the shared strict manifest, full-file hash, and ELF admission, reside on the
architecture directory's filesystem, and have its directory device and inode retained. A corrupt or unsafe canonical
release therefore causes zero recovery mutation. Only after that complete admission and identity binding succeeds does
removal recover matching reserved remnants under the same lease.

After recovery, the active slot lease passes the canonical release's exact manifest-derived identity to
`requireUnreferenced`; unreadable or corrupt reference authority fails closed. Immediately before commit, removal
reopens the canonical name, verifies its retained device/inode binding, and checks cancellation.

Removal generates only the exact slot-scoped reserved-name grammar above and validates every generated name. The
name-generation and no-replace-rename transaction permits at most eight total attempts: the first plus at most seven
retries. Only `EEXIST` from the no-replace rename is retryable; name generation, grammar validation, cancellation,
binding, and every other rename error fail immediately. The sole commit is descriptor-relative
`renameat2(RENAME_NOREPLACE)` from the canonical version name to one fresh reserved name within the pinned architecture
directory. Unsupported kernel semantics, cross-filesystem movement, or any other rename failure has no fallback to
plain rename, per-file movement, copying, or recursive removal. Rename success immediately transitions the private
removal target to committed, close-only state and fixes `removed=true` before any later fallible operation.

Post-commit work ignores cancellation and first fsyncs the architecture directory. It then closes the old executable
admission but continues best-effort cleanup if close fails, verifies that the reserved name still binds the retained old
directory, unlinks `manifest.json`, `jailer`, and `firecracker` in that fixed order through the retained directory
descriptor, and fsyncs that directory. It reverifies the reserved binding before `rmdir` and fsyncs the architecture
directory again after a successful removal. Leaf failures do not prevent later safe fixed-leaf cleanup, but `rmdir`
occurs only after the fixed leaves, old-directory fsync, and binding checks permit it. Target release is always
close-only; no release path may unlink the canonical name or a replacement reserved name.

Removal-owned rename, fsync, unlink, and `rmdir` failures use `CodeBinaryRemoveFailed` with `ClassInternal`. Shared
store admission and reference-authority `DomainError` values retain their original code, class, entity, details, and
wrapped cause; removal cleanup and annotations never recode them.

Every error after the rename preserves the primary `DomainError` and adds `release_removed=true`. Failure of the first
architecture fsync also adds `durability_uncertain=true` and `retired_release_retained=true`. A failure before `rmdir`
or a failed `rmdir` adds `retired_release_retained=true`; failure only at the final architecture fsync adds
`durability_uncertain=true` without claiming that the retired directory remains. Pre-commit errors add none of these
details because the canonical release remains installed.

The commit makes the canonical slot absent in one directory operation; it never exposes a partial canonical release. A
crash before commit leaves the complete canonical release. A crash after commit leaves the canonical slot absent and a
complete or safe fixed-leaf subset under the reserved name. A retry follows the same admission order: it admits an
existing canonical release before recovery, or recovers first and returns unchanged when canonical is safely absent. A
retry after `rmdir` still fsyncs the architecture directory to confirm durability. Corrupt recovery state always fails
closed for operator inspection. `RemoveAll`, pathname reconstruction, and recursive cleanup are prohibited.

L1 removal tests cover absence at each store level without a reference scan; complete admission and exact reference
identity; corrupt-canonical rejection with zero recovery mutation; referenced and corrupt-reference rejection;
same-filesystem and both canonical/reserved binding races; success on the eighth total attempt; exhaustion after eight
`EEXIST` results; immediate failure without retry for every non-`EEXIST` error; cancellation before and after commit;
every no-replace syscall classification; the first parent fsync; admission close; all three leaf unlinks; old-directory
fsync; both reserved-binding checks; `rmdir`; the final parent fsync; error-code and combined primary-error metadata;
close-only release; and crash/retry at every commit and cleanup boundary. Recovery tests prove all matching entries are
admitted before mutation, binding replacement cannot delete a different directory, only safe subsets of the three fixed
leaves are accepted, and every observable canonical slot is one complete three-file release or absent.

A future public `--force` may bypass only an untrusted SQLite projection warning in the ordinary process. It is never
sent to root and never bypasses root-owned instance references, corrupt reference authority, store admission, or any
other receiver invariant.

#### Architecture-scoped display projection

The SQLite `binaries` table now records `architecture`. Its active-member uniqueness is
`(type, architecture, version)`, and its default uniqueness is `(type, architecture)`. Binary list, prefix,
type/version, latest, and default resolution are scoped to the runtime architecture; the Jailer migration pairs a
Firecracker row only with a same-architecture Jailer row. Stable display IDs for root-authoritative executable results
derive from type, architecture, version, and executable SHA-256.

The repository now has one atomic `ReplaceReleaseProjection` transaction for a complete
`(architecture, version)` Firecracker/Jailer pair and one exact-slot `RemoveReleaseProjection` operation. Replacement
soft-deletes a superseded active member, preserves or explicitly selects each architecture-scoped default, and rolls
back both members on failure. Removal soft-deletes only the exact architecture/version slot. Neither operation changes
the same version for another architecture.

Public release-authority Slice 2 is implemented. `mvm bin pull` resolves one exact release, optionally transfers the
exact local mirror archive, and calls the registered typed install action before any SQLite read. Only an authoritative
installed/replaced/unchanged result can replace the projection. A root error is returned unchanged with no SQLite
write; projection failure retains the root outcome and marks repair required so an idempotent retry can reconcile it.

`mvm bin rm` accepts exact release versions and sends root only version plus runtime architecture. Root removal or
already-absent results reconcile the exact projection slot. Local VM/snapshot references are advisory only, and
`--force` suppresses that warning without changing the root request. Local list/default/prune read the architecture-
scoped display projection without statting root-owned paths.

Release-authority Slice 3 is implemented. The local downloader, source builder, filesystem removal methods, path and
checksum Jailer installer, `mvm run jailer install/remove-release` actions, and path-bearing legacy install result are
deleted without compatibility code. The typed trusted-release client/receiver is the sole release mutation path.
The former transitional VM launch path has been replaced by `VMLaunchRequest` through the typed lifecycle client in
`internal/core/vm/lifecycle.go`. `ResolvePair` remains a binary-service helper, but production launch does not call it.
SQLite remains untrusted throughout.

Implementation note (2026-08-29): the private Jailer service derives the exact source identity from a validated
`(version, architecture)` release slot and rejects non-canonical slots before constructing any source value. Its
dedicated checksum authority independently fetches the derived sidecar with the closed transport policy above and
returns a typed archive digest only after exact grammar validation. Forged private source values fail before a request,
and response cleanup preserves the primary `DomainError` metadata. The private ELF admission parser validates the
bounded header shape, selected architecture, exact bounded file size, and complete program-header-table extent without
loading or executing candidate bytes. The private manifest codec enforces the closed schema, record and executable
bounds, typed digests, and manifest-derived instance release identity.
The private read-side store foundation pins and validates the fixed root/architecture/version directory chain, then
reads `manifest.json` once through the retained slot descriptor with stable metadata and exact slot verification. It
then opens the two fixed executable leaves nonblocking, verifies their exact metadata, manifest sizes and full hashes,
closed ELF policy, read bounds, and pre/post-read stability, and retains the same descriptors at offset zero. The private
release authority now acquires the release-slot lease before those reads and returns one prepared value owning the lease,
pinned store chain, manifest-derived identity, and verified descriptors with checked reverse cleanup. These foundations
are not yet wired to the privileged request or legacy installer. The write-side store foundation also creates or opens
only the fixed managed `mvmctl/binaries` base through pinned ancestors, corrects metadata only on directories it created,
and durably syncs each newly observed child and parent. It can now create and retain the fixed anonymous archive stage
described above, including fail-closed metadata admission, cancellation-independent cleanup, and cleanup-error
preservation. That stage now admits one bounded exact-length caller stream with positioned writes, exact EOF,
independent-digest verification, fsync, stable identity and metadata, zero offset, and permanent poisoning after any
started failure. The exact audited x86_64 archive versions, complete 24-member allowlists, raw gzip/PAX/tar structure,
metadata grammar, and extraction bounds are now frozen above; aarch64 remains fail-closed pending its own archive audit.
The strict bounded gzip/PAX/GNU-tar parser now enforces that closed contract, routes bytes only for the exact
Firecracker/Jailer members through its private selected-writer seam, retains the anonymous archive descriptor at offset
zero, and poisons the stage after any started failure. Mirror-backed validation passed for all eight audited x86_64
release archives listed above. The selected-writer seam is now backed by two root-owned anonymous selected-executable
staging descriptors. Extraction writes only the exact Firecracker/Jailer bytes with positioned sequential writes.
Finalization binds each complete file's exact size and full-file SHA-256 digest to the closed ELF admission policy,
changes both admitted files to exact mode `0755`, fsyncs them, and re-verifies final descriptor identity, metadata, and
zero offset. Unit and fault tests cover this lifecycle, and the complete staging, extraction, and finalization path has
also passed against all eight cached audited x86_64 archives. Both executable stages remain anonymous and unpublished.
The write side now creates and pins the fixed architecture directory only while the exact active release-slot lease is
held, durably admitting that directory before use. Slot-scoped recovery enforces the complete reserved candidate-name
grammar and fail-closed directory/leaf metadata policy, admits all matching candidates before deletion, and performs
only cancellation-independent, resumable fixed-leaf cleanup with ordered fsyncs. The device/inode binding rechecks
required above remain pending and must land with removal before recovery is used by a privileged action. Strict
manifest staging and candidate assembly are now implemented. The canonical manifest is written and fsynced anonymously.
The finalized Firecracker, Jailer, and manifest objects are linked into one exact root-owned mode-`0700` reserved
candidate;
the linked files are fsynced first, followed by the candidate directory and then the architecture directory; all
writable descriptors are checked closed; and the complete exact candidate is re-admitted through the shared
installed-release verifier. The production linker uses only `AT_EMPTY_PATH`. Fault injection covers candidate creation,
linking, metadata checks, fsyncs, checked writable-stage closure, re-admission, discard, recovery, cancellation, and
partial failures. Candidate assembly itself creates no canonical version directory. Both private publication
transitions are now implemented. An existing canonical version must have exactly the three fixed leaves and pass the
shared strict manifest, full-file hash, and ELF admission before an identical canonical manifest returns unchanged
without a reference scan. A different complete release conflicts on absent-only publication; explicit replacement
passes the old manifest-derived identity to the active release-slot lease's exact `requireUnreferenced` scan. Unsafe or
corrupt installed or reference-authority state fails closed. Immediately before replacement, both the candidate and
canonical directory name-to-identity bindings are rechecked.

An absent slot commits only through descriptor-relative `renameat2(RENAME_NOREPLACE)` with no fallback. Explicit
replacement commits only through descriptor-relative `renameat2(RENAME_EXCHANGE)` with no absent-install fallback.
Exchange success changes the candidate to replaced, close-only state before cancellation-independent post-commit work.
That work fsyncs the architecture directory, unlinks only the three fixed old-release leaves through the retained old
directory descriptor, fsyncs the retired directory, rechecks its reserved-name binding, removes it, and fsyncs the
architecture directory again. Post-commit errors preserve the primary `DomainError` and report
`release_replaced=true`, plus `durability_uncertain=true` or `retired_release_retained=true` where applicable. L1 tests
cover reference and corrupt-authority rejection, both binding races, cancellation boundaries, exchange syscall errors,
both parent fsyncs, every fixed retirement step, cleanup, recovery, and combined-error metadata. Private end-to-end
install composition now selects caller-stream or root-fetch admission, independently resolves checksum authority,
assembles and publishes the exact candidate, and returns a closed outcome with fully re-admitted manifest metadata.
Precommit failure returns a zero result, while committed results survive post-commit cleanup errors. This private path
also implements atomic installed-release removal and the reserved-directory recovery binding correction. Removal uses
existing-only traversal, full canonical admission before recovery, exact reference proof, an eight-attempt
`RENAME_NOREPLACE` commit, explicit committed/close-only target state, ordered fixed-leaf retirement, and exact
post-commit details. Recovery now rechecks each reserved directory's device/inode binding before leaf cleanup and
before `rmdir`. This private path now has registered typed receiver handlers, a named caller capability, and public
pull/remove API consumers. Legacy routes are deleted; the aarch64 archive audit and L2 release qualification remain
Task 6 work.

The strict wire codec and caller socketpair process transport, including concurrent upload/response, EOF qualification,
half-close, and bounded reaping, are implemented. Receiver increments 5a and 5b are also implemented. The production
entry owns fd 0 directly; admission sets and rechecks `CLOEXEC`, rejects initial `O_NONBLOCK`, verifies
`AF_UNIX`/`SOCK_STREAM` and a positive peer PID from `SO_PEERCRED`, and matches the peer UID/GID to the authenticated
sudo caller before environment sanitization, executable verification, group authorization, or action dispatch.
Structurally admitted failures receive one matching bounded error frame
under the fixed absolute response deadline, followed by `SHUT_WR`; malformed invocation or channel admission receives no
frame, and closed actions are rejected without reading request bytes. Raw nonblocking `SendmsgN` plus bounded `POLLOUT`
keeps response delivery deadline-safe even if a duplicate descriptor later mutates shared status flags. The caller and
receiver now share the exact closed action grammar, and the obsolete standalone EOF-delimited JSON decoder is removed.
L1 fault tests cover admission and ordering, grammar parity, peer mismatch, framed-error failures, deadlines,
cancellation, no-drain behavior, and cleanup. Real socketpair tests prove kernel peer authentication and response EOF
while the receiver process remains alive, plus the status-flag mutation deadline case. Independent audit findings on
initial blocking-mode validation, post-admission status-flag mutation-safe response deadlines, caller/receiver grammar
parity, and process-independent EOF proof were corrected before commit.

Slice 5b adds the exact closed release values and concrete authority-owning `TrustedReleaseServer`. Its install method
accepts the typed request plus one reader and declared length; nonzero input streams once into Jailer's existing archive
stage, which owns exact-length and EOF admission before extraction or canonical publication. Zero-payload install and
remove require EOF before their effects. Private request readers use raw `Recvmsg(MSG_DONTWAIT)` with absolute-deadline
`POLLIN`; cancellable waits recheck the original context at most every 100 ms. Header reads receive five seconds,
nonzero payload reads receive a fresh five minutes, and zero/remove EOF checks retain the header deadline. Each success
or error delivery receives a fresh five-second deadline, emits one typed result or preserved `DomainError`, completes
the frame, and then calls `SHUT_WR`. Install results are checked for their closed outcome, exact request slot, lowercase
SHA-256 values, and executable-size policy before success. Focused Jailer and privileged L1 tests cover closed decoding,
all outcomes, zero/nonzero stream ownership, payload and EOF rejection, blocked cancellation, phase deadlines, status
mutation, invalid effect results, error details, response failure/half-close, and the no-read unknown-action boundary.
Slice 6 adds the private minimal exchange seam and named `TrustedReleaseClient.Install` and `Remove` methods. Valid
install input transfers payload ownership exactly once; pre-exchange failure closes it and reports known pre-start
status, while rejected public input retains caller ownership. Only actual response EOF establishes response authority;
impossible pre-start EOF, missing, malformed, truncated, mismatched, or non-EOF responses fail with the required known
or unknown outcome classification. A valid root success or `DomainError` wins over later upload, exit, or reap
diagnostics. The central switch registers exactly the two trusted-release actions and distinguishes handler-owned
delivery failure from an unhandled action, preventing an outer second frame. Focused normal and race tests cover named
routing, semantic result admission, cancellation, ownership, response evidence, remote-error precedence, and both
install/remove no-double-frame paths.

### Paths, process identity, and runtime state

Privileged code treats the normal CLI, arguments, environment, database, cache, manifests, and downloaded content as
untrusted. Managed filesystem objects are opened once through descriptor-relative no-symlink resolution and retained as
pinned descriptors through each operation. Validation followed by pathname reopen is prohibited.

`MVM_CACHE_DIR` remains the user-selected location for persistent user state and large VM artifacts. The privileged
protocol may carry exactly one typed managed-cache locator; it is a namespace locator, not authority for an individual
effect. The receiver requires one canonical absolute path, rejects dot components, NULs, symlinks, magic links, unsafe
owners/modes, and unsupported mount topology, and pins the directory before resolving any resource. All subsequent
inputs are typed IDs, closed format enums, and presence/access intent. A request never supplies a kernel, rootfs,
snapshot, volume, config, PID, socket, log, mount-target, or temporary-file path.

The resource-bearing cache root must use a kernel-backed local filesystem from this closed set: ext2/ext3/ext4, XFS,
Btrfs, F2FS, bcachefs, tmpfs, or ZFS. FUSE, remote filesystems, overlay or other stacked filesystems, and automount cache
roots are rejected. The filesystem allowlist applies to the final pinned cache root, not `/` or unrelated ancestor
mounts. Every ancestor is still opened descriptor-relatively and checked for safe ownership, mode, and automount
topology. Bind, idmapped, shared, or private views of an approved underlying filesystem remain supported because their
authority comes from retained descriptors and exact identity checks, not the pathname or propagation mode.

Identity inspection requests synchronized `statx` metadata. It prefers `STATX_MNT_ID_UNIQUE`, records the identity kind,
and falls back to ordinary mount ID or explicit unavailability on older kernels. A later comparison includes the kind so
ordinary and unique mount identities are never treated as interchangeable.

This exception is deliberately narrower than a generic path interface. Dropping custom cache roots would break the
documented large-filesystem use case, while a persistent root-owned path registry would still need safe pathname
resolution after reboot. Instead, each live instance record binds the pinned cache root's stable identity (device,
inode, and mount identity where available). A later operation fails closed if it cannot re-pin the same cache identity.
Descendants are opened relative to that pinned root with beneath/no-symlink/no-magic-link resolution and retained until
the privileged effect and rollback are complete.

Privileged-visible basenames are canonical and derived by the receiver. Volume storage is keyed by volume ID rather
than user-visible name; the VM rootfs uses fixed `rootfs.img`; kernel and image names use their canonical IDs plus only
enumerated representations; cloud-init, Firecracker runtime, and snapshot leaves use compile-time fixed names. The user
database may describe a resource, but it cannot choose the basename root will open. Snapshot create exposes the snapshot
read-write and writes its fixed `rootfs.img`, `memory`, and `vmstate` leaves. Restore exposes the snapshot read-only and
overlays the new VM's pinned `/rootfs` at `/snapshot/rootfs.img` inside that VM's private mount namespace; no persistent
phantom-rootfs symlink is created.

The v0.3 canonical persistent layout is:

| Resource | Relative to the pinned managed cache root |
|---|---|
| VM directory | `vms/<vm-id>/` |
| VM rootfs | `vms/<vm-id>/rootfs.img` |
| Cloud-init ISO | `vms/<vm-id>/cloud-init.iso` |
| Firecracker configuration | `vms/<vm-id>/firecracker.json` |
| Persistent VM outputs | Fixed `vms/<vm-id>/firecracker.log`, `firecracker.console.log`, and optional `firecracker.metrics` regular-file leaves |
| Volume | `volumes/<volume-id>.raw` |
| Kernel | `kernels/<kernel-id>` |
| Snapshot | `snapshots/<snapshot-id>/{rootfs.img,memory,vmstate}` |
| Durable image | `images/<image-id>.zst` |
| Image staging | `images/staging/<image-id>/{source.raw,rootfs.img}` |

Base VM launch admission uses a closed receiver policy before any descriptor is handed to the launch implementation.
The typed selection binds the VM ID, kernel ID, expected rootfs size, and a closed Firecracker launch intent. That
intent contains boot arguments, vCPU and memory values, SMT and dirty-page state, rootfs cache mode, guest MAC,
topology-derived TAP identity, cloud-init presence, logger and metrics presence, optional CPU configuration, and an
optional vsock CID. It contains no paths. Root derives every component and jail-visible path, then opens each resource
below the pinned cache descriptor with beneath/no-symlink/no-magic-link/no-cross-mount resolution. The base resource
limits are:

| Resource | Required size | Access and mode policy |
|---|---:|---|
| VM rootfs | 128 MiB through 16 TiB, exactly equal to the bounded expected size | Caller-owned, one-link regular file; owner read/write; no group/world write, execute, or special bits |
| Firecracker configuration | 1 byte through 1 MiB | Caller-owned, one-link regular file; owner read; no group/world write, execute, or special bits |
| Kernel | 1 byte through 1 GiB | Caller-owned, one-link regular file; owner read; execute bits permitted; no group/world write or special bits |
| Cloud-init ISO | 1 byte through 256 MiB | Caller-owned, one-link regular file; owner read; no group/world write, execute, or special bits |

The expected rootfs size is an equality check inside the receiver's hard range; it never raises the hard maximum. These
checks authorize only the base launch set. Snapshot restore, volume attachment, snapshot creation, output creation, and
image provisioning each require their own closed policy before their descriptors can join a launch or mutation lease.
The data-volume producer/API/CLI now supports raw only, with no create-time format selection. QCOW2 remains supported
for image import/conversion. Public use paths reject unsupported persisted volume formats and incomplete selections;
relaunch requires exact persisted IDs. This is normal-process input validation, not privileged descriptor admission.
The user approved release-specific MMIO device-budget accounting, a 10,000,000-byte complete vmstate ceiling,
and exact snapshot memory length derived from trusted captured RAM. Raw-volume attachment may proceed without
new per-volume or aggregate storage quota caps, while enforcing the approved device budget and strict pinned-file
ownership, identity, logical-length, and access checks. This is not a promise of available physical storage or
support for arbitrary device counts. The old draft's 16-volume, 16-TiB data-volume, and 1-GiB state limits are not
accepted policy. Existing base rootfs and image policies are unchanged. The
[resource-limit proposal](../improvements/volume-snapshot-resource-limits.md) records these decisions and the
remaining qualification and snapshot-authority gaps.

Snapshot storage decision (2026-09-19): captured artifacts may use root-controlled storage beneath the managed cache,
with CLI-mediated removal rather than operator filesystem deletion. Root ownership alone is not provenance or
immutability: capture must exclude untrusted writers and retained writable descriptors before authenticating output,
and restore must retain immutable backing for its lifetime. The user also requires consistent data-volume capture
and restore in 0.3.0; excluding VMs with attached data volumes is not the final release policy. Capture must bind one
consistent guest state across memory, vmstate, rootfs, and attached disks, and restore must preserve their guest-visible
device identities using independent backing. Caller-supplied capture metadata remains non-authoritative. Detailed
producer isolation and consistency composition remain implementation dependencies, not completed guarantees.
The user subsequently paused snapshot implementation for a separate design pass; changing execution credentials,
API ownership, or active backing is not authorized by the storage decision alone. No exploit or impossibility of a
narrower design has been established in this implementation-only pass.
For the future snapshot design, the user requires exclusive write ownership during capture and refusal when another
VM has writable access to the same volume. This does not authorize coordinated multi-VM capture or resume the paused
implementation. Host writers and retained writable aliases must also be addressed by the final isolation contract.

The caller-owned `firecracker.json` is admission evidence, not launch authority. Immediately before allocation or
reading, root repeats synchronized metadata inspection and enforces the 1-byte-through-1-MiB bound. It uses positioned
reads, an EOF growth probe, cancellation checks, and pre/post device, inode, type, mode, owner, group, link, size,
mtime, and ctime equality. Malformed UTF-8 is rejected before JSON decoding; strict closed JSON must be semantically
identical to the complete root-built intent. Caller bytes are then discarded and the source descriptor is closed before
root creates the authoritative configuration.

Root writes its canonical bytes to a fresh `MFD_CLOEXEC|MFD_ALLOW_SEALING` memfd, sets root ownership and mode `0444`,
and verifies exact metadata, exact `FD_CLOEXEC`, zero offset, cancellation-aware byte-for-byte readback, and all of
`F_SEAL_SEAL`, `F_SEAL_SHRINK`, `F_SEAL_GROW`, `F_SEAL_WRITE`, and `F_SEAL_FUTURE_WRITE`. Required-seal inclusion
permits the additional `F_SEAL_EXEC` set by `MFD_NOEXEC_SEAL`, including when selected by `vm.memfd_noexec=1`; see the
[kernel memfd documentation](https://cdn.kernel.org/doc/html/latest/userspace-api/mfd_noexec.html). A real
`MFD_NOEXEC_SEAL` test covers this case without changing host sysctls.

The retained private capability shares its descriptor and synchronized checked-close state across copied handles.
Release closes once without caller cancellation and returns the first cached result, including cleanup failure.
It exposes no path, raw bytes, generic syscall surface, or public descriptor accessor. The mount transaction must
consume that capability descriptor directly and apply read-only, nosuid, nodev, and noexec mount attributes; pathname
reopening or `/proc/self/fd` reconstruction is prohibited.

Implementation note (2026-08-30): the private Jailer service implements the base launch selection, resource lease, and
sealed configuration authority described above. It transfers the remaining descriptor chain and the sealed capability
into checked reverse cleanup. The private schema-3 instance record now binds cache identity. The public launch request
does not yet carry the cache locator and base selection, and the mount-namespace launch path does not consume the
root-side lease or sealed configuration. Snapshot, volume, and image-provisioning admission policies remain pending.
Persistent outputs follow the implemented private preparation policy below; public launch and mount consumption
remain separate implementation work.

Sockets and PID mirrors are not persistent cache artifacts. The current isolated-execution implementation splits
caller-facing outputs from the Firecracker API and vsock sockets beneath root-controlled ephemeral trees:

```text
/run/mvmctl/                         root:root 0711
├── authority/                       root:root 0700
│   └── <uid>/                       root:root 0700
├── runtime/                         root:root 0711
│   └── <uid>/                       root:root 0711
│       └── <vm-id>/                 caller-uid:caller-gid 0700
│           ├── console.sock
│           ├── firecracker.pid
│           └── console.pid
└── vmm-runtime/                     root:root 0700
    └── <uid>/                       root:root 0700
        └── <vm-id>/                 execution-uid:execution-gid 0700
            ├── firecracker.api.socket
            └── vsock.sock
```

Isolation amendment (2026-09-27): the earlier single caller-owned socket tree was superseded by the approved
isolated-VM execution boundary. Firecracker binds its API socket under the private `/vmm-runtime` mount; the root
broker pins and verifies that socket through the observed jail root. Public VM JSON and SQLite no longer persist an
operator `api_socket_path`, because no such endpoint exists. The caller runtime remains non-authoritative.

Implementation note (updated 2026-09-04): `internal/lib/authorityfs` owns the descriptor-relative initializer for
`/run/mvmctl` and `/run/mvmctl/authority`. Jailer's index lock, release-lock directory, per-UID authority directories,
and per-VM locks use its closed named capabilities, while persistent records remain at `/var/lib/mvmctl/instances`.
Existing managed objects are verified and never repaired; focused L1 evidence covers modes, symlinks, concurrent
creation, creation faults and descriptor cleanup, scans, lock placement, copied-capability release, cached cleanup
errors, cancellation, and concurrent acquire/release. Capability values share pointer-held state, making checked
release exactly once and idempotent even after a value copy. The separate implemented LoopMount UID/VM/image lock
family and its private service adapter are used by the exact provision/inspect receiver actions described above. A
separate closed Network family now
backs the private managed-network
registration authority's global-index and per-network locks. Its strict schema-1 record/codec/store persists only owner,
network, boot, and derived bridge identity beneath `/var/lib/mvmctl/networks/<uid>` with atomic no-replace publication,
post-rename authority evidence, and exact reverse cached close-once cleanup. That registration entry point is private
and unreferenced and does not receive the Jailer VM lock.

The separate private Jailer runtime-directory foundation now descriptor-relatively creates exact root-owned
mode-`0711` `/run/mvmctl/runtime` and `<uid>` parents, then exclusively creates and pins the caller-owned mode-`0700`
`<vm-id>` output directory. It rejects unsafe existing parents and every existing VM directory without repair, retains
device/inode identity, returns a non-nil lease after post-create metadata failure, and removes only the exact empty
directory. Removal rechecks the retained and current entry identities, reconciles an unlink that took effect while
reporting failure, and retries only the parent `fsync` when absence is already proven. Copied leases share one
mutex-protected, cancellation-independent remove/release state and cache the first release result. Only the retained
durable `launching` authority derives the recorded owner UID/GID and VM ID to create it. A partial post-create failure
remains attached for abort; activation and abort/active cleanup transfer the same lease without reopening a path; and
cleanup removes and releases the exact empty directory before replacing `cleaning` with `cleaned`. A non-empty runtime
directory fails closed and leaves retryable cleanup authority. Cleanup first unlinks only the five compiled runtime
basenames through the retained directory descriptor. `ENOENT` is idempotent, symlinks are not followed, directory or
mount entries fail closed, and unexpected names remain untouched. Fresh cleanup after a controller restart reopens
only this exact existing hierarchy through root-controlled parents and verifies the caller-owned VM leaf before
retaining it. It never creates or repairs recovery state; absence is already clean, while unsafe state leaves the
durable record in retryable `cleaning`. The directory is not yet mounted at `/run/mvm/runtime` or wired to any
privileged or public action. Fixed socket/PID-leaf admission and production launch rollback remain pending.

The Network family also creates one exact root-owned
`/run/mvmctl/authority/<uid>/netns/<vm-id>` placeholder while retaining its directory, leaf, and mount identity. The
private network effect creates a new network namespace on a disposable locked OS thread, clones and publishes its exact
nsfs mount through `open_tree`/`move_mount`, verifies restoration of the pinned host namespace, and removes only the
retained mount and placeholder with explicit uncertain-unmount evidence. A separate private typed link effect completes
the `TopologyEffects` boundary. It creates the exact namespace-local bridge, host/namespace veth pair, and TAP down;
attaches only identity-checked endpoints; inspects every mutation; and deletes only exact retained bridge, veth, and
TAP identities. Each rtnetlink connection uses an explicit retained namespace descriptor.

TAP creation enters the retained VM namespace on a disposable locked thread, opens only fixed `/dev/net/tun`, and uses
`TUNSETIFF` with TAP/no-PI/exclusive flags followed by `TUNSETOWNER` for the authenticated non-root UID. It sets no
group authority. The effect rechecks type, no-PI, owner, absent group, down state, ifindex, and the managed alias
before final `TUNSETPERSIST`, then verifies the persistent identity through rtnetlink. Host-namespace restoration
failure retires the contaminated worker.

Historical foundation status: this was neither a production topology nor a public action. At that stage no production
caller constructed the private topology service; Jailer VM-lock transfer, route/address and verified link-up stages,
firewall application, durable VM-topology state, Jailer handoff, runtime mount consumption, public cutover, and
live-kernel qualification were pending. Current production composition in
`internal/service/jailer/lifecycle_server.go` prepares topology and completes activation during typed launch.
The accepted candidate-bound evidence and remaining limits are recorded in the coverage checkpoint above.

The root-owned UID parent prevents the caller from replacing the VM runtime directory. Root creates and pins that
directory descriptor-relatively after durable launch registration, verifies its owner, mode, device, and inode, and
retains the descriptor through mount and rollback. The dropped VM process uses umask `0077`. Caller-runtime socket
leaves have no world access; private API/vsock sockets are isolated-execution-owned and root-brokered. PID leaves are
caller-owned `0600` positive-decimal display mirrors capped at 32 bytes. Privileged process control never trusts a PID
mirror.

The caller can mutate leaves inside its runtime directory, so root treats the directory only as a fixed output area,
never as authority. Firecracker API and vsock sockets are instead mounted from the private execution-owned runtime at
`/vmm-runtime` inside the jail. The user-owned cache VM directory is never mounted wholesale. Persistent
configuration and output files are opened and verified individually, then mounted or inherited through their pinned
descriptors.

The three persistent output leaves are caller-owned `0600` regular files with one link. A launch truncates each enabled
output exactly once, only after the root launch record is durable, and retains the files after stop or crash for
inspection. `firecracker.metrics` is created only when metrics are enabled. Direct Firecracker writes do not provide a
truthful hard live-size cap; v0.3 therefore promises bounded readers and one-launch retention, not live rotation. A
future hard cap requires a separately designed and supervised FIFO output collector.

Implementation note (2026-09-13): private output preparation requires successful durable schema-3 registration and
both children still blocked. The launch lease derives owner/VM/cache authority and retains the output capability
before opening descendants or attempting mutation. Existing exact files are truncated once; missing files use
`O_TMPFILE`, owner/mode verification, file fsync, and no-replace linking followed by directory fsync. A partial attempt
is never replayed on that launch lease. Mutation, publication, uncertain-outcome, and durability evidence remains
available to abort. The same pointer-shared capability transfers through activation, abort, and cleanup; release closes
once and leaves published files intact. No public launch or descriptor-only mount consumer uses this foundation yet.

Warm-cache files are unprivileged accelerators and never root authority. Existing database path columns may remain as
derived display/local metadata during the clean break, but privileged handlers reconstruct these names from typed
identities and never authorize a path from SQLite.

Every privileged VM operation is serialized by a root-owned per-VM lock and authorized by a minimal root-owned instance
record. Mutating operations require a pidfd, use `pidfd_send_signal`, and observe process exit through that pidfd; a
host without the required pidfd support fails capability admission instead of falling back to a racy raw PID signal.
PID reuse fails closed.

Release launch preparation acquires the `(version, architecture)` release-slot lock before resolving the root manifest.
The prepared value retains the verified manifest, pinned release directory, and pinned Firecracker/Jailer descriptors.
Its consuming `registerLaunching(ctx, caller, intent)` method derives the full release identity internally, then
transfers its pinned store admission, release directory, executable descriptors, and release-slot lease into the launch
lease as soon as the owner-bound record replacement occurs. A pre-rename failure leaves the prepared value live; a
post-rename durability failure returns the launch lease. The launch lease therefore owns the prepared release used by
its zero-additional-argument `activateVerifiedProcess(ctx)` method. The unprivileged caller never supplies executable
hashes, and a separate release-slot registration seam cannot construct a launch record.

#### Two-phase Jailer process authority

Firecracker Jailer 1.16.1 does not exec the trusted-store Firecracker inode directly. Its documented and implemented
lifecycle creates `<chroot-base>/<exec-name>/<id>/root`, copies `--exec-file` into that root, initially changes the copy
to the requested UID/GID, joins the requested network namespace, configures cgroups, unshares a new mount namespace,
bind-mounts and pivots to the jail root, prepares devices and directories, drops credentials, and finally execs the
copy. See the upstream [Jailer documentation](https://github.com/firecracker-microvm/firecracker/blob/v1.16.1/docs/jailer.md),
[`env.rs`](https://github.com/firecracker-microvm/firecracker/blob/v1.16.1/src/jailer/src/env.rs), and
[`chroot.rs`](https://github.com/firecracker-microvm/firecracker/blob/v1.16.1/src/jailer/src/chroot.rs).

Consequently, the trusted-store Firecracker device/inode can never equal `/proc/<pid>/exe`, and the final process root,
mount namespace, executable copy, cgroup observation, and dropped credentials do not exist before Jailer performs
effects. A one-phase record containing complete final identity before those effects is impossible. Jailer is invoked
without `--daemonize` and without `--new-pid-ns`, so the receiver-owned PID, start ticks, and pidfd continue to identify
one task while it changes from the blocked mvmctl child, to Jailer, to the copied Firecracker. Jailer's PID file and all
user-visible PID mirrors remain display evidence only.

The current strict instance-record schema version is 7, with this lifecycle:

```text
absent  ── registerLaunching ──> launching ── activateVerifiedProcess ──> active
cleaned ── registerLaunching ──> launching
launching ──── Abort ────> cleaning
active    ── BeginCleanup ──> cleaning
launching|active|cleaning ── recovery BeginCleanup ──> cleaning
cleaning  ───── Complete ─────> cleaned
```

Final removal records `retirement=pending` under the exact VM lock before shutdown. This prevents relaunch and
new snapshot capture. Ordinary stop retains the trusted release in `stopped_release`. Terminal removal writes
`retirement=complete` after resource cleanup and clears that claim. Trusted release retirement also checks the
exact pair stored in protected snapshots across enrolled caches.

The strict on-disk shape has these fixed fields; state-specific objects are omitted, not encoded with zero values:

| Scope | Exact fields | Present in |
|---|---|---|
| Record | `schema_version`, `owner_uid`, `vm_id`, `network_placement`, `lifecycle`, `retirement`, `launch_generation`, `cleanup_generation` | Every state |
| `topology_checkpoint` | `generation`, `sha256` | Optional proof of the prior cleaned topology or its observed absence |
| `launch` | `owner_gid`, `network_placement`, `execution_identity`, `snapshot_id`, `cache_locator`, `host_boot_id`, `pid`, `start_time_ticks`, `relay`, `managed_cache`, `release`; optional `output_identity`, `startup_relay`, `jail_tree`, `snapshot_restore_receipt` | `launching`, `active`, `cleaning` |
| `launch.execution_identity` | `uid`, `gid` for the isolated execution account, distinct from the operator | Nested under `launch` |
| `launch.output_identity` | `log`, optional `metrics`, each with `device` and `inode` | Nested under `launch` when present |
| `launch.relay` | `kind`; when `present`, also `pid`, `start_time_ticks` | Nested under `launch` |
| `launch.startup_relay` | Same closed identity shape as `active.relay` | Nested under `launch` when the relay has a pre-release receipt |
| `launch.jail_tree` | `token`, `parent` and optional `directory`; identities carry `device`, `inode` | Nested under `launch` when the journal records the staged jail tree |
| `managed_cache` | `device_major`, `device_minor`, `inode`, `mount_identity.kind`, `mount_identity.id` | Nested under `launch` |
| `release` | `version`, `architecture`, `firecracker_sha256`, `jailer_sha256` | Nested under `launch` |
| `stopped_release` | `version`, `architecture`, `firecracker_sha256`, `jailer_sha256` | Cleaned VM until terminal removal |
| `active` | `user_ids`, `group_ids`, `supplementary_groups`, `mount_namespace`, `jail_root`, `executable`, `relay` | `active`, and `cleaning` only after activation |
| `active.relay` | `kind`; when `present`, also `lifecycle`, `user_ids`, `group_ids`, `supplementary_groups`, `mount_namespace`, `root`, `executable` | Nested under `active` |
| Each credential set | `real`, `effective`, `saved`, `filesystem` | Nested under `active` |
| Each namespace/root identity | `device`, `inode` | Nested under `active` |
| `active.executable` | `device`, `inode`, `size_bytes`, `mode`, `uid`, `gid`, `links`, `manifest_sha256` | Nested under `active` |
| `active.relay.executable` | `device`, `inode`, `size_bytes`, `mode`, `uid`, `gid`, `links`, `sha256` | Nested under `active.relay` when present |

The current record is schema 7. The strict codec rejects earlier schemas, unknown or duplicate fields, missing
required fields, and state-specific objects that disagree with the lifecycle. v0.3 requires fresh records.
Current launch admission requires an explicit, complete `managed` or endpoint-free `networkless` placement. Omitted,
unknown, and mixed shapes are rejected in launch and durable recovery; older cleaned tombstones are not adopted.
The networkless root lifecycle has a focused installed-candidate create/stop/start/vsock-exec smoke pass, not the full
Python or networked policy qualification.

`launching` is durable pre-effect intent, not a process-health claim. Fixed cgroup and jail paths are derived from the
VM ID and compiled constants; the exact cgroup membership and fixed jail metadata are verified rather than duplicated
as caller-shaped strings. The record has no cgroup path or cgroup object. It carries no caller path, raw descriptor,
Jailer argv, or fabricated final identity.

The relay field is an explicit closed union in both state-specific objects. `launch.relay.kind` is either `absent`,
with no locator fields, or `present`, with the handshake-blocked relay's PID and start ticks. `active.relay.kind` must
agree and is either `absent`, with no identity fields, or `present`, with receiver-observed UID and GID sets, the exact
empty supplementary-group set, host mount-namespace and host-root device/inode identities, and the relay executable's
device, inode, size, mode, owner, link count, and SHA-256. Every real/effective/saved/filesystem relay UID must equal the
authenticated caller UID and every GID must equal the authenticated caller GID. A present relay remains in the
receiver's host mount namespace with a root equal to the receiver's host `/` and executes the exact receiver-pinned
root-owned `/usr/local/bin/mvm` content. The record stores no socket path, PID-file path, raw descriptor, or argv.
`console.pid` and every other PID mirror remain display-only.

The approved independent-console extension adds a required `running|stopping|stopped` lifecycle to a present
active relay while retaining its complete locator and final identity in every state. Root `jailer-console-observe` uses
existing-only instance authority, verifies that identity and the fixed caller runtime endpoint, and performs no
repair. A successfully read, canonical current boot ID differing from validated launch authority proves the
prior-boot relay stopped, including interrupted launching or cleaning records. Observation then returns no PID or
socket and never opens a current process or endpoint. Failed or malformed boot observations remain errors; same-boot
incomplete lifecycle authority remains unavailable. This read-side classification does not relax stop authority.
Root `jailer-console-stop` holds the verified relay pidfd, publishes durable `stopping` before signaling and
publishes `stopped` only after actual exit. Retry must re-admit the same recorded task; a reused or ambiguous PID
never authorizes a signal. Firecracker remains running, and VM status is based on its identity independently of
console availability. Recovery does not reopen or signal a durably stopped relay. This is a clean break: even
schema-5 cleaned tombstones are not adopted. A lost or invalid post-start stop reply returns `process.error`
with explicit `process_started` and `outcome_unknown` details, not a claim that no effect occurred.
Installed-candidate endpoint admission and unchanged Firecracker/vsock survival remain qualification gates.

`active` retains that intent and adds receiver-observed final identity: every real/effective/saved/filesystem UID and
GID, the exact empty supplementary-group set, final mount-namespace device/inode, final
process-root/jail-root device/inode and fixed metadata, and the copied Firecracker's device/inode, exact size, mode,
owner, link count, and manifest digest. Every Firecracker process credential in `active.user_ids` and
`active.group_ids` must equal the respective recorded `launch.execution_identity` field, not the operator UID/GID.
The copied executable itself remains root-owned (`active.executable.uid` and `.gid` are zero). Rust's Unix
[`Command::uid`](https://doc.rust-lang.org/stable/std/os/unix/process/trait.CommandExt.html#tymethod.uid) calls
`setgroups(0, NULL)` when no groups are specified, and Jailer specifies none; v0.3 therefore requires an empty set
rather than accepting an arbitrary sorted set. Activation also requires exact membership in the derived cgroup.
For current managed launches, network namespace identity remains owned by the closed network topology capability and
is compared during activation without importing a raw path or descriptor into the record interface.

After dispatcher exit or crash, fresh recovery may re-admit a present relay only by opening a pidfd, matching boot ID,
PID, start ticks, every final credential, host namespace/root identity, and exact executable metadata and digest. A
missing or mismatched task is never signaled by PID; incomplete or ambiguous evidence returns `unavailable` and
preserves authority. A launching relay may be aborted only after its locator and expected blocked executable identity
are both proved. An absent relay requires no relay cleanup.

`cleaning` preserves the launch locator and any committed active identity required for exact cleanup. `cleaned` is the
persistent same-UID tombstone and retains only the record fields above; it carries no launch, cache, release, or process
identity. This is necessary because a managed cache's mount identity is valid only for one mount lifetime and cannot
authorize a relaunch after reboot. Release-reference scans treat `launching`, `active`, and `cleaning` as references.
`registerLaunching` starts `launch_generation` at one or increments the retained value exactly once; the first
transition into `cleaning` increments `cleanup_generation` exactly once, while repeated `BeginCleanup` calls preserve
it.

The activation order is fixed:

1. Spawn the Firecracker child and, when enabled, the dropped-caller console relay, each blocked on its own inherited
   private two-way handshake. EOF makes either child exit without exec or external effect.
2. Open the Firecracker-child pidfd and, when present, the relay pidfd, then send fresh parent challenges and require
   each still-blocked child to acknowledge before accepting PID-derived evidence. Read and recheck start ticks while
   each child remains blocked. A dead child cannot
   authenticate a reused PID, and a live acknowledged child cannot coexist with another task using that PID.
3. Consume the prepared release to atomically persist `launching` before output, mount, cgroup, link, namespace,
   chroot, or executable-handoff effects. The returned launch lease retains the release and VM locks, the Firecracker
   pidfd, the optional relay pidfd, and every later resource lease until it is consumed by activation or abort.
4. Under those locks, reconcile the exact derived Jailer destination
   `/var/lib/mvmctl/jailer/firecracker/<vm-id>`. Process absence must be proved before removing an exactly admitted,
   non-mounted stale fixed tree descriptor-relatively and bottom-up. Any unexpected entry, mount at or below the tree,
   replacement race, or incomplete admission returns `unavailable`; Jailer is not executed. Recheck the pinned parent
   and destination absence immediately before handoff. The authenticated root launch child then
   creates and pins the exclusive fresh VM/root tree before mounting resources and executing Jailer;
   a caller-created or previously existing tree is never adopted. This ordering adjustment was
   explicitly approved on 2026-09-19 because mounts require their fixed destination to exist.
   Prepare the separate fixed-name cgroup-v2 authority by descriptor-pinning `/sys/fs/cgroup`, its compiled `mvmctl`
   parent, and the `<vm-id>` leaf boundary with exact metadata and mount checks. The VM leaf must be freshly absent;
   an existing legacy leaf is never adopted. For a typed policy-v1 launch intent, require fixed `cpu`, `memory`, and
   `pids` controller readiness at the root and then the parent. Enable only missing controllers additively and verify
   each descriptor-relative readback; never disable an existing controller.
5. Prepare fixed outputs, the runtime directory, initial private mount namespace, and retained named mount sources.
   Do not create the final jail destination before the absence checkpoint. With the launch
   lease's VM lock already retained, acquire the later network mutation lock, then the host-global firewall mutation
   lock; create namespace-local and host links down; apply the complete nftables generation atomically and verify it
   through a fresh inspection. Only after firewall success may the exact links be raised and reverified. Both mutation
   locks remain held through this activation checkpoint. A failure before their successful release keeps or lowers
   links and leaves both children blocked while typed abort unwinds with the same locks. After successful activation,
   release the firewall then network mutation lock while the opaque topology and verified endpoint authority remain.
6. Release the relay, observe and record its exact caller credentials, empty supplementary groups, host mount
   namespace/root, root-owned `/usr/local/bin/mvm` executable metadata and digest, and verify readiness.
7. Recheck the pinned release, fresh jail-destination absence, cgroup-leaf absence, and root-then-parent controller
   readiness at the last handoff boundary, then release the authenticated Firecracker child. It creates
   and descriptor-pins the exclusive fresh jail tree, attaches only the root-parent-prepared fixed-name detached
   mounts, and executes the exact Jailer with the pinned network namespace. The root parent materializes the sealed
   configuration in a private read-only tmpfs and retains the original source descriptors for attestation; the child
   re-pins the fixed jail parent in its own mount namespace before attaching resources.
   No existing tree, caller-supplied path, or generic command can substitute for this transition.
   Record successful
   Jailer-handoff provenance in the retained cgroup authority before it may bind the resulting leaf. The prepared
   release supplies the fixed store paths; the caller supplies neither a hash nor path. This release occurs only after
   the complete firewall generation and links are verified.
8. Retain the original pidfd for stable task identity and exit detection while bounded, context-aware observation
   waits for both Jailer's isolated-owner private root and copied executable before binding their pre-seal identity.
   It then repeatedly opens and verifies `/proc/<pid>/exe` until it is the copied Firecracker rather than transient Jailer
   state. Each poll matches the pinned root and executable before reading final credentials, so it cannot combine
   pre-exec Jailer credentials with post-exec Firecracker objects. A matching final task must still pass the strict
   credential checks; invalid final credentials are not a retryable transition. The compiled observation budget is
   10 seconds with a 25-millisecond minimum interval; an earlier context
   deadline wins. Each interval checks the pidfd nonblocking for exit and rechecks boot ID, PID, and start ticks. An
   exited pidfd ends observation immediately. A pidfd becomes readable for exit, not for `exec`, so it is never used as
   an executable-transition notification; see [`pidfd_open(2)`](https://man7.org/linux/man-pages/man2/pidfd_open.2.html).
   No busy or unbounded loop is permitted.
9. Open the derived jail root descriptor-relatively. Require the host jail-root leaf and `/proc/<pid>/root` to be the
   same device/inode, and require its fixed `firecracker` leaf to be the same inode as `/proc/<pid>/exe`.
10. Change the final jail root and copied executable to exact `root:root` mode `0755`, beneath exact `root:root` mode
   `0700` Jailer base and per-VM ancestors. Set each object's final mode before changing its ownership: Firecracker is
   already running, so an intermediate `root:root 0700` root would deny its isolated task absolute-path traversal.
   Hash the sealed copy against the exact release manifest and recheck metadata. If sealing stops between mode and
   ownership changes, stopped cleanup admits an isolated-owned `0755` jail root only for the exact recorded launch
   UID/GID and only before an active identity is committed. Active roots still require the sealed ownership and inode;
   private ancestors and foreign ownership are not admitted by this interrupted-seal exception.
11. Re-observe boot ID, PID/start ticks, credentials, empty groups, cgroup, namespaces, root, executable, relay identity,
    and pidfd liveness. Before membership, descriptor-relatively read back exact policy-v1 `cpu.max`, `cpu.weight`,
    `memory.high`, `memory.max`, `memory.swap.max`, and `pids.max` values. Then prove through the retained cgroup
    authority that the pidfd/start-tick-bound task is the exact leaf's sole member. A failed limit or membership proof
    preserves that same lease, and retry repeats both. Then atomically replace `launching` with `active`.

Root resolves NAT uplink intent through typed rtnetlink in the retained host network namespace.
The caller may choose Auto, None, or name an existing interface with an optional on-link IPv4 next hop.
Ifindex, route table, routing rules, and cleanup authority come from root. See
[ADR-0017](0017-per-vm-network-namespaces-and-typed-policies.md#nat-uplink-selection-and-routing)
for the network admission and lifecycle contract.

Sealing makes the copied inode immutable to the dropped caller and preserves the exact-content proof established at
activation. Later status batches can compare the root-owned inode and metadata without rehashing every executable;
release installation/removal still uses the exact manifest and release-reference locks. A process becoming `active`
proves final launch identity, not Firecracker API, SSH, or guest-agent readiness.

The blocked console relay remains in the host mount namespace and receives only inherited PTY, pinned log, and pinned
runtime-directory descriptors. It never reopens a caller path or retains the VM namespace. Live snapshot and volume
operations reopen the final `/proc/<pid>/ns/mnt` after verifying active identity; no pre-Jailer or persistent namespace
descriptor is treated as the final namespace.

Every resource-owning composite lease, including launch, active, cleanup, release-slot, authority-root, and UID-directory
leases, uses pointer-shared mutex-protected lifecycle state. Checked release runs once across copies and concurrent
callers, ignores cancellation while preserving context values, and caches and repeats the first cleanup result. It
never retries an unlock or close against a descriptor number that the kernel may have reused. This matches the closed
`authorityfs` capabilities and `verifiedProcessLease`; it does not add a generic callback, raw fd, or raw path seam.

The ordinary privileged dispatcher remains synchronous and short-lived. Once both instance
and topology are durably active and their recovery metadata is complete, a distinct successful
detach closes operation-local descriptors and locks without stopping the VM or dismantling its
resources. Root-owned records and the namespace's root-owned nsfs mount retain lifetime
responsibility. Later status, exec, stop, and recovery calls reacquire the locks and re-admit
exact persisted identities; no user SQLite value substitutes for those records. A failed or
durability-uncertain activation cannot detach. The network capability must implement exact
same-boot reopening before this path is enabled; see ADR-0017's retained activation authority.

The private child transport adds two narrow subprocess-boundary exceptions: fixed-binary
`os.StartProcess` in `lifecycle_child_spawn.go` creates the authenticated handshake-blocked child,
and `syscall.Exec` in `lifecycle_child.go` performs the fixed admitted Jailer handoff after
descriptor-only mount preparation. Neither accepts a caller-supplied executable or generic
command. The reserved early child route exits the process on every outcome and never returns
its namespace-bound thread to ordinary application initialization.

`launchLease.Abort(ctx)` and `activeLease.BeginCleanup(ctx)` are consuming transitions. They atomically move the held
release reference and slot lock, VM lock, pidfds, and every acquired output, mount, topology, and firewall endpoint
resource lease, including the fixed-name cgroup authority, into one `cleanupLease`; the source lease becomes inert.
Abort may call the cgroup authority's causal `BindForCleanup` only after the exact retained task has been terminated
and reaped. A post-registration error never releases and
reacquires the VM lock before cleaning. `instanceAuthority.BeginCleanup(ctx, caller, vmID)` exists only for a fresh
dispatcher performing recovery admission and reacquires the exact record and locks in global order. It is not the
error-path transition for a live launch or active lease. There is one named `Abort` method, not interchangeable aliases
or a generic state transition. Once activation has released its mutation locks, later stop, failure, or recovery
cleanup reacquires the per-network lock and then the host-global firewall lock under the retained or freshly admitted
VM lock. Active lifetime authority never holds either mutation lock and therefore does not serialize unrelated VMs.

Every durable transition has a typed commit result. Before rename, registration returns no launch lease and leaves the
prepared release live; activation returns no active lease and leaves the launch lease live. Once the launching rename
succeeds, registration transfers in-memory ownership to a non-nil launch lease before any later parent-directory
`fsync` or checked close. Once the active rename succeeds, activation likewise transfers ownership to a non-nil active
lease first. Those post-rename failures return that lease together with a `DomainError` carrying
`record_replaced=true` and, when persistence is uncertain, `durability_uncertain=true`. The caller invokes
`launchLease.Abort` or `activeLease.BeginCleanup` through the returned authority, preserves the primary error plus
bounded cleanup diagnostics, and never acts through the stale source lease. No process, VM, release, network, or
firewall authority is dropped between a failed pre-release activation checkpoint and cleaning; the network and
firewall mutation locks remain held. After a fully successful activation checkpoint, the firewall then network
mutation lock release normally; the active lease retains only the topology and endpoint authority needed to reacquire
them in canonical order for later cleanup.

Implementation note (updated 2026-09-04): main implements the private strict schema-3 record/codec and process-authority
side of its lifecycle. An already-created Firecracker child and optional relay can be admitted behind challenged
EOF-fails-closed gates with retained close-on-exec pidfds, exact PID/start locators, and a pinned receiver executable.
`preparedRelease.registerLaunching` rechecks that authority, derives the manifest release identity, writes durable
`launching`, and transfers the process, pinned store, release-slot lock, executable admission, and VM lock into the
launch lease. The lease can prove the exact Jailer destination absent immediately before child release, bind the
Jailer-created root and copy afterward, and retain an owner-bound topology-selected network-namespace identity.

The same private graph now owns a fixed-name cgroup-v2 capability without adding any cgroup path to schema 3. It pins
the cgroup root, compiled parent, and VM leaf through descriptors; verifies exact metadata, mount identity, and
replacement stability; refuses to adopt an existing legacy leaf; proves fresh absence during preparation and again at
the last handoff boundary; and records successful Jailer-handoff provenance before binding. Binding and activation
prove that the retained pidfd/start-tick task is the exact leaf's sole member, with same-lease retry after verification
failure. That authority transfers through launch, active, and cleanup. Abort binds for cleanup only after exact task
termination and reap. Cleanup requires the exact unreplaced leaf to be empty, removes it descriptor-relatively with
retryable replacement-safe convergence before durable `cleaned`, and treats a terminal close error after proven
removal as converged.

The private launch intent may also retain one closed policy-v1 cgroup-control policy: CPU quota/period/weight, memory
high/max/swap max, and a PID maximum. Preparation proves `cpu`, `memory`, and `pids` readiness first at the fixed root
and then at the compiled parent. It writes only missing `+controller` tokens, preserves extra enabled controllers, and
requires exact descriptor-relative readback after each additive write. The final pre-handoff boundary repeats the
complete readiness check. After Jailer handoff, activation reads and parses the six fixed leaf files and requires exact
policy equality before sole-membership verification; a retry repeats both checks on the same retained authority.
Recovery and launches without this intent perform no controller mutation. A relay handoff that succeeded before the
Firecracker handoff failed is recorded independently, so retry resumes only the pending Firecracker release instead of
releasing the relay twice.

Fresh private `BeginCleanup` now integrates that authority without reconstructing a path or extending schema 3. It
reopens the exact recorded process set through pidfds and start ticks, admits Firecracker as either the complete active
identity or the exact launching task, durably transfers the record and retained resources into `cleaning`, and
re-admits the fixed leaf only with exact sole membership. A re-admission or final membership error preserves the same
cleanup lease and marks cgroup cleanup pending for retry. A host-boot mismatch opens and signals no process; it may
proceed only after proving the fixed leaf stably absent and rejects a present or changing leaf. Launching recovery
retains its provisional absence proof through exact task termination and reap before causal `BindForCleanup`. Only
fresh-recovery cgroup admission callbacks run outside the `cleanupLease` mutex; ordinary `Complete` still serializes
cleanup effects under it.

Private `activateVerifiedProcess` uses strict bounded `/proc` parsing and descriptor-pinned observations. It enforces
the 10-second/25-millisecond executable-transition loop, repeated pidfd liveness and PID/start identity, boot ID,
credentials, empty supplementary groups, exact derived cgroup, topology-selected network namespace, final root and
copied executable, release digest, and optional relay identity. It seals the jail root and copied Firecracker to
`root:root 0755`, then commits `active` with the existing post-rename target-lease contract. Private `Abort`, active
`BeginCleanup`, fresh-recovery `BeginCleanup`, and `Complete` transfer cleanup ownership without releasing the VM lock.
The launch-owned path now retains the per-VM runtime directory from durable `launching` through activation or abort,
then removes and releases it before `cleaned` only when it is exactly the retained empty directory. These paths signal
only through pidfds, wait and reap before `cleaned`, treat `POLLIN`, `POLLHUP`, and their combination as dead pidfds,
preserve retryable cleanup authority, and avoid signaling across a boot change. Fresh cleanup recovery is bounded to
the recorded Firecracker and optional relay and requires complete active identity plus executable digests before
same-boot cleanup authority is returned. Process, runtime-directory, prepared-destination, destination, active,
cleanup, and recovery capabilities are pointer-shared, close once, and cache their first cleanup result. Fresh cleanup
also reopens the exact existing root-controlled runtime hierarchy without creating or repairing it, then transfers the
pinned VM directory into the same fixed-leaf and empty-directory cleanup path. Missing state is already clean; unsafe
state preserves the `cleaning` record and retained VM lock for retry.

The schema-2 complete-identity experiment was not integrated because it fabricated pre-Jailer final identity and
compared the trusted-store inode with Jailer's copy. Historical foundation status: the process graph was private and
uncomposed, with the following work pending:
same-boot dead-process cgroup reconciliation, replacement of `entry.go`'s path-based cgroup preparation/removal,
production child spawning and launch activation, network/firewall acquisition, final live topology verification,
stale-tree and mount cleanup, persistent-output consumption, public status composition and complete reconciliation,
privileged/public create/start/stop wiring, and live L2, Tier 3, and system qualification. That private capability alone
was not production host enforcement or release evidence. Current production launch enters through
`internal/core/vm/lifecycle.go` and `internal/service/privileged/lifecycle_handler.go`, which compose the root lifecycle
server. This source integration does not establish complete release qualification.

Live snapshot and volume operations reopen and verify `/proc/<pid>/ns/mnt` while the process is alive and enter only
that namespace. No persistent mount-namespace handle is retained after the operation, because doing so would retain
every mount after process exit. Cleanup stops and reaps the verified relay, unmounts named resources in reverse order,
unlinks only the five fixed runtime leaves, and removes the runtime directory only when empty. It preserves persistent
outputs and never recursively traverses a caller-writable tree or a tree that may contain a mount. Unexpected runtime
entries leave a bounded recoverable cleanup record instead of authorizing recursive deletion.

State is split by authority and lifetime:

| State | Location | Ownership/lifetime |
|---|---|---|
| User DB and VM artifacts | Existing `MVM_CACHE_DIR`, normally `~/.cache/mvmctl` | User-owned, persistent |
| Trusted release pairs and manifests | `/var/lib/mvmctl/binaries/<architecture>/<version>` | Root-owned, persistent |
| Privileged instance ownership/release records | `/var/lib/mvmctl/instances/<uid>` | Root-owned, persistent, minimal |
| Managed-network owner/bridge identity records | `/var/lib/mvmctl/networks/<uid>` | Root-owned, persistent, minimal; not VM-topology authority |
| Jailer chroot directories | `/var/lib/mvmctl/jailer` | Root-owned lifecycle state |
| Per-VM locks and launch handshakes | `/run/mvmctl/authority/<uid>` | Root-owned `0700`, ephemeral; no persistent mount-namespace handles |
| Console outputs and PID mirrors | `/run/mvmctl/runtime/<uid>/<vm-id>` | Root-controlled parent, caller-owned `0700` VM directory, ephemeral and non-authoritative |
| Firecracker API and vsock sockets | `/run/mvmctl/vmm-runtime/<uid>/<vm-id>` | Root-controlled `0700` parents, isolated execution-owned `0700` VM directory; API access is root-brokered |
| Cgroups | `/sys/fs/cgroup/mvmctl/<vm-id>` | Kernel runtime state |
| `/run/mvm` and `/vmm-runtime` | Inside the jail | Individually pinned persistent leaves plus the private execution-owned runtime mount; not caller authority |

Moving durable user state out of `~/.cache/mvmctl` is a separate XDG migration decision. Full state must not move to
`/run` or `/var/run`.

### Failure and reconciliation contract

A durable `launching` record exists before the first externally mutable privileged launch side effect. A blocked child
may exist first only while an inherited private handshake makes external mutation impossible and EOF forces exit.
Every post-registration failure retains a live lifecycle handle and invokes a typed abort that verifies the persistent
VM and optional relay PID/start locators, terminates either process only through its separately verified pidfd, checks
cgroup emptiness through retained private authority, and cleans namespace/chroot/instance state in order. A fresh
dispatcher can now recover that cgroup authority for an exact active or launching task, or prove stable absence across
a boot mismatch, before cleanup continues. Same-boot dead-process cgroup reconciliation remains pending.

Startup and pre-launch reconciliation compare root instance records, processes, cgroups, and chroot directories. They do
not trust the user database as root authorization. Operations are idempotent and either converge to a known state or
return a precise error without deleting potentially mounted user data.

Read-side status is also reconciled. Before `mvm vm ls`, `mvm vm ps`, or `mvm vm inspect` filters or renders a status,
the normal process obtains one bounded typed batch observation from root authority. Its closed outcomes are `running`,
`stopped`, `crashed`, and `unavailable`: an absent/cleaned record or host boot-ID mismatch is `stopped`; a same-boot
missing, dead, or mismatched active process is `crashed`; and a permission, I/O, corrupt-record, missing-capability, or
incomplete authoritative inspection is `unavailable`. Stopped and crashed are successful observations, not internal
errors. Any unavailable item fails the complete read rather than returning a partial or stale projection.

Implementation note (2026-09-13): the private schema-3 batch observer implements those classifications for at most
1,000 canonical unique VM IDs, using one ownership-index scan and at most one VM lock/process set at a time. Active
observation retains pidfds across two descriptor-pinned metadata reads and a final liveness sweep without rehashing
executables. It compares the persisted mount namespace, root, executable metadata, credentials, and derived cgroup
path. Network namespace identity is only compared between observations; schema 3 does not persist it, so this is not
proof of the expected topology namespace. Same-boot `launching` and `cleaning` return unavailable. The observer neither
signals nor repairs state and returns no partial map on failure. Public status remains unwired until the schema-3
lifecycle writer and required recovery are composed. L1 benchmarks use real record files with fake process/lock effects,
one owner, and no relays; they do not qualify live 1,000-VM or host-reboot behavior.

Reconciliation handles an interrupted `launching` record by exact case. A boot mismatch becomes stopped and cleans
fixed artifacts without signaling. A same-boot missing PID or start-tick mismatch becomes crashed and never signals the
current PID. The exact same task already running the final copied Firecracker may complete the idempotent seal,
reverification, and `active` commit. The exact same task still in Jailer, another transient exec state, or a mismatched
exec is terminated only through its verified pidfd and proceeds to cleaning. A present relay is separately re-admitted
through its locator and complete state-appropriate identity; `console.pid` is never read for authority. A boot
mismatch, missing relay, or locator mismatch never signals any current PID. If either process cannot be classified,
recovery returns unavailable and neither guesses nor deletes ambiguous state. `cleaning` always resumes idempotently.

| Durable state and observation | Required recovery | Outcome returned by that recovery pass |
|---|---|---|
| `launching`, host boot mismatch | Do not signal; clean fixed host artifacts and commit `cleaned` | `stopped` |
| `launching`, PID absent or start mismatch | Do not signal any current PID; clean fixed artifacts and commit `cleaned` | `crashed` |
| `launching`, exact task and optional relay prove final identities | Finish sealing and verification, then commit `active` | `running` |
| `launching`, exact task is Jailer/transient/wrong exec and optional relay is exactly admitted | Terminate only through verified pidfds, then clean | `crashed` |
| `active`, host boot mismatch | Do not signal; reconcile fixed artifacts to `cleaned` | `stopped` |
| `active`, same-boot Firecracker absent/dead/identity mismatch | Do not signal an unverified task; reconcile through `cleaning` | `crashed` |
| `cleaning` | Resume the recorded cleanup generation idempotently | `stopped` |
| Any state that cannot be classified completely | Preserve authority and perform no guessed kill/delete | `unavailable`; fail the read |

The read path never opens one sudo process per VM and never dials the Firecracker API or guest agent as a liveness tick.
It may update the user database as a projection only after it receives a complete authoritative result; SQLite remains
non-authoritative.

The target contract is that every create, start, reboot, and snapshot-restore path prepares the same complete typed
relaunch state. If the VM has a persisted vsock configuration, the root launch request includes only its validated CID;
root derives the fixed runtime UDS leaf. The normal process retains the agent port and token for the post-launch client
probe instead of exposing them to root. A repository failure aborts launch instead of silently omitting the device.
Root removes an old fixed vsock socket only after authority proves that no live active or recoverable launching process
owns it.

Snapshot restore additionally preserves the trusted snapshot-captured network ID, guest IPv4 address, and guest MAC;
those values are part of the guest's embedded network state rather than fresh allocation inputs. Root must admit
trusted snapshot metadata, reserve that exact endpoint for the restored VM, and fail before launch when the address or
MAC conflicts, the source VM still owns the endpoint, or the requested destination network differs. v0.3.0 does not
support fresh IP/MAC allocation during restore, cross-network restore, or a simultaneous endpoint clone. The new VM's
derived host TAP name may differ, but the firewall anti-spoof endpoint must use the captured guest address and MAC.
Root-owned snapshot network metadata, restore composition, conflict tests, and live snapshot qualification remain
pending; user SQLite rows or caller-supplied snapshot metadata never authorize the reservation.

Implementation note (2026-09-04): the transitional public start, reboot, and snapshot-restore paths now load a private
normal-process `vmRelaunchState`. An absent vsock row is a valid device absence; lookup failure, mismatched VM identity,
and an invalid persisted CID fail before respawn. A present row is cloned, its UDS metadata is normalized to the fixed
managed leaf, and its CID, agent port, and token remain available to the normal process. Only the validated CID crosses
the Firecracker launch-input seam; the core VM/Jailer path derives fixed host and `/run/mvm/vsock.sock` leaves.
Snapshot restore preserves the vmstate CID and supplies the fixed jail-visible UDS override. Create still uses its
existing builder state instead of the common relaunch state. Root-built descriptor-pinned `/run/mvm/runtime`
activation backed by the host `/run/mvmctl/runtime` tree, authority-verified stale-socket cleanup, transactional
lifecycle, host-reboot reconciliation, and L2 stop/start, reboot, host-reboot, and snapshot-exec qualification remain
pending. This increment does not establish that the reported host-to-guest `mvm exec` restart failure is fully fixed.

The fresh v0.3 SQLite schema permits the same valid guest CID in multiple `vm_vsock_config` rows and retains a
non-unique CID index. Firecracker processes with distinct UDS endpoints have independent CID namespaces, and a snapshot
clone must preserve the CID encoded in its vmstate. Removing global CID uniqueness is a clean-install schema break;
v0.3 provides no migration or adoption of the older unique constraint.

## Alternatives Considered

### Separate privileged helper binary

This provides the smallest executable trust boundary, but creates a second artifact and contradicts the product's
single-binary contract. Rejected in favor of early dispatch within one immutable system installation.

### User-owned CLI with a sudo command digest

Pinning a digest would make every user update require sudoers regeneration and would retain a user-owned path at the
root boundary. It also leaves the public CLI initialization path exposed to root execution. Rejected.

### Continue wildcard sudo for a root-owned public CLI

Root ownership fixes executable replacement but `mvm *` would still allow every public command to run as root and load
user state under root authority. Rejected. Only the reserved early dispatcher is allowed.

### Setuid or broad file capabilities

Both would expose privilege on every invocation and make the whole public CLI a security boundary. Required operations
also span mount, network, cgroup, and process privileges that do not reduce cleanly to a safe fixed capability set.
Rejected.

### One-phase complete process identity

Recording the trusted-store inode or the pre-Jailer mount namespace as final identity would describe a process that
cannot exist: Jailer creates a different executable inode and pivots into a later namespace. Fabricating either value,
or performing Jailer effects before any durable record exists, fails closed recovery. Rejected in favor of durable
`launching` intent followed by receiver-observed `active` identity.

### Jailer PID files, daemonization, or a new PID namespace

Jailer's PID file and caller-visible PID mirrors are replaceable display evidence, while daemonization or a new PID
namespace would break the original PID/start/pidfd continuity used by the authority record. Rejected; the blocked child
execs Jailer and Firecracker as one pidfd-pinned task.

### Root daemon, polkit service, or systemd RPC

These can provide a strong authorization boundary but add a long-running service, protocol lifecycle, and additional
deployment artifacts. Rejected for the initial implementation; reconsider only if concurrency or policy needs exceed the
short-lived dispatcher model.

## Consequences

**Benefits:**

- The product retains one compiled and installed executable.
- Passwordless sudo can no longer execute user-selected program bytes or raw host-tool arguments.
- Root execution bypasses user configuration and the ordinary CLI initialization graph.
- The `mvm` group has a precise meaning: authorized mvmctl operator, not unrestricted root.
- Privileged state and user state have explicit owners and recovery responsibilities.

**Costs and limitations:**

- Installation and system-binary replacement require an explicit administrator step.
- Development binaries cannot perform privileged work unless a compatible system binary is installed.
- All raw privileged callsites must be replaced by typed operations before the final sudoers policy is enabled.
- The single executable contains more code than a dedicated helper, so early dispatch and import-graph isolation require
  strict tests and review.
- Multi-user ownership, crash recovery, release verification, namespace mounts, and firewall atomicity add implementation
  and L2 testing cost.

## Clean Installation and Release Gate

ADR-0005 remains a historical description of the pre-v0.3 policy. v0.3.0 provides no compatibility or automated
migration path for that policy, its user state, or its runtime resources. The implementation and release sequence is:

1. Add early privileged dispatch, the exact administrator bootstrap route, and negative tests while the final marker-only
   path is unreachable from sudoers.
2. Replace every supported privileged service/tool call with a typed operation.
3. On a clean host, install the trusted artifact as the root-owned system binary and atomically activate only the
   marker-scoped sudoers drop-in after `visudo` validation.
4. Run installation, replacement, privilege-abuse, multi-user, path-race, PID-reuse, crash-recovery, Jailer, cgroup,
   snapshot, hotplug, and firewall L2 tests through the installed binary.
5. Mark ADR-0005 superseded for v0.3.0, update all current-behavior documentation, and only then describe the new
   boundary as active.

No implementation phase is complete while documentation describes a different executable path, sudo policy, state
location, lifecycle guarantee, or known limitation.

## Related Decisions

- ADR-0002: One release artifact and one installed executable remain the product contract.
- ADR-0005: Pre-v0.3 group-based wildcard sudo policy; superseded when the v0.3.0 release gate passes.
- ADR-0012: Root boundary, namespace, cgroup, and recovery behavior require L2 verification.
- ADR-0015: Jailer remains canonical; its privilege-boundary and cleanup requirements are refined here.
