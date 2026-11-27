package proctreetest

import (
	"syscall"
	"time"
)

// Gone は、プロセス pid が wait までに終わったか、もういないかを返します。
func Gone(pid int, wait time.Duration) bool {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return true
	}
	defer syscall.CloseHandle(h)
	ev, err := syscall.WaitForSingleObject(h, uint32(wait.Milliseconds()))
	return err == nil && ev == syscall.WAIT_OBJECT_0
}
