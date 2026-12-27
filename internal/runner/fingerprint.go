package runner

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"sort"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/instrument"
)

// fingerprints returns the hashes used to decide whether each package is the same as last time, and
// the test hashes.
//
// The hash of a package includes the environment (env), all top-level declarations of its non-test
// sources (normalized AST, including declarations without mutants), its test files and testdata,
// and the hashes of the imported packages loaded this time. From imported packages, only the code
// part without tests is used (changing the tests of an imported package does not change the results
// of the importing one). The code of an imported package includes the code of its own imports, so
// changes further down propagate as well.
//
// Following imports only goes through the packages loaded this time. Local dependencies that this
// chain does not reach (packages that were not loaded, and loaded packages that can be reached only
// through them) are selected from the transitive dependencies in go list, and the hashes of their
// file contents are added (unreached). If there is nothing to add, the hash is the same as without
// this step. The files of the standard library and of external modules are not included. For
// external modules, depHashes includes the version selected by go.
//
// What cannot be tracked through the AST of the sources (cgo Go files, go:embed files, non-Go
// sources, module versions, and local packages imported only by tests) is computed by depHashes and
// added. The language version of the package's module is added too.
//
// With --cross-package (sources.cross; a nil sources means without it), a marker (cross) is added
// and, if there are other test sources A that link B, the code of A (code if it was loaded, the
// hash of its files if not) and the test files and testdata of A are added too (because the tests
// of A are used to evaluate B). The test hashes of test sources that were not loaded are also
// returned. The part of the code hash of a test source A that is A's own (own for a loaded one,
// without imported packages) is also stored in the testSource of A (code), and testHashesFor adds
// it to the hashes of A's tests used to evaluate B. Without the flag, neither is added, so the
// hashes are the same as before the flag existed.
func fingerprints(deps depSums, pkgs []*instrument.Package, env string, sources *sourceSet) (map[string]string, map[string]map[string]string, error) {
	own := map[string]string{}      // only non-test sources
	testsAll := map[string]string{} // test files and testdata
	tests := map[string]map[string]string{}
	byPath := map[string]*instrument.Package{}
	for _, p := range pkgs {
		byPath[p.PkgPath] = p
		// Sort the hashes of the top-level declarations and the imports before combining them, so
		// that the result does not depend on which file a declaration is in. Moving a function to
		// another file changes nothing.
		var decls []string
		for _, f := range p.Files {
			for _, d := range f.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, s := range g.Specs {
						decls = append(decls, "import "+identity.HashNode(s))
					}
					continue
				}
				decls = append(decls, identity.HashNode(d))
			}
		}
		sort.Strings(decls)
		// The language version (the go line of go.mod) changes the meaning of the code of the
		// package, so it goes both into the code part that propagates to importing packages and
		// into the shared part of the tests, which makes all tests of this package run again. In a
		// workspace, go.mod is not part of the environment key, so this is the only place where the
		// language version of a loaded package is tracked.
		lang := "go " + p.GoVersion
		parts := append([]string{env, p.PkgPath, p.Name, lang, "files " + deps.code[p.PkgPath]}, decls...)
		// If there is a go list result, read only the test files used under the current build
		// settings (so that a test with the same name in a file excluded by build constraints does
		// not overwrite the hash of the one in use). Otherwise, look at the directory.
		var files []string
		if lp, ok := deps.local[p.PkgPath]; ok {
			files = lp.testFiles()
		}
		th, all, err := cache.TestHashes(p.Dir, files, identity.Hash(lang, deps.tests[p.PkgPath]))
		if err != nil {
			return nil, nil, err
		}
		tests[p.PkgPath] = th
		testsAll[p.PkgPath] = all
		own[p.PkgPath] = identity.Hash(parts...)
	}
	unreached, err := unreachedDeps(deps.local, byPath)
	if err != nil {
		return nil, nil, err
	}
	// code combines the non-test sources, the code of the imported packages, and the dependencies
	// that the chain does not reach.
	code := map[string]string{}
	var codeFP func(p *instrument.Package) string
	codeFP = func(p *instrument.Package) string {
		if h, ok := code[p.PkgPath]; ok {
			return h
		}
		parts := []string{own[p.PkgPath]}
		var imps []string
		for _, imp := range p.Types.Imports() {
			imps = append(imps, imp.Path())
		}
		sort.Strings(imps)
		for _, path := range imps {
			if q, ok := byPath[path]; ok {
				parts = append(parts, path, codeFP(q))
			}
		}
		if u, ok := unreached[p.PkgPath]; ok {
			// An import path contains no spaces, so this cannot be confused with the pairs of
			// imported packages.
			parts = append(parts, " unreached", u)
		}
		code[p.PkgPath] = identity.Hash(parts...)
		return code[p.PkgPath]
	}
	// srcCode holds the non-test code of the test sources (--cross-package).
	srcCode := map[string]string{}
	cross := sources != nil && sources.cross
	if cross {
		for _, s := range sources.sorted {
			if q, ok := byPath[s.path]; ok {
				srcCode[s.path] = codeFP(q)
				continue
			}
			// A test source that was not loaded (such as a package that contains only test files).
			// Include the language version too.
			lp, ok := deps.local[s.path]
			if !ok {
				continue
			}
			h, err := lp.hashSource()
			if err != nil {
				return nil, nil, err
			}
			srcCode[s.path] = h
			th, all, err := cache.TestHashes(s.dir, lp.testFiles(), identity.Hash("go "+s.goVersion, deps.tests[s.path]))
			if err != nil {
				return nil, nil, err
			}
			tests[s.path] = th
			testsAll[s.path] = all
		}
	}
	if cross {
		// testHashesFor adds only the code of the test source itself (without imported packages).
		// If imported packages were included, just changing the patterns without changing any file
		// (how an imported package is represented depends on whether it is loaded) would cause
		// results from other test sources to be evaluated again. This is the same approximation as
		// for the tests of the package itself, which do not track edits to what they call. For a
		// test source that was not loaded, it is the hash of its own files to begin with.
		for _, s := range sources.sorted {
			if _, ok := byPath[s.path]; ok {
				s.code = own[s.path]
			} else {
				s.code = srcCode[s.path]
			}
		}
	}
	fps := map[string]string{}
	for _, p := range pkgs {
		parts := []string{codeFP(p), testsAll[p.PkgPath]}
		if cross {
			// Changing the flag or the mode must not reuse results in stage 1. The marker for full
			// mode is cross, the same as before the modes were separated.
			parts = append(parts, "cross")
			if !sources.all {
				parts = append(parts, "uncovered")
			}
			for _, s := range sources.linking(p.PkgPath) {
				if s.path != p.PkgPath {
					parts = append(parts, s.path, srcCode[s.path], testsAll[s.path])
				}
			}
		}
		fps[p.PkgPath] = identity.Hash(parts...)
	}
	return fps, tests, nil
}

// testHashesFor makes the test hashes of the test sources sources, used to evaluate the mutants of
// package pkg, available in the same form as in MutantResult.Tests (just the name for tests of pkg,
// "package path.test name" for others). It returns nil if tests is nil (the cache is not used).
//
// The hash of A's own non-test code (testSource.code, set by fingerprints; without imported
// packages) is added to the hashes of the tests of another test source A. Changing the code of A
// (such as A.F, which calls B) changes how the tests of A use B, so this keeps the results of B
// that were evaluated with the tests of A from being reused (this errs on the safe side; it is not
// added to the tests of the package itself, so nothing changes without the flag). Edits to the
// packages that A imports (including B itself) are not tracked (the same approximation as for the
// tests of the package itself).
func testHashesFor(tests map[string]map[string]string, pkg string, sources []*testSource) map[string]string {
	if tests == nil {
		return nil
	}
	if len(sources) == 0 || len(sources) == 1 && sources[0].path == pkg {
		return tests[pkg]
	}
	out := map[string]string{}
	for _, s := range sources {
		for name, h := range tests[s.path] {
			if s.path != pkg {
				h = identity.Hash(h, " code", s.code)
			}
			out[s.testName(pkg, name)] = h
		}
	}
	return out
}

// unreachedDeps returns, for each loaded package (loaded), the file hashes of the local
// dependencies that following imports does not reach. Packages with nothing to add are not
// returned.
//
// The chain reaches the packages that can be reached by following only the imports of loaded
// packages (the same as codeFP in fingerprints). local is created by depHashes from go list and
// holds the transitive dependencies (Deps). If it is empty, nothing is returned.
func unreachedDeps(local map[string]*listedPkg, loaded map[string]*instrument.Package) (map[string]string, error) {
	reached := map[string]map[string]bool{}
	var reach func(p *instrument.Package) map[string]bool
	reach = func(p *instrument.Package) map[string]bool {
		if r, ok := reached[p.PkgPath]; ok {
			return r
		}
		r := map[string]bool{}
		for _, imp := range p.Types.Imports() {
			if q, ok := loaded[imp.Path()]; ok {
				r[q.PkgPath] = true
				maps.Copy(r, reach(q))
			}
		}
		reached[p.PkgPath] = r
		return r
	}
	sums := map[string]string{} // file hashes; each package is read only once
	out := map[string]string{}
	for path, p := range loaded {
		lp, ok := local[path]
		if !ok {
			continue
		}
		r := reach(p)
		var parts []string
		for _, d := range slices.Sorted(slices.Values(lp.Deps)) {
			q, ok := local[d]
			if !ok || d == path || r[d] {
				continue
			}
			h, ok := sums[d]
			if !ok {
				var err error
				if h, err = q.hashSource(); err != nil {
					return nil, err
				}
				sums[d] = h
			}
			parts = append(parts, d, h)
		}
		if len(parts) > 0 {
			out[path] = identity.Hash(parts...)
		}
	}
	return out, nil
}
