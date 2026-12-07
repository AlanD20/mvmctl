package rtnetlink

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// Execute uses an exclusive NETLINK_ROUTE connection for one request. A dump is
// admitted only after its unmodified terminal message confirms completion.
func Execute(ctx context.Context, conn *netlink.Conn, request netlink.Message) ([]netlink.Message, error) {
	if request.Header.Flags != netlink.Request|netlink.Dump {
		return conn.Execute(request)
	}

	var responseType netlink.HeaderType
	switch request.Header.Type {
	case unix.RTM_GETLINK:
		responseType = unix.RTM_NEWLINK
	case unix.RTM_GETADDR:
		responseType = unix.RTM_NEWADDR
	case unix.RTM_GETROUTE:
		responseType = unix.RTM_NEWROUTE
	case unix.RTM_GETRULE:
		responseType = unix.RTM_NEWRULE
	default:
		return nil, errors.New("unsupported route-netlink dump request")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	// The pinned Conn.Receive strips the terminal message, including any DUMP_INTR flag.
	sent, err := conn.Send(request)
	if err != nil {
		return nil, err
	}
	dump := routeDump{request: sent.Header, responseType: responseType}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		datagram, err := receiveDatagram(ctx, raw)
		if err != nil {
			return nil, fmt.Errorf("receive route-netlink dump: %w", err)
		}
		done, err := dump.consume(datagram)
		if err != nil {
			return nil, err
		}
		if done {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return dump.replies, nil
		}
	}
}

func receiveDatagram(ctx context.Context, conn syscall.RawConn) ([]byte, error) {
	var datagram []byte
	var receiveErr error
	err := conn.Read(func(fd uintptr) bool {
		if receiveErr = ctx.Err(); receiveErr != nil {
			return true
		}
		datagram, receiveErr = readKernelDatagram(ctx, int(fd))
		return !errors.Is(receiveErr, unix.EAGAIN)
	})
	if err != nil {
		return nil, err
	}
	return datagram, receiveErr
}

func readKernelDatagram(ctx context.Context, fd int) ([]byte, error) {
	// MSG_TRUNC on a peek returns the full queued datagram length without consuming it.
	size, _, _, source, err := unix.Recvmsg(fd, nil, nil, unix.MSG_PEEK|unix.MSG_TRUNC)
	if err != nil {
		return nil, err
	}
	kernel, ok := source.(*unix.SockaddrNetlink)
	if !ok || kernel.Family != unix.AF_NETLINK || kernel.Pid != 0 || kernel.Groups != 0 {
		return nil, errors.New("route-netlink dump has a non-kernel source")
	}
	if size < unix.NLMSG_HDRLEN {
		return nil, errors.New("route-netlink dump datagram is too short")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	datagram := make([]byte, size)
	n, oob, flags, _, err := unix.Recvmsg(fd, datagram, nil, 0)
	if err != nil {
		return nil, err
	}
	if n != size || oob != 0 || flags != 0 {
		return nil, errors.New("route-netlink dump datagram is truncated or flagged")
	}
	return datagram, nil
}

type routeDump struct {
	request      netlink.Header
	responseType netlink.HeaderType
	replies      []netlink.Message
}

func (dump *routeDump) consume(datagram []byte) (bool, error) {
	for len(datagram) > 0 {
		if len(datagram) < unix.NLMSG_HDRLEN {
			return false, errors.New("route-netlink dump header is truncated")
		}
		length := int(binary.NativeEndian.Uint32(datagram[:4]))
		aligned := (length + 3) &^ 3
		if length < unix.NLMSG_HDRLEN || aligned < length || aligned > len(datagram) {
			return false, errors.New("route-netlink dump message length is invalid")
		}
		header := netlink.Header{
			Length:   uint32(length),
			Type:     netlink.HeaderType(binary.NativeEndian.Uint16(datagram[4:6])),
			Flags:    netlink.HeaderFlags(binary.NativeEndian.Uint16(datagram[6:8])),
			Sequence: binary.NativeEndian.Uint32(datagram[8:12]),
			PID:      binary.NativeEndian.Uint32(datagram[12:16]),
		}
		if header.Sequence != dump.request.Sequence || header.PID != dump.request.PID {
			return false, errors.New("route-netlink dump reply does not match the request")
		}
		if header.Flags&netlink.DumpInterrupted != 0 {
			return false, errors.New("route-netlink dump was interrupted")
		}
		data := datagram[unix.NLMSG_HDRLEN:length]
		datagram = datagram[aligned:]

		switch header.Type {
		case netlink.Done:
			if len(datagram) != 0 {
				return false, errors.New("route-netlink dump has data after its terminal message")
			}
			err := dump.complete(header.Flags, data)
			return err == nil, err
		case netlink.Error:
			if len(data) >= 4 {
				status := int32(binary.NativeEndian.Uint32(data[:4]))
				if status < 0 {
					return false, fmt.Errorf("kernel rejected route-netlink dump: %w", unix.Errno(-int64(status)))
				}
			}
			return false, errors.New("unexpected acknowledgement in route-netlink dump")
		case dump.responseType:
			if header.Flags&^netlink.DumpFiltered != netlink.Multi {
				return false, errors.New("route-netlink dump reply lacks valid multipart flags")
			}
			dump.replies = append(dump.replies, netlink.Message{Header: header, Data: data})
		default:
			return false, errors.New("unexpected message in route-netlink dump")
		}
	}
	return false, nil
}

func (dump *routeDump) complete(flags netlink.HeaderFlags, data []byte) error {
	if flags&^(netlink.DumpFiltered|netlink.AcknowledgeTLVs) != netlink.Multi || len(data) < 4 {
		return errors.New("invalid route-netlink dump terminal message")
	}
	if flags&netlink.AcknowledgeTLVs != 0 {
		attrs, err := netlink.UnmarshalAttributes(data[4:])
		if err != nil || len(attrs) == 0 || len(data)%4 != 0 {
			return errors.New("invalid route-netlink dump terminal attributes")
		}
	} else if len(data) != 4 {
		return errors.New("invalid route-netlink dump terminal status length")
	}

	status := int32(binary.NativeEndian.Uint32(data[:4]))
	if status == 0 {
		return nil
	}
	// A strict route dump of a nonexistent table reports ENOENT in DONE.
	// Callers may treat that exact result as absence only before any data arrived.
	if status == -int32(unix.ENOENT) && dump.request.Type == unix.RTM_GETROUTE && len(dump.replies) == 0 {
		return unix.ENOENT
	}
	return fmt.Errorf("route-netlink dump failed with terminal status %d", status)
}
