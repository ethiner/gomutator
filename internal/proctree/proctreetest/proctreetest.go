// Package proctreetest は、テストバイナリを「孫を起こして止まらない子」として起動し、孫が残らないことを
// 確かめるための手伝いです。テストからだけ使います。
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

// Env は、テストバイナリを子として起動するための環境変数を返します。孫の PID は pidFile に書かれます。
func Env(pidFile string) []string {
	return []string{envRole + "=child", envPIDFile + "=" + pidFile}
}

// Act は、Env を付けて起動されたテストバイナリの中で呼びます。
//   - 孫として起こされたなら、自分の PID を書いて止まりません(戻らない)
//   - 子として起こされたなら、同じ引数で孫を起こし(孫は出力のパイプを引き継ぐ)、孫の PID が書かれてから
//     true を返します
//   - どちらでもなければ false を返します
func Act() bool {
	pidFile := os.Getenv(envPIDFile)
	switch os.Getenv(envRole) {
	case "grandchild":
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o644); err == nil {
			os.Rename(tmp, pidFile)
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

// Grandchild は、孫の PID が書かれるのを見張り、書かれたらすぐ孫のハンドルを取ります。孫が生きているうちに
// ハンドルを持つので、孫が終わって PID が使い回されても、別のプロセスを孫と取り違えません。
type Grandchild struct {
	ready chan struct{}
	pid   int
	proc  *proc // 取れなかったら nil
	gone  bool  // ハンドルを取る前に、孫がもういなかった
	err   error
}

// Watch は pidFile の見張りを始めます。テストの終わりに見張りをやめ、孫が残っていれば止めます。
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
				g.err = errors.New("孫の PID が書かれませんでした")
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

// Ready は、孫のハンドルを取ったら(取れなかったときも)閉じます。
func (g *Grandchild) Ready() <-chan struct{} {
	return g.ready
}

// Gone は、孫が wait までに終わったかを返します。孫の PID が書かれていなければ、テストを止めます。
func (g *Grandchild) Gone(t testing.TB, wait time.Duration) bool {
	t.Helper()
	select {
	case <-g.ready:
	case <-time.After(max(wait, 5*time.Second)):
		t.Fatal("孫の PID が書かれていません")
	}
	if g.err != nil {
		t.Fatal(g.err)
	}
	return g.gone || g.proc.wait(wait)
}

// PID は孫の PID です。Ready のあとで使います。
func (g *Grandchild) PID() int {
	return g.pid
}
