package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/identity"
)

// listedPkg holds the fields used from the output of go list -json.
type listedPkg struct {
	ImportPath string
	Dir        string
	Standard   bool
	Module     *struct {
		Path      string
		Version   string
		Main      bool
		GoVersion string
		Replace   *struct{ Path, Version string }
	}
	Match    []string // set only for packages that match the patterns
	GoFiles  []string
	CgoFiles []string
	// Test files (those that satisfy the build constraints)
	TestGoFiles, XTestGoFiles []string
	// Non-Go sources (as listed in go help list)
	CFiles, CXXFiles, MFiles, HFiles, FFiles, SFiles []string
	SwigFiles, SwigCXXFiles, SysoFiles               []string

	EmbedFiles      []string
	TestEmbedFiles  []string
	XTestEmbedFiles []string
	// Patterns of the go:embed directives in test files
	TestEmbedPatterns, XTestEmbedPatterns []string
	Deps                                  []string
}

// depHashes returns, as hashes per package, what cannot be tracked through the AST of the sources
// alone.
//
//   - code: the non-test code files that are not part of the AST of declarations (outsideAST) and
//     the module versions of the code dependencies (modulesOf). It is also included in the hashes
//     of the importing packages.
//   - tests: the files and testdata of local packages imported only by tests (such as testutil),
//     the module versions of test-only dependencies, and all files embedded with go:embed
//     (including those of tests). It goes into the shared part of the test hashes, so if it
//     changes, all tests of the package are considered changed.
//   - local: the go list output for local packages. fingerprints uses it to select the dependencies
//     that are not reached by following imports.
//   - testBins: the dependencies of the test binaries of local packages ("X.test" in go list). With
//     --cross-package, they determine which packages a test source links (sourcesFor).
//   - testOnly: the local packages imported only by tests, as included in tests (findTestChanges).
//
// Local means the main module and the modules that replace points to a directory (isLocal). The
// files of the standard library and of external modules are not read (external modules are tracked
// by the selected version and go.sum). Module versions are included per package because the modules
// that go list reports depend on the patterns (putting them into the environment key would discard
// everything whenever the patterns change).
func depHashes(ctx context.Context, tc toolchain, dir string, patterns []string) (depSums, error) {
	out, err := tc.listDeps(ctx, dir, patterns)
	if err != nil {
		return depSums{}, err
	}
	byPath, err := parseListed(out)
	if err != nil {
		return depSums{}, err
	}
	// plain looks up packages by name without the square brackets. If testutil imports the target
	// package, go list may output only "testutil [p.test]", which is recompiled for the test, and
	// not the plain testutil. The files are the same in both, so the variant is used if there is no
	// plain one.
	plain := map[string]*listedPkg{}
	for path, p := range byPath {
		name := stripVariant(path)
		if _, ok := plain[name]; !ok || name == path {
			plain[name] = p
		}
	}

	local := map[string]*listedPkg{}
	for name, p := range plain {
		if isLocal(p) && !strings.HasSuffix(name, ".test") {
			local[name] = p
		}
	}

	code, tests, testBins, testDepsOnly := map[string]string{}, map[string]string{}, map[string][]string{}, map[string][]string{}
	for path, p := range byPath {
		if strings.Contains(path, " ") || strings.HasSuffix(path, ".test") || !isLocal(p) {
			continue // test variants, main packages of tests, the standard library, and so on
		}
		codeOutside, err := hashFiles(p.Dir, p.outsideAST())
		if err != nil {
			return depSums{}, err
		}
		allEmbed, err := hashFiles(p.Dir, append(append(append([]string{}, p.EmbedFiles...), p.TestEmbedFiles...), p.XTestEmbedFiles...))
		if err != nil {
			return depSums{}, err
		}
		code[path] = identity.Hash(append([]string{codeOutside}, modulesOf(plain, p.Deps)...)...)

		// The test-only dependencies are the dependencies of the test binary minus the code
		// dependencies and the package itself.
		codeDeps := map[string]bool{path: true, path + "_test": true}
		for _, d := range p.Deps {
			codeDeps[stripVariant(d)] = true
		}
		var testDeps, testOnly []string
		if tp, ok := byPath[path+".test"]; ok {
			for _, d := range tp.Deps {
				d = stripVariant(d)
				testBins[path] = append(testBins[path], d)
				if codeDeps[d] {
					continue
				}
				testDeps = append(testDeps, d)
				if _, ok := local[d]; ok {
					testOnly = append(testOnly, d)
				}
			}
		}
		sort.Strings(testOnly)
		parts := append([]string{allEmbed}, modulesOf(plain, testDeps)...)
		testDepsOnly[path] = slices.Compact(testOnly)
		for _, d := range testDepsOnly[path] {
			h, err := local[d].hashSource()
			if err != nil {
				return depSums{}, err
			}
			// A test helper may read its own testdata (for example, by finding its directory with
			// runtime.Caller).
			td, err := cache.HashDir(filepath.Join(local[d].Dir, "testdata"))
			if err != nil {
				return depSums{}, err
			}
			parts = append(parts, d, h, td)
		}
		tests[path] = identity.Hash(parts...)
	}
	return depSums{code, tests, local, testBins, testDepsOnly}, nil
}

// parseListed parses the output of toolchain.listDeps into a map keyed by ImportPath, which contains
// test variants such as "example.com/p [example.com/p.test]" too.
func parseListed(out []byte) (map[string]*listedPkg, error) {
	byPath := map[string]*listedPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return byPath, nil
		} else if err != nil {
			return nil, fmt.Errorf("could not parse the go list output: %w", err)
		}
		byPath[p.ImportPath] = &p
	}
}

type depSums struct {
	code, tests map[string]string
	local       map[string]*listedPkg
	testBins    map[string][]string
	testOnly    map[string][]string
}

// modulesOf returns the paths, versions, and replacements of the modules of the packages deps
// (names in go list), except the main module. These are the versions selected by go, so they
// reflect changes in the require of any module, the replace of go.work, and vendoring
// (modules.txt).
//
// If replace points to a directory, its path is left out, because it can depend on where the module
// is checked out. The packages in it are tracked by the contents of their files (isLocal).
func modulesOf(plain map[string]*listedPkg, deps []string) []string {
	set := map[string]bool{}
	for _, d := range deps {
		q, ok := plain[stripVariant(d)]
		if !ok || q.Module == nil || q.Module.Main {
			continue
		}
		m := q.Module
		s := m.Path + " " + m.Version
		if r := m.Replace; r != nil && r.Version == "" {
			s += " => (local)"
		} else if r != nil {
			s += " => " + r.Path + " " + r.Version
		}
		set[s] = true
	}
	return slices.Sorted(maps.Keys(set))
}

// isLocal reports whether p belongs to the main module (including every module of go.work) or to a
// module that replace points to a directory. Neither appears in go.sum, so they are tracked by the
// contents of their files.
func isLocal(p *listedPkg) bool {
	if p.Standard || p.Module == nil {
		return false
	}
	return p.Module.Main || p.Module.Replace != nil && p.Module.Replace.Version == ""
}

// outsideAST returns the files used to build the package that are not part of the AST of
// declarations (fingerprints): cgo Go files (go/packages returns the syntax of the files after cgo
// has rewritten them, and instrument drops those; C code is written in the comment before import
// "C", so the raw bytes are compared), go:embed files, and non-Go sources.
func (p *listedPkg) outsideAST() []string {
	return slices.Concat(p.CgoFiles, p.EmbedFiles, p.CFiles, p.CXXFiles, p.MFiles, p.HFiles, p.FFiles,
		p.SFiles, p.SwigFiles, p.SwigCXXFiles, p.SysoFiles)
}

// hashSource returns a hash of the names and contents of the code files of the package (GoFiles and
// outsideAST) and the language version of its module (the go line of go.mod, which determines
// things such as how for variables behave). Only the go.mod of the main module of a single module
// is part of the environment key, so the language versions of modules pointed to by replace and of
// the modules of go.work can be tracked only here and in fingerprints. The go.mod file itself is
// not read: for modules in vendor, go list leaves Module.GoMod empty and takes the language version
// from vendor/modules.txt.
func (p *listedPkg) hashSource() (string, error) {
	h, err := hashFiles(p.Dir, slices.Concat(p.GoFiles, p.outsideAST()))
	if err != nil {
		return "", err
	}
	return identity.Hash(h, "go "+p.Module.GoVersion), nil
}

// testFiles returns the test files used under the current build settings (TestGoFiles and
// XTestGoFiles). If build constraints exclude all of them, it returns an empty slice, not nil
// (given nil, cache.TestHashes reads every *_test.go in the directory).
func (p *listedPkg) testFiles() []string {
	return append(append([]string{}, p.TestGoFiles...), p.XTestGoFiles...)
}

// stripVariant extracts "example.com/p" from "example.com/p [example.com/p.test]".
func stripVariant(path string) string {
	if i := strings.Index(path, " ["); i >= 0 {
		return path[:i]
	}
	return path
}

// hashFiles returns a hash of the names and contents of files in dir (paths relative to dir).
func hashFiles(dir string, files []string) (string, error) {
	sorted := append([]string{}, files...)
	sort.Strings(sorted)
	parts := make([]string, 0, 2*len(sorted))
	for _, f := range sorted {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			return "", err
		}
		parts = append(parts, f, identity.Hash(string(b)))
	}
	return identity.Hash(parts...), nil
}
