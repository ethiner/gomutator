package proctree

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/proctree/proctreetest"
)

// TestHelperProcess は、テストが子と孫として起こすプロセスです。
//   - sleep: 孫。出力を書いてから、自分の PID を PROCTREE_PIDFILE に書き、止まらない
//   - hang: 子。孫を exec.Command で起こし(出力のパイプを引き継ぐ)、孫の PID が書かれたら止まらない
//   - exit: 子。hang と同じく孫を起こし、孫の PID が書かれたらすぐ終わる
//   - nested: 子。孫を proctree.Run で起こし(入れ子の Job)、孫の PID が書かれたら止まらない
//   - escape: 子。exit と同じだが、孫を木の外に出す(Unix では setsid)
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("PROCTREE_HELPER")
	pidFile := os.Getenv("PROCTREE_PIDFILE")
	switch mode {
	case "":
		t.Skip("子プロセスとして起動されたときだけ動く")
	case "sleep":
		os.Stdout.WriteString("grandchild\n")
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		return
	}
	cmd := helper(context.Background(), "sleep", pidFile)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if mode == "escape" {
		detach(cmd)
	}
	if mode == "nested" {
		go Run(cmd)
	} else if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	os.Stdout.WriteString("child\n")
	if mode == "exit" || mode == "escape" {
		os.Exit(0)
	}
	time.Sleep(5 * time.Minute)
}

func helper(ctx context.Context, mode, pidFile string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "PROCTREE_HELPER="+mode, "PROCTREE_PIDFILE="+pidFile)
	return cmd
}

// runTree は、モード mode の子を上限 timeout で CombinedOutput に通し、出力、エラー、かかった時間、
// 孫の PID を返します。
func runTree(t *testing.T, mode string, timeout time.Duration) (string, error, time.Duration, int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	out, err := CombinedOutput(helper(ctx, mode, pidFile))
	elapsed := time.Since(start)
	if _, serr := os.Stat(pidFile); serr != nil {
		t.Fatalf("孫の PID が書かれていません: %v\n%s", serr, out)
	}
	return string(out), err, elapsed, proctreetest.PID(t, pidFile)
}

func TestRunTimeoutStopsGrandchild(t *testing.T) {
	modes := []string{"hang", "nested"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "nested" && runtime.GOOS != "windows" {
				t.Skip("Unix のプロセスグループは入れ子にならないので、子が別のグループに入れた孫は止められない")
			}
			const timeout = 5 * time.Second
			out, err, elapsed, pid := runTree(t, mode, timeout)
			if err == nil {
				t.Error("時間切れなのにエラーになりませんでした")
			}
			if elapsed > timeout+10*time.Second {
				t.Errorf("%v かかりました。時間切れのあと、すぐに戻っていません", elapsed)
			}
			if !proctreetest.Gone(pid, 5*time.Second) {
				t.Errorf("時間切れのあとに、孫(PID %d)が残っています", pid)
			}
			if !strings.Contains(out, "grandchild") || !strings.Contains(out, "child\n") {
				t.Errorf("子と孫の出力が読めていません: %q", out)
			}
		})
	}
}

func TestRunExitStopsGrandchild(t *testing.T) {
	t.Parallel()
	out, err, elapsed, pid := runTree(t, "exit", time.Minute)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	// 孫は出力のパイプを握ったまま止まらないので、子が終わったところで孫を止めないと戻らない。
	if elapsed > 30*time.Second {
		t.Errorf("%v かかりました。子が終わったあと、すぐに戻っていません", elapsed)
	}
	if !proctreetest.Gone(pid, 5*time.Second) {
		t.Errorf("子が終わったあとに、孫(PID %d)が残っています", pid)
	}
	if !strings.Contains(out, "grandchild") || !strings.Contains(out, "child\n") {
		t.Errorf("子と孫の出力が読めていません: %q", out)
	}
}

// 木の外のプロセスが出力のパイプを握っていても、上限で読み側を閉じて戻る。
func TestDrainLimit(t *testing.T) {
	var buf bytes.Buffer
	o := &output{}
	w, err := o.pipeTo(&buf)
	if err != nil {
		t.Fatal(err)
	}
	held := w.(*os.File)
	defer held.Close()
	held.WriteString("before\n")
	start := time.Now()
	if err := o.drain(100 * time.Millisecond); err != nil {
		t.Errorf("drain = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("%v かかりました。上限で読み側を閉じていません", d)
	}
	if buf.String() != "before\n" {
		t.Errorf("出力 = %q", buf.String())
	}
}
