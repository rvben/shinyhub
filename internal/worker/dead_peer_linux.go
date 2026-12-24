//go:build linux

package worker

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// setUserTimeout sets TCP_USER_TIMEOUT. A live peer acknowledges in its kernel
// even while its process is busy, so a slow worker does not trip it.
func setUserTimeout(c syscall.RawConn, d time.Duration) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
	}); err != nil {
		return err
	}
	return sockErr
}
