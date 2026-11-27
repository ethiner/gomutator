// Package proctree は、プロセスを、そのプロセスが起こした子孫ごと止められるように実行します。
//
// cmd の Context が終わったとき(時間切れ)と、プロセスが普通に終わったときの両方で、残った子孫を
// 止めます。Windows では Job Object を、Unix ではプロセスグループを使います。Unix では、自分で
// setsid や setpgid をした子孫は止められません。
package proctree

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// drainLimit は、木を止めたあとに出力を読み切るのを待つ上限です。木の外に逃げた子孫が出力の
// パイプを握っていると、読み終わらないためです。
const drainLimit = time.Second

// Run は cmd を起動して終わるまで待ち、残った子孫を止めてから、cmd.Wait のエラーを返します。
// cmd は exec.CommandContext で作ります。cmd.Cancel と cmd.SysProcAttr の一部は Run が上書きします。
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
	t.stop()
	if derr := out.drain(drainLimit); err == nil {
		err = derr
	}
	return err
}

// CombinedOutput は Run と同じように cmd を実行し、標準出力と標準エラーをまとめて返します。
func CombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.Stderr = &b
	err := Run(cmd)
	return b.Bytes(), err
}

// output は、Run が子の Stdout と Stderr の代わりに作ったパイプです。書き込み側の *os.File を
// 子に渡すので、cmd.Wait はパイプを待たず、子が終わった時点で戻ります。
type output struct {
	child   []*os.File // 子に渡した書き込み側。起動したら閉じる
	readers []*os.File
	done    []chan error
}

// redirect は、cmd.Stdout と cmd.Stderr のうち *os.File でも nil でもないものを、パイプに
// 差し替えます。同じ書き込み先なら、1 本のパイプを共有します(os/exec と同じ)。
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

// sameWriter は a と b が同じ書き込み先かを返します。比べられない型なら別とみなします。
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

// drain は、出力を最後まで読むのを limit まで待ち、過ぎたら読み側を閉じて止めます。止めたときは、
// 読みのエラーを返しません。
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
