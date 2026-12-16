package proctree

import (
	"os/exec"
	"runtime"
	"testing"
	"unsafe"
)

// detach does nothing on Windows. Breaking away from the Job is not allowed, so there is no way to
// get outside the tree.
func detach(cmd *exec.Cmd) {}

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
