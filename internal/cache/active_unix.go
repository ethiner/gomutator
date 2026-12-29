//go:build unix

package cache

import (
	"errors"
	"syscall"
	"time"
)

// processAlive reports whether there is a process with the PID pid. It may be another one than at the time
// started, but PIDs on Unix are assigned in sequence and are not reused soon.
func processAlive(pid int, _ time.Time) bool {
	// Any other error means that there is one, but that it belongs to someone else.
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
