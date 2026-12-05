//go:build linux

package hub

import (
	"crypto/tls"
	"net"

	"golang.org/x/sys/unix"
)

// tcpAckedOf returns a reader of how many bytes written on conn, a
// connection the member route accepted (TLS over TCP, or TCP), the peer's
// kernel has acknowledged (TCP_INFO tcpi_bytes_acked). It returns nil for a
// connection that is not TCP underneath; the reader reports false when the
// socket option fails.
func tcpAckedOf(conn net.Conn) func() (uint64, bool) {
	if t, ok := conn.(*tls.Conn); ok {
		conn = t.NetConn()
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok || tcp == nil {
		return nil
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return nil
	}
	return func() (uint64, bool) {
		var info *unix.TCPInfo
		var infoErr error
		if err := raw.Control(func(fd uintptr) {
			info, infoErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		}); err != nil || infoErr != nil || info == nil {
			return 0, false
		}
		return info.Bytes_acked, true
	}
}
