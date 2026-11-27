package coverage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/proctree/proctreetest"
)

func TestMain(m *testing.M) {
	// proctreetest.Env を付けて起動されたら、孫を起こしてすぐ終わる(-test.list の代わり)。
	if proctreetest.Act() {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// テストバイナリが起こした孫が出力のパイプを握ったまま止まらなくても、ListTests はすぐ戻り、孫を残さない。
func TestListTestsStopsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	env := append(os.Environ(), proctreetest.Env(pidFile)...)
	start := time.Now()
	if _, err := ListTests(context.Background(), os.Args[0], t.TempDir(), env); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("%v かかりました。テストバイナリが終わったあと、孫を止めずに出力を待っています", d)
	}
	if pid := proctreetest.PID(t, pidFile); !proctreetest.Gone(pid, 5*time.Second) {
		t.Errorf("孫(PID %d)が残っています", pid)
	}
}
