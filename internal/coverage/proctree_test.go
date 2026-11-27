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

// テストバイナリが起こした孫が出力のパイプを握ったまま止まらなくても、ListTests と measureOne はすぐ戻り、
// 孫を残さない。
func TestStopsGrandchild(t *testing.T) {
	calls := map[string]func(env []string) error{
		"ListTests": func(env []string) error {
			_, err := ListTests(context.Background(), os.Args[0], t.TempDir(), env)
			return err
		},
		// 子はプロファイルを書かずに終わるので、プロファイルを読めないエラーになる。見るのは戻る早さと孫だけ。
		"measureOne": func(env []string) error {
			measureOne(context.Background(), os.Args[0], t.TempDir(), t.TempDir(), "TestNothing", env)
			return nil
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			g := proctreetest.Watch(t, pidFile)
			start := time.Now()
			if err := call(append(os.Environ(), proctreetest.Env(pidFile)...)); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d > time.Minute {
				t.Errorf("%v かかりました。テストバイナリが終わったあと、孫を止めずに出力を待っています", d)
			}
			if !g.Gone(t, 5*time.Second) {
				t.Errorf("孫(PID %d)が残っています", g.PID())
			}
		})
	}
}
