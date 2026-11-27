//go:build unix

package proctreetest

import (
	"syscall"
	"time"
)

// proc は孫のプロセスです。Unix の PID は順に振られ、すぐには使い回されないので、PID だけを持ちます。
type proc struct {
	pid int
}

// open は pid のプロセスを確かめます。プロセスがもういなければ gone を true にします。
func open(pid int) (p *proc, gone bool, err error) {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return nil, true, nil
	}
	return &proc{pid: pid}, false, nil
}

// wait は、プロセスが d までに終わったかを返します。親を失った孫は init などが回収するので、少し待ちます。
func (p *proc) wait(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if syscall.Kill(p.pid, 0) == syscall.ESRCH {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *proc) kill() {
	syscall.Kill(p.pid, syscall.SIGKILL)
}

func (p *proc) close() {}
