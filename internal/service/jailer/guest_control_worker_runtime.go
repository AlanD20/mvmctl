package jailer

import (
	"context"
	"errors"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// AdmitGuestControlWorker rechecks current VM and the exact recorded root process before readiness.
// It releases all admission locks before the bootstrap acknowledgement can block.
func AdmitGuestControlWorker(
	ctx context.Context,
	setup GuestControlWorkerSetup,
	session *GuestControlSession,
	bootstrap net.Conn,
) (returnErr error) {
	principal, err := session.Principal()
	if err != nil {
		return err
	}
	if principal != setup.Principal {
		return instanceValidationError("worker session incarnation differs")
	}
	sessionID, err := session.aliasSessionID()
	if err != nil {
		return err
	}
	if err := updateGuestControlWorkerSession(ctx, setup, "spawned", "", sessionID); err != nil {
		return err
	}
	if _, err := bootstrap.Write([]byte{2}); err != nil {
		return err
	}
	var ack [1]byte
	if _, err := io.ReadFull(bootstrap, ack[:]); err != nil {
		return err
	}
	if ack[0] != 3 {
		return instanceValidationError("invalid worker handoff acknowledgement")
	}
	return bootstrap.Close()
}

// ActivateWorkerSession publishes a newly authenticated stream before it can synchronize aliases.
func (session *GuestControlSession) ActivateWorkerSession(ctx context.Context, setup GuestControlWorkerSetup) error {
	principal, err := session.Principal()
	if err != nil {
		return err
	}
	if principal != setup.Principal {
		return instanceValidationError("worker session incarnation differs")
	}
	id, err := session.aliasSessionID()
	if err != nil {
		return err
	}
	return updateGuestControlWorkerSession(ctx, setup, "ready", "", id)
}

// InvalidateWorkerSession fences receipts from the exact failed stream before reconnecting.
func (session *GuestControlSession) InvalidateWorkerSession(ctx context.Context, setup GuestControlWorkerSetup) error {
	state := session.state
	state.mu.Lock()
	id, principal := state.aliasSession, state.principal
	state.mu.Unlock()
	if id == "" || principal != setup.Principal {
		return instanceValidationError("worker session incarnation differs")
	}
	return updateGuestControlWorkerSession(ctx, setup, "ready", id, "")
}

func updateGuestControlWorkerSession(
	ctx context.Context, setup GuestControlWorkerSetup, phase, previous, next string,
) error {
	return withGuestControlWorkerRecord(ctx, setup, phase, func(state *guestControlWorkerLeaseState) error {
		record := state.store.record
		if record.SessionID != previous {
			return instanceValidationError("worker session is no longer current")
		}
		if record.Revision == ^uint64(0) {
			return instanceValidationError("worker revision is exhausted")
		}
		record.Revision++
		record.Phase = "ready"
		record.SessionID = next
		return state.store.persist(ctx, record)
	})
}

// RecheckGuestControlWorker fences reconnects to the same recorded worker and VM incarnation.
func RecheckGuestControlWorker(ctx context.Context, setup GuestControlWorkerSetup) error {
	return withGuestControlWorkerRecord(ctx, setup, "ready", func(state *guestControlWorkerLeaseState) error {
		if state.store.record.SessionID != "" {
			return instanceValidationError("worker must invalidate its old session before reconnecting")
		}
		return nil
	})
}

func withGuestControlWorkerRecord(
	ctx context.Context, setup GuestControlWorkerSetup, phase string, update func(*guestControlWorkerLeaseState) error,
) (returnErr error) {
	p := setup.Principal
	admission, err := NewFloatingIPAdmissionServer().Open(ctx, p.OwnerUID, p.OwnerGID, FloatingIPAdmissionRequest{VMID: p.VMID})
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, admission.Release(context.WithoutCancel(ctx))) }()
	return admission.withGuestControlWorkerRecord(ctx, setup, phase, update)
}

// MarkDisconnectedGuestControlWorkerStopping fences idle exit under the VM lock used to observe grants.
func (admission *FloatingIPAdmissionLease) MarkDisconnectedGuestControlWorkerStopping(
	ctx context.Context, setup GuestControlWorkerSetup,
) error {
	return admission.withGuestControlWorkerRecord(ctx, setup, "ready", func(state *guestControlWorkerLeaseState) error {
		if state.store.record.SessionID != "" {
			return instanceValidationError("idle reconnect retirement requires a disconnected worker")
		}
		return state.store.markStopping(ctx)
	})
}

func (admission *FloatingIPAdmissionLease) withGuestControlWorkerRecord(
	ctx context.Context, setup GuestControlWorkerSetup, phase string, update func(*guestControlWorkerLeaseState) error,
) (returnErr error) {
	lease, err := NewGuestControlWorkerServer().Lock(ctx, admission)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Release(context.WithoutCancel(ctx))) }()
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	record, err := state.admitWorkerSelf(ctx, setup, phase)
	if err != nil {
		return err
	}
	fd, absent, err := reopenGuestControlWorkerProcess(ctx, record)
	if err != nil {
		return err
	}
	if absent {
		return instanceValidationError("worker process is absent")
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	return update(state)
}

func (state *guestControlWorkerLeaseState) admitWorkerSelf(
	ctx context.Context, setup GuestControlWorkerSetup, phase string,
) (guestControlWorkerRecord, error) {
	if err := state.ready(ctx); err != nil {
		return guestControlWorkerRecord{}, err
	}
	p := setup.Principal
	record := state.store.record
	if !state.store.found || state.principal != p || record.principal() != p || record.Generation != setup.Generation ||
		record.Phase != phase || record.Process == nil || record.Process.PID != os.Getpid() {
		return guestControlWorkerRecord{}, instanceValidationError("worker record differs from exact current child")
	}
	return record, nil
}
