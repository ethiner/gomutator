package proctree

import (
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"unsafe"
)

// detach does nothing on Windows. Breaking away from the Job is not allowed, so there is no way to
// get outside the tree.
func detach(cmd *exec.Cmd) {}

// waitExit waits until the process pid, a child that was not waited for, has exited.
func waitExit(t *testing.T, pid int) {
	t.Helper()
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(h)
	if ev, err := syscall.WaitForSingleObject(h, 60_000); ev != syscall.WAIT_OBJECT_0 {
		t.Fatalf("the process did not exit: %d, %v", ev, err)
	}
}

// TestJobExtendedLimitSize checks that jobExtendedLimit has the same size as the C struct, because
// SetInformationJobObject fails if the size is different.
func TestJobExtendedLimitSize(t *testing.T) {
	want := uintptr(144)
	if runtime.GOARCH == "386" || runtime.GOARCH == "arm" {
		want = 112
	}
	if got := unsafe.Sizeof(jobExtendedLimit{}); got != want {
		t.Errorf("size of JOBOBJECT_EXTENDED_LIMIT_INFORMATION = %d, want %d", got, want)
	}
}
