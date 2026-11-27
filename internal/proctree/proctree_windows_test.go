package proctree

import (
	"os/exec"
	"runtime"
	"testing"
	"unsafe"
)

// detach は、Windows では何もしません。Job から抜けることは許していないので、木の外に出す方法がありません。
func detach(cmd *exec.Cmd) {}

// SetInformationJobObject は大きさが違うと失敗するので、C の構造体と同じ大きさかを確かめる。
func TestJobExtendedLimitSize(t *testing.T) {
	want := uintptr(144)
	if runtime.GOARCH == "386" || runtime.GOARCH == "arm" {
		want = 112
	}
	if got := unsafe.Sizeof(jobExtendedLimit{}); got != want {
		t.Errorf("JOBOBJECT_EXTENDED_LIMIT_INFORMATION の大きさ = %d, want %d", got, want)
	}
}
