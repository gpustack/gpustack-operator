package sshserver

import (
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	channelTypeDirectTCPIP       = "direct-tcpip"
	channelTypeDirectStreamLocal = "direct-streamlocal@openssh.com"
	forwardDialTimeout           = 10 * time.Second
)

type directTCPIPPayload struct {
	DestAddr string
	DestPort uint32
	OrigAddr string
	OrigPort uint32
}

type directStreamLocalPayload struct {
	SocketPath     string
	Reserved       string
	ReservedUint32 uint32
}

func (s *Server) handleDirectTCPIP(ctx context.Context, newChan ssh.NewChannel) {
	var p directTCPIPPayload
	if err := ssh.Unmarshal(newChan.ExtraData(), &p); err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, "invalid direct-tcpip payload")
		return
	}
	if p.DestAddr == "" || p.DestPort == 0 || p.DestPort > 65535 {
		_ = newChan.Reject(ssh.ConnectionFailed, "invalid destination")
		return
	}

	target := net.JoinHostPort(p.DestAddr, strconv.FormatUint(uint64(p.DestPort), 10))
	dialer := net.Dialer{Timeout: forwardDialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, "connection failed")
		return
	}

	ch, reqs, err := newChan.Accept()
	if err != nil {
		_ = conn.Close()
		return
	}

	// reqs closes on SSH_MSG_CHANNEL_CLOSE (not SSH_MSG_CHANNEL_EOF), so canceling
	// fwdCtx tears down idle backend sockets when the local client aborts without
	// breaking normal CloseWrite half-close responses.
	fwdCtx, cancelFwd := context.WithCancel(ctx)
	go func() {
		ssh.DiscardRequests(reqs)
		cancelFwd()
	}()

	proxyBidirectional(fwdCtx, ch, conn)
	cancelFwd()
}

func (s *Server) handleDirectStreamLocal(ctx context.Context, newChan ssh.NewChannel) {
	var p directStreamLocalPayload
	if err := ssh.Unmarshal(newChan.ExtraData(), &p); err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, "invalid direct-streamlocal payload")
		return
	}
	if p.SocketPath == "" {
		_ = newChan.Reject(ssh.ConnectionFailed, "empty socket path")
		return
	}

	dialer := net.Dialer{Timeout: forwardDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", p.SocketPath)
	if err != nil {
		_ = newChan.Reject(ssh.ConnectionFailed, "connection failed")
		return
	}

	ch, reqs, err := newChan.Accept()
	if err != nil {
		_ = conn.Close()
		return
	}

	fwdCtx, cancelFwd := context.WithCancel(ctx)
	go func() {
		ssh.DiscardRequests(reqs)
		cancelFwd()
	}()

	proxyBidirectional(fwdCtx, ch, conn)
	cancelFwd()
}

func proxyBidirectional(ctx context.Context, ch ssh.Channel, conn net.Conn) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
			_ = ch.Close()
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(conn, ch)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, conn)
		_ = ch.CloseWrite()
	}()

	wg.Wait()
	close(done)
	_ = conn.Close()
	_ = ch.Close()
}
