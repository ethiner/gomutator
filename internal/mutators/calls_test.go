package mutators

import (
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

// fakeFunc creates the function name of package pkgPath. If recv is not empty, the function is a
// method of the type with that name (of a pointer to it if ptr is true).
func fakeFunc(pkgPath, recv string, ptr bool, name string) *types.Func {
	pkg := types.NewPackage(pkgPath, pkgPath[strings.LastIndex(pkgPath, "/")+1:])
	var r *types.Var
	if recv != "" {
		var t types.Type = types.NewNamed(types.NewTypeName(token.NoPos, pkg, recv, nil), types.NewStruct(nil, nil), nil)
		if ptr {
			t = types.NewPointer(t)
		}
		r = types.NewVar(token.NoPos, pkg, "r", t)
	}
	return types.NewFunc(token.NoPos, pkg, name, types.NewSignatureType(r, nil, nil, nil, nil, false))
}

func TestSkipCallsDefault(t *testing.T) {
	m, err := NewCallMatcher(DefaultSkipCalls)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f    *types.Func
		want bool
	}{
		// Printing to standard output is the output itself that a CLI produces or an Example
		// checks, so it is not skipped by default.
		{fakeFunc("fmt", "", false, "Println"), false},
		{fakeFunc("fmt", "", false, "Printf"), false},
		{fakeFunc("fmt", "", false, "Print"), false},
		{fakeFunc("fmt", "", false, "Fprintln"), false}, // real output (such as an HTTP response)
		{fakeFunc("fmt", "", false, "Sprintf"), false},
		{fakeFunc("log", "", false, "Printf"), true},
		{fakeFunc("log", "Logger", true, "Println"), true},
		{fakeFunc("log", "", false, "Fatal"), false}, // exits; deleting it changes the control flow
		{fakeFunc("log", "", false, "Panicf"), false},
		{fakeFunc("log", "Logger", true, "Fatalf"), false},
		{fakeFunc("log", "", false, "SetOutput"), false},
		{fakeFunc("log/slog", "", false, "Info"), true},
		{fakeFunc("log/slog", "", false, "DebugContext"), true},
		{fakeFunc("log/slog", "", false, "Warn"), true},
		{fakeFunc("log/slog", "", false, "ErrorContext"), true},
		{fakeFunc("log/slog", "", false, "LogAttrs"), true},
		{fakeFunc("log/slog", "", false, "SetDefault"), false}, // configuration, not output
		{fakeFunc("log/slog", "Logger", true, "InfoContext"), true},
		{fakeFunc("log/slog", "Logger", true, "Log"), true},
		{fakeFunc("log/slog", "Logger", true, "LogAttrs"), true},
		{fakeFunc("log/slog", "Logger", true, "Debug"), true},
		{fakeFunc("log/slog", "Logger", true, "WarnContext"), true},
		{fakeFunc("log/slog", "Logger", true, "Error"), true},
		// The other methods of Logger do not write logs, so they are not included (Logger.* would
		// silently skip even methods added in future versions of Go).
		{fakeFunc("log/slog", "Logger", true, "With"), false},
		{fakeFunc("log/slog", "Logger", true, "WithGroup"), false},
		{fakeFunc("log/slog", "Logger", true, "Enabled"), false},
		{fakeFunc("log/slog", "Logger", true, "Handler"), false},
		{fakeFunc("example.com/log", "", false, "Printf"), false},
		{fakeFunc("example.com/p", "T", false, "Printf"), false},
	} {
		if got := m.Match(c.f); got != c.want {
			t.Errorf("%s: Match = %v, want %v", c.f.FullName(), got, c.want)
		}
	}
	// Functions without a package (such as the Error method of error) and nil do not match.
	if m.Match(types.NewFunc(token.NoPos, nil, "Println", types.NewSignatureType(nil, nil, nil, nil, nil, false))) || m.Match(nil) {
		t.Error("matched a function without a package or nil")
	}
}

// TestSkipCallsPatterns checks how patterns are read (a whole package path or "package path.name",
// default and none).
func TestSkipCallsPatterns(t *testing.T) {
	for _, c := range []struct {
		in      []string
		want    []string // nil means DefaultSkipCalls
		wantErr string
	}{
		{in: []string{"default"}},
		{in: []string{"none"}, want: []string{}},
		{in: []string{"default", "example.com/obs.Inc"}, want: append(slices.Clone(DefaultSkipCalls), "example.com/obs.Inc")},
		{in: []string{"example.com/obs.*", "example.com/obs.*"}, want: []string{"example.com/obs.*"}},
		{in: []string{"none", "fmt.Print*"}, wantErr: "none cannot be combined with other values"},
		{in: []string{""}, wantErr: "empty pattern"},
		{in: []string{"fmt.Print["}, wantErr: "invalid pattern: fmt.Print["},
		{in: []string{".Printf"}, wantErr: "invalid pattern: .Printf"},
		{in: []string{"*.Printf"}, wantErr: "the package path cannot contain wildcards such as *: *.Printf"},
	} {
		got, err := ExpandSkipCalls(c.in)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%q: error = %v, want one containing %q", c.in, err, c.wantErr)
			}
			continue
		}
		want := c.want
		if want == nil {
			want = DefaultSkipCalls
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %q, %v; want %q", c.in, got, err, want)
		}
	}

	// A whole package path (the last element may contain a .) and "package path.name".
	m, err := NewCallMatcher([]string{"gopkg.in/yaml.v3", "example.com/obs.Logger.*", "example.com/m.Inc"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f    *types.Func
		want bool
	}{
		{fakeFunc("gopkg.in/yaml.v3", "", false, "Marshal"), true},
		{fakeFunc("gopkg.in/yaml.v3", "Encoder", true, "Encode"), true},
		{fakeFunc("gopkg.in/yaml", "", false, "Marshal"), false},
		{fakeFunc("example.com/obs", "Logger", false, "Info"), true},
		{fakeFunc("example.com/obs", "", false, "Info"), false},
		{fakeFunc("example.com/m", "", false, "Inc"), true},
		{fakeFunc("example.com/m", "", false, "Incr"), false},
		{fakeFunc("example.com/m/sub", "", false, "Inc"), false},
	} {
		if got := m.Match(c.f); got != c.want {
			t.Errorf("%s: Match = %v, want %v", c.f.FullName(), got, c.want)
		}
	}
}

// TestSkipCallsStarDot checks that * in the name part does not match across a . (a method matches
// only when written as Type.Method) (example.com/metrics.Inc* also matched the method
// IncomeReport.Save).
func TestSkipCallsStarDot(t *testing.T) {
	m, err := NewCallMatcher([]string{"example.com/metrics.Inc*", "example.com/obs.*.Info", "log/slog.Log*"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f    *types.Func
		want bool
	}{
		{fakeFunc("example.com/metrics", "", false, "Inc"), true},
		{fakeFunc("example.com/metrics", "", false, "IncBy"), true},
		{fakeFunc("example.com/metrics", "IncomeReport", true, "Save"), false},
		{fakeFunc("example.com/obs", "Logger", true, "Info"), true},
		{fakeFunc("example.com/obs", "", false, "Info"), false},
		{fakeFunc("log/slog", "", false, "LogAttrs"), true},
		{fakeFunc("log/slog", "Logger", true, "Info"), false},
	} {
		if got := m.Match(c.f); got != c.want {
			t.Errorf("%s: Match = %v, want %v", c.f.FullName(), got, c.want)
		}
	}
}

// TestSkipCallsUnused checks that Unused returns the patterns that matched no call. It does not
// return patterns of the default list (so that projects that write no logs do not get a notice on
// every run). For a pattern written with the package name (slog.Info), it suggests the form with
// the package path, taken from the package paths of all calls passed to Match, whether or not they
// matched.
func TestSkipCallsUnused(t *testing.T) {
	m, err := NewCallMatcher(append(slices.Clone(DefaultSkipCalls), "slog.Info", "example.com/metrics.Inc", "example.com/metrics.Incr", "example.com/none"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*types.Func{
		fakeFunc("log/slog", "", false, "Info"),
		fakeFunc("example.com/metrics", "", false, "Inc"),
		fakeFunc("example.com/metrics", "", false, "Inc"),
	} {
		m.Match(f)
	}
	got := m.Unused()
	want := []string{
		"--skip-calls pattern slog.Info matched no call statement (write packages by path; did you mean log/slog.Info?)",
		"--skip-calls pattern example.com/metrics.Incr matched no call statement (it may be misspelled or no longer needed; write packages by path and methods as Type.Method)",
		"--skip-calls pattern example.com/none matched no call statement (it may be misspelled or no longer needed; write packages by path and methods as Type.Method)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Unused =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var nilMatcher *CallMatcher
	if nilMatcher.Unused() != nil {
		t.Error("a nil CallMatcher returned notices")
	}
}
