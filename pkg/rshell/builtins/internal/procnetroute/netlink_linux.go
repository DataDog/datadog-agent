// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package procnetroute

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

const (
	netlinkRecvBufSize = 65536
	netlinkRecvTimeout = 5 * time.Second
	netlinkSeq         = 1

	// Linux netlink/rtnetlink message framing constants (from linux/netlink.h, linux/rtnetlink.h).
	afUnspec = 0

	nlmsgError  = 2
	nlmsgDone   = 3
	nlmsgHdrLen = 16

	nlmFRequest  = 0x0001
	nlmFMulti    = 0x0002
	nlmFDumpIntr = 0x0010
	nlmFRoot     = 0x0100
	nlmFMatch    = 0x0200
	nlmFDump     = nlmFRoot | nlmFMatch

	rtmNewLink  = 16
	rtmGetLink  = 18
	rtmNewRoute = 24
	rtmGetRoute = 26
)

// netlinkRecvTimeval computes the SO_RCVTIMEO value for the next Recvfrom call,
// clamping the remaining ctx deadline to netlinkRecvTimeout. Returns ok=false
// when the deadline has already expired.
func netlinkRecvTimeval(ctx context.Context, now time.Time) (unix.Timeval, bool) {
	timeout := netlinkRecvTimeout
	if deadline, ok := ctx.Deadline(); ok {
		rem := deadline.Sub(now)
		if rem <= 0 {
			return unix.Timeval{}, false
		}
		if rem < timeout {
			timeout = rem
		}
	}
	tv := unix.NsecToTimeval(timeout.Nanoseconds())
	if tv.Sec == 0 && tv.Usec == 0 {
		// Linux interprets {0, 0} as an infinite timeout; clamp to 1µs.
		tv.Usec = 1
	}
	return tv, true
}

func readLinkInfos(ctx context.Context) (map[int]string, map[int]string, error) {
	body := make([]byte, ifInfoLen)
	body[0] = afUnspec
	msgs, err := netlinkRequest(ctx, rtmGetLink, nlmFRequest|nlmFDump, body, rtmNewLink, true)
	if err != nil {
		return nil, nil, err
	}
	ifNames, peers := ParseLinkPeers(msgs)
	return ifNames, peers, nil
}

func readNetlinkRoutes(ctx context.Context) ([]NetlinkRoute, error) {
	ifNames, _, err := readLinkInfos(ctx)
	if err != nil {
		return nil, err
	}

	body := make([]byte, rtMsgLen)
	body[0] = afInet
	msgs, err := netlinkRequest(ctx, rtmGetRoute, nlmFRequest|nlmFDump, body, rtmNewRoute, true)
	if err != nil {
		return nil, err
	}
	return ParseNetlinkRoutes(msgs, ifNames), nil
}

func getNetlinkRoute(ctx context.Context, dst [4]byte) (*NetlinkRoute, error) {
	body := make([]byte, rtMsgLen+rtAttrLen+4)
	body[0] = afInet
	body[1] = 32 // rtm_dst_len = /32
	binary.NativeEndian.PutUint16(body[rtMsgLen:rtMsgLen+2], rtAttrLen+4)
	binary.NativeEndian.PutUint16(body[rtMsgLen+2:rtMsgLen+4], rtaDst)
	copy(body[rtMsgLen+rtAttrLen:rtMsgLen+rtAttrLen+4], dst[:])

	msgs, err := netlinkRequest(ctx, rtmGetRoute, nlmFRequest, body, rtmNewRoute, false)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, ErrRouteUnreachable
	}

	ifNames, _, err := readLinkInfos(ctx)
	if err != nil {
		// Proceeding with an empty map degrades interface names to "if<N>"
		// rather than discarding a valid kernel route lookup.
		ifNames = nil
	}

	r, ok := ParseNetlinkRoute(msgs[0], ifNames, false)
	if !ok {
		return nil, ErrRouteUnreachable
	}
	return &r, nil
}

// netlinkRequest sends a single read-only NETLINK_ROUTE request to the Linux
// kernel (nl_pid == 0) and collects matching reply message payloads.
func netlinkRequest(
	ctx context.Context,
	msgType uint16,
	flags uint16,
	body []byte,
	expectedReplyType uint16,
	expectMulti bool,
) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("procnetroute: open netlink socket: %w", err)
	}
	defer unix.Close(fd)

	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("procnetroute: bind netlink socket: %w", err)
	}

	_, hasDeadline := ctx.Deadline()
	tv, ok := netlinkRecvTimeval(ctx, time.Now())
	if !ok {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.DeadlineExceeded
	}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return nil, fmt.Errorf("procnetroute: set netlink recv timeout: %w", err)
	}

	req := make([]byte, nlmsgHdrLen+len(body))
	binary.NativeEndian.PutUint32(req[0:4], uint32(len(req)))
	binary.NativeEndian.PutUint16(req[4:6], msgType)
	binary.NativeEndian.PutUint16(req[6:8], flags)
	binary.NativeEndian.PutUint32(req[8:12], netlinkSeq)
	copy(req[nlmsgHdrLen:], body)

	kernelAddr := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	if err := unix.Sendto(fd, req, 0, kernelAddr); err != nil {
		return nil, fmt.Errorf("procnetroute: send netlink request: %w", err)
	}

	buf := make([]byte, netlinkRecvBufSize)
	var replies [][]byte

	for reads := 0; reads < MaxTotalLines; reads++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hasDeadline && reads > 0 {
			tv, ok := netlinkRecvTimeval(ctx, time.Now())
			if !ok {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, context.DeadlineExceeded
			}
			if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
				return nil, fmt.Errorf("procnetroute: set netlink recv timeout: %w", err)
			}
		}

		n, from, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("procnetroute: recv netlink reply: %w", err)
		}
		if fromNL, ok := from.(*unix.SockaddrNetlink); !ok || fromNL.Pid != 0 {
			continue
		}

		done, err := consumeNetlinkDatagram(
			buf[:n],
			msgType,
			expectedReplyType,
			expectMulti,
			&replies,
		)
		if err != nil {
			return nil, err
		}
		if done {
			return replies, nil
		}
	}

	return nil, ErrMaxTotalLines
}

// consumeNetlinkDatagram parses netlink messages in datagram matching
// netlinkSeq, appending expectedReplyType payloads to *replies. It returns
// done=true when the transaction completes. For multipart dumps it rejects
// NLM_F_DUMP_INTR and negative NLMSG_DONE status codes so callers can fall
// back instead of returning an incomplete snapshot.
func consumeNetlinkDatagram(
	datagram []byte,
	msgType uint16,
	expectedReplyType uint16,
	expectMulti bool,
	replies *[][]byte,
) (bool, error) {
	for off := 0; off+nlmsgHdrLen <= len(datagram); {
		nlLen := int(binary.NativeEndian.Uint32(datagram[off : off+4]))
		nlType := binary.NativeEndian.Uint16(datagram[off+4 : off+6])
		nlFlags := binary.NativeEndian.Uint16(datagram[off+6 : off+8])
		nlSeq := binary.NativeEndian.Uint32(datagram[off+8 : off+12])
		if nlLen < nlmsgHdrLen || nlLen > len(datagram)-off {
			break
		}

		payload := datagram[off+nlmsgHdrLen : off+nlLen]

		if nlSeq == netlinkSeq {
			if expectMulti && nlFlags&nlmFDumpIntr != 0 {
				return false, ErrNetlinkDumpInterrupted
			}
			switch nlType {
			case nlmsgDone:
				if len(payload) > 0 && len(payload) < 4 {
					return false, errors.New("procnetroute: truncated netlink done message")
				}
				if len(payload) >= 4 {
					if doneErr := int32(binary.NativeEndian.Uint32(payload[0:4])); doneErr < 0 {
						return false, fmt.Errorf("procnetroute: netlink dump error %d", -doneErr)
					}
				}
				return true, nil
			case nlmsgError:
				if len(payload) < 4 {
					return false, errors.New("procnetroute: truncated netlink error message")
				}
				errno := int32(binary.NativeEndian.Uint32(payload[0:4]))
				if errno == 0 {
					if !expectMulti {
						return true, nil
					}
				} else {
					posErrno := -errno
					if msgType == rtmGetRoute && !expectMulti {
						switch posErrno {
						case int32(unix.ENETUNREACH):
							return false, ErrRouteUnreachable
						case int32(unix.EHOSTUNREACH):
							return false, ErrRouteHostUnreachable
						case int32(unix.EACCES):
							return false, ErrRouteProhibited
						case int32(unix.EINVAL):
							return false, ErrRouteInvalid
						}
					}
					return false, fmt.Errorf("procnetroute: netlink error %d", posErrno)
				}
			case expectedReplyType:
				if len(*replies) >= MaxRoutes {
					return false, ErrMaxRoutes
				}
				cp := make([]byte, len(payload))
				copy(cp, payload)
				*replies = append(*replies, cp)
				if !expectMulti && nlFlags&nlmFMulti == 0 {
					return true, nil
				}
			}
		}

		aligned := (nlLen + 3) &^ 3
		if aligned <= 0 || aligned > len(datagram)-off {
			break
		}
		off += aligned
	}

	return !expectMulti && len(*replies) > 0, nil
}
