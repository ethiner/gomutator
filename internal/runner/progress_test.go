package runner

import (
	"slices"
	"testing"
	"time"
)

// TestRunProgress checks that Run writes to Progress the number of packages to evaluate, the start
// of each package, the phases of the work, the size of the batch of mutants being evaluated and how
// many of it are done, and the number of launches with a mutant active. A package reused in stage 1
// writes no phase (so that the display shows a line only for packages that did some work).
func TestRunProgress(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, excludeModule, excludeWorld())
	run := func() (*Report, []ProgressState, ProgressState) {
		t.Helper()
		pg := NewProgress()
		var states []ProgressState
		pg.onChange = func(s ProgressState) { states = append(states, s) }
		cfg := c.config()
		cfg.Progress = pg
		rep, _ := c.runConfig(cfg)
		return rep, states, pg.State()
	}

	rep, states, last := run()
	if last.Packages != 2 || last.Index != 2 || last.Package != "example.com/ex/sub" || last.Runs != rep.TestRuns || last.Elapsed <= 0 {
		t.Errorf("最後の状態 = %+v; want 2 つのうち 2 つ目の sub、起動 %d 回", last, rep.TestRuns)
	}
	phases := map[string][]string{}
	var order []string
	for _, s := range states {
		if s.Package == "" {
			continue
		}
		if !slices.Contains(order, s.Package) {
			order = append(order, s.Package)
			if s.Phase != "" || s.Mutants == 0 {
				t.Errorf("%s の始まりの状態 = %+v; want 段階なし、ミュータントあり", s.Package, s)
			}
		}
		if s.Phase != "" && !slices.Contains(phases[s.Package], s.Phase) {
			phases[s.Package] = append(phases[s.Package], s.Phase)
		}
		if s.Done > s.Batch {
			t.Errorf("終わった数が組の数を超えました: %+v", s)
		}
	}
	if !slices.Equal(order, []string{"example.com/ex", "example.com/ex/sub"}) {
		t.Errorf("パッケージの順 = %v", order)
	}
	for _, pkg := range order {
		for _, want := range []string{"カバレッジの測定", "ビルド", "判定"} {
			if !slices.Contains(phases[pkg], want) {
				t.Errorf("%s の段階 %v に %s がありません", pkg, phases[pkg], want)
			}
		}
	}
	if last.Batch == 0 || last.Done != last.Batch {
		t.Errorf("最後の判定の組: 終わった %d / %d", last.Done, last.Batch)
	}

	// The second run reuses everything in stage 1, so the packages advance but no phase is written.
	_, states, last = run()
	if last.Index != 2 || last.Runs != 0 {
		t.Errorf("2 回目の最後の状態 = %+v", last)
	}
	for _, s := range states {
		if s.Phase != "" && s.Phase != "読み込み" {
			t.Errorf("2 回目に段階 %q を書きました: %+v", s.Phase, s)
		}
	}
}

// TestProgressPhases checks that, of overlapping phases, the one shown is the last one started that
// has not finished yet.
func TestProgressPhases(t *testing.T) {
	var pg *Progress
	pg.enter("ビルド") // does nothing on nil
	pg.leave("ビルド")
	if s := pg.State(); s != (ProgressState{}) {
		t.Errorf("nil の状態 = %+v", s)
	}

	pg = NewProgress()
	pg.begin(1)
	pg.startPackage("p", 3)
	pg.enter("ビルド")
	pg.enter("カバレッジの測定")
	if s := pg.State(); s.Phase != "カバレッジの測定" {
		t.Errorf("段階 = %q, want カバレッジの測定", s.Phase)
	}
	pg.leave("カバレッジの測定")
	if s := pg.State(); s.Phase != "ビルド" {
		t.Errorf("測定が終わったあとの段階 = %q, want まだ終わっていないビルド", s.Phase)
	}
	pg.leave("ビルド")
	if s := pg.State(); s.Phase != "ビルド" {
		t.Errorf("どれも終わったあとの段階 = %q, want 最後のビルドのまま", s.Phase)
	}
	pg.batchStart(2)
	pg.mutantDone()
	if s := pg.State(); s.Phase != "判定" || s.Batch != 2 || s.Done != 1 {
		t.Errorf("判定の組 = %+v", s)
	}
	pg.startPackage("q", 5)
	if s := pg.State(); s.Phase != "" || s.Batch != 0 || s.Done != 0 || s.Index != 2 || s.Seq != 2 {
		t.Errorf("次のパッケージの始まり = %+v", s)
	}
	time.Sleep(time.Millisecond)
	if pg.State().Elapsed <= 0 {
		t.Error("経過時間が 0 です")
	}
}
