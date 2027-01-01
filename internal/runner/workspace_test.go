package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// moduleList returns the output of go list -m -json for modules in the directories dirs.
func moduleList(t *testing.T, dirs ...string) []byte {
	t.Helper()
	var out []byte
	for _, d := range dirs {
		b, err := json.MarshalIndent(map[string]any{"Path": "example.com/" + filepath.Base(d), "Main": true, "Dir": d}, "", "\t")
		if err != nil {
			t.Fatal(err)
		}
		out = append(append(out, b...), '\n')
	}
	return out
}

// TestWorkspaceHint checks when the message about the modules of a workspace comes, and what it says.
func TestWorkspaceHint(t *testing.T) {
	root := t.TempDir()
	in := func(names ...string) []string {
		var out []string
		for _, n := range names {
			out = append(out, filepath.Join(root, filepath.FromSlash(n)))
		}
		return out
	}
	work := filepath.Join(root, "go.work")
	const isRoot = "the directory is the root of a go.work workspace and is not in a module; give the modules, for example: gomutator run "
	var many []string
	for i := range maxHintModules + 2 {
		many = append(many, fmt.Sprintf("m%d", i))
	}
	for _, tt := range []struct {
		name         string
		work, mod    string
		dir          string // below root
		modules      []string
		patterns     []string
		want         string
		envErr, mErr error
	}{
		{name: "root", work: work, mod: os.DevNull, modules: in("a", "b/c"), patterns: []string{"./..."}, want: isRoot + "./a/... ./b/c/..."},
		{name: "GOMOD is empty", work: work, modules: in("a"), patterns: []string{"."}, want: isRoot + "./a/..."},
		{name: "one pattern is outside", work: work, mod: os.DevNull, modules: in("a"), patterns: []string{"./a/...", "./x"}, want: isRoot + "./a/..."},
		{name: "absolute pattern", work: work, mod: os.DevNull, modules: in("a"), patterns: []string{root + "/..."}, want: isRoot + "./a/..."},
		{name: "many modules", work: work, mod: os.DevNull, modules: in(many...), patterns: []string{"./..."},
			want: isRoot + "./m0/... ./m1/... ./m2/... ./m3/... ./m4/... ./m5/... ./m6/... ./m7/... ./m8/... ./m9/... (and 2 more)"},
		{name: "below the root", work: work, mod: os.DevNull, dir: "docs", modules: in("a", "docs/tool"), patterns: []string{"./..."},
			want: "the directory belongs to a go.work workspace (" + work + ") and is not in a module; give the modules, for example: gomutator run ../a/... ./tool/..."},
		// The patterns are fine, so the error has another reason.
		{name: "pattern in a module", work: work, mod: os.DevNull, modules: in("a"), patterns: []string{"./a/..."}},
		{name: "absolute pattern in a module", work: work, mod: os.DevNull, modules: in("a"), patterns: []string{in("a")[0]}},
		{name: "import path", work: work, mod: os.DevNull, modules: in("a"), patterns: []string{"example.com/x"}},
		{name: "no workspace", mod: os.DevNull, modules: in("a"), patterns: []string{"./..."}},
		{name: "GOWORK=off", work: "off", mod: os.DevNull, modules: in("a"), patterns: []string{"./..."}},
		{name: "in a module", work: work, mod: filepath.Join(root, "go.mod"), modules: in("a"), patterns: []string{"./..."}},
		{name: "no modules", work: work, mod: os.DevNull, patterns: []string{"./..."}},
		{name: "go env fails", work: work, modules: in("a"), patterns: []string{"./..."}, envErr: errors.New("no go")},
		{name: "go list -m fails", work: work, modules: in("a"), patterns: []string{"./..."}, mErr: errors.New("bad go.work")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(nil)
			f.env = func(context.Context, string, ...string) (map[string]string, error) {
				return map[string]string{"GOWORK": tt.work, "GOMOD": tt.mod}, tt.envErr
			}
			f.modules = func(context.Context, string) ([]byte, error) { return moduleList(t, tt.modules...), tt.mErr }
			if got := workspaceHint(context.Background(), f, filepath.Join(root, tt.dir), tt.patterns); got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestRunLoadError checks what Run reports if no packages can be loaded: what go list says about them, if there are
// none, and the message about a workspace. The original error stays in it.
func TestRunLoadError(t *testing.T) {
	listErr := errors.New("missing go.sum entry for module providing package example.com/x")
	broken := errors.New("the packages contain errors")
	for _, tt := range []struct {
		name       string
		load, list error
		work       bool
		want       string // the whole message, without that of the workspace
		withHint   bool
	}{
		{name: "no packages", load: fmt.Errorf("%w: ./...", instrument.ErrNoPackages), want: "no target packages found: ./..."},
		{name: "no packages, and go list fails", load: fmt.Errorf("%w: ./...", instrument.ErrNoPackages), list: listErr, want: "no target packages found: ./...\n" + listErr.Error()},
		// The packages were found, so this error says what is wrong with them.
		{name: "another error", load: broken, list: listErr, want: broken.Error()},
		{name: "workspace", load: broken, work: true, want: broken.Error(), withHint: true},
	} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, dry run %v", tt.name, dryRun), func(t *testing.T) {
				c := newFakeEnv(t, infModule, infWorld())
				c.f.loader = func(string, []string) ([]*instrument.Package, error) { return nil, tt.load }
				c.f.list = func(context.Context, string, []string) ([]byte, error) { return nil, tt.list }
				if tt.work {
					c.f.env = func(context.Context, string, ...string) (map[string]string, error) {
						return map[string]string{"GOWORK": filepath.Join(c.dir, "go.work")}, nil
					}
					c.f.modules = func(context.Context, string) ([]byte, error) { return moduleList(t, filepath.Join(c.dir, "a")), nil }
				}
				cfg := c.config()
				cfg.DryRun = dryRun
				_, err := Run(context.Background(), cfg)
				if !errors.Is(err, tt.load) {
					t.Fatalf("error %v, want %v in it", err, tt.load)
				}
				hint, rest, found := strings.Cut(err.Error(), "\n")
				if !tt.withHint {
					hint, rest = "", err.Error()
				}
				if rest != tt.want || tt.withHint && (!found || !strings.HasSuffix(hint, "for example: gomutator run ./a/...")) {
					t.Errorf("error %q, want %q (workspace: %v)", err, tt.want, tt.withHint)
				}
			})
		}
	}
}

// TestRunLoadErrorReal checks these messages with the real go command.
func TestRunLoadErrorReal(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list; skipped with -short")
	}
	parallelRun(t)
	const test = "package p\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) || Pos(0) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n"
	const pos = "package p\n\nfunc Pos(x int) bool { return x > 0 }\n"
	workspace := map[string]string{
		"go.work":       "go 1.22\n\nuse (\n\t./a\n\t./sub/b\n)\n",
		"a/go.mod":      "module example.com/a\n\ngo 1.22\n",
		"a/p.go":        pos,
		"a/p_test.go":   test,
		"sub/b/go.mod":  "module example.com/b\n\ngo 1.22\n",
		"sub/b/p.go":    pos,
		"docs/notes.md": "",
	}
	for _, tt := range []struct {
		name     string
		files    map[string]string
		dir      string
		patterns []string
		want     []string // parts of the error; nil if there is none
	}{
		{"root of a workspace", workspace, ".", nil, []string{"the directory is the root of a go.work workspace and is not in a module; give the modules, for example: gomutator run ./a/... ./sub/b/...\n"}},
		{"another directory of a workspace", workspace, "docs", []string{"./..."}, []string{"the directory belongs to a go.work workspace (", "for example: gomutator run ../a/... ../sub/b/...\n"}},
		{"module given", workspace, ".", []string{"./a/..."}, nil},
		{"directory of a module", workspace, "a", nil, nil},
		// Without the tests, there is nothing wrong with the package, except that it has no code.
		{"error in the tests only", map[string]string{
			"go.mod":    "module example.com/p\n\ngo 1.22\n\nrequire example.com/missing v1.0.0\n",
			"p_test.go": "package p\n\nimport (\n\t\"testing\"\n\n\t\"example.com/missing\"\n)\n\nfunc TestX(t *testing.T) { missing.X() }\n",
		}, ".", nil, []string{"no target packages found: ./...\n", "example.com/missing"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeModule(t, root, tt.files)
			_, err := Run(context.Background(), Config{Parallel: testParallel, Mutators: rorOnly, Dir: filepath.Join(root, tt.dir), Patterns: tt.patterns})
			if tt.want == nil {
				if err != nil {
					t.Error(err)
				}
				return
			}
			for _, w := range tt.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("error %v, want %q in it", err, w)
				}
			}
			if err != nil && strings.Contains(err.Error(), "gomutator run") != strings.Contains(tt.want[0], "go.work") {
				t.Errorf("error %v: unexpected message about a workspace", err)
			}
		})
	}
}
