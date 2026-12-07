package vsock

import (
	"context"
	"net"
	"time"

	"mvmctl/pkg/errs"
)

// agentSetup owns the deadline and cancellation watcher until protocol setup completes.
// Closing or finishing a setup stops the watcher before ending its context.
type agentSetup struct {
	net.Conn
	caller context.Context
	ctx    context.Context
	cancel context.CancelFunc
	stop   func() bool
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
	return nil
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
