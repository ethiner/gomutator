package proctreetest

import (
	"errors"
	"syscall"
	"time"
)

// proc is a handle to the grandchild process.
type proc struct {
	h syscall.Handle
}

// open opens a handle to pid. It sets gone to true if the process no longer exists.
func open(pid int) (p *proc, gone bool, err error) {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_TERMINATE, false, uint32(pid))
	const errInvalidParameter = syscall.Errno(87) // ERROR_INVALID_PARAMETER: there is no process with that PID
	if errors.Is(err, errInvalidParameter) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &proc{h: h}, false, nil
}

func (p *proc) wait(d time.Duration) bool {
	ev, err := syscall.WaitForSingleObject(p.h, uint32(d.Milliseconds()))
	return err == nil && ev == syscall.WAIT_OBJECT_0
}

func (p *proc) kill() {
	_ = syscall.TerminateProcess(p.h, 1)
}

func (p *proc) close() {
	syscall.CloseHandle(p.h)
}
