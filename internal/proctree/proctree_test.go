package proctree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
//   - fail: a process that exits by itself with code 1, without starting a grandchild
//   - wait: a process that never exits, without starting a grandchild
//   - file: a process that creates a file with a fixed name in the temporary directory, fails if it
//     exists, writes its path to PROCTREE_PIDFILE, and never exits
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("PROCTREE_HELPER")
	pidFile := os.Getenv("PROCTREE_PIDFILE")
	switch mode {
	case "":
		t.Skip("runs only when launched as a child process")
	case "fail":
		os.Exit(1)
	case "wait":
		time.Sleep(5 * time.Minute)
		return
	case "file":
		f, err := os.OpenFile(filepath.Join(os.TempDir(), "fixed"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		publish(t, pidFile, f.Name())
		time.Sleep(5 * time.Minute)
		return
	case "sleep":
		os.Stdout.WriteString("grandchild\n")
		publish(t, pidFile, strconv.Itoa(os.Getpid()))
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
		os.Exit(0) //nolint:gocritic // The deferred Close belongs to the "file" case, which returns before this.
	}
	time.Sleep(5 * time.Minute)
}

// publish writes content to the file name in one step, so that nobody reads only a part of it.
func publish(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name+".tmp", []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(name+".tmp", name); err != nil {
		t.Fatal(err)
	}
}

func helper(ctx context.Context, mode, pidFile string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "PROCTREE_HELPER="+mode, "PROCTREE_PIDFILE="+pidFile)
	return cmd
}

// runTree runs a child with the given mode through CombinedOutput and returns the output, the
// elapsed time, the grandchild and the error. If cancelOnReady is true, it cancels the Context once
// the grandchild's PID is written (the same path as a timeout). It does not cut off after a fixed
// time, so even if startup is slow, the child is never killed before the grandchild appears.
func runTree(t *testing.T, mode string, cancelOnReady bool) (string, time.Duration, *proctreetest.Grandchild, error) {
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
	return string(out), time.Since(start), g, err
}

func TestRunTimeoutStopsGrandchild(t *testing.T) {
	modes := []string{"hang", "nested"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "nested" && runtime.GOOS != "windows" {
				t.Skip("process groups do not nest on Unix, so a grandchild that the child put in another group cannot be killed")
			}
			out, elapsed, g, err := runTree(t, mode, true)
			if err == nil {
				t.Error("no error although the context was canceled")
			}
			if elapsed > time.Minute {
				t.Errorf("took %v; did not return soon after the cancellation", elapsed)
			}
			if !g.Gone(t, 5*time.Second) {
				t.Errorf("the grandchild (PID %d) is still running after the cancellation", g.PID())
			}
			if !strings.Contains(out, "grandchild") {
				t.Errorf("the output of the grandchild was not read: %q", out)
			}
		})
	}
}

func TestRunExitStopsGrandchild(t *testing.T) {
	t.Parallel()
	out, elapsed, g, err := runTree(t, "exit", false)
	if err != nil {
		t.Fatalf("err = %v\n%s", err, out)
	}
	// The grandchild holds the output pipe and never exits, so this does not return unless the
	// grandchild is killed when the child exits.
	if elapsed > time.Minute {
		t.Errorf("took %v; did not return soon after the child exited", elapsed)
	}
	if !g.Gone(t, 5*time.Second) {
		t.Errorf("the grandchild (PID %d) is still running after the child exited", g.PID())
	}
	if !strings.Contains(out, "grandchild") || !strings.Contains(out, "child\n") {
		t.Errorf("the output of the child and the grandchild was not read: %q", out)
	}
}

// TestRunErrKilled checks that Run tells a process that it killed from one that exited by itself. A
// process that exits by itself with code 1 does not count as killed even if the context is done
// before cmd.Wait notices the exit.
func TestRunErrKilled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := helper(ctx, "wait", "")
	time.AfterFunc(200*time.Millisecond, cancel)
	if err := Run(cmd); !errors.Is(err, ErrKilled) {
		t.Errorf("killed by the context: err = %v, want ErrKilled", err)
	}
	if cmd.ProcessState == nil {
		t.Error("killed by the context: no process state")
	}

	var exitErr *exec.ExitError
	if err := Run(helper(context.Background(), "fail", "")); errors.Is(err, ErrKilled) || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("exited by itself: err = %v, want exit status 1 without ErrKilled", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	cmd = helper(ctx, "fail", "")
	tr, err := start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.stop()
	// Wait for the process without cmd.Wait, so that the context is done after the process has exited
	// but before cmd.Wait looks at it.
	waitExit(t, cmd.Process.Pid)
	cancel()
	for !tr.canceled.Load() {
		time.Sleep(time.Millisecond)
	}
	if err := cmd.Wait(); err == nil || tr.killed(cmd.ProcessState) {
		t.Errorf("context done after the process exited: err = %v, killed %v, want exit status 1 and false", err, tr.killed(cmd.ProcessState))
	}
}

// TestRunTempDir checks that processes do not share their temporary directory, whether they run at
// the same time or one after the other, and that nothing is left of it when a process was killed.
// Each process creates the same file, which fails if it exists, and is killed while the file is
// open.
func TestRunTempDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	launch := func(name string) (file string, stop func()) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		ready := filepath.Join(dir, name)
		done := make(chan error, 1)
		go func() {
			out, err := CombinedOutput(helper(ctx, "file", ready))
			if !errors.Is(err, ErrKilled) {
				err = fmt.Errorf("process %s: err = %v, want ErrKilled\n%s", name, err, out)
			}
			done <- err
		}()
		for {
			if data, err := os.ReadFile(ready); err == nil {
				return string(data), func() {
					cancel()
					if err := <-done; !errors.Is(err, ErrKilled) {
						t.Error(err)
					}
				}
			}
			select {
			case err := <-done:
				cancel()
				t.Fatal(err)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	gone := func(file string) {
		if _, err := os.Stat(filepath.Dir(file)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the temporary directory of a process that was killed is still there: %s (%v)", filepath.Dir(file), err)
		}
	}
	a, stopA := launch("a")
	b, stopB := launch("b")
	stopA()
	gone(a)
	c, stopC := launch("c")
	stopB()
	stopC()
	gone(b)
	gone(c)
	if a == b || a == c || b == c {
		t.Errorf("the processes share a temporary directory: %s, %s, %s", a, b, c)
	}
	if rel, err := filepath.Rel(os.TempDir(), a); err != nil || len(rel) > 20 {
		t.Errorf("the path in the temporary directory is %q (%v), want a short one, so that a Unix socket fits", rel, err)
	}
}

// TestTempDirRelative checks that the environment variables for a child hold the absolute path of its
// temporary directory even if they hold a relative path here, because the child may run in another
// directory.
func TestTempDirRelative(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range tempVars {
		t.Setenv(name, ".")
	}
	cmd := exec.Command("unused")
	dir, err := tempDir(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer removeAll(dir)
	if fi, err := os.Stat(dir); !filepath.IsAbs(dir) || err != nil || !fi.IsDir() {
		t.Errorf("temporary directory %q (%v), want the absolute path of a directory", dir, err)
	}
	for _, name := range tempVars {
		if !slices.Contains(cmd.Env, name+"="+dir) {
			t.Errorf("%s is not %q in the environment of the child", name, dir)
		}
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
		t.Fatalf("returned after %v; did not wait for the end of the output until the limit", d)
	}
	if d > 10*time.Second {
		t.Errorf("took %v; did not close the read end at the limit", d)
	}
	if buf.String() != "before\n" {
		t.Errorf("output = %q", buf.String())
	}
}
