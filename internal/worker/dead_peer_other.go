//go:build !linux

package worker

import (
	"syscall"
	"time"
)

// setUserTimeout has no portable equivalent; the response-header timeout is the
// bound on these platforms.
func setUserTimeout(syscall.RawConn, time.Duration) error { return nil }
