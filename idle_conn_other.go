//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris
// +build !darwin,!dragonfly,!freebsd,!linux,!netbsd,!openbsd,!solaris

package t1k

import "net"

// Other platforms retain the existing transport-error handling.
func idleTCPConnError(*net.TCPConn) error { return nil }
