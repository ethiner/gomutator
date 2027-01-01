package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRunDryRun checks that DryRun only returns the list of mutants, as Pending: it starts no go
// env, go list, builds or tests, and saves nothing.
func TestRunDryRun(t *testing.T) {
	parallelRun(t)
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeEnv{t: t, dir: dir, cacheDir: filepath.Join(t.TempDir(), ".gomutator"), f: newFake(sampleWorld())}
	c.f.env = func(context.Context, string, ...string) (map[string]string, error) {
		t.Error("dry-run called go env")
		return nil, nil
	}
	c.f.list = func(context.Context, string, []string) ([]byte, error) {
		t.Error("dry-run called go list")
		return nil, nil
	}
	for _, cross := range []bool{false, true} {
		cfg := c.config()
		cfg.Mutators = nil
		cfg.DryRun = true
		cfg.CrossPackage = cross
		rep, _ := c.runConfig(cfg)
		if !rep.DryRun {
			t.Error("Report.DryRun = false, want true")
		}
		if len(rep.Results) != 34 || rep.Total != 34 {
			t.Fatalf("got %d results, %d in total, want 34 and 34", len(rep.Results), rep.Total)
		}
		for _, r := range rep.Results {
			if r.Status != Pending || r.Reused || len(r.Tests) != 0 {
				t.Errorf("%s: %s, reused %v, tests %v; want Pending, false, none", fakeRunName(r), r.Status, r.Reused, r.Tests)
			}
		}
		if rep.Builds != 0 || rep.CoverBuilds != 0 || rep.TestRuns != 0 || rep.RecordRuns != 0 {
			t.Errorf("got %d builds, %d coverage builds, %d test runs, %d recording runs; want all 0", rep.Builds, rep.CoverBuilds, rep.TestRuns, rep.RecordRuns)
		}
		if got := c.f.takeRuns(); len(got) != 0 {
			t.Errorf("mutants run = %q, want none", got)
		}
		if score, _, scored := rep.Score(); score != 0 || scored != 0 {
			t.Errorf("score denominator = %d, want 0 (Pending is not counted)", scored)
		}
	}
	if _, err := os.Stat(c.cacheDir); !os.IsNotExist(err) {
		t.Errorf("dry-run created the cache directory: %v", err)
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
		t.Fatalf("got %d results, %d in total, Since %q; want 5, 20, HEAD", len(rep.Results), rep.Total, rep.Since)
	}
	for _, r := range rep.Results {
		if r.Status != Pending || r.Scope != "func IsAdult" {
			t.Errorf("result = %s %s, want Pending in IsAdult", r.Status, r.Scope)
		}
	}
}
