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

// runTree は、モード mode の子を CombinedOutput に通し、出力、エラー、かかった時間、孫を返します。
// cancelOnReady が真なら、孫の PID が書かれたところで Context を取り消します(時間切れと同じ経路)。
// 決まった時間で切らないので、起動が遅くても、孫が出る前に止めてしまうことはありません。
func runTree(t *testing.T, mode string, cancelOnReady bool) (string, error, time.Duration, *proctreetest.Grandchild) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	g := proctreetest.Watch(t, pidFile)
	if cancelOnReady {
		go func() {
			<-g.Ready()
			cancel()
		}()
	}
	start := time.Now()
	out, err := CombinedOutput(helper(ctx, mode, pidFile))
	return string(out), err, time.Since(start), g
}

func TestRunTimeoutStopsGrandchild(t *testing.T) {
	modes := []string{"hang", "nested"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "nested" && runtime.GOOS != "windows" {
				t.Skip("Unix のプロセスグループは入れ子にならないので、子が別のグループに入れた孫は止められない")
			}
			out, err, elapsed, g := runTree(t, mode, true)
			if err == nil {
				t.Error("取り消したのにエラーになりませんでした")
			}
			if elapsed > time.Minute {
				t.Errorf("%v かかりました。取り消したあと、すぐに戻っていません", elapsed)
			}
			if !g.Gone(t, 5*time.Second) {
				t.Errorf("取り消したあとに、孫(PID %d)が残っています", g.PID())
			}
			if !strings.Contains(out, "grandchild") {
				t.Errorf("孫の出力が読めていません: %q", out)
			}
		})
	}
}

func TestRunExitStopsGrandchild(t *testing.T) {
	t.Parallel()
	out, err, elapsed, g := runTree(t, "exit", false)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	// 孫は出力のパイプを握ったまま止まらないので、子が終わったところで孫を止めないと戻らない。
	if elapsed > time.Minute {
		t.Errorf("%v かかりました。子が終わったあと、すぐに戻っていません", elapsed)
	}
	if !g.Gone(t, 5*time.Second) {
		t.Errorf("子が終わったあとに、孫(PID %d)が残っています", g.PID())
	}
	if !strings.Contains(out, "grandchild") || !strings.Contains(out, "child\n") {
		t.Errorf("子と孫の出力が読めていません: %q", out)
	}
}

// 木の外のプロセスが出力のパイプを握っていても、上限で読み側を閉じて戻る。
// 書き側が開いたままなので、上限より前には戻らない(読み終わりを待たずに戻ると、出力が欠けうる)。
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
	const limit = time.Second
	start := time.Now()
	if err := o.drain(limit); err != nil {
		t.Errorf("drain = %v", err)
	}
	d := time.Since(start)
	if d < limit {
		// 読むゴルーチンがまだ buf に書いているかもしれないので、buf は見ない。
		t.Fatalf("%v で戻りました。上限まで読み終わりを待っていません", d)
	}
	if d > 10*time.Second {
		t.Errorf("%v かかりました。上限で読み側を閉じていません", d)
	}
	if buf.String() != "before\n" {
		t.Errorf("出力 = %q", buf.String())
	}
}
