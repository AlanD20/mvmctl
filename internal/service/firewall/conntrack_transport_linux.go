package firewall

import (
	"bytes"
	"context"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

type conntrackTransport struct {
	*kernelObservationTransport
	datagram [kernelObservationDatagramBytes]byte
}

func newConntrackTransport(
	connection kernelObservationNetlinkConnection,
	recvmsg kernelObservationRecvmsg,
) *conntrackTransport {
	return &conntrackTransport{kernelObservationTransport: newKernelObservationTransport(connection, recvmsg)}
}

// conntrackExchange is separate from the read-only nftables whitelist. Its only callers construct
// an AF_INET dump or a fully identified deletion from a decoded kernel flow. Like observation
// exchanges, it owns its connection exclusively until completion.
func (transport *conntrackTransport) conntrackExchange(
	ctx context.Context,
	request netlink.Message,
	visitFlow func(conntrackFlow) error,
) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return kernelObservationTransportError("conntrack context ended before send", err, false)
	}
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { closed <- transport.closeConnection(context.WithoutCancel(ctx)) })
	defer func() {
		var closeErr error
		if !stop() {
			closeErr = <-closed
		}
		if err := ctx.Err(); err != nil {
			returnErr = kernelObservationTransportError("conntrack request context ended", err, true)
		}
		if closeErr != nil {
			returnErr = appendGenerationCleanupError(returnErr, "close conntrack cancellation socket", closeErr)
		}
	}()
	sent, err := transport.connection.Send(request)
	if err != nil {
		return kernelObservationTransportError("send conntrack request", err, true)
	}
	length := uint32((netlinkHeaderBytes + len(request.Data) + 3) &^ 3)
	if sent.Header.Type != request.Header.Type ||
		sent.Header.Flags != request.Header.Flags ||
		sent.Header.Length != length ||
		sent.Header.Sequence == 0 ||
		sent.Header.PID == 0 ||
		!bytes.Equal(sent.Data, request.Data) {
		return kernelObservationTransportError("sent conntrack request identity differs", nil, true)
	}
	raw, err := transport.connection.SyscallConn()
	if err != nil {
		return kernelObservationTransportError("acquire conntrack raw socket", err, true)
	}
	if raw == nil {
		return kernelObservationTransportError("conntrack raw socket is unavailable", nil, true)
	}
	for {
		data, err := transport.receiveDatagram(ctx, raw, transport.datagram[:])
		if err != nil {
			return kernelObservationTransportError("receive conntrack response", err, true)
		}
		// The fixed receive buffer bounds each datagram. Process and discard its records before
		// reading another datagram, with no snapshot budget charged for unrelated flows.
		var datagramBudget kernelObservationReceiveBudget
		messages, err := transport.parseDatagram(data, sent.Header.Sequence, sent.Header.PID, &datagramBudget)
		if err != nil {
			return err
		}
		for i, message := range messages {
			switch message.Header.Type {
			case netlink.Error:
				if len(messages) != 1 {
					return kernelObservationTransportError("conntrack error shares a datagram", nil, true)
				}
				return decodeKernelNetlinkAcknowledgement(message, sent, request.Header.Type == conntrackDelete)
			case netlink.Done:
				if request.Header.Type != conntrackGet || i != len(messages)-1 {
					return kernelObservationTransportError("conntrack terminal response is invalid", nil, true)
				}
				return validateKernelObservationDone(message, kernelObservationReplyMultipart)
			default:
				// An AF_INET conntrack dump marks flow records DUMP_FILTERED on Linux. It still
				// requires MULTI; interruption and every other unexpected flag remain refusals.
				if request.Header.Type != conntrackGet ||
					visitFlow == nil || message.Header.Type != conntrackNew ||
					message.Header.Flags & ^netlink.DumpFiltered != netlink.Multi {
					return kernelObservationTransportError("conntrack response type or flags differ", nil, true)
				}
				flow, err := decodeConntrackFlow(message.Data)
				if err != nil {
					return err
				}
				if err := visitFlow(flow); err != nil {
					return err
				}
			}
		}
	}
}

func (transport *conntrackTransport) scanFlows(
	ctx context.Context,
	visitFlow func(conntrackFlow) error,
) error {
	request := netlink.Message{
		Header: netlink.Header{Type: conntrackGet, Flags: netlink.Request | netlink.Dump},
		Data:   []byte{unix.AF_INET, 0, 0, 0},
	}
	return transport.conntrackExchange(ctx, request, visitFlow)
}
