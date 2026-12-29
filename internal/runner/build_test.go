package runner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBisect(t *testing.T) {
	items := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	tests := []struct {
		name string
		bad  []int
	}{
		{"no cause", nil},
		{"one", []int{6}},
		{"first and last", []int{0, 9}},
		{"several", []int{2, 3, 7}},
		{"all", items},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			ok := func(set []int) (bool, error) {
				calls++
				for _, x := range set {
					if slices.Contains(tt.bad, x) {
						return false, nil
					}
				}
				return true, nil
			}
			got, err := bisect(items, ok)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.bad) {
				t.Errorf("bisect = %v, want %v", got, tt.bad)
			}
			if calls > 2*len(items)+1 {
				t.Errorf("got %d builds, too many", calls)
			}
		})
	}
}

func TestBisectInteraction(t *testing.T) {
	// It fails only when both 3 and 4 are present. Each half passes on its own, so bisect returns
	// the whole range.
	ok := func(set []int) (bool, error) {
		return !(slices.Contains(set, 3) && slices.Contains(set, 4)), nil
	}
	got, err := bisect([]int{0, 1, 2, 3, 4, 5, 6, 7}, ok)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, 3) || !slices.Contains(got, 4) {
		t.Errorf("bisect = %v, want it to contain 3 and 4", got)
	}
}

func TestBisectError(t *testing.T) {
	want := errors.New("go not found")
	_, err := bisect([]int{1, 2}, func([]int) (bool, error) { return false, want })
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want %v", err, want)
	}
}

func TestErrorLineRE(t *testing.T) {
	for line, want := range map[string]string{
		`..\..\gomutator-1\src\1\p0\f0_a.go:5:34: cannot use x`:     `..\..\gomutator-1\src\1\p0\f0_a.go`,
		`C:\Users\x\AppData\Local\Temp\f0_a.go:13:22: cannot use y`: `C:\Users\x\AppData\Local\Temp\f0_a.go`,
		`/tmp/gomutator-1/f0_a.go:1:2: z`:                           `/tmp/gomutator-1/f0_a.go`,
	} {
		m := errorLineRE.FindStringSubmatch(line)
		if m == nil || m[1] != want {
			t.Errorf("%q: %q, want %q", line, m, want)
		}
	}
	if errorLineRE.MatchString("# example.com/nb [example.com/nb.test]") {
		t.Error("matched the header line")
	}
}

// namedBoolModule is a module with places that use the result of a comparison as a named bool type.
// Line 11 has a comparison that does not build if it is wrapped only in _gomutator_cmp (a == b)
// next to one that can be wrapped (a < b).
var namedBoolModule = map[string]string{
	"go.mod": "module example.com/nb\n\ngo 1.22\n",
	"a.go": `package nb

type MyBool bool

func F(a, b int) MyBool { return a < b }

func G(a, b int) bool { return a < b }

func H(m MyBool) bool { return bool(m) }

func K(a, b int) bool { return H(a == b) || a < b }
`,
	"a_test.go": `package nb

import "testing"

func TestAll(t *testing.T) {
	if !G(1, 2) || G(2, 1) || G(2, 2) {
		t.Error("G")
	}
	if !F(1, 2) {
		t.Error("F")
	}
	if !K(1, 2) || K(2, 1) || !K(2, 2) {
		t.Error("K")
	}
}
`,
}

// runNamedBool runs namedBoolModule with cfg and returns a map from "line:original→replacement" to
// the result.
func runNamedBool(t *testing.T, cfg Config) (*Report, map[string]MutantResult) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	dir := t.TempDir()
	writeModule(t, dir, namedBoolModule)
	cfg.Dir, cfg.Parallel = dir, testParallel
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[key(r)] = r
	}
	return rep, got
}

// TestRunNamedBoolDefault checks that comparisons whose result is used as a named bool type (a < b
// in F and a == b in K) are also wrapped in (_gomutator_cmp(...) == (0 == 0)) and evaluated with 5
// mutants each, with no CompileError and a single build (before that, the 10 mutants of these 2
// sites were CompileError).
func TestRunNamedBoolDefault(t *testing.T) {
	parallelRun(t)
	rep, got := runNamedBool(t, Config{Mutators: rorOnly})
	if len(rep.Results) != 20 || rep.Count(CompileError) != 0 {
		t.Errorf("got %d mutants and %d CompileError, want 20 and 0", len(rep.Results), rep.Count(CompileError))
	}
	if rep.Builds != 1 {
		t.Errorf("got %d builds, want 1", rep.Builds)
	}
	// Tests are selected by infection, so a Survived mutant whose value changes in no test does not
	// run slow tests (20 runs with the earlier method).
	expectUninfected(t, rep, 20)
	// F is tested only with F(1, 2), and K with (1, 2), (2, 1) and (2, 2). The Survived mutants
	// derived by hand are the following 4; the others are Killed.
	survived := map[string]bool{
		"5:<→<=": true, "5:<→!=": true, // same result for F(1, 2)
		"11:==→<=": true, // H(a == b) in K: still true for (2, 2)
		"11:<→<=":  true, // a < b in K: H(a == b) makes it true for (2, 2)
	}
	for k, r := range got {
		want := Killed
		if survived[k] {
			want = Survived
		}
		if r.Status != want {
			t.Errorf("%s: %s, want %s", k, r.Status, want)
		}
	}
	if k, s := rep.Count(Killed), rep.Count(Survived); k != 16 || s != 4 {
		t.Errorf("Killed %d, Survived %d, want 16 and 4 (score 80.0%%)", k, s)
	}
}

// checkCompileErrors checks that, when build failures were handled, only the comparisons a < b in F
// and a == b in K became CompileError (when the fake toolchain makes these 2 sites break the
// build). The caller checks the number of builds.
func checkCompileErrors(t *testing.T, rep *Report, got map[string]MutantResult, reason string) {
	t.Helper()
	if len(rep.Results) != 20 {
		t.Errorf("got %d mutants, want 20 (4 sites)", len(rep.Results))
	}
	if n := rep.Count(CompileError); n != 10 {
		t.Errorf("got %d CompileError, want 10 (2 sites × 5)", n)
	}
	for _, r := range rep.Results {
		bad := r.Pos.Line == 5 || (r.Pos.Line == 11 && r.Original == "==")
		if bad != (r.Status == CompileError) {
			t.Errorf("%s: %s, want CompileError only for F and for a == b in K", key(r), r.Status)
		}
		if bad && !strings.Contains(r.Reason, reason) {
			t.Errorf("%s: reason = %q, want it to contain %q", key(r), r.Reason, reason)
		}
	}
	// The comparison on the same line that can be wrapped was evaluated.
	if r := got["11:<→>"]; r.Status != Killed {
		t.Errorf("11:<→>: %s, want Killed", r.Status)
	}
	if r := got["7:<→<="]; r.Status != Killed {
		t.Errorf("7:<→<=: %s, want Killed", r.Status)
	}
}

// TestRunSymlinkedDir checks that the mutants are built in when Dir contains a symbolic link (a
// junction on Windows) and is not the current directory. The temporary directory of macOS is always
// such a directory.
func TestRunSymlinkedDir(t *testing.T) {
	parallelRun(t)
	if testing.Short() {
		t.Skip("runs go test -c; skipped with -short")
	}
	base := t.TempDir()
	target, link := filepath.Join(base, "real"), filepath.Join(base, "link")
	writeModule(t, target, namedBoolModule)
	linkDir(t, link, target)
	rep, err := Run(context.Background(), Config{Dir: link, Parallel: testParallel, Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if k, s := rep.Count(Killed), rep.Count(Survived); k != 16 || s != 4 {
		t.Errorf("Killed %d, Survived %d, want 16 and 4 as without the link", k, s)
	}
}
