//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris
// +build darwin dragonfly freebsd linux netbsd openbsd solaris

package t1k

import (
	"io"
	"net"
	"syscall"
)

// idleTCPConnError observes a FIN/RST already received while the connection
// was idle. PEEK does not consume protocol data and DONTWAIT never waits for it.
func idleTCPConnError(socket *net.TCPConn) error {
	raw, err := socket.SyscallConn()
	if err != nil {
		return err
	}
	var socketErr error
	err = raw.Control(func(fd uintptr) {
		var buf [1]byte
		for {
			n, _, err := syscall.Recvfrom(int(fd), buf[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
			if err == syscall.EINTR {
				continue
			}
			if err == syscall.EAGAIN || err == syscall.EWOULDBLOCK {
				return
			}
			if err != nil {
				socketErr = err
			} else if n == 0 {
				socketErr = io.EOF
			}
			return
		}
	})
	if err != nil {
		return err
	}
	return socketErr
}
