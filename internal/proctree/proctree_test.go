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

// TestHelperProcess is the process that the tests start as a child and a grandchild.
//   - sleep: the grandchild. It writes some output, then writes its PID to PROCTREE_PIDFILE, and
//     never exits
//   - hang: a child. It starts the grandchild with exec.Command (which inherits the output pipe)
//     and, once the grandchild's PID is written, never exits
//   - exit: a child. It starts the grandchild like hang, and exits as soon as the grandchild's PID
//     is written
//   - nested: a child. It starts the grandchild with proctree.Run (a nested Job) and, once the
//     grandchild's PID is written, never exits
//   - escape: a child. Same as exit, but it puts the grandchild outside the tree (setsid on Unix)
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

// runTree runs a child with the given mode through CombinedOutput and returns the output, the
// error, the elapsed time and the grandchild. If cancelOnReady is true, it cancels the Context once
// the grandchild's PID is written (the same path as a timeout). It does not cut off after a fixed
// time, so even if startup is slow, the child is never killed before the grandchild appears.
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
	// The grandchild holds the output pipe and never exits, so this does not return unless the
	// grandchild is killed when the child exits.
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

// TestDrainLimit checks that even if a process outside the tree holds the output pipe, drain closes
// the read end at the limit and returns. The write end stays open, so it does not return before the
// limit (returning without waiting for the end of the output could lose some of it).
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
		// The reading goroutine may still be writing to buf, so do not look at buf.
		t.Fatalf("%v で戻りました。上限まで読み終わりを待っていません", d)
	}
	if d > 10*time.Second {
		t.Errorf("%v かかりました。上限で読み側を閉じていません", d)
	}
	if buf.String() != "before\n" {
		t.Errorf("出力 = %q", buf.String())
	}
}
