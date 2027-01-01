package runner

import (
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// srcLoad loads and type-checks packages without starting the go command, in place of
// instrument.Load (it is the load of the fake toolchain). Packages in the module are type-checked
// from source, and the standard library with the source importer. The types of the standard library
// are built only once per test binary and reused.
//
// It supports only what the fake tests use: the patterns ".", "./dir", "./..." and "./dir/...", and
// imports of the standard library and of packages in the same module. cgo, imports of external
// modules and other patterns are errors. TestSrcLoadMatchesLoad checks that the results are the
// same as the real ones.
func srcLoad(dir string, patterns []string) ([]*instrument.Package, error) {
	root, modPath, goVersion, err := findModule(dir)
	if err != nil {
		return nil, err
	}
	l := &srcLoader{root: root, modPath: modPath, goVersion: goVersion, roots: map[string]bool{}, done: map[string]*srcPkg{}}
	var dirs []string
	for _, pat := range patterns {
		ds, err := l.match(dir, pat)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, ds...)
	}
	var paths []string
	for _, d := range dirs {
		p, err := l.pkgPath(d)
		if err != nil {
			return nil, err
		}
		if !l.roots[p] {
			l.roots[p] = true
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		if _, err := l.load(p); err != nil {
			return nil, err
		}
	}
	var out []*instrument.Package
	var msgs []string
	for _, p := range l.order(paths) {
		sp := l.done[p]
		msgs = append(msgs, sp.errs...)
		if len(sp.files) == 0 {
			continue
		}
		out = append(out, &instrument.Package{
			PkgPath: p, Name: sp.types.Name(), Dir: sp.dir, GoVersion: goVersion, Module: modPath, GoMod: filepath.Join(root, "go.mod"),
			Fset: srcFset, Files: sp.files, Types: sp.types, Info: sp.info,
		})
	}
	if len(msgs) > 0 {
		return nil, errors.New("the packages contain errors:\n" + strings.Join(msgs, "\n"))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s", instrument.ErrNoPackages, strings.Join(patterns, " "))
	}
	return out, nil
}

// srcFset is the FileSet that holds all files of the fake load. The types of the standard library
// are reused, so all positions go into one FileSet (a FileSet may be used concurrently).
var srcFset = token.NewFileSet()

// stdImporter is an importer that type-checks the standard library from source. It remembers the
// results, so it does not type-check a package a second time. It cannot be used concurrently, so
// stdMu guards it.
var (
	stdMu       sync.Mutex
	stdImporter = importer.ForCompiler(srcFset, "source", nil).(types.ImporterFrom)
)

func importStd(path string) (*types.Package, error) {
	stdMu.Lock()
	defer stdMu.Unlock()
	return stdImporter.ImportFrom(path, filepath.Join(build.Default.GOROOT, "src"), 0)
}

type srcLoader struct {
	root, modPath, goVersion string
	roots                    map[string]bool // packages requested for loading (type-checked with function bodies, and given an Info)
	done                     map[string]*srcPkg
}

type srcPkg struct {
	dir     string
	imports []string // imports in the same module (in name order)
	files   []*ast.File
	types   *types.Package
	info    *types.Info
	errs    []string
}

var (
	moduleRE = regexp.MustCompile(`(?m)^module\s+(\S+)\s*$`)
	goRE     = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
)

// findModule searches for go.mod from dir upward, and returns the root, the path and the go value
// of the module.
func findModule(dir string) (root, modPath, goVersion string, err error) {
	for d := dir; ; d = filepath.Dir(d) {
		b, err := os.ReadFile(filepath.Join(d, "go.mod"))
		if err == nil {
			m := moduleRE.FindSubmatch(b)
			if m == nil {
				return "", "", "", fmt.Errorf("go.mod in %s has no module line", d)
			}
			if g := goRE.FindSubmatch(b); g != nil {
				goVersion = string(g[1])
			}
			return d, string(m[1]), goVersion, nil
		}
		if filepath.Dir(d) == d {
			return "", "", "", fmt.Errorf("no go.mod in %s or above", dir)
		}
	}
}

// match returns the directories that match the pattern pat.
func (l *srcLoader) match(dir, pat string) ([]string, error) {
	rest, all := strings.CutSuffix(pat, "/...")
	if pat == "..." {
		rest, all = ".", true
	}
	if rest != "." && !strings.HasPrefix(rest, "./") {
		return nil, fmt.Errorf("pattern not supported by the fake load: %s", pat)
	}
	base := filepath.Join(dir, filepath.FromSlash(rest))
	if !all {
		return []string{base}, nil
	}
	var dirs []string
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if path != base {
			name := d.Name()
			if name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir // nested module
			}
		}
		if ok, err := hasGoFiles(path); err != nil {
			return err
		} else if ok {
			dirs = append(dirs, path)
		}
		return nil
	})
	return dirs, err
}

func hasGoFiles(dir string) (bool, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
			return true, nil
		}
	}
	return false, nil
}

func (l *srcLoader) pkgPath(dir string) (string, error) {
	rel, err := filepath.Rel(l.root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside module %s", dir, l.root)
	}
	if rel == "." {
		return l.modPath, nil
	}
	return l.modPath + "/" + filepath.ToSlash(rel), nil
}

// load loads and type-checks the package path in the module. If the package was not requested, it
// is type-checked as an import, without function bodies (go/packages does not look at the bodies of
// dependencies that were not requested either).
func (l *srcLoader) load(path string) (*srcPkg, error) {
	if sp, ok := l.done[path]; ok {
		if sp == nil {
			return nil, fmt.Errorf("import cycle: %s", path)
		}
		return sp, nil
	}
	l.done[path] = nil
	dir := filepath.Join(l.root, filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(path, l.modPath), "/")))
	bp, err := build.Default.ImportDir(dir, 0)
	var noGo *build.NoGoError
	if err != nil && !errors.As(err, &noGo) {
		return nil, err
	}
	if len(bp.CgoFiles) > 0 {
		return nil, fmt.Errorf("the fake load does not support cgo: %s", path)
	}
	sp := &srcPkg{dir: dir}
	for _, imp := range bp.Imports {
		if l.inModule(imp) {
			sp.imports = append(sp.imports, imp)
		}
	}
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(srcFset, filepath.Join(dir, name), nil, parser.AllErrors|parser.ParseComments)
		if err != nil {
			sp.errs = append(sp.errs, err.Error())
		}
		if f != nil {
			sp.files = append(sp.files, f)
		}
	}
	root := l.roots[path]
	if root {
		sp.info = &types.Info{
			Types:        map[ast.Expr]types.TypeAndValue{},
			Defs:         map[*ast.Ident]types.Object{},
			Uses:         map[*ast.Ident]types.Object{},
			Implicits:    map[ast.Node]types.Object{},
			Instances:    map[*ast.Ident]types.Instance{},
			Scopes:       map[ast.Node]*types.Scope{},
			Selections:   map[*ast.SelectorExpr]*types.Selection{},
			FileVersions: map[*ast.File]string{},
		}
	}
	conf := &types.Config{
		Importer:         importerFunc(l.importPkg),
		IgnoreFuncBodies: !root,
		Sizes:            types.SizesFor("gc", runtime.GOARCH),
		Error:            func(err error) { sp.errs = append(sp.errs, err.Error()) },
	}
	if l.goVersion != "" {
		conf.GoVersion = "go" + l.goVersion
	}
	sp.types = types.NewPackage(path, bp.Name)
	_ = types.NewChecker(conf, srcFset, sp.types, sp.info).Files(sp.files)
	l.done[path] = sp
	return sp, nil
}

func (l *srcLoader) importPkg(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	if l.inModule(path) {
		sp, err := l.load(path)
		if err != nil {
			return nil, err
		}
		if len(sp.errs) > 0 {
			return nil, fmt.Errorf("%s contains errors", path)
		}
		return sp.types, nil
	}
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		return importStd(path)
	}
	return nil, fmt.Errorf("the fake load can import only the standard library and packages in the same module: %s", path)
}

func (l *srcLoader) inModule(path string) bool {
	return path == l.modPath || strings.HasPrefix(path, l.modPath+"/")
}

// order puts the requested packages in the same order as go list -deps: it visits them in the
// requested order (by name) and puts imports first. go/packages returns packages in this order, and
// mutant IDs are assigned in this order.
func (l *srcLoader) order(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	var visit func(p string)
	visit = func(p string) {
		if seen[p] || l.done[p] == nil { // an import that could not be loaded (type checking reports the error)
			return
		}
		seen[p] = true
		for _, imp := range l.done[p].imports {
			visit(imp)
		}
		if l.roots[p] {
			out = append(out, p)
		}
	}
	for _, p := range paths {
		visit(p)
	}
	return out
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// checkedLoad loads with both the real instrument.Load and srcLoad, and returns an error if the
// results differ.
func checkedLoad(dir string, patterns []string) ([]*instrument.Package, error) {
	want, wantErr := instrument.Load(dir, patterns)
	got, gotErr := srcLoad(dir, patterns)
	if (wantErr != nil) != (gotErr != nil) {
		return nil, fmt.Errorf("the error of the fake load differs from the real one (%s %q): real %v, fake %v", dir, patterns, wantErr, gotErr)
	}
	if wantErr != nil {
		return nil, wantErr
	}
	if err := diffLoads(want, got); err != nil {
		return nil, fmt.Errorf("the result of the fake load differs from the real one (%s %q): %w", dir, patterns, err)
	}
	return got, nil
}

// diffLoads checks that everything the runner derives from the result of a load (the fields and
// order of the packages, the mutants of every mutator, the contents of the files with mutants
// embedded, and the package and test hashes) is the same for want and got.
func diffLoads(want, got []*instrument.Package) error {
	type pkgView struct {
		PkgPath, Name, Dir, GoVersion, Module, GoMod string
		Files, Imports                               []string
	}
	view := func(pkgs []*instrument.Package) []pkgView {
		var out []pkgView
		for _, p := range pkgs {
			v := pkgView{PkgPath: p.PkgPath, Name: p.Name, Dir: p.Dir, GoVersion: p.GoVersion, Module: p.Module, GoMod: p.GoMod}
			for _, f := range p.Files {
				v.Files = append(v.Files, p.Fset.File(f.Pos()).Name())
			}
			for _, imp := range p.Types.Imports() {
				v.Imports = append(v.Imports, imp.Path())
			}
			sort.Strings(v.Imports)
			out = append(out, v)
		}
		return out
	}
	if w, g := view(want), view(got); !reflect.DeepEqual(w, g) {
		return fmt.Errorf("packages:\nreal %+v\nfake %+v", w, g)
	}
	instrumented := func(pkgs []*instrument.Package) ([]instrument.Mutant, map[string]string, error) {
		tmp, err := os.MkdirTemp("", "srcload-")
		if err != nil {
			return nil, nil, err
		}
		defer os.RemoveAll(tmp)
		res, err := instrument.Instrument(pkgs, tmp, instrument.Options{})
		if err != nil {
			return nil, nil, err
		}
		files := map[string]string{}
		for src, dst := range res.Overlay {
			b, err := os.ReadFile(dst)
			if err != nil {
				return nil, nil, err
			}
			files[src] = string(b)
		}
		return res.Mutants, files, nil
	}
	wm, wf, werr := instrumented(want)
	gm, gf, gerr := instrumented(got)
	if werr != nil || gerr != nil {
		if fmt.Sprint(werr) != fmt.Sprint(gerr) {
			return fmt.Errorf("embedding: real %v, fake %v", werr, gerr)
		}
		return nil
	}
	if !reflect.DeepEqual(wm, gm) {
		for i := range min(len(wm), len(gm)) {
			if !reflect.DeepEqual(wm[i], gm[i]) {
				return fmt.Errorf("mutant %d:\nreal %+v\nfake %+v", i, wm[i], gm[i])
			}
		}
		return fmt.Errorf("number of mutants: real %d, fake %d", len(wm), len(gm))
	}
	if !reflect.DeepEqual(wf, gf) {
		return errors.New("the contents of the files with mutants embedded differ")
	}
	wfp, wth, werr := fingerprints(depSums{}, want, "env", nil)
	gfp, gth, gerr := fingerprints(depSums{}, got, "env", nil)
	if fmt.Sprint(werr) != fmt.Sprint(gerr) || !reflect.DeepEqual(wfp, gfp) || !reflect.DeepEqual(wth, gth) {
		return fmt.Errorf("hashes: real %v %v %v, fake %v %v %v", wfp, wth, werr, gfp, gth, gerr)
	}
	return nil
}

// edgeModule is a module for checking that pattern expansion and the go/build rules work the same
// as in the real load.
var edgeModule = map[string]string{
	"go.mod":   "module example.com/edge\n\ngo 1.21\n",
	"data.txt": "x",
	"a.go": `package edge

import (
	_ "embed"
	"fmt"
	"strings"

	"example.com/edge/inner"
)

//go:embed data.txt
var data string

func Join(xs []string) string {
	var out []string
	for i, x := range xs {
		if i > 0 && x != "" {
			out = append(out, fmt.Sprint(inner.Max(i, len(x))))
		}
	}
	return strings.Join(out, ",") + data
}
`,
	// Per-file version (changes the meaning of loop variables).
	"v.go":                          "//go:build go1.22\n\npackage edge\n\nfunc Funcs() []func() int {\n\tvar fs []func() int\n\tfor i := 0; i < 3; i++ {\n\t\tfs = append(fs, func() int { return i * 2 })\n\t}\n\treturn fs\n}\n",
	"gen.go":                        "// Code generated by hand. DO NOT EDIT.\n\npackage edge\n\nfunc Gen(a int) bool { return a > 1 }\n",
	"ignored.go":                    "//go:build ignore\n\npackage edge\n\nfunc Broken( {\n",
	"other_" + runtime.GOOS + ".go": "package edge\n\nfunc OS(n int) int { return n + 1 }\n",
	"a_test.go":                     "package edge\n\nimport \"testing\"\n\nfunc TestJoin(t *testing.T) { _ = Join(nil) }\n",
	"inner/inner.go": `package inner

import "cmp"

func Max[T cmp.Ordered](a, b T) T {
	if a < b {
		return b
	}
	return a
}

type Pair struct{ A, B int }

func (p *Pair) Swap() { p.A, p.B = p.B, p.A }
`,
	"inner/deep/d.go":    "package deep\n\nimport \"testing\"\n\nfunc Check(t *testing.T, ok bool) {\n\tif !ok {\n\t\tt.Fatal()\n\t}\n}\n",
	"cmd/tool/main.go":   "package main\n\nimport \"os\"\n\nfunc main() {\n\tif len(os.Args) > 2 {\n\t\tos.Exit(1)\n\t}\n}\n",
	"onlytest/x_test.go": "package onlytest\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n",
	"testdata/t.go":      "package t\n\nfunc T(a int) bool { return a < 1 }\n",
	"_skip/s.go":         "package s\n\nfunc S(a int) bool { return a < 1 }\n",
	".hidden/h.go":       "package h\n\nfunc H(a int) bool { return a < 1 }\n",
	"nested/go.mod":      "module example.com/nested\n\ngo 1.22\n",
	"nested/n.go":        "package nested\n\nfunc N(a int) bool { return a < 1 }\n",
}

// TestSrcLoadMatchesLoad checks that the load of the fake toolchain (srcLoad) gives the same result
// as the real instrument.Load (diffLoads). It compares the modules used by the fake tests, modules
// with many kinds of mutations, and a module that exercises patterns and the go/build rules. The
// real load runs here only once per pattern.
func TestSrcLoadMatchesLoad(t *testing.T) {
	sample, err := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		module   map[string]string // if nil, use dir as is
		dir      string
		patterns []string
		wantErr  string // if not empty, both the real and the fake load should fail with this error
	}{
		{"cache", cacheModule, "", nil, ""},
		{"cache-sub", cacheModule, "", []string{"./sub"}, ""},
		{"cache-dot", cacheModule, "", []string{"."}, ""},
		{"deps", depsModule, "", nil, ""},
		{"namedBool", namedBoolModule, "", nil, ""},
		{"equality", equalityModule, "", nil, ""},
		{"traps", trapsModule, "", nil, ""},
		{"loops", loopsModule, "", nil, ""},
		{"sample", nil, sample, nil, ""},
		{"edge", edgeModule, "", []string{"./..."}, ""},
		{"edge-inner", edgeModule, "", []string{"./inner/..."}, ""},
		{"edge-missing", edgeModule, "", []string{"./onlytest"}, "no target packages found"},
		// Syntax newer than the version in go.mod (range over an integer requires go1.22) is a
		// type-checking error.
		{"newer", map[string]string{
			"go.mod": "module example.com/nw\n\ngo 1.21\n",
			"a.go":   "package nw\n\nfunc F() (n int) {\n\tfor i := range 3 {\n\t\tn += i\n\t}\n\treturn\n}\n",
		}, "", nil, "the packages contain errors"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := c.dir
			if c.module != nil {
				dir = t.TempDir()
				writeModule(t, dir, c.module)
			}
			patterns := c.patterns
			if patterns == nil {
				patterns = []string{"./..."}
			}
			_, err := checkedLoad(dir, patterns)
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatal(err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr) || strings.Contains(err.Error(), "fake load")):
				t.Fatalf("error = %v, want %q from both the real and the fake load", err, c.wantErr)
			}
		})
	}
}
