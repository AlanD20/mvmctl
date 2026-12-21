package firewall

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"time"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

const (
	kernelApplicationCurrentNetworkNamespacePath = "/proc/thread-self/ns/net"
	kernelApplicationSocketBufferBytes           = 32 << 20
	kernelApplicationSocketTimeout               = 30 * time.Second
)

type kernelApplicationNamespaceWorker func(context.Context) (kernelApplicationConnection, error)

type kernelApplicationNamespaceDeps struct {
	runWorker            func(context.Context, kernelApplicationNamespaceWorker) (kernelApplicationConnection, error)
	lockThread           func(context.Context) error
	unlockThread         func(context.Context) error
	openCurrentNamespace func(context.Context) (int, error)
	inspectNamespace     func(context.Context, int) (generationNamespaceIdentity, error)
	setNamespace         func(context.Context, int) error
	newConnection        func(context.Context) (kernelApplicationConnection, error)
	closeNamespace       func(context.Context, int) error
}

type kernelApplicationSocketConfigurationDeps struct {
	setDeadline   func(*netlink.Conn, time.Time) error
	setReadBuffer func(*netlink.Conn, int) error
	setSendBuffer func(*netlink.Conn, int) error
	inspectBuffer func(*netlink.Conn) (readBytes int, sendBytes int, err error)
	close         func(*netlink.Conn) error
}

type kernelApplicationNFTablesConstructor func(...nftables.ConnOption) (*nftables.Conn, error)

type googleNFTablesApplicationConnection struct {
	connection        *nftables.Conn
	netlinkConnection *netlink.Conn
}

func (connection *googleNFTablesApplicationConnection) deleteTable(table *nftables.Table) {
	connection.connection.DelTable(table)
}

func (connection *googleNFTablesApplicationConnection) addTable(table *nftables.Table) {
	connection.connection.AddTable(table)
}

func (connection *googleNFTablesApplicationConnection) addChain(chain *nftables.Chain) {
	connection.connection.AddChain(chain)
}

func (connection *googleNFTablesApplicationConnection) deleteChain(chain *nftables.Chain) {
	connection.connection.DelChain(chain)
}

func (connection *googleNFTablesApplicationConnection) addLabelAddressSet(
	set *nftables.Set, elements []nftables.SetElement,
) error {
	if err := connection.connection.AddSet(set, nil); err != nil {
		return err
	}
	return queueKernelSetElementChunks(set, elements, connection.connection.SetAddElements)
}

func (connection *googleNFTablesApplicationConnection) deleteLabelAddressSet(set *nftables.Set) {
	connection.connection.DelSet(set)
}

func (connection *googleNFTablesApplicationConnection) addSecondarySet(set *nftables.Set) error {
	return connection.connection.AddSet(set, nil)
}

func (connection *googleNFTablesApplicationConnection) deleteSecondarySet(set *nftables.Set) {
	connection.connection.DelSet(set)
}

func (connection *googleNFTablesApplicationConnection) deleteSecondaryElements(
	set *nftables.Set,
	elements []nftables.SetElement,
) error {
	return queueKernelSetElementChunks(set, elements, connection.connection.SetDeleteElements)
}

func (connection *googleNFTablesApplicationConnection) addSecondaryElements(
	set *nftables.Set,
	elements []nftables.SetElement,
) error {
	return queueKernelSetElementChunks(set, elements, connection.connection.SetAddElements)
}

// The pinned encoder wraps the key data, key, and element in three netlink attributes.
const kernelSetKeyElementBytes = 3*netlinkAttributeHeaderBytes + secondaryLeaseKeyBytes

func queueKernelSetElementChunks(
	set *nftables.Set,
	elements []nftables.SetElement,
	queue func(*nftables.Set, []nftables.SetElement) error,
) error {
	// v0.3.0 makeElemList places every element in one 16-bit-length list attribute. Its
	// message also carries the table, set name, and transaction ID. Queue all chunks on
	// the same connection so Flush still applies them and the associated rules atomically.
	envelope := kernelNetfilterMessageBytes + netlinkAttributeBytes(len(set.Table.Name)+1) +
		netlinkAttributeBytes(len(set.Name)+1) + netlinkAttributeBytes(4)
	listBytes := min(math.MaxUint16, maxKernelObservationMessageBytes-envelope) - netlinkAttributeHeaderBytes
	elementBytes := kernelSetKeyElementBytes
	if set.HasTimeout {
		elementBytes += netlinkAttributeBytes(8)
	}
	for chunk := range slices.Chunk(elements, listBytes/elementBytes) {
		if err := queue(set, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (connection *googleNFTablesApplicationConnection) flushChain(chain *nftables.Chain) {
	connection.connection.FlushChain(chain)
}

func (connection *googleNFTablesApplicationConnection) addRule(rule compiledRule) {
	connection.connection.AddRule(rule.rule)
}

func (connection *googleNFTablesApplicationConnection) flush() error {
	return connection.connection.Flush()
}

// interrupt expires only the retained namespace-bound socket. It deliberately does not call CloseLasting: clearing
// nftables.Conn.nlconn before Flush acquires its mutex would permit v0.3.0 to redial a transient socket elsewhere.
func (connection *googleNFTablesApplicationConnection) interrupt() error {
	if connection.netlinkConnection == nil {
		return errors.New("retained kernel application socket is unavailable")
	}
	return connection.netlinkConnection.SetDeadline(time.Now())
}

func (connection *googleNFTablesApplicationConnection) close() error {
	return connection.connection.CloseLasting()
}

func (lease *kernelObservationNamespaceLease) newApplicationConnection(
	ctx context.Context,
) (kernelApplicationConnection, error) {
	if lease == nil || lease.state == nil {
		return nil, generationAuthorityError("kernel application namespace lease is unavailable", nil, nil)
	}
	if ctx == nil {
		return nil, generationAuthorityError("kernel application context is required", nil, nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, generationAuthorityError("open kernel application connection", err, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active || state.released || state.fd < kernelObservationNamespaceMinimumFD ||
		state.identity.device == 0 || state.identity.inode == 0 {
		return nil, generationAuthorityError("kernel application namespace lease is released", nil, nil)
	}
	if err := validateKernelApplicationNamespaceDeps(state.applicationDeps); err != nil {
		return nil, err
	}
	identity, err := state.applicationDeps.inspectNamespace(ctx, state.fd)
	if err != nil {
		return nil, preserveGenerationAuthorityError("recheck retained kernel application namespace", err)
	}
	if identity != state.identity {
		return nil, generationAuthorityError("retained kernel application namespace identity changed", nil, nil)
	}
	connection, err := state.applicationDeps.runWorker(ctx, func(workerCtx context.Context) (
		kernelApplicationConnection,
		error,
	) {
		return openKernelApplicationConnectionOnWorker(workerCtx, state.applicationDeps, state.fd, state.identity)
	})
	if err != nil {
		return nil, preserveGenerationAuthorityError("open exact namespace-bound kernel application connection", err)
	}
	if connection == nil {
		return nil, generationAuthorityError("kernel application connection is unavailable", nil, nil)
	}
	return connection, nil
}

func openKernelApplicationConnectionOnWorker(
	ctx context.Context,
	deps kernelApplicationNamespaceDeps,
	targetFD int,
	targetIdentity generationNamespaceIdentity,
) (returnConnection kernelApplicationConnection, returnErr error) {
	threadLocked := false
	mustRestore := false
	restoreSafe := false
	hostFD := -1
	currentFD := -1
	hostIdentity := generationNamespaceIdentity{}
	var connection kernelApplicationConnection
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		if mustRestore {
			var restoreErr error
			restoreSafe, restoreErr = restoreKernelApplicationNamespace(cleanupCtx, deps, hostFD, hostIdentity)
			returnErr = errors.Join(returnErr, restoreErr)
		}
		returnErr = errors.Join(
			returnErr,
			closeKernelApplicationNamespace(cleanupCtx, deps, &currentFD),
			closeKernelApplicationNamespace(cleanupCtx, deps, &hostFD),
		)
		if threadLocked && (!mustRestore || restoreSafe) {
			returnErr = errors.Join(returnErr, deps.unlockThread(cleanupCtx))
		}
		if returnErr != nil && connection != nil {
			returnErr = errors.Join(returnErr, connection.close())
			returnConnection = nil
		}
	}()

	if err := deps.lockThread(ctx); err != nil {
		return nil, fmt.Errorf("lock kernel application namespace worker: %w", err)
	}
	threadLocked = true
	var err error
	hostFD, err = deps.openCurrentNamespace(ctx)
	if err != nil {
		return nil, fmt.Errorf("pin current kernel application namespace: %w", err)
	}
	hostIdentity, err = deps.inspectNamespace(ctx, hostFD)
	if err != nil {
		return nil, fmt.Errorf("inspect current kernel application namespace: %w", err)
	}
	if hostIdentity != targetIdentity {
		return nil, errors.New("current kernel application namespace does not match retained authority")
	}
	targetBefore, err := deps.inspectNamespace(ctx, targetFD)
	if err != nil {
		return nil, fmt.Errorf("inspect target kernel application namespace: %w", err)
	}
	if targetBefore != targetIdentity {
		return nil, errors.New("target kernel application namespace identity changed")
	}
	if err := deps.setNamespace(ctx, targetFD); err != nil {
		return nil, fmt.Errorf("enter retained kernel application namespace: %w", err)
	}
	mustRestore = true
	currentFD, err = deps.openCurrentNamespace(ctx)
	if err != nil {
		return nil, fmt.Errorf("open entered kernel application namespace: %w", err)
	}
	currentIdentity, err := deps.inspectNamespace(ctx, currentFD)
	if err != nil {
		return nil, fmt.Errorf("inspect entered kernel application namespace: %w", err)
	}
	if currentIdentity != targetIdentity {
		return nil, errors.New("kernel application worker entered the wrong network namespace")
	}
	connection, err = deps.newConnection(ctx)
	if err != nil {
		return nil, fmt.Errorf("create lasting kernel application connection: %w", err)
	}
	if connection == nil {
		return nil, errors.New("lasting kernel application constructor returned no connection")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return connection, nil
}

func restoreKernelApplicationNamespace(
	ctx context.Context,
	deps kernelApplicationNamespaceDeps,
	hostFD int,
	want generationNamespaceIdentity,
) (safe bool, returnErr error) {
	if hostFD < kernelObservationNamespaceMinimumFD || want.device == 0 || want.inode == 0 {
		return false, errors.New("original kernel application namespace pin is incomplete")
	}
	if err := deps.setNamespace(ctx, hostFD); err != nil {
		return false, fmt.Errorf("restore original kernel application namespace: %w", err)
	}
	currentFD, err := deps.openCurrentNamespace(ctx)
	if err != nil {
		return false, fmt.Errorf("verify restored kernel application namespace: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, closeKernelApplicationNamespace(ctx, deps, &currentFD))
	}()
	got, err := deps.inspectNamespace(ctx, currentFD)
	if err != nil {
		return false, fmt.Errorf("verify restored kernel application namespace: %w", err)
	}
	if got != want {
		return false, errors.New("restored kernel application namespace does not match pinned host namespace")
	}
	return true, nil
}

func validateKernelApplicationNamespaceDeps(deps kernelApplicationNamespaceDeps) error {
	if deps.runWorker == nil || deps.lockThread == nil || deps.unlockThread == nil ||
		deps.openCurrentNamespace == nil || deps.inspectNamespace == nil || deps.setNamespace == nil ||
		deps.newConnection == nil || deps.closeNamespace == nil {
		return generationAuthorityError("kernel application namespace dependencies are incomplete", nil, nil)
	}
	return nil
}

func closeKernelApplicationNamespace(
	ctx context.Context,
	deps kernelApplicationNamespaceDeps,
	fd *int,
) error {
	if fd == nil || *fd < 0 {
		return nil
	}
	value := *fd
	*fd = -1
	return deps.closeNamespace(context.WithoutCancel(ctx), value)
}

func realKernelApplicationNamespaceDeps(
	observation kernelObservationNamespaceDeps,
) kernelApplicationNamespaceDeps {
	return kernelApplicationNamespaceDeps{
		runWorker: func(ctx context.Context, worker kernelApplicationNamespaceWorker) (
			kernelApplicationConnection,
			error,
		) {
			if err := kernelObservationNamespaceContextErr(ctx); err != nil {
				return nil, err
			}
			if worker == nil {
				return nil, errors.New("kernel application namespace worker is required")
			}
			type workerResult struct {
				connection kernelApplicationConnection
				err        error
			}
			result := make(chan workerResult, 1)
			// CRITICAL: A worker whose namespace restoration cannot be proven exits while still locked, causing the Go
			// runtime to retire that contaminated OS thread instead of returning it to the scheduler.
			go func() {
				connection, err := worker(ctx)
				result <- workerResult{connection: connection, err: err}
			}()
			completed := <-result
			return completed.connection, completed.err
		},
		lockThread: func(ctx context.Context) error {
			if err := kernelObservationNamespaceContextErr(ctx); err != nil {
				return err
			}
			runtime.LockOSThread()
			if err := ctx.Err(); err != nil {
				runtime.UnlockOSThread()
				return err
			}
			return nil
		},
		unlockThread: func(context.Context) error {
			runtime.UnlockOSThread()
			return nil
		},
		openCurrentNamespace: func(ctx context.Context) (int, error) {
			if err := kernelObservationNamespaceContextErr(ctx); err != nil {
				return -1, err
			}
			return unix.Open(
				kernelApplicationCurrentNetworkNamespacePath,
				kernelObservationNamespaceOpenFlags,
				0,
			)
		},
		inspectNamespace: func(ctx context.Context, fd int) (generationNamespaceIdentity, error) {
			return inspectKernelObservationNamespace(ctx, observation, fd)
		},
		setNamespace: func(ctx context.Context, fd int) error {
			if err := kernelObservationNamespaceContextErr(ctx); err != nil {
				return err
			}
			return unix.Setns(fd, unix.CLONE_NEWNET)
		},
		newConnection: newGoogleNFTablesApplicationConnection,
		closeNamespace: func(ctx context.Context, fd int) error {
			if err := kernelObservationNamespaceContextErr(ctx); err != nil {
				return err
			}
			return unix.Close(fd)
		},
	}
}

func newGoogleNFTablesApplicationConnection(ctx context.Context) (kernelApplicationConnection, error) {
	return newGoogleNFTablesApplicationConnectionWithDeps(
		ctx,
		time.Now(),
		nftables.New,
		realKernelApplicationSocketConfigurationDeps(),
	)
}

func newGoogleNFTablesApplicationConnectionWithDeps(
	ctx context.Context,
	now time.Time,
	constructor kernelApplicationNFTablesConstructor,
	socketDeps kernelApplicationSocketConfigurationDeps,
) (kernelApplicationConnection, error) {
	if err := kernelObservationNamespaceContextErr(ctx); err != nil {
		return nil, err
	}
	if constructor == nil {
		return nil, errors.New("kernel application nftables constructor is unavailable")
	}
	deadline := kernelApplicationSocketDeadline(ctx, now)
	var retained *netlink.Conn
	options := []nftables.ConnOption{
		nftables.AsLasting(),
		nftables.WithSockOptions(func(connection *netlink.Conn) error {
			if err := configureKernelApplicationSocket(connection, deadline, socketDeps); err != nil {
				return err
			}
			retained = connection
			return nil
		}),
	}
	connection, err := constructor(options...)
	if err != nil {
		if retained != nil {
			return nil, errors.Join(err, socketDeps.close(retained))
		}
		return nil, err
	}
	if connection == nil {
		if retained != nil {
			return nil, errors.Join(
				errors.New("kernel application nftables constructor returned no connection"),
				socketDeps.close(retained),
			)
		}
		return nil, errors.New("kernel application nftables constructor returned no connection")
	}
	if retained == nil {
		return nil, errors.Join(
			errors.New("kernel application constructor did not retain its configured socket"),
			connection.CloseLasting(),
		)
	}
	return &googleNFTablesApplicationConnection{connection: connection, netlinkConnection: retained}, nil
}

func kernelApplicationSocketDeadline(ctx context.Context, now time.Time) time.Time {
	deadline := now.Add(kernelApplicationSocketTimeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		return callerDeadline
	}
	return deadline
}

func configureKernelApplicationSocket(
	connection *netlink.Conn,
	deadline time.Time,
	deps kernelApplicationSocketConfigurationDeps,
) error {
	if connection == nil || deadline.IsZero() || deps.setDeadline == nil || deps.setReadBuffer == nil ||
		deps.setSendBuffer == nil || deps.inspectBuffer == nil || deps.close == nil {
		return errors.New("kernel application socket configuration is incomplete")
	}
	closeAfterFailure := func(stage string, err error) error {
		return errors.Join(fmt.Errorf("%s: %w", stage, err), deps.close(connection))
	}
	if err := deps.setDeadline(connection, deadline); err != nil {
		return closeAfterFailure("set kernel application socket deadline", err)
	}
	if err := deps.setReadBuffer(connection, kernelApplicationSocketBufferBytes); err != nil {
		return closeAfterFailure("set kernel application receive buffer", err)
	}
	if err := deps.setSendBuffer(connection, kernelApplicationSocketBufferBytes); err != nil {
		return closeAfterFailure("set kernel application send buffer", err)
	}
	readBytes, sendBytes, err := deps.inspectBuffer(connection)
	if err != nil {
		return closeAfterFailure("inspect kernel application socket buffers", err)
	}
	if readBytes < kernelApplicationSocketBufferBytes || sendBytes < kernelApplicationSocketBufferBytes {
		return closeAfterFailure(
			"verify kernel application socket buffers",
			fmt.Errorf("receive=%d send=%d", readBytes, sendBytes),
		)
	}
	return nil
}

func realKernelApplicationSocketConfigurationDeps() kernelApplicationSocketConfigurationDeps {
	return kernelApplicationSocketConfigurationDeps{
		setDeadline: func(connection *netlink.Conn, deadline time.Time) error {
			return connection.SetDeadline(deadline)
		},
		setReadBuffer: func(connection *netlink.Conn, bytes int) error {
			return connection.SetReadBuffer(bytes)
		},
		setSendBuffer: func(connection *netlink.Conn, bytes int) error {
			return connection.SetWriteBuffer(bytes)
		},
		inspectBuffer: inspectKernelApplicationSocketBuffers,
		close:         func(connection *netlink.Conn) error { return connection.Close() },
	}
}

func inspectKernelApplicationSocketBuffers(connection *netlink.Conn) (int, int, error) {
	raw, err := connection.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	if raw == nil {
		return 0, 0, errors.New("kernel application socket descriptor is unavailable")
	}
	readBytes := 0
	sendBytes := 0
	var inspectErr error
	controlErr := raw.Control(func(fd uintptr) {
		readBytes, inspectErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
		if inspectErr != nil {
			return
		}
		sendBytes, inspectErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF)
	})
	return readBytes, sendBytes, errors.Join(controlErr, inspectErr)
}

var _ kernelApplicationConnection = (*googleNFTablesApplicationConnection)(nil)
