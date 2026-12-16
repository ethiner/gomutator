package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sinceRepo creates a git repository with the contents of testdata/sample and commits them.
func sinceRepo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	return gitRepo(t)
}

// gitRepo creates a git repository with the contents of testdata/sample and commits them.
func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git がない")
	}
	dir := t.TempDir()
	files := map[string]string{}
	for _, name := range []string{"go.mod", "sample.go", "sample_test.go"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sample", name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(b)
	}
	writeModule(t, dir, files)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=gomutator-test", "-c", "user.email=test@example.invalid",
			"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestRunSince(t *testing.T) {
	parallelRun(t)
	dir := sinceRepo(t)

	// With no changes, nothing is evaluated and nothing is built.
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, Since: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Results) != 0 || rep.Builds != 0 || rep.CoverBuilds != 0 || rep.Total != 20 {
		t.Errorf("変更なし: 結果 %d 個、ビルド %d 回(カバレッジ用 %d 回)、全体 %d 個; want 0、0、0、20",
			len(rep.Results), rep.Builds, rep.CoverBuilds, rep.Total)
	}

	// Only the uncommitted edit (IsAdult) and the untracked file are targets.
	path := filepath.Join(dir, "sample.go")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := strings.Replace(string(b), "\treturn age >= 18\n", "\treturn age >= 18 // 編集\n", 1)
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package sample\n\nfunc Big(n int) bool { return n > 1000 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err = Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, Since: "HEAD", keepFast: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Results) != 10 || rep.Total != 25 {
		t.Fatalf("編集のあと: 結果 %d 個(全体 %d 個), want 10(全体 25 個)", len(rep.Results), rep.Total)
	}
	for _, r := range rep.Results {
		switch {
		case strings.HasSuffix(r.Scope, " IsAdult"):
			want := Killed
			if r.Replacement == ">" {
				want = Survived
			}
			if r.Status != want {
				t.Errorf("IsAdult %s: %s, want %s", key(r), r.Status, want)
			}
		case strings.HasSuffix(r.Scope, " Big"):
			if r.Status != NoCoverage {
				t.Errorf("Big %s: %s, want NoCoverage", key(r), r.Status)
			}
		default:
			t.Errorf("対象でない %s %s が判定されました", r.Scope, key(r))
		}
	}
	// Big has no tests. >→>, whose boundary no test reaches, does not infect, but it is run because
	// the tests are fast (keepFast is set to a large value so that this does not depend on the
	// speed of the machine).
	if rep.TestRuns != 5 {
		t.Errorf("実行 %d 回, want 5(Big はテストがない。>→> は感染しないが、テストが速いので実行する)", rep.TestRuns)
	}
	expectUninfected(t, rep, 5)

	if _, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: dir, Since: "no-such-ref"}); err == nil || !strings.Contains(err.Error(), "no-such-ref") {
		t.Errorf("不明な ref: err = %v", err)
	}
}
