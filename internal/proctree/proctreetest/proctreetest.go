// Package proctreetest helps tests start the test binary as a child that starts a grandchild and
// never stops, and check that the grandchild does not survive. It is used only from tests.
package proctreetest

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

const (
	envRole    = "PROCTREETEST_ROLE"
	envPIDFile = "PROCTREETEST_PIDFILE"
)

// Env returns the environment variables for starting the test binary as the child. The PID of the
// grandchild is written to pidFile.
func Env(pidFile string) []string {
	return []string{envRole + "=child", envPIDFile + "=" + pidFile}
}

// Act is called in a test binary started with Env.
//   - If it was started as the grandchild, it writes its own PID and never stops (it does not
//     return)
//   - If it was started as the child, it starts the grandchild with the same arguments (the
//     grandchild inherits the output pipes) and returns true once the PID of the grandchild has
//     been written
//   - Otherwise, it returns false
func Act() bool {
	pidFile := os.Getenv(envPIDFile)
	switch os.Getenv(envRole) {
	case "grandchild":
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o644); err == nil {
			_ = os.Rename(tmp, pidFile)
		}
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	case "child":
		cmd := exec.Command(os.Args[0], os.Args[1:]...)
		cmd.Env = append(os.Environ(), envRole+"=grandchild")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		for {
			if _, err := os.Stat(pidFile); err == nil {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return false
}

// Grandchild watches for the PID of the grandchild to be written and opens a handle to the
// grandchild as soon as it is. Holding a handle while the grandchild is still alive means that
// another process is not mistaken for it if it exits and its PID is reused.
type Grandchild struct {
	ready chan struct{}
	pid   int
	proc  *proc // nil if it could not be opened
	gone  bool  // the grandchild was already gone before the handle was opened
	err   error
}

// Watch starts watching pidFile. At the end of the test, it stops watching and kills the grandchild
// if it is still alive.
func Watch(t testing.TB, pidFile string) *Grandchild {
	g := &Grandchild{ready: make(chan struct{})}
	stop := make(chan struct{})
	go func() {
		defer close(g.ready)
		for {
			if b, err := os.ReadFile(pidFile); err == nil {
				if g.pid, g.err = strconv.Atoi(string(b)); g.err == nil {
					g.proc, g.gone, g.err = open(g.pid)
				}
				return
			}
			select {
			case <-stop:
				g.err = errors.New("the grandchild's PID was never written")
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-g.ready
		if g.proc != nil {
			if !g.proc.wait(0) {
				g.proc.kill()
			}
			g.proc.close()
		}
	})
	return g
}

// Ready returns a channel that is closed once the handle to the grandchild has been opened (or
// could not be opened).
func (g *Grandchild) Ready() <-chan struct{} {
	return g.ready
}

// Gone reports whether the grandchild exited within wait. It stops the test if the PID of the
// grandchild was never written.
func (g *Grandchild) Gone(t testing.TB, wait time.Duration) bool {
	t.Helper()
	select {
	case <-g.ready:
	case <-time.After(max(wait, 5*time.Second)):
		t.Fatal("the grandchild's PID has not been written")
	}
	if g.err != nil {
		t.Fatal(g.err)
	}
	return g.gone || g.proc.wait(wait)
}

// PID returns the PID of the grandchild. Use it after Ready.
func (g *Grandchild) PID() int {
	return g.pid
}
