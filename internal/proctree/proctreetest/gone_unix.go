//go:build unix

package proctreetest

import (
	"syscall"
	"time"
)

// Gone は、プロセス pid が wait までに終わったか、もういないかを返します。親を失った孫は init などが
// 回収するので、少し待ちます。
func Gone(pid int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}
