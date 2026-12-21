package vsock

import (
	"context"
	"net"
	"time"

	"mvmctl/pkg/errs"
)

// agentSetup owns the deadline and cancellation watcher until protocol setup completes.
// Once connected, only caller cancellation may interrupt the session.
type agentSetup struct {
	net.Conn
	caller        context.Context
	ctx           context.Context
	cancel        context.CancelFunc
	stop          func() bool
	reportVersion func(context.Context, string)
	version       string
}

func newAgentSetup(ctx context.Context, timeout time.Duration) *agentSetup {
	setupCtx, cancel := context.WithTimeout(ctx, timeout)
	return &agentSetup{caller: ctx, ctx: setupCtx, cancel: cancel}
}

func (s *agentSetup) attach(conn net.Conn) error {
	s.Conn = conn
	deadline, _ := s.ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return s.failure(errs.WrapMsg(errs.CodeVsockConnectionFailed, "set agent setup deadline", err))
	}
	s.stop = context.AfterFunc(s.ctx, func() { _ = conn.Close() })
	return s.failure(nil)
}

func (s *agentSetup) failure(err error) error {
	if callerErr := setupContextError(s.caller); callerErr != nil {
		return callerErr
	}
	if setupErr := setupContextError(s.ctx); setupErr != nil {
		return errs.WrapMsg(errs.CodeVsockConnectionFailed, "guest agent connection setup timed out", setupErr)
	}
	return err
}

func (s *agentSetup) finish() error {
	s.stop()
	if err := s.failure(nil); err != nil {
		return err
	}
	if err := s.Conn.SetDeadline(time.Time{}); err != nil {
		return errs.WrapMsg(errs.CodeVsockConnectionFailed, "clear agent setup deadline", err)
	}
	s.cancel()
	conn := s.Conn
	s.stop = context.AfterFunc(s.caller, func() { _ = conn.Close() })
	s.notifyVersion()
	return s.caller.Err()
}

// Keep database bookkeeping outside the probe budget, even when the
// operation-specific handshake fails after a successful version probe.
func (s *agentSetup) notifyVersion() {
	if s.reportVersion != nil {
		s.reportVersion(s.caller, s.version)
		s.reportVersion = nil
	}
}

func (s *agentSetup) closeAttempt() error {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	if s.Conn == nil {
		return nil
	}
	err := s.Conn.Close()
	s.Conn = nil
	return err
}

func (s *agentSetup) Close() error {
	err := s.closeAttempt()
	s.cancel()
	s.notifyVersion()
	return err
}

func setupContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Socket I/O can report its deadline before the context timer is scheduled.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}
