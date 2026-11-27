package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sinceRepo は testdata/sample の中身で git のリポジトリを作り、コミットします。
func sinceRepo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	return gitRepo(t)
}

// gitRepo は testdata/sample の中身で git のリポジトリを作り、コミットします。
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
	dir := sinceRepo(t)

	// 変更がなければ、何も判定せず、何もビルドしない。
	rep, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: dir, Since: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Results) != 0 || rep.Builds != 0 || rep.CoverBuilds != 0 || rep.Total != 20 {
		t.Errorf("変更なし: 結果 %d 個、ビルド %d 回(カバレッジ用 %d 回)、全体 %d 個; want 0、0、0、20",
			len(rep.Results), rep.Builds, rep.CoverBuilds, rep.Total)
	}

	// コミットしていない編集(IsAdult)と、未追跡のファイルだけが対象になる。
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
	rep, err = Run(context.Background(), Config{Mutators: rorOnly, Dir: dir, Since: "HEAD"})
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
	if rep.TestRuns != 5 {
		t.Errorf("実行 %d 回, want 5(Big はテストがない)", rep.TestRuns)
	}

	if _, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: dir, Since: "no-such-ref"}); err == nil || !strings.Contains(err.Error(), "no-such-ref") {
		t.Errorf("不明な ref: err = %v", err)
	}
}

// TestRunSinceCache は、--since のあとの全体の実行で、判定していなかったミュータントを判定し、
// 判定したものは使い回すことを確かめます。
func TestOldRunSinceCache(t *testing.T) {
	dir := sinceRepo(t)
	cacheDir := t.TempDir()
	run := func(since string) *Report {
		t.Helper()
		rep, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: dir, Since: since, CacheDir: cacheDir, ToolVersion: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	path := filepath.Join(dir, "sample.go")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), "\treturn age >= 18\n", "\treturn age >= 18 // 編集\n", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := run("HEAD")
	if len(rep.Results) != 5 || rep.TestRuns != 5 {
		t.Fatalf("--since: 結果 %d 個、実行 %d 回, want 5 と 5", len(rep.Results), rep.TestRuns)
	}
	// 同じ --since をもう一度: 何も変えていなければ、ビルドもテストもしない。
	rep = run("HEAD")
	if len(rep.Results) != 5 || rep.Reused != 5 || rep.TestRuns != 0 || rep.CoverBuilds != 0 || rep.Builds != 0 {
		t.Errorf("--since の 2 回目: 結果 %d 個、使い回し %d、実行 %d 回、ビルド %d 回(カバレッジ用 %d 回); want 5、5、0、0、0",
			len(rep.Results), rep.Reused, rep.TestRuns, rep.Builds, rep.CoverBuilds)
	}
	// 全体の実行: --since で判定した 5 個は使い回し、残りの 15 個を判定する。
	rep = run("")
	if len(rep.Results) != 20 || rep.Reused != 5 || rep.TestRuns != 15 {
		t.Errorf("全体: 結果 %d 個、使い回し %d、実行 %d 回; want 20、5、15", len(rep.Results), rep.Reused, rep.TestRuns)
	}
	if rep.Count(Survived) != 3 {
		t.Errorf("全体: Survived = %d, want 3(testdata/sample/README.md の表)", rep.Count(Survived))
	}
	// もう一度全体を実行すると、何もしない。
	rep = run("")
	if rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 || rep.Reused != 20 {
		t.Errorf("全体の 2 回目: ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回、使い回し %d; want 0、0、0、20",
			rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.Reused)
	}
}

// TestRunSinceAfterFull は、全体の実行 → --since → --since → 全体の実行を、何も変えずに続けたとき、
// 最初の 1 回のあとはビルドもテストもしないことを確かめます(README の記述どおり)。
func TestOldRunSinceAfterFull(t *testing.T) {
	dir := sinceRepo(t)
	cacheDir := t.TempDir()
	run := func(since string) *Report {
		t.Helper()
		rep, err := Run(context.Background(), Config{Mutators: rorOnly, Dir: dir, Since: since, CacheDir: cacheDir, ToolVersion: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	path := filepath.Join(dir, "sample.go")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), "\treturn age >= 18\n", "\treturn age >= 18 // 編集\n", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := run(""); rep.TestRuns != 20 {
		t.Fatalf("1 回目の全体: 実行 %d 回, want 20", rep.TestRuns)
	}
	for i, since := range []string{"HEAD", "HEAD", ""} {
		rep := run(since)
		want := 20
		if since != "" {
			want = 5
		}
		if len(rep.Results) != want || rep.Reused != want || rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 {
			t.Errorf("%d 回目(--since=%q): 結果 %d 個、使い回し %d、ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回; want %d、%d、0、0、0",
				i+2, since, len(rep.Results), rep.Reused, rep.Builds, rep.CoverBuilds, rep.TestRuns, want, want)
		}
	}
}
