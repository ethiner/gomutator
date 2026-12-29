package cache

import (
	"errors"
	"syscall"
	"time"
)

// processAlive reports whether the process that had the PID pid at the time started is still running. Windows
// soon uses a PID again, so a process that was created later is another one.
func processAlive(pid int, started time.Time) bool {
	const (
		queryLimitedInformation = 0x1000            // PROCESS_QUERY_LIMITED_INFORMATION
		errInvalidParameter     = syscall.Errno(87) // ERROR_INVALID_PARAMETER: there is no process with that PID
	)
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|queryLimitedInformation, false, uint32(pid))
	if err != nil {
		// Any other error means that there is one, but that it belongs to someone else.
		return !errors.Is(err, errInvalidParameter)
	}
	defer syscall.CloseHandle(h)
	// A process that has exited can still be opened for as long as anyone has a handle to it.
	if ev, err := syscall.WaitForSingleObject(h, 0); err == nil && ev == syscall.WAIT_OBJECT_0 {
		return false
	}
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return true
	}
	return created.Nanoseconds()/int64(time.Second) <= started.Unix()
}
