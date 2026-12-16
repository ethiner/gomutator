package runner

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/diff"
)

// ignoreModule is a module for tests that ignore mutants with directives.
var ignoreModule = map[string]string{
	"go.mod": "module example.com/ig\n\ngo 1.22\n",
	"a.go": `package ig

func IsAdult(age int) bool { return age >= 18 }

func Discount(total int) int {
	if total >= 10000 {
		return total - total/10
	}
	return total
}
`,
	"a_test.go": "package ig\n\nimport \"testing\"\n\nfunc TestIsAdult(t *testing.T) {}\n\nfunc TestDiscount(t *testing.T) {}\n",
}

func ignoreWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{"example.com/ig": {
		{name: "TestIsAdult", covers: []string{"IsAdult"}, survive: []string{"IsAdult >=→>"}},
		{name: "TestDiscount", covers: []string{"Discount"}},
	}}
}

// TestRunIgnore checks that, after a directive is added (a comment-only change), its mutants are
// not evaluated but reported as Ignored with the reason, and are left out of the score. Comments
// are part of neither the package hash nor ScopeHash, so the other mutants are reused in stage 1.
// After the directive is removed, the earlier entries (kept by merging) are reused, and no Ignored
// remains. Narrowing with --mutators would cause the package to be merged by itself, so run every
// mutator.
func TestRunIgnore(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, ignoreModule, ignoreWorld())
	run := func() (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = nil
		return c.runConfig(cfg)
	}

	// IsAdult has 5 ROR and 1 ZERO. Discount has 2 COND, 5 ROR, 2 AOR and 2 ZERO.
	rep, first := run()
	if len(first) != 17 || rep.Count(Survived) != 1 || rep.Count(Ignored) != 0 {
		t.Fatalf("first run: results %d, Survived %d, Ignored %d; want 17, 1, 0", len(first), rep.Count(Survived), rep.Count(Ignored))
	}
	c.f.takeRuns()

	// Add a directive (a comment only). The 6 mutants of IsAdult become Ignored, and Discount is
	// reused in stage 1.
	const directive = " //gomutator:ignore all boundary 18 is not defined by the spec"
	c.edit("a.go", "return age >= 18 }", "return age >= 18 }"+directive)
	for _, step := range []string{"directive added", "unchanged"} {
		rep, got := run()
		expectRuns(t, step, rep, 0, 0, 0)
		c.expectRan(step, got)
		if len(got) != 17 || rep.Total != 17 || rep.Count(Ignored) != 6 || rep.Reused != 11 {
			t.Errorf("%s: results %d, total %d, Ignored %d, reused %d; want 17, 17, 6, 11", step, len(got), rep.Total, rep.Count(Ignored), rep.Reused)
		}
		for _, r := range got {
			ignored := strings.HasSuffix(r.Scope, "IsAdult")
			if ignored != (r.Status == Ignored) || ignored && (r.Reason != "boundary 18 is not defined by the spec" || r.Reused || len(r.Tests) != 0) {
				t.Errorf("%s: %s: %s, reason %q, reused %v, tests %v", step, fakeRunName(r), r.Status, r.Reason, r.Reused, r.Tests)
			}
		}
		if score, detected, scored := rep.Score(); score != 100 || detected != 11 || scored != 11 {
			t.Errorf("%s: score %.1f (%d / %d), want 100 (11 / 11, excluding Ignored)", step, score, detected, scored)
		}
		if len(rep.Warnings) != 0 {
			t.Errorf("%s: warnings %q", step, rep.Warnings)
		}
	}

	// After the directive is removed, the earlier entries are reused in stage 1 (they were kept by
	// merging while the directive was there).
	c.edit("a.go", directive, "")
	rep, got := run()
	expectRuns(t, "directive removed", rep, 0, 0, 0)
	sameStatus(t, "directive removed", first, got)
	if rep.Count(Ignored) != 0 || rep.Reused != 17 {
		t.Errorf("directive removed: Ignored %d, reused %d; want 0 and 17", rep.Count(Ignored), rep.Reused)
	}

	// A malformed directive causes a warning and ignores nothing. Warnings are not kept in the
	// cache, so after it is fixed, they do not appear, even in stage 1.
	c.edit("a.go", "return age >= 18 }", "return age >= 18 } //gomutator:ignore ROR")
	rep, got = run()
	if rep.Count(Ignored) != 0 || !slices.ContainsFunc(rep.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "a.go:3: //gomutator:ignore has no reason")
	}) {
		t.Errorf("directive without a reason: Ignored %d, warnings %q", rep.Count(Ignored), rep.Warnings)
	}
	sameStatus(t, "directive without a reason", first, got)
	c.edit("a.go", "//gomutator:ignore ROR", "//gomutator:ignore ROR reason")
	if rep, _ := run(); len(rep.Warnings) != 0 || rep.Count(Ignored) != 5 {
		t.Errorf("fixed: warnings %q, Ignored %d; want none and 5", rep.Warnings, rep.Count(Ignored))
	}

	// When the directive is narrowed to one replacement, only that replacement is ignored, and the
	// other replacements at the same site are still evaluated (here the change is only in a
	// comment, so the earlier entries are reused).
	c.edit("a.go", "//gomutator:ignore ROR reason", "//gomutator:ignore ROR:> handling of exactly 18 is undecided")
	rep, got = run()
	expectRuns(t, "narrowed to one replacement", rep, 0, 0, 0)
	if len(got) != 17 || rep.Count(Ignored) != 1 || rep.Count(Survived) != 0 || rep.Reused != 16 || len(rep.Warnings) != 0 {
		t.Errorf("narrowed to one replacement: results %d, Ignored %d, Survived %d, reused %d, warnings %q; want 17, 1, 0, 16, none",
			len(got), rep.Count(Ignored), rep.Count(Survived), rep.Reused, rep.Warnings)
	}
	for _, r := range got {
		if r.Status == Ignored && fakeRunName(r) != "IsAdult 3:>=→>" {
			t.Errorf("narrowed to one replacement: %s was ignored", fakeRunName(r))
		}
	}
}

// TestRunIgnoreScopeChange checks that, when the code of an ignored function changes while its
// directive stays, and the directive is removed afterwards, the old entries kept by merging while
// it was ignored (their ScopeHash differs) are not used and the mutants are evaluated again.
func TestRunIgnoreScopeChange(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, ignoreModule, ignoreWorld())
	run := func() (*Report, map[string]MutantResult) {
		t.Helper()
		cfg := c.config()
		cfg.Mutators = nil
		return c.runConfig(cfg)
	}
	rep, first := run()
	if len(first) != 17 || rep.Count(Survived) != 1 {
		t.Fatalf("first run: results %d, Survived %d; want 17 and 1", len(first), rep.Count(Survived))
	}
	c.f.takeRuns()

	// Change the code of IsAdult while its ROR mutants stay ignored. The 5 ROR mutants are not
	// evaluated (the old entries are merged and stay), and only the 1 ZERO mutant is evaluated
	// again.
	c.edit("a.go", "return age >= 18 }", "return age >= 20 } //gomutator:ignore ROR boundary is not defined by the spec")
	rep, got := run()
	if runs := c.f.takeRuns(); len(runs) != 1 || !strings.HasPrefix(runs[0], "IsAdult ") {
		t.Errorf("changed while ignored: ran mutants %q; want the 1 ZERO of IsAdult", runs)
	}
	if rep.Count(Ignored) != 5 || rep.Reused != 11 {
		t.Errorf("changed while ignored: Ignored %d, reused %d; want 5 and 11", rep.Count(Ignored), rep.Reused)
	}

	// After the directive is removed, the 5 ROR mutants are evaluated without using the old
	// entries, whose ScopeHash differs.
	c.edit("a.go", " //gomutator:ignore ROR boundary is not defined by the spec", "")
	rep, got = run()
	var want []string
	for _, r := range got {
		if r.Mutator == "ROR" && strings.HasSuffix(r.Scope, "IsAdult") {
			want = append(want, fakeRunName(r))
			if r.Reused {
				t.Errorf("directive removed: an old entry was used for %s", fakeRunName(r))
			}
		}
	}
	slices.Sort(want)
	if runs := c.f.takeRuns(); len(want) != 5 || !slices.Equal(runs, want) {
		t.Errorf("directive removed: ran mutants %q; want %q (the 5 ROR of IsAdult)", runs, want)
	}
	if rep.Count(Ignored) != 0 || rep.Reused != 12 || rep.Count(Survived) != 1 {
		t.Errorf("directive removed: Ignored %d, reused %d, Survived %d; want 0, 12, 1", rep.Count(Ignored), rep.Reused, rep.Count(Survived))
	}
}

// TestRunIgnoreFirst checks that, also when there are no previous entries, ignored mutants are not
// run and only the rest are evaluated. A package with only ignored mutants is not even built.
func TestRunIgnoreFirst(t *testing.T) {
	parallelRun(t)
	module := map[string]string{}
	for k, v := range ignoreModule {
		module[k] = v
	}
	module["a.go"] = strings.Replace(module["a.go"], "func IsAdult", "//gomutator:ignore all test\nfunc IsAdult", 1)
	module["sub/b.go"] = "//gomutator:file-ignore all ignore everything\npackage sub\n\nfunc F(a int) bool { return a > 0 }\n"
	module["sub/b_test.go"] = "package sub\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n"
	world := ignoreWorld()
	world["example.com/ig/sub"] = []*fakeTest{{name: "TestF", covers: []string{"F"}}}
	c := newFakeEnv(t, module, world)
	rep, got := c.run()
	c.expectRan("first run", got, "Discount")
	if rep.Count(Ignored) != 10 || rep.Count(Killed) != 5 || rep.Total != 15 {
		t.Errorf("Ignored %d, Killed %d, total %d; want 10, 5, 15", rep.Count(Ignored), rep.Count(Killed), rep.Total)
	}
	if rep.Builds != 1 || rep.CoverBuilds != 1 {
		t.Errorf("builds %d (for coverage %d), want 1 and 1 (sub is not built)", rep.Builds, rep.CoverBuilds)
	}

	// A dry run also reports the ignored mutants as Ignored with the reason.
	cfg := c.config()
	cfg.DryRun = true
	rep, got = c.runConfig(cfg)
	if rep.Count(Ignored) != 10 || rep.Count(Pending) != 5 || rep.Total != 15 {
		t.Errorf("dry-run: Ignored %d, Pending %d, total %d; want 10, 5, 15", rep.Count(Ignored), rep.Count(Pending), rep.Total)
	}
	for _, r := range got {
		if r.Status == Ignored && r.Reason == "" {
			t.Errorf("dry-run: %s has no reason", fakeRunName(r))
		}
	}
}

// TestRunIgnoreSince checks that, with --since, ignored mutants that do not overlap the changes are
// not reported. git is real.
func TestRunIgnoreSince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t) // the IsAdult line is changed
	c.edit("sample.go", "func Clamp(", "//gomutator:ignore ROR uncommitted directive\nfunc Clamp(")
	c.edit("sample.go", "// edited\n", "//gomutator:ignore ROR >= boundary\n")
	for _, dry := range []bool{false, true} {
		cfg := c.config()
		cfg.DryRun, cfg.Since = dry, "HEAD"
		rep, got := c.runConfig(cfg)
		// In Clamp, only the directive line was added; the lines with mutants have not changed.
		if len(got) != 5 || rep.Count(Ignored) != 5 {
			t.Errorf("dry-run %v: results %d, Ignored %d; want 5 and 5", dry, len(got), rep.Count(Ignored))
		}
		for _, r := range got {
			if r.Scope != "func IsAdult" || r.Reason != ">= boundary" {
				t.Errorf("dry-run %v: %s was reported (reason %q)", dry, fakeRunName(r), r.Reason)
			}
		}
	}
}

// TestRunSinceDiffOnce checks that the changed ranges for --since are computed only once for both
// the ignored and the evaluated mutants (if they were computed twice, the selections would disagree
// when the working tree changes in between). It replaces diffChanged, so it is not parallel
// (parallel tests run after the non-parallel ones have finished).
func TestRunSinceDiffOnce(t *testing.T) {
	c := fakeSinceRepo(t)
	c.edit("sample.go", "// edited\n", "//gomutator:ignore ROR >= boundary\n")
	orig := diffChanged
	t.Cleanup(func() { diffChanged = orig })
	calls := 0
	diffChanged = func(ctx context.Context, dir, ref string) (*diff.Changes, error) {
		calls++
		return orig(ctx, dir, ref)
	}
	for _, dry := range []bool{false, true} {
		calls = 0
		cfg := c.config()
		cfg.DryRun, cfg.Since = dry, "HEAD"
		if rep, _ := c.runConfig(cfg); rep.Count(Ignored) != 5 {
			t.Errorf("dry-run %v: Ignored %d; want 5", dry, rep.Count(Ignored))
		}
		if calls != 1 {
			t.Errorf("dry-run %v: computed the changed ranges %d times; want 1", dry, calls)
		}
	}
}
