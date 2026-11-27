// Package proctreetest は、テストバイナリを「孫を起こして止まらない子」として起動し、孫が残らないことを
// 確かめるための手伝いです。テストからだけ使います。
package proctreetest

import (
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

// PID は、pidFile に書かれた孫の PID を返します。テストの終わりに孫が残っていれば止めます。
func PID(t testing.TB, pidFile string) int {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("孫の PID が書かれていません: %v", err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(pid); err == nil && !Gone(pid, 0) {
			p.Kill()
		}
	})
	return pid
}
