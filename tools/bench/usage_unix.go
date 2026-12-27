//go:build unix

package main

import (
	"os"
	"runtime"
	"syscall"
)

// usageOf returns what an exited process and those of its descendants that were waited for used. A
// test binary that gomutator stops is waited for, but the processes that it had started are not.
func usageOf(s *os.ProcessState) usage {
	r, ok := s.SysUsage().(*syscall.Rusage)
	if !ok {
		return usage{}
	}
	rss := int64(r.Maxrss)        //nolint:unconvert // Maxrss is an int32 on 32-bit platforms.
	if runtime.GOOS != "darwin" { // Everywhere else, the unit is 1024 bytes.
		rss *= 1024
	}
	return usage{known: true, cpu: s.UserTime() + s.SystemTime(), maxRSS: rss}
}
