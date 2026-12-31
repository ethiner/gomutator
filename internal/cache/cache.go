package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ethiner/gomutator/internal/identity"
)

// FormatVersion is the version of the format of the cache. Bump it when the format or the conditions
// for reuse change. Changes to the code of gomutator itself are handled by ToolID (version and sum
// for a release, hash of the executable for a development build). Version 9 is when evaluation also
// started to run each test alone, which changed the meaning of Killed. On 2026-12-12, Limit and
// DefaultLimit of Timeout changed from the limit of a whole mutant to the limit of the launch that
// timed out, but the version was not bumped because the format and the comparison in WithinLimit
// are the same (older entries are discarded by ToolID). Version 10 is when a test that fails alone
// stopped making every mutant of its package run all tests together, and Together became a list.
// Version 11 is when EnvKey stopped hashing file paths and the value of GOWORK (also a path), so that
// it is the same for every checkout with the same contents. Version 12 is when Entry.HitLimit was
// added. Version 13 is when Entry.KilledBySub was added, and when several tests started to be run in one
// process, which changed what a pass means (EnvKey).
//
// Prune works on the results of all environments, so it also combines and removes those of other versions of
// gomutator with the same FormatVersion. A new field of a segment or an entry, even an optional one, and a new
// kind of file therefore need a new version: the version of gomutator that the results are of would not know it.
// This does not apply to files that no result depends on, such as an activeFile.
const FormatVersion = 13

// EnvDir is the environment variable that sets the cache directory. The CLI reads it, and
// the runner removes it from the environment of the tests.
const EnvDir = "GOMUTATOR_CACHE_DIR"

// Entry is the previous result of one mutant.
type Entry struct {
	// Fingerprint is the hash of the package when this result was evaluated (or revalidated). If
	// the package hash is the same this time, the result can be used without running anything
	// (stage 1). Entries of mutants not evaluated because of --since keep their earlier value.
	Fingerprint string `json:",omitempty"`
	ScopeHash   string
	Status      string   // "Killed", "Survived", "Timeout", "NoCoverage", or "CompileError"
	Tests       []string `json:",omitempty"` // tests used for the verdict ("package path.test name" for tests of other packages)
	AllTests    bool     `json:",omitempty"`
	KilledBy    string   `json:",omitempty"` // top-level test that failed; empty if unknown
	// KilledBySub is the subtest of KilledBy that failed, or empty if there is none. It is only for display:
	// whether the entry can be used depends on KilledBy.
	KilledBySub string `json:",omitempty"`
	// TestHashes holds the hash of each test in Tests at the time of evaluation.
	TestHashes map[string]string `json:",omitempty"`
	Reason     string            `json:",omitempty"` // reason of CompileError
	// Limit and DefaultLimit are recorded only for Timeout. Limit is the limit of the test binary
	// launch that timed out in that run (--timeout, or the default limit of that launch), and
	// DefaultLimit is the default limit of that launch (limits are decided per launch from the
	// tests it runs).
	Limit        time.Duration `json:",omitempty"`
	DefaultLimit time.Duration `json:",omitempty"`
	// Took and CPU are recorded only for Timeout: the wall-clock time and the CPU time of the launch
	// that timed out. They tell a loop that never stops (CPU close to Took) from a launch that
	// waited or was stalled (CPU close to 0). Nothing depends on them.
	Took time.Duration `json:",omitempty"`
	CPU  time.Duration `json:",omitempty"`
	// HitLimit, for Timeout, means that the launch was stopped before its time limit, because it had
	// evaluated the mutation site far more often than the test does with no mutant active. How long it
	// had to run for that depends on the time limit, so Limit and DefaultLimit are recorded and
	// compared as for any other Timeout (WithinLimit). A run that does not select by infection
	// (--no-infection) does not use such an entry, because it only has the time limit.
	HitLimit bool `json:",omitempty"`
	// Narrowed means that some of Tests were not run because they did not change the value (did not
	// infect the mutant) while recording. Uninfected, for Survived, means that no test infected the
	// mutant while recording (slow tests were not run; fast tests were run and passed). A run that
	// does not select by infection (--no-infection) does not use Narrowed entries.
	Narrowed   bool `json:",omitempty"`
	Uninfected bool `json:",omitempty"`
	// NoInfection is set on Survived evaluated in a run that does not select by infection
	// (--no-infection). A run that selects by infection does not use such an entry, because reusing
	// it would leave the result without the "value unchanged while recording" mark.
	NoInfection bool `json:",omitempty"`
	// Together holds the import paths of the test sources (packages whose tests were used) of which
	// all tests were also to be run together in one process, because a test that covers the mutant
	// fails alone. It is empty if the mutant was Killed by a test that was run alone: the verdict
	// then depends only on that test.
	Together []string `json:",omitempty"`
	// Unchecked holds, for Survived, those of Tests that may have passed only because of other tests
	// that were running at the same time. Such an entry is never used. It only tells the next run
	// which passes to check.
	Unchecked []string `json:",omitempty"`
	// Retried holds, sorted and always as "package path.test name", those of the tests used for the
	// verdict that failed in the coverage measurement of the run that evaluated the mutant and passed
	// the retry (coverRetryWarning in the runner). It is about the evaluation, so it stays as it is
	// for as long as the verdict is reused, even if the covering tests change. When stage 2 reuses
	// the entry, the runner warns again about those that still cover the mutant. Stage 1 prints
	// Package.Warnings instead.
	Retried []string `json:"Retried,omitempty"`
}

// ReusableIn reports whether the entry e can be used in a run that selects by infection
// (noInfection is false) or one that does not (true). A run that does not select by infection does
// not use verdicts narrowed by infection (Narrowed), nor a Timeout before the time limit (HitLimit),
// which needs the same recordings. It gives such a mutant all of its time limit. A run that does
// select does not use Survived from a run that does not (NoInfection). The verdicts should be the
// same either way, but this preserves the marks and the value of --no-infection for troubleshooting.
// No run uses an entry with Unchecked.
func (e Entry) ReusableIn(noInfection bool) bool {
	if len(e.Unchecked) > 0 {
		return false
	}
	if noInfection {
		return !e.Narrowed && !e.HitLimit
	}
	return !e.NoInfection
}

// Package holds the previous results of one package.
type Package struct {
	Mutants  map[string]Entry // MutantKey -> result
	Warnings []string         `json:",omitempty"` // warnings of the last run that evaluated the package, to print again in stage 1
}

// writeIgnore places a .gitignore in the cache directory dir, if there is none, that keeps its contents
// out of Git. It never opens an existing one for writing, so processes that start at the same time cannot
// truncate each other's.
func writeIgnore(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, ".gitignore"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("# gomutator cache.\n*\n")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ToolID identifies the running gomutator. It is part of EnvKey, so that all previous results are
// discarded when gomutator changes. It is computed once per process. It is a variable so that tests
// can replace it.
var ToolID = sync.OnceValues(func() (string, error) {
	bi, _ := debug.ReadBuildInfo()
	return toolID(bi, exeHash)
})

// toolID derives the value that identifies gomutator from the build information bi.
//
//   - Release: a build whose module has a sum (go install …@version, built from the module cache)
//     is identified by the module path, version, sum, and the Go version used for the build. The
//     executable is not read, so the value is the same regardless of the install location or the
//     machine. The versions of dependencies are fixed by the go.mod of that version.
//   - Development build: anything else (such as go build in a local checkout) is identified by the
//     hash of the executable. A local build can get a version from a tag (such as v0.9.0+dirty) but
//     never a sum, so uncommitted changes are not missed.
func toolID(bi *debug.BuildInfo, exe func() (string, error)) (string, error) {
	if bi != nil && bi.Main.Sum != "" {
		return "release " + identity.Hash(bi.Main.Path, bi.Main.Version, bi.Main.Sum, bi.GoVersion), nil
	}
	h, err := exe()
	if err != nil {
		return "", err
	}
	return "exe " + h, nil
}

// exeHash returns the hash of the executable of the running program (gomutator, or the test binary
// in tests).
func exeHash() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// EnvKey returns a hash of everything that invalidates all results when it changes: the Go version
// and build settings such as GOOS (goEnv, the values of go env run in the target directory), the
// contents of goMods (go.mod) and their go.sum, the contents of goWork (go.work; empty if not
// used), the version of gomutator, the value that identifies gomutator (tool; ToolID), the
// version of the format of the cache, and whether every test runs in a process of its own (isolateTests;
// --isolate-tests).
//
// The latter is part of the key because a pass means something else in each mode. Without it, a test can pass
// because of what another one has done before in the same process, so a Survived of one mode does not have to
// be one of the other.
//
// The key does not depend on where the module is checked out. The files are included by their
// contents only, with CRLF read as LF (Git may convert line endings on checkout, and they mean
// nothing to go in these files), and GOWORK in goEnv, the path of go.work, is left out. Paths written
// in the files are included as they are, so an absolute path in a replace directive has to be the
// same in both checkouts.
//
// In a workspace, goMods is ignored, because the go.mod files of the loaded packages depend on the
// patterns (the language version and the selected versions that go.mod controls are included per
// package by the caller).
//
// go.work.sum is not included. In workspace mode, every go list appends the sums needed by the
// loaded packages to go.work.sum, so its contents depend on the patterns. The selected versions are
// included per package by the caller, and the sums only verify the contents of those versions.
func EnvKey(goEnv map[string]string, goMods []string, goWork, toolVersion, tool string, isolateTests bool) (string, error) {
	parts := []string{fmt.Sprint(FormatVersion), toolVersion, tool, fmt.Sprintf("isolate-tests=%t", isolateTests)}
	for _, k := range slices.Sorted(maps.Keys(goEnv)) {
		if k != "GOWORK" {
			parts = append(parts, k+"="+goEnv[k])
		}
	}
	if goWork != "" {
		work, err := readText(goWork)
		if err != nil {
			return "", err
		}
		return identity.Hash(append(parts, "workspace", work)...), nil
	}
	// One hash per module, sorted by value and not by path. Modules with the same contents count once.
	var mods []string
	for _, m := range goMods {
		mod, err := readText(m)
		if err != nil {
			return "", err
		}
		sum, err := readText(filepath.Join(filepath.Dir(m), "go.sum"))
		if err != nil {
			return "", err
		}
		mods = append(mods, identity.Hash("module", mod, sum))
	}
	sort.Strings(mods)
	return identity.Hash(append(parts, slices.Compact(mods)...)...), nil
}

// readText returns the contents of the file at path with CRLF replaced by LF, or an empty string if
// there is no such file.
func readText(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n"), nil
}

// TestHashes returns the hashes of the top-level tests (Test, Example, and Fuzz) in the test files
// of the directory dir, and the hash of all test files together.
//
// files are the names of the test files to read (relative to dir): TestGoFiles and XTestGoFiles of
// go list, which satisfy the build constraints under the current build settings. Reading excluded
// files too would let tests with the same name in two files with opposite tags overwrite the hash
// of the one in use (so that a rewritten test would not be run and the previous verdict would be
// reused), or stop on a broken file with //go:build ignore. If files is empty (not nil), nothing is
// read. If it is nil (no go list result), all *_test.go files in the directory are read, except
// those whose names start with _ or ., which go always ignores.
//
// The hash of a test covers the test function itself (for an Example, the // Output: comment too),
// the other declarations in the test files (helpers, TestMain, variables, imports), and the
// contents of dir/testdata. If a helper or test data changes, all tests of the package are
// considered changed.
//
// extra is a hash added to the part shared by all tests (hashes of packages imported only by tests
// and of files embedded with go:embed; computed by the caller).
//
// If two or more tests have the same name (for example, in files with opposite tags when there is
// no go list result), they are hashed together in file name order, so that changing any of them
// counts as changing the test. The hash of a name that occurs only once is unaffected.
func TestHashes(dir string, files []string, extra string) (tests map[string]string, all string, err error) {
	var paths []string
	if files == nil {
		m, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			return nil, "", err
		}
		for _, path := range m {
			if name := filepath.Base(path); !strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".") {
				paths = append(paths, path)
			}
		}
	} else {
		for _, name := range files {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	sort.Strings(paths)
	fset := token.NewFileSet()
	type fn struct{ name, hash string }
	var fns []fn
	var support []string
	for _, path := range paths {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return nil, "", fmt.Errorf("could not parse %s: %w", path, err)
		}
		support = append(support, "package "+f.Name.Name)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && IsTestFunc(fd) {
				h := identity.HashNode(fd)
				if strings.HasPrefix(fd.Name.Name, "Example") {
					// The expected output is in the // Output: comment, so include the source text
					// too.
					tf := fset.File(fd.Pos())
					h = identity.Hash(h, string(src[tf.Offset(fd.Pos()):tf.Offset(fd.End())]))
				}
				fns = append(fns, fn{fd.Name.Name, h})
				continue
			}
			support = append(support, identity.HashNode(d))
		}
	}
	td, err := HashDir(filepath.Join(dir, "testdata"))
	if err != nil {
		return nil, "", err
	}
	supportHash := identity.Hash(append(support, td, extra)...)
	same := map[string][]string{}
	for _, f := range fns {
		same[f.name] = append(same[f.name], f.hash)
	}
	tests = map[string]string{}
	allParts := []string{supportHash}
	for _, f := range fns {
		if _, ok := tests[f.name]; !ok {
			h := f.hash
			if hs := same[f.name]; len(hs) > 1 {
				h = identity.Hash(hs...)
			}
			tests[f.name] = identity.Hash(h, supportHash)
		}
		allParts = append(allParts, f.name, tests[f.name])
	}
	return tests, identity.Hash(allParts...), nil
}

// IsTestFunc reports whether fd is a top-level test that go test runs. It checks the parameters as
// well as the name prefix. TestMain (which takes *testing.M), helpers whose names start with Fuzz,
// and the like are not tests; they belong to the shared part included in the hash of the other
// tests.
func IsTestFunc(fd *ast.FuncDecl) bool {
	if fd.Recv != nil || fd.Type.TypeParams != nil {
		return false
	}
	name, params, results := fd.Name.Name, fd.Type.Params.List, fd.Type.Results
	switch {
	case hasTestPrefix(name, "Test"):
		return results == nil && oneParam(params, "T")
	case hasTestPrefix(name, "Fuzz"):
		return results == nil && oneParam(params, "F")
	case hasTestPrefix(name, "Example"):
		return len(params) == 0 && results == nil
	}
	return false
}

// hasTestPrefix, like go test, also checks that the prefix is not followed by a lower-case letter
// (Testing and Fuzzy are not tests).
func hasTestPrefix(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	if rest == "" {
		return true
	}
	r := []rune(rest)[0]
	return !unicode.IsLower(r)
}

// oneParam reports whether the only parameter is *pkg.typ (pkg may be an alias of testing).
func oneParam(params []*ast.Field, typ string) bool {
	if len(params) != 1 || len(params[0].Names) > 1 {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == typ
}

// HashDir returns a hash of the names and contents of the files in the directory dir, or an empty
// string if there are none.
//
// Tests read through links (symbolic links and Windows junctions), so links are followed too (even
// those that point outside dir). The target path of a followed link is not included (the target of
// a junction is an absolute path that differs between machines). A link back to an ancestor is not
// followed; how many levels up it points is included instead. For links that cannot be followed,
// and for anything that is neither a regular file nor a directory (such as named pipes), only the
// name and the value of os.Readlink are included.
func HashDir(dir string) (string, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return "", nil //nolint:nilerr // A directory that cannot be read counts as one without files.
	}
	var parts []string
	if err := hashTree(dir, "", []os.FileInfo{fi}, &parts); err != nil {
		return "", err
	}
	return identity.Hash(parts...), nil
}

// hashTree walks the directory path (rel is relative to dir of HashDir) in name order and appends
// names and contents to parts. chain holds the ancestor directories from dir to path (including
// path).
//
// Loops are checked only when entering a link, because a tree without links has none. The ancestors
// include ordinary directories too. With link targets only, a link back to an ordinary ancestor
// would be cut only after one more round, and this would compound at each level of nesting, so the
// amount of work would grow exponentially with the depth.
func hashTree(path, rel string, chain []os.FileInfo, parts *[]string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p, r := filepath.Join(path, e.Name()), e.Name()
		if rel != "" {
			r = rel + "/" + e.Name()
		}
		// Junctions have ModeIrregular.
		if e.Type()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
			switch {
			case e.IsDir():
				var fi os.FileInfo
				if fi, err = e.Info(); err == nil {
					err = hashTree(p, r, append(chain, fi), parts)
				}
			case e.Type().IsRegular():
				err = hashFile(p, r, parts)
			default:
				*parts = append(*parts, r, "irregular "+e.Type().String())
			}
			if err != nil {
				return err
			}
			continue
		}
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			target, _ := os.Readlink(p)
			*parts = append(*parts, r, "-> "+target)
		case fi.IsDir():
			if up := ancestor(chain, fi); up > 0 {
				*parts = append(*parts, r, fmt.Sprintf("loop %d", up))
			} else if err := hashTree(p, r, append(chain, fi), parts); err != nil {
				return err
			}
		case fi.Mode().IsRegular():
			if err := hashFile(p, r, parts); err != nil {
				return err
			}
		default:
			target, _ := os.Readlink(p)
			*parts = append(*parts, r, "-> "+target+" "+fi.Mode().String())
		}
	}
	return nil
}

func hashFile(path, rel string, parts *[]string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	*parts = append(*parts, rel, identity.Hash(string(b)))
	return nil
}

// ancestor returns the position in chain of the directory that is the same as fi, counting the last
// one as 1, or 0 if there is none.
func ancestor(chain []os.FileInfo, fi os.FileInfo) int {
	for i := len(chain) - 1; i >= 0; i-- {
		if os.SameFile(chain[i], fi) {
			return len(chain) - i
		}
	}
	return 0
}

// WithinLimit reports whether the previous result e can be reused under this run's limit timeout
// (--timeout; 0 means the default limit). It is true for anything other than Timeout.
//
// Timeout means "the launch that timed out did not finish within its limit", so it is not reused if
// the limit of that launch is longer this time. The default limit is only known after the
// measurement and the baseline run, so if this run uses the default, the default limit of the
// launch that timed out last time (DefaultLimit) is taken as this run's value. Default against
// default is therefore reused without comparing the fluctuations between runs. Launches before the
// one that timed out passed within their limits last time, so even if a shorter limit makes one of
// them time out this time, the verdict is still Timeout.
//
// The same holds for a Timeout with HitLimit: with a longer limit, it can also take longer until the
// launch is stopped for evaluating the mutation site too often, so it could finish.
func (e Entry) WithinLimit(timeout time.Duration) bool {
	if e.Status != "Timeout" {
		return true
	}
	if timeout == 0 {
		timeout = e.DefaultLimit
	}
	return e.Limit > 0 && timeout <= e.Limit
}

// Plan says how a mutant would be evaluated this time, as far as it is known after the coverage has
// been measured (Entry.Reusable).
type Plan struct {
	ScopeHash string
	// Tests, AllTests, and Together are what an entry would hold under the same names. TestHashes can
	// hold the hashes of more tests.
	Tests      []string
	AllTests   bool
	Together   []string
	TestHashes map[string]string
	// Alone holds those of Tests that would be run alone: they cover the mutant and do not fail
	// alone.
	Alone   []string
	Timeout time.Duration // --timeout (0 means the default limit of each launch; WithinLimit)
}

// Reusable reports whether the previous result e can be used as is after the coverage has been
// measured again.
//
//   - It cannot be used if ScopeHash has changed.
//   - CompileError and NoCoverage are not reused, because they can be determined again without
//     running anything.
//   - Killed by a test that was run alone can be used if that test would be run alone for the mutant
//     again and its content has not changed.
//   - Anything else (Survived, Timeout, Killed when all tests were run together, Killed without a
//     known failed test) can depend on all tests. It can be used if the tests are the same, none of
//     them has changed, and all tests would be run together for the same test sources. Timeout
//     additionally requires WithinLimit.
func (e Entry) Reusable(p Plan) bool {
	if e.ScopeHash != p.ScopeHash || !e.WithinLimit(p.Timeout) {
		return false
	}
	same := func(test string) bool {
		h, ok := p.TestHashes[test]
		return ok && h == e.TestHashes[test]
	}
	switch e.Status {
	case "Killed":
		if e.KilledBy != "" && len(e.Together) == 0 {
			return slices.Contains(p.Alone, e.KilledBy) && same(e.KilledBy)
		}
	case "Survived", "Timeout":
	default:
		return false
	}
	return p.AllTests == e.AllTests && sameSet(p.Tests, e.Tests) && sameSet(p.Together, e.Together) &&
		!slices.ContainsFunc(p.Tests, func(t string) bool { return !same(t) })
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}
