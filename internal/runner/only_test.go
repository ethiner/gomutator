package runner

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
)

// keyOf returns the key of the mutant in results that is called name (fakeRunName without the line,
// as in "IsAdult >=→>").
func keyOf(t *testing.T, results map[string]MutantResult, name string) string {
	t.Helper()
	for k, r := range results {
		if mutantName(r.Mutant) == name {
			return k
		}
	}
	t.Fatalf("no mutant %s", name)
	return ""
}

// only runs c with cfg.Only set to keys.
func (c *fakeEnv) only(cfg Config, keys ...string) (*Report, map[string]MutantResult) {
	c.t.Helper()
	cfg.Only = keys
	return c.runConfig(cfg)
}

// TestRunOnly follows the use of Only: a full run finds a survivor, a test is changed to kill it, and
// a run with only its key runs nothing but that mutant and keeps the entries of all others.
func TestRunOnly(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	_, all := c.run()
	key, other := keyOf(t, all, "IsAdult >=→>"), keyOf(t, all, "Adult <→<=")
	if all[key].Status != Survived || all[other].Status != Survived {
		t.Fatalf("got %s and %s, want two survivors", all[key].Status, all[other].Status)
	}
	old := c.saved()

	// Nothing has changed: the result is reused.
	rep, got := c.only(c.config(), key)
	expectRuns(t, "unchanged", rep, 0, 0, 0)
	if len(got) != 1 || !got[key].Reused || got[key].Status != Survived || rep.Total != 30 || !reflect.DeepEqual(rep.Only, []string{key}) {
		t.Errorf("unchanged: results = %+v, Total %d, Only %q", rep.Results, rep.Total, rep.Only)
	}
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Error("unchanged: the saved results changed")
	}

	// NoReuse runs the selected mutant again, but keeps the entries of the others too.
	c.f.takeRuns()
	cfg := c.config()
	cfg.NoReuse = true
	rep, _ = c.only(cfg, key)
	if runs := c.f.takeRuns(); len(runs) != 1 || rep.Reused != 0 {
		t.Errorf("NoReuse: ran %q, reused %d; want only the selected mutant to be run", runs, rep.Reused)
	}
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Error("NoReuse: the saved results changed")
	}

	c.edit("a_test.go", "IsAdult(10) {", "IsAdult(10) || !IsAdult(18) {")
	c.f.test(cmPkg, "TestIsAdult").survive = nil
	rep, got = c.only(c.config(), key)
	if runs := c.f.takeRuns(); len(got) != 1 || got[key].Status != Killed || len(runs) != 1 {
		t.Errorf("after changing the test: results = %+v, ran %q; want only %s, Killed", rep.Results, runs, key)
	}
	if score, detected, scored := rep.Score(); score != 100 || detected != 1 || scored != 1 {
		t.Errorf("after changing the test: score = %v (%d of %d), want only the selected mutant to count", score, detected, scored)
	}
	now := c.saved()
	if e := now[cmPkg].Mutants[key]; e.Status != Killed.String() {
		t.Errorf("after changing the test: saved as %s, want Killed", e.Status)
	}
	now[cmPkg].Mutants[key] = old[cmPkg].Mutants[key]
	if !reflect.DeepEqual(now, old) {
		t.Error("after changing the test: entries of other mutants changed")
	}

	// A full run reuses it, and runs the other 4 mutants that the changed test covers.
	_, got = c.run()
	if runs := c.f.takeRuns(); len(got) != 30 || !got[key].Reused || got[key].Status != Killed || len(runs) != 4 {
		t.Errorf("full run: %d results, %s reused %v, ran %q; want 30, Killed, true and the 4 others in IsAdult", len(got), got[key].Status, got[key].Reused, runs)
	}

	// Several keys, in different packages. A repeated key counts once.
	if _, got = c.only(c.config(), key, other, key); len(got) != 2 || got[other].Status != Survived {
		t.Errorf("two keys: results = %+v", got)
	}
	// With DryRun, they are only listed.
	cfg = c.config()
	cfg.DryRun = true
	if rep, got = c.only(cfg, other); len(got) != 1 || got[other].Status != Pending || rep.Total != 30 || len(rep.Only) != 1 {
		t.Errorf("dry run: results = %+v, Total %d", rep.Results, rep.Total)
	}
}

// TestRunOnlyAllMutators checks that a run with Only keeps the entries of the other mutants also when
// all mutators are used. (With only some of them, as in the other tests, the results are merged into
// the previous entries for that reason alone.)
func TestRunOnlyAllMutators(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	cfg.Mutators = nil
	_, all := c.runConfig(cfg)
	old := c.saved()
	if n := len(old[cmPkg].Mutants) + len(old[cmSub].Mutants); n != len(all) || n <= 30 {
		t.Fatalf("saved %d entries for %d mutants, want all of them and more than the 30 of ROR", n, len(all))
	}
	c.only(cfg, keyOf(t, all, "IsAdult >=→>"))
	if now := c.saved(); !reflect.DeepEqual(now, old) {
		t.Errorf("the saved results changed: %d entries for %s, want %d", len(now[cmPkg].Mutants), cmPkg, len(old[cmPkg].Mutants))
	}
}

// TestRunOnlyFirst checks that a full run after a first run with Only evaluates everything else.
func TestRunOnlyFirst(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	cfg := c.config()
	cfg.CacheDir = ""
	_, all := c.runConfig(cfg)
	key := keyOf(t, all, "IsAdult >=→>")
	c.only(c.config(), key)
	if s := c.saved(); len(s) != 1 || len(s[cmPkg].Mutants) != 1 {
		t.Fatalf("saved %+v, want one entry", s)
	}
	rep, got := c.run()
	sameStatus(t, "full run", all, got)
	if rep.Reused != 1 || !got[key].Reused {
		t.Errorf("full run: reused = %d, want only the mutant evaluated before", rep.Reused)
	}
}

// TestRunOnlyUnknown checks that a key that no mutant has is an error, with and without DryRun, and
// that nothing is built or saved then.
func TestRunOnlyUnknown(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	dry := c.config()
	dry.DryRun = true
	_, all := c.runConfig(dry)
	key, sub := keyOf(t, all, "IsAdult >=→>"), keyOf(t, all, "Adult <→<=")
	excluded, zero := c.config(), c.config()
	excluded.ExcludeFiles = []string{"a.go"}
	zero.Mutators = []string{"ZERO"}
	for _, tt := range []struct {
		name    string
		cfg     Config
		keys    []string
		missing string // the end of the first part of the message
	}{
		{"one of two", c.config(), []string{key, "nope", "nope"}, `has the key "nope" (`},
		{"both", c.config(), []string{"x", "y"}, `has the key "x", "y" (`},
		{"dry run", dry, []string{"nope"}, `has the key "nope" (`},
		{"part of a key", c.config(), []string{key[:8]}, `has the key "` + key[:8] + `" (`},
		{"other package", c.config("./sub"), []string{sub, key}, `has the key "` + key + `" (`},
		{"excluded file", excluded, []string{key}, `has the key "` + key + `" (`},
		{"other mutator", zero, []string{key}, `has the key "` + key + `" (`},
	} {
		tt.cfg.Only = tt.keys
		rep, err := Run(context.Background(), tt.cfg)
		if err == nil || !strings.HasPrefix(err.Error(), "--only: no mutant in the target packages ") || !strings.Contains(err.Error(), tt.missing) {
			t.Errorf("%s: %v, err = %v; want an error with %q", tt.name, rep, err, tt.missing)
		}
	}
	if len(c.f.coverBuilds)+len(c.f.switchBuilds) != 0 {
		t.Errorf("built %q and %q", c.f.coverBuilds, c.f.switchBuilds)
	}
	if _, err := os.Stat(c.cacheDir); !os.IsNotExist(err) {
		t.Errorf("the cache directory was created: %v", err)
	}
}

// TestRunOnlySince checks that, with Since too, only the mutants selected by both are evaluated, that
// a warning names those left out, and that it is an error if none is left. git is real.
func TestRunOnlySince(t *testing.T) {
	parallelRun(t)
	c := fakeSinceRepo(t) // the IsAdult line is changed
	_, all := c.run()
	changed, unchanged := keyOf(t, all, "IsAdult >=→>"), keyOf(t, all, "Discount >=→>")
	for _, dry := range []bool{false, true} {
		cfg := c.config()
		cfg.Since, cfg.DryRun = "HEAD", dry
		rep, got := c.only(cfg, unchanged, changed)
		if len(got) != 1 || got[changed].Key == "" || rep.Total != 20 {
			t.Errorf("dry run %v: results = %+v, Total %d; want only the changed mutant", dry, rep.Results, rep.Total)
		}
		if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], unchanged) || !strings.Contains(rep.Warnings[0], "--since HEAD") {
			t.Errorf("dry run %v: warnings = %q, want one that names %s", dry, rep.Warnings, unchanged)
		}
		if rep, _ := c.only(cfg, changed); len(rep.Warnings) != 0 {
			t.Errorf("dry run %v: warnings = %q, want none", dry, rep.Warnings)
		}
		cfg.Only = []string{unchanged}
		if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "none of the selected mutants overlap the changes of --since HEAD") {
			t.Errorf("dry run %v: err = %v, want an error because nothing is left", dry, err)
		}
	}
}

// TestRunOnlyIgnored checks that a mutant ignored by a directive can be selected and is reported as
// Ignored, and that ignored mutants that are not selected are not reported.
func TestRunOnlyIgnored(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, cacheModule, cacheWorld())
	c.edit("a.go", "func IsAdult(age int) bool { return age >= 18 }", "func IsAdult(age int) bool { return age >= 18 } //gomutator:ignore ROR boundary")
	_, all := c.run()
	c.f.takeRuns()
	ignored, killed := keyOf(t, all, "IsAdult >=→>"), keyOf(t, all, "Discount >=→>")
	rep, got := c.only(c.config(), ignored)
	if len(got) != 1 || got[ignored].Status != Ignored || got[ignored].Reason != "boundary" {
		t.Errorf("ignored: results = %+v", rep.Results)
	}
	expectRuns(t, "ignored", rep, 0, 0, 0)
	if rep, got = c.only(c.config(), killed); len(got) != 1 || got[killed].Status != Killed {
		t.Errorf("not ignored: results = %+v", rep.Results)
	}
}
