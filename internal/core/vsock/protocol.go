package vsock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"time"

	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

// --- Constants ---

const (
	constConnectTimeout         = 5 * time.Second
	maxConnectResponseLineBytes = 14 // "OK " + ten decimal uint32 digits + newline.
)

// --- File transfer protocol constants ---

const (
	requestTypeFileTransfer = "file-transfer"
	requestTypeVersion      = "version"
	responseTypeFTReady     = "ft-ready"
	responseTypeVersion     = "version"
	ftBufferSize            = 262144
)

// --- Wire protocol types (unexported) ---

// execRequest is the JSON frame sent from host to guest agent.
type execRequest struct {
	ID              string            `json:"id"`
	Type            string            `json:"type"` // "exec", "exec-tty", "ping", "resize"
	Command         string            `json:"command,omitempty"`
	Token           string            `json:"token,omitempty"`
	Timeout         int               `json:"timeout,omitempty"`
	User            string            `json:"user,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	NoSync          bool              `json:"no_sync,omitempty"`
	Rows            int               `json:"rows,omitempty"`
	Cols            int               `json:"cols,omitempty"`
	SourceSessionID string            `json:"source_session_id,omitempty"`
}

// execResponse is the JSON frame received from the guest agent.
type execResponse struct {
	ID         string `json:"id"`
	Type       string `json:"type"` // "result", "tty", "pong", "stdout", "stderr"
	Status     int    `json:"status,omitempty"`
	Data       string `json:"data,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	DurationMs int    `json:"duration_ms,omitempty"`
	Error      string `json:"error,omitempty"`
}

// --- UDS dial and CONNECT handshake ---

// dialAndHandshake obtains the VM's authenticated private UDS connection and performs guest CONNECT.
func dialAndHandshake(ctx context.Context, vmID string, port int, attemptNum int) (net.Conn, error) {
	slog.Debug("vsock dial attempt",
		"vm_id", vmID,
		"port", port,
		"attempt", attemptNum,
	)

	conn, err := jailer.NewHostVsockClient().Open(ctx, vmID)
	if err != nil {
		return nil, errs.Wrap(errs.CodeVsockConnectionFailed, err)
	}
	return connectGuest(ctx, conn, vmID, port, attemptNum)
}

// connectGuest performs the guest CONNECT protocol on an admitted host-vsock connection.
func connectGuest(
	ctx context.Context, conn net.Conn, vmID string, port int, attemptNum int,
) (_ net.Conn, returnErr error) {
	defer func() {
		if returnErr != nil {
			_ = conn.Close()
		}
	}()
	deadline := time.Now().Add(constConnectTimeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, errs.WrapMsg(errs.CodeVsockHandshakeFailed, "set CONNECT deadline", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// The unprivileged caller alone selects the guest port and later supplies its agent token.
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		return nil, connectHandshakeError(ctx, "failed to write CONNECT handshake", err)
	}

	response, err := readConnectResponseLine(conn)
	if err != nil {
		slog.Debug("vsock handshake read failed", "vm_id", vmID, "port", port, "attempt", attemptNum, "error", err)
		return nil, connectHandshakeError(ctx, "failed to read CONNECT response", err)
	}
	// Firecracker acknowledges with "OK <assigned_hostside_port>\n".
	if !validConnectResponse(response) {
		got := trimTrailingNewline(response)
		slog.Debug("vsock handshake failed", "vm_id", vmID, "port", port, "attempt", attemptNum, "response", got)
		return nil, errs.New(errs.CodeVsockHandshakeFailed,
			fmt.Sprintf("handshake failed: got %q, expected \"OK ...\"", got))
	}
	stop()
	if err := setupContextError(ctx); err != nil {
		return nil, errs.WrapMsg(errs.CodeVsockHandshakeFailed, "handshake cancelled by context", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, errs.WrapMsg(errs.CodeVsockHandshakeFailed, "clear CONNECT deadline", err)
	}
	slog.Debug("vsock handshake succeeded",
		"vm_id", vmID, "port", port, "attempt", attemptNum, "response", trimTrailingNewline(response))
	return conn, nil
}

func connectHandshakeError(ctx context.Context, message string, err error) error {
	if contextErr := setupContextError(ctx); contextErr != nil {
		return errs.WrapMsg(errs.CodeVsockHandshakeFailed, "handshake cancelled by context", contextErr)
	}
	return errs.WrapMsg(errs.CodeVsockHandshakeFailed, message, err)
}

// readConnectResponseLine reads only the ACK bytes, preserving any immediately following guest data.
func readConnectResponseLine(conn net.Conn) (string, error) {
	var response [maxConnectResponseLineBytes]byte
	for i := range response {
		if _, err := io.ReadFull(conn, response[i:i+1]); err != nil {
			return "", err
		}
		if response[i] == '\n' {
			return string(response[:i+1]), nil
		}
	}
	return "", fmt.Errorf("CONNECT response exceeds %d bytes", maxConnectResponseLineBytes)
}

func validConnectResponse(response string) bool {
	if len(response) < 5 || len(response) > maxConnectResponseLineBytes ||
		response[:3] != "OK " || response[len(response)-1] != '\n' {
		return false
	}
	port := response[3 : len(response)-1]
	for i := range port {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseUint(port, 10, 32)
	return err == nil
}

// trimTrailingNewline removes a single trailing newline from s.
func trimTrailingNewline(s string) string {
	if len(s) > 0 && s[len(s)-1] == '\n' {
		return s[:len(s)-1]
	}
	return s
}

// --- Exported protocol primitives ---

// SendFrame marshals v as JSON and writes it to conn followed by a newline.
func SendFrame(conn net.Conn, v any) error {
	return json.NewEncoder(conn).Encode(v)
}

// ReadFrame reads one newline-delimited JSON frame from conn and returns the
// frame's type string and raw data bytes. Designed for external consumers like
// ReadFrame reads one newline-delimited JSON frame from conn and returns
// the frame type and raw data bytes. External consumers use this to
// dispatch on frame type without importing internal wire types.
func ReadFrame(conn net.Conn) (frameType string, data []byte, err error) {
	var resp execResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return "", nil, err
	}
	return resp.Type, []byte(resp.Data), nil
}

// readFrameRaw is an unexported helper that reads a JSON frame and
// unmarshals it directly into v. Internal callers use this when they
// need typed access to the full frame (e.g. execRequest, execResponse).
func readFrameRaw(conn net.Conn, v any) error {
	return json.NewDecoder(conn).Decode(v)
}

// DialVM connects to an exact VM's private vsock through root peer admission and guest CONNECT.
// Returns an open connection that is ready to send/receive JSON frames.
func DialVM(ctx context.Context, vmID string, port int) (net.Conn, error) {
	return dialAndHandshake(ctx, vmID, port, 1)
}
