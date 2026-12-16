// Package proctree runs processes in such a way that they can be killed together with all the
// descendants they started.
//
// Remaining descendants are killed both when the Context of cmd is done (on timeout) and when the
// process exits normally. It uses a Job Object on Windows and a process group on Unix. On Unix,
// descendants that called setsid or setpgid themselves cannot be killed.
package proctree

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// drainLimit is how long to wait for the output to be read to the end after the tree has been
// killed. Reading would never finish if a descendant that escaped from the tree held the output
// pipe.
const drainLimit = time.Second

// ErrKilled means that the process did not exit by itself but was killed because the Context of cmd
// was done.
var ErrKilled = errors.New("killed because its context was done")

// Run starts cmd, waits for it to exit, kills the remaining descendants, and returns the error of
// cmd.Wait. cmd must be created with exec.CommandContext. Run overwrites cmd.Cancel and parts of
// cmd.SysProcAttr.
//
// If the process was killed because the Context was done, the error wraps ErrKilled too. If the
// process exited by itself, it does not, even if the Context is done by the time Run returns (for
// example, while the output is read to the end). The state of the Context alone does not tell the two
// apart. If the Context is done before the process could be started, the error is that of the
// Context.
func Run(cmd *exec.Cmd) error {
	out, err := redirect(cmd)
	if err != nil {
		return err
	}
	t, err := start(cmd)
	out.closeChildEnds()
	if err != nil {
		out.drain(0)
		return err
	}
	err = cmd.Wait()
	if s := cmd.ProcessState; s != nil && s.Success() {
		// The Context was done just after the process had exited. The error is only about the attempt
		// to kill it.
		err = nil
	}
	killed := t.killed(cmd.ProcessState)
	t.stop()
	derr := out.drain(drainLimit)
	switch {
	case killed:
		return fmt.Errorf("%w: %w", ErrKilled, err)
	case err == nil:
		return derr
	}
	return err
}

// CombinedOutput runs cmd in the same way as Run and returns its stdout and stderr together.
func CombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.Stderr = &b
	err := Run(cmd)
	return b.Bytes(), err
}

// output holds the pipes that Run created in place of the Stdout and Stderr of the child. The child
// gets the write end as an *os.File, so cmd.Wait does not wait for the pipes and returns as soon as
// the child exits.
type output struct {
	child   []*os.File // write ends passed to the child; closed once it has started
	readers []*os.File
	done    []chan error
}

// redirect replaces cmd.Stdout and cmd.Stderr with pipes, unless they are nil or an *os.File. If
// both are the same writer, they share one pipe (as in os/exec).
func redirect(cmd *exec.Cmd) (*output, error) {
	o := &output{}
	stdout, err := o.pipeTo(cmd.Stdout)
	if err != nil {
		return nil, err
	}
	stderr := stdout
	if !sameWriter(cmd.Stderr, cmd.Stdout) {
		if stderr, err = o.pipeTo(cmd.Stderr); err != nil {
			o.closeChildEnds()
			o.drain(0)
			return nil, err
		}
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return o, nil
}

func (o *output) pipeTo(w io.Writer) (io.Writer, error) {
	if w == nil {
		return nil, nil
	}
	if f, ok := w.(*os.File); ok {
		return f, nil
	}
	r, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(w, r)
		done <- err
	}()
	o.child = append(o.child, pw)
	o.readers = append(o.readers, r)
	o.done = append(o.done, done)
	return pw, nil
}

// sameWriter reports whether a and b are the same writer. Values of types that cannot be compared
// are treated as different.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

func (o *output) closeChildEnds() {
	for _, f := range o.child {
		f.Close()
	}
}

func (o *output) closeReaders() {
	for _, r := range o.readers {
		r.Close()
	}
}

// drain waits up to limit for the output to be read to the end, and after that closes the read ends
// to stop. If it had to stop, it does not return read errors.
func (o *output) drain(limit time.Duration) error {
	timer := time.AfterFunc(limit, o.closeReaders)
	var errs []error
	for _, done := range o.done {
		errs = append(errs, <-done)
	}
	if !timer.Stop() {
		return nil
	}
	o.closeReaders()
	return errors.Join(errs...)
}
