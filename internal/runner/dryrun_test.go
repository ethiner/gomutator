package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRunDryRun checks that DryRun only returns the list of mutants, as Pending: it starts no go
// env, go list, builds or tests, and writes no snapshot.
func TestRunDryRun(t *testing.T) {
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeEnv{t: t, dir: dir, cacheDir: filepath.Join(t.TempDir(), ".gomutator"), f: newFake(sampleWorld())}
	c.f.env = func(context.Context, string) (map[string]string, error) {
		t.Error("dry-run で go env を呼びました")
		return nil, nil
	}
	c.f.list = func(context.Context, string, []string) ([]byte, error) {
		t.Error("dry-run で go list を呼びました")
		return nil, nil
	}
	for _, cross := range []bool{false, true} {
		cfg := c.config()
		cfg.Mutators = nil
		cfg.DryRun = true
		cfg.CrossPackage = cross
		rep, _ := c.runConfig(cfg)
		if !rep.DryRun {
			t.Error("Report.DryRun が false です")
		}
		if len(rep.Results) != 34 || rep.Total != 34 {
			t.Fatalf("結果 %d 個、全体 %d 個, want 34 と 34", len(rep.Results), rep.Total)
		}
		for _, r := range rep.Results {
			if r.Status != Pending || r.Reused || len(r.Tests) != 0 {
				t.Errorf("%s: %s、使い回し %v、テスト %v; want Pending、false、なし", fakeRunName(r), r.Status, r.Reused, r.Tests)
			}
		}
		if rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 || rep.RecordRuns != 0 {
			t.Errorf("ビルド %d 回(カバレッジ用 %d 回)、実行 %d 回、記録 %d 回; want すべて 0", rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.RecordRuns)
		}
		if got := c.f.takeRuns(); len(got) != 0 {
			t.Errorf("実行したミュータント = %q, want なし", got)
		}
		if score, _, scored := rep.Score(); score != 0 || scored != 0 {
			t.Errorf("スコアの分母 = %d, want 0(Pending は数えない)", scored)
		}
	}
	if _, err := os.Stat(c.cacheDir); !os.IsNotExist(err) {
		t.Errorf("dry-run でキャッシュのディレクトリを作りました: %v", err)
	}
}

// TestRunDryRunSince checks that DryRun also selects mutants with --since. It uses the real git.
func TestRunDryRunSince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t)
	cfg := c.config() // ROR only
	cfg.DryRun, cfg.Since = true, "HEAD"
	rep, _ := c.runConfig(cfg)
	if len(rep.Results) != 5 || rep.Total != 20 || rep.Since != "HEAD" {
		t.Fatalf("結果 %d 個、全体 %d 個、Since %q; want 5、20、HEAD", len(rep.Results), rep.Total, rep.Since)
	}
	for _, r := range rep.Results {
		if r.Status != Pending || r.Scope != "func IsAdult" {
			t.Errorf("結果 = %s %s, want Pending の IsAdult", r.Status, r.Scope)
		}
	}
}
