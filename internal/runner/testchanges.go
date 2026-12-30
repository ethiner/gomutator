package runner

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/diff"
	"github.com/ethiner/gomutator/internal/instrument"
)

// This file finds the tests that the changes of Config.Since affect (Config.IncludeTestChanges).
//
// What belongs to a test is the same as for the test hashes of the cache (cache.TestHashes): the test
// function itself, and everything that all tests of the package share. The latter is not traced to the
// tests that use it, so a change to it counts as a change to all of them. Both sides of the diff are looked
// at: the lines that are new by what they are part of now, and the lines that are gone by what they were
// part of in the base. The new side alone could not tell a line that was deleted from a test from a whole
// function that was deleted between two others.

// testChange says which tests of one test source changed.
type testChange struct {
	all   bool            // something that all tests share
	tests map[string]bool // names of the tests that changed themselves (top-level ones, as in the coverage)
}

// testChanges holds the changes by the import path of the test source. Test sources without any are left
// out.
type testChanges map[string]testChange

// includes reports whether test, an element of MutantResult.Tests or KilledBy of a mutant in package
// pkgPath, has changed.
func (c testChanges) includes(pkgPath, test string) bool {
	id := TestID(pkgPath, test)
	i := strings.LastIndex(id, ".")
	s, ok := c[id[:i]]
	return ok && (s.all || s.tests[id[i+1:]])
}

// findTestChanges returns the changes to the tests of sources, and to those that are not a test source of the
// target packages pkgs any more because of the changes (formerSources).
func findTestChanges(ctx context.Context, changes *diff.Changes, pkgs []*instrument.Package, sources *sourceSet, deps depSums) (testChanges, error) {
	out := testChanges{}
	for _, s := range sources.sorted {
		c, err := changedTests(ctx, changes, s, deps)
		if err != nil {
			return nil, err
		}
		if c.all || len(c.tests) > 0 {
			out[s.path] = c
		}
	}
	return out, formerSources(ctx, changes, pkgs, sources, deps, out)
}

// formerSources adds to out the packages that the changes may have removed from the test sources. No test of
// them is used now, so this only matters for the previous results (selection.addEarlier):
//
//   - a target package whose last test files were deleted, or have got build constraints that exclude them
//   - with Config.CrossPackage, the same for any other package of the local modules, which may be gone
//     altogether, and one whose tests do not link a target package any more
//
// The import path of a package that go list does not know follows from its directory. If there never was one
// with this path, no previous result names its tests.
func formerSources(ctx context.Context, changes *diff.Changes, pkgs []*instrument.Package, sources *sourceSet, deps depSums, out testChanges) error {
	add := func(path, dir string, f diff.File) error {
		if _, ok := sources.byPath[path]; ok || !isTestFile(f.Rel) {
			return nil
		}
		// All test files that are left are excluded, or the package would be in sources or in deps.
		c := testChange{tests: map[string]bool{}}
		if err := c.addFile(ctx, changes, dir, f, true); err != nil || !c.all {
			return err
		}
		out[path] = c
		return nil
	}
	for _, p := range pkgs {
		for _, f := range changes.Under(p.Dir) {
			if err := add(p.PkgPath, p.Dir, f); err != nil {
				return err
			}
		}
	}
	if !sources.cross {
		return nil
	}
	roots := map[string]string{} // directories by import path
	for path, lp := range deps.local {
		if dir, top := lp.top(changes); dir != "" {
			roots[top] = dir
		}
		if _, ok := sources.byPath[path]; ok || len(lp.Match) == 0 || len(lp.testFiles()) == 0 {
			continue
		}
		c, err := changedTests(ctx, changes, &testSource{path: path, dir: lp.Dir}, deps)
		if err != nil {
			return err
		}
		if c.all || len(c.tests) > 0 {
			out[path] = c
		}
	}
	for top, root := range roots {
		for _, f := range changes.Under(root) {
			sub := path.Dir(f.Rel)
			pkg := path.Join(top, sub)
			if lp := deps.local[pkg]; lp != nil && len(lp.testFiles()) > 0 {
				continue
			}
			f.Rel = path.Base(f.Rel)
			if err := add(pkg, filepath.Join(root, filepath.FromSlash(sub)), f); err != nil {
				return err
			}
		}
	}
	return nil
}

// top returns the topmost directory of the module of p, among those that contain that of p, in which
// anything has changed, and the import path that belongs to it. dir is empty if there is none.
func (p *listedPkg) top(changes *diff.Changes) (dir, importPath string) {
	for d, ip := p.Dir, stripVariant(p.ImportPath); ; d, ip = filepath.Dir(d), path.Dir(ip) {
		if len(changes.Under(d)) > 0 {
			dir, importPath = d, ip
		}
		if ip == p.Module.Path || !strings.HasPrefix(ip, p.Module.Path+"/") {
			return dir, importPath
		}
	}
}

// changedTests returns the changes to the tests of s. All of them count as changed if one of these did:
//
//   - a test file as a whole (it was added, deleted, or renamed), or something in it outside of the tests
//     (testFile.touched)
//   - a file in testdata, or one that a go:embed directive in a test file matches
//   - a file of a local package that only the tests import, or in its testdata
//
// Without the output of go list (deps), only the test files and testdata are known.
func changedTests(ctx context.Context, changes *diff.Changes, s *testSource, deps depSums) (testChange, error) {
	c := testChange{tests: map[string]bool{}}
	lp := deps.local[s.path]
	for _, f := range changes.Under(s.dir) {
		switch {
		case inTestdata(f.Rel):
			c.all = true
		case isTestFile(f.Rel):
			// Without go list, it is not known which files the build constraints exclude.
			excluded := lp != nil && !slices.Contains(lp.testFiles(), f.Rel)
			if err := c.addFile(ctx, changes, s.dir, f, excluded); err != nil {
				return c, err
			}
		case lp != nil && embeds(slices.Concat(lp.TestEmbedPatterns, lp.XTestEmbedPatterns), f.Rel):
			c.all = true
		}
		if c.all {
			return c, nil
		}
	}
	for _, d := range deps.testOnly[s.path] {
		helper := deps.local[d]
		if slices.ContainsFunc(changes.Under(helper.Dir), func(f diff.File) bool { return helper.isSource(f.Rel) }) {
			c.all = true
			return c, nil
		}
	}
	return c, nil
}

// inTestdata reports whether rel, a path relative to the directory of a package, is in its testdata. It
// can be testdata itself if that is a link or a submodule.
func inTestdata(rel string) bool { return rel == "testdata" || strings.HasPrefix(rel, "testdata/") }

// isTestFile reports whether rel, a path relative to the directory of a package, is one of its test files,
// apart from build constraints.
func isTestFile(rel string) bool {
	return !strings.Contains(rel, "/") && strings.HasSuffix(rel, "_test.go") && !strings.HasPrefix(rel, "_") && !strings.HasPrefix(rel, ".")
}

// embeds reports whether one of patterns, those of go:embed directives, matches the file rel or a directory
// that it is in. In contrast to the list of the embedded files, this also finds deleted ones.
func embeds(patterns []string, rel string) bool {
	for p := rel; p != "."; p = path.Dir(p) {
		if slices.ContainsFunc(patterns, func(pattern string) bool {
			ok, err := path.Match(strings.TrimPrefix(pattern, "all:"), p)
			return ok && err == nil || pattern == "." || pattern == "all:."
		}) {
			return true
		}
	}
	return false
}

// isSource reports whether the file rel, relative to the directory of the package, is or was one of those
// that depHashes includes for a package that only tests import. The Go files that the build constraints
// exclude count too, because it is not known whether a deleted file was one.
func (p *listedPkg) isSource(rel string) bool {
	return inTestdata(rel) || slices.Contains(p.outsideAST(), rel) ||
		!strings.Contains(rel, "/") && strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go")
}

// addFile adds the changes of f, a test file of the test source in dir. excluded means that the build
// constraints exclude it now. Then it only matters if that may be new.
func (c *testChange) addFile(ctx context.Context, changes *diff.Changes, dir string, f diff.File, excluded bool) error {
	if f.Deleted {
		c.all = true
		return nil
	}
	if f.Added || len(f.Hunks) == 0 {
		c.all = c.all || !excluded
		return nil
	}
	src, err := os.ReadFile(filepath.Join(dir, f.Rel))
	if err != nil {
		return err
	}
	base, err := changes.BaseContent(ctx, f)
	if err != nil {
		return err
	}
	now, errNow := parseTestFile(src)
	old, errOld := parseTestFile(base)
	if errNow != nil || errOld != nil {
		c.all = true
		return nil //nolint:nilerr // The build reports what is wrong with the file.
	}
	for _, h := range f.Hunks {
		if excluded {
			c.all = c.all || now.inHeader(h.New) || old.inHeader(h.Old)
			continue
		}
		added, shared := now.touched(h.New)
		deleted, sharedOld := old.touched(h.Old)
		// Another test may have relied on a test that is gone. It does not cover anything itself any more.
		gone := slices.ContainsFunc(deleted, func(t string) bool { return !now.tests[t] })
		c.all = c.all || shared || sharedOld || gone
		for _, t := range slices.Concat(added, deleted) {
			c.tests[t] = true
		}
	}
	return nil
}

// testFile is one side of a changed test file.
type testFile struct {
	header int             // last line of the package clause
	decls  []testDecl      // top-level declarations
	pragma []int           // lines of the comments that are directives for the go command or the compiler
	tests  map[string]bool // names of the tests
}

// testDecl is a top-level declaration.
type testDecl struct {
	lines diff.Range
	test  string // empty if it is not a test
}

func parseTestFile(src []byte) (*testFile, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	// The diff knows nothing of //line directives.
	line := func(p token.Pos) int { return fset.PositionFor(p, false).Line }
	t := &testFile{header: line(f.Name.End()), tests: map[string]bool{}}
	for _, d := range f.Decls {
		decl := testDecl{lines: diff.Range{Start: line(d.Pos()), End: line(d.End())}}
		if fd, ok := d.(*ast.FuncDecl); ok && cache.IsTestFunc(fd) {
			decl.test = fd.Name.Name
			t.tests[decl.test] = true
			if fd.Doc != nil {
				decl.lines.Start = line(fd.Doc.Pos())
			}
		}
		t.decls = append(t.decls, decl)
	}
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, "//go:") {
				t.pragma = append(t.pragma, line(c.Pos()))
			}
		}
	}
	return t, nil
}

func overlap(a, b diff.Range) bool {
	return !a.Empty() && !b.Empty() && a.Start <= b.End && b.Start <= a.End
}

// inHeader reports whether lines overlap the part of the file up to the package clause, which contains the
// build constraints.
func (t *testFile) inHeader(lines diff.Range) bool {
	return overlap(lines, diff.Range{Start: 1, End: t.header})
}

// touched returns the tests that lines are part of, including their doc comments. shared means that they
// also are part of something that can affect all tests: the lines up to the package clause, the imports, and
// all other declarations, such as helpers, TestMain, and variables. Blank lines and comments between
// declarations affect nothing. Otherwise, a new test would count as a change to all of them because of
// the blank line before it.
func (t *testFile) touched(lines diff.Range) (tests []string, shared bool) {
	shared = t.inHeader(lines)
	inTest := func(line int) bool {
		return slices.ContainsFunc(t.decls, func(d testDecl) bool { return d.test != "" && d.lines.Start <= line && line <= d.lines.End })
	}
	for _, d := range t.decls {
		switch {
		case !overlap(lines, d.lines):
		case d.test != "":
			tests = append(tests, d.test)
		default:
			shared = true
		}
	}
	for _, l := range t.pragma {
		shared = shared || overlap(lines, diff.Range{Start: l, End: l}) && !inTest(l)
	}
	return tests, shared
}
