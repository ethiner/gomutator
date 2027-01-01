package instrument

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"go/version"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/ethiner/gomutator/internal/identity"
	"github.com/ethiner/gomutator/internal/mutators"
)

// EnvActive is the name of the environment variable that passes the ID of the mutant to activate.
const EnvActive = "GOMUTATOR_ACTIVE"

// EnvRecord is the name of the environment variable that turns on the record mode by passing the
// file to which the IDs of infected mutants are written (RuntimeSource).
const EnvRecord = "GOMUTATOR_RECORD"

// EnvMapOrder is the name of the environment variable that fixes the order of map ranges (asc or
// desc), in the record mode and with a mutant active (_gomutator_seq in RuntimeSource).
const EnvMapOrder = "GOMUTATOR_MAPORDER"

// EnvHitLimit is the name of the environment variable that passes how many times the site of the
// active mutant may be evaluated before the process exits with ExitHitLimit, if it has also run for as
// long as EnvHitTime says. If one of them is not set, or this one is 0, there is no limit
// (_gomutator_hit in RuntimeSource).
const EnvHitLimit = "GOMUTATOR_HIT_LIMIT"

// EnvHitTime is the name of the environment variable that passes, in milliseconds, how long the process
// must have run before it exits because of EnvHitLimit.
const EnvHitTime = "GOMUTATOR_HIT_TIME"

// EnvVars returns the names of all environment variables that the embedded code reads. They must be
// removed from the environment that a test binary inherits.
func EnvVars() []string { return []string{EnvActive, EnvRecord, EnvMapOrder, EnvHitLimit, EnvHitTime} }

// ExitHitLimit is the exit code of a process that has exceeded EnvHitLimit (and EnvHitTime). It differs from those of
// a test binary (1 for a failure, 2 for a panic), of a record that cannot be written (3), of the race
// detector (66) and the fuzz workers (70) of Go, and from those that shells use (from 124).
const ExitHitLimit = 117

// mapOrderGoVersion is the language version required to wrap map ranges (with range over func).
const mapOrderGoVersion = "go1.23"

// RuntimeFileName is the name of the runtime file added to the package through the overlay.
const RuntimeFileName = "zz_gomutator_runtime.go"

// Identifiers used by the embedded code. They are checked for collisions with the identifiers of
// the target package.
const (
	identActive   = "_gomutator_active"
	identOrdered  = "_gomutator_ordered"
	identCmp      = "_gomutator_cmp"
	identTable    = "_gomutator_ror"
	identInt      = "_gomutator_int"
	identFloat    = "_gomutator_float"
	identAOR      = "_gomutator_aor"
	identIArith   = "_gomutator_iarith"
	identFArith   = "_gomutator_farith"
	identCond     = "_gomutator_cond"
	identOn       = "_gomutator_on"
	identZero     = "_gomutator_zero"
	identIAssign  = "_gomutator_iassign"
	identFAssign  = "_gomutator_fassign"
	identFlip     = "_gomutator_flip"
	identLogic    = "_gomutator_logic"
	identNot      = "_gomutator_not"
	identLeft     = "_gomutator_left"
	identZeroAlso = "_gomutator_zeroalso"
	identSeq      = "_gomutator_seq"
)

// srcTrue and srcFalse are the constants true and false in the embedded code. The names true and
// false are not keywords, so the target code can declare something else with them.
const (
	srcTrue  = "(0 == 0)"
	srcFalse = "(0 != 0)"
)

var runtimeIdents = []string{identActive, identOrdered, identCmp, identTable, identInt, identFloat,
	identAOR, identIArith, identFArith, identCond, identOn, identZero, identIAssign, identFAssign,
	identFlip, identLogic, identNot, identLeft, identZeroAlso,
	// Identifiers of the record mode (RuntimeSource), and import aliases
	"_gomutator_recPath", "_gomutator_recOn", "_gomutator_recSeen", "_gomutator_recMu", "_gomutator_recFile",
	"_gomutator_infect", "_gomutator_recFail", "_gomutator_recDone", "_gomutator_cmpop", "_gomutator_recCmp", "_gomutator_iop",
	"_gomutator_recIArith", "_gomutator_fop", "_gomutator_recFArith", "_gomutator_fsame", "_gomutator_recZero",
	"_gomutator_isZero", "_gomutator_math", "_gomutator_reflect", "_gomutator_sync", "_gomutator_atomic",
	"_gomutator_unsafe", "_gomutator_recWrite",
	// Counting hits (RuntimeSource)
	"_gomutator_recHits", "_gomutator_recHit", "_gomutator_hitLimit", "_gomutator_hitTime", "_gomutator_hitStart",
	"_gomutator_hits", "_gomutator_hit", "_gomutator_hitOver", "_gomutator_reach", "_gomutator_time",
	// Wrapper for map ranges (RuntimeSource)
	identSeq, "_gomutator_mapOrder", "_gomutator_mapSlow", "_gomutator_seqSlow", "_gomutator_recMap", "_gomutator_recMapSeen",
	"_gomutator_seqSorted", "_gomutator_keyCmp", "_gomutator_cmp3", "_gomutator_sort"}

// RuntimeLang is the language version (as for -lang of the compiler) with which a package that has
// mutation sites must be compiled at least: the runtime file and the calls to its helpers use generics.
//
// It must not be raised for the packages of OldPackages. From go1.22 on, for example, each iteration of
// a loop has its own variables, so their code would do something else.
const RuntimeLang = "go1.18"

// Mutant is one embedded mutant.
type Mutant struct {
	ID   int // number within this run, passed in GOMUTATOR_ACTIVE
	Site int // ID of the mutation site in which the mutant is embedded (Site.ID)
	// Key is an ID without line and column numbers that identifies the same mutant across runs
	// (internal/identity).
	Key       string
	Scope     string // name of the top-level declaration that contains the mutant
	ScopeHash string // hash of the normalized AST of that scope
	PkgPath   string
	File      string         // absolute path of the original file
	Pos       token.Position // position of the operator (for a condition, a statement, or a return, its start)
	// End is the position just after the replaced range (operator, condition, statement, or
	// return). It is used in reports.
	End token.Position
	// StartLine and EndLine are the range of lines occupied by the mutation site (used by --since
	// to check for overlap): the whole expression for comparisons, arithmetic, logical operators,
	// and !, the assignment statement for assignment operators, the condition for COND, the
	// statement for STMT, and the return statement for ZERO.
	StartLine, EndLine int
	Mutator            string
	Original           string
	Replacement        string
	// Equivalent means that the mutant behaves like the original in every run of the program,
	// whatever the tests do, so no test can detect it. It is set only for the replacements of
	// comparison operators (ROR) and of conditions that are a comparison (COND) for which this
	// follows from the code (markEquivalent).
	Equivalent bool
}

// Package is a type-checked package to be transformed.
type Package struct {
	PkgPath   string
	Name      string
	Dir       string
	GoVersion string // value of go in go.mod (for example "1.22"); empty if unknown (without a go line, it is "1.16" for a main module, and empty for others)
	Module    string // path of the module; empty if the package is in none (as with GO111MODULE=off)
	GoMod     string // absolute path of go.mod; empty if unknown, as for a module in vendor
	Fset      *token.FileSet
	Files     []*ast.File // non-test source files
	Types     *types.Package
	Info      *types.Info
}

// Site is one place where mutants are embedded (a comparison, an arithmetic or logical
// expression, a !, the condition of an if, a statement, or a return). Whether it compiles does not
// depend on the replacement, so this is the unit in which mutants are excluded.
type Site struct {
	ID      int // ID of the first mutant of this site
	PkgPath string
	File    string // absolute path of the original file
	Mutants []Mutant

	wraps []wrap // ranges to wrap; more than one for a logical operator and a return with several results
	// skipCall is the callee of a call statement (STMT) that Options.SkipCall leaves out
	// (mutators.CallName; empty if it is not left out).
	skipCall string
}

// wrap is an edit that wraps [start, end) of the original file in open and close. If hasOp is set,
// [opOff, opEnd) (a binary operator) is replaced by "," so that the two operands become arguments
// of the helper.
type wrap struct {
	start, end   int
	open, close  string
	hasOp        bool
	opOff, opEnd int
	// rank is the order, from the outside, among wraps of the same range (smaller is further out).
	// It is needed because a return value and a comparison can wrap the same range, as in return a
	// < b, and so can the left operand of an operator and the expression that it consists of, as in
	// a && b && c.
	rank int
}

// Order, from the outside, when wrapping the same range.
const (
	rankStmt    = iota // statement deletion
	rankOuter          // return results and conditions of if
	rankOperand        // operands of logical operators and of !
	rankLogic          // logical expressions
	rankArith          // arithmetic
	rankCmp            // comparison
)

// rankRange is the order for wrapping the expression of a map range (it never has the same range as
// a mutant).
const rankRange = rankOuter

// Options holds the settings of New.
type Options struct {
	// Mutators holds the names of the mutators to use (from mutators.All). nil means all of them.
	Mutators []string
	// No mutants are created for files (given by the absolute path of the original file) for which
	// SkipFile returns true (--exclude-files of the CLI). It is called for every file of the
	// package, including generated files. nil means that no file is excluded.
	SkipFile func(path string) bool
	// STMT does not delete a statement that only calls a function for which SkipCall returns true
	// (--skip-calls of the CLI). If the receiver or an argument contains something that may have
	// side effects (a function call or a channel receive), the STMT mutant is created even if the
	// function matches. nil means that no call is left out.
	SkipCall func(*types.Func) bool
}

func (o Options) use(name string) bool {
	return o.Mutators == nil || slices.Contains(o.Mutators, name)
}

// Instrumenter assigns the IDs of the mutants once, and can then write out, any number of times,
// files in which only selected mutation sites are embedded. The IDs do not depend on what is
// written.
type Instrumenter struct {
	Sites   []*Site
	Mutants []Mutant
	// Ignored holds the mutants ignored by directives in the source (//gomutator:ignore) and the
	// STMT mutants of call statements left out by Options.SkipCall (those with Call). They are not
	// part of Mutants (they are not evaluated). If all mutants of a site are ignored, the site is
	// not part of Sites either and is not embedded. If only some are, the site is embedded and the
	// ignored mutants stay in Site.Mutants (they have IDs, so they can be listed in source order).
	// Notices holds notices such as mistakes in directives.
	Ignored []IgnoredMutant
	Notices []Notice
	// Filtered holds the packages in which some of the created mutants were ignored by directives
	// (as when only some of the mutators are used with --mutators, the runner saves them by merging
	// into the previous entries). It does not include packages in which mutants were only left out
	// by Options.SkipFile and SkipCall.
	Filtered map[string]bool
	// Excluded holds the mutants that would have been created in the files excluded by
	// Options.SkipFile (they are neither evaluated nor shown in the results; this is for reporting
	// how many were excluded). Directives are not read for them, so mutants that a directive would
	// ignore are included too.
	Excluded []Mutant
	files    []*srcFile
	pkgs     []*Package
}

type srcFile struct {
	pkg   int // index into pkgs
	index int // number of the file in the package
	path  string
	src   []byte
	sites []*Site
	// ranges holds the edits that wrap the expressions of map ranges in _gomutator_seq (they have
	// no mutants; mapRanges). If rangesOff is set, Write does not apply them (DropMapRanges).
	ranges    []wrap
	rangesOff bool
}

// MapRanges returns the number of map ranges currently being wrapped.
func (in *Instrumenter) MapRanges() int {
	n := 0
	for _, f := range in.files {
		if !f.rangesOff {
			n += len(f.ranges)
		}
	}
	return n
}

// HasMapRanges reports whether there are map ranges that can be wrapped, also if DropMapRanges has made Write
// leave them unwrapped since.
func (in *Instrumenter) HasMapRanges() bool {
	return slices.ContainsFunc(in.files, func(f *srcFile) bool { return len(f.ranges) > 0 })
}

// DropMapRanges makes later calls to Write leave the map ranges of package pkgPath (all packages if
// empty) unwrapped. The runner uses it to remove the wrappers and build again when the build with
// them fails or when the baseline run fails only because of them. It returns nil if there was
// nothing to remove, and otherwise a function that restores the wrappers removed by this call (for
// when removing them did not help).
func (in *Instrumenter) DropMapRanges(pkgPath string) (restore func()) {
	var off []*srcFile
	for _, f := range in.files {
		if len(f.ranges) > 0 && !f.rangesOff && (pkgPath == "" || in.pkgs[f.pkg].PkgPath == pkgPath) {
			f.rangesOff = true
			off = append(off, f)
		}
	}
	if len(off) == 0 {
		return nil
	}
	return func() {
		for _, f := range off {
			f.rangesOff = false
		}
	}
}

// New examines all mutation sites in pkgs and numbers the mutants from 0. It only reads the
// original files.
func New(pkgs []*Package, opts Options) (*Instrumenter, error) {
	in := &Instrumenter{pkgs: pkgs, Filtered: map[string]bool{}}
	nextID := 0
	for pi, p := range pkgs {
		if err := checkCollisions(p); err != nil {
			return nil, err
		}
		scopeNames := map[string]int{} // to distinguish scopes with the same name (such as multiple init functions)
		for fi, f := range p.Files {
			path := p.Fset.File(f.Pos()).Name()
			// Call it for generated files too (the caller counts whether each pattern matched
			// anything).
			excluded := opts.SkipFile != nil && opts.SkipFile(path)
			if ast.IsGenerated(f) {
				continue
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			sites, err := planFile(p, f, src, &nextID, scopeNames, opts)
			if err != nil {
				return nil, fmt.Errorf("could not transform %s: %w", path, err)
			}
			if excluded {
				// Plan the file and then discard the result, so that the IDs and the numbers of
				// scopes with the same name do not depend on exclusions. Directives are not read.
				// The wrappers for map ranges stay (to vary the map order when recording infection
				// for mutants in other files).
				for _, s := range sites {
					in.Excluded = append(in.Excluded, s.Mutants...)
				}
				sites = nil
			}
			var dirs []*directive
			var notices []Notice
			if !excluded {
				dirs, notices = parseDirectives(f, p.Fset.File(f.Pos()), src)
			}
			sites, ignored, unused := ignoreSites(sites, dirs, opts.Mutators == nil)
			in.Ignored = append(in.Ignored, ignored...)
			in.Notices = append(append(in.Notices, notices...), unused...)
			// Call statements to leave out are put into Ignored, together with the callee, after
			// the directives are matched (if a directive applies, the mutant counts as ignored by
			// the directive). Directives are matched against all sites before any are left out, so
			// that a directive does not end up with no mutants to ignore. This does not make the
			// package Filtered (previous entries are not merged into the cache): logging calls are
			// left out by default, so almost every package that logs would otherwise count as only
			// partly evaluated.
			sites = slices.DeleteFunc(sites, func(s *Site) bool {
				if s.skipCall == "" {
					return false
				}
				for _, m := range s.Mutants {
					in.Ignored = append(in.Ignored, IgnoredMutant{Mutant: m, Call: s.skipCall})
				}
				return true
			})
			skip := map[int]bool{} // IDs of the mutants ignored by directives; they are not evaluated even if the site is embedded
			for _, m := range ignored {
				skip[m.ID] = true
			}
			if len(ignored) > 0 {
				in.Filtered[p.PkgPath] = true
			}
			ranges := mapRanges(p, f)
			if len(sites) == 0 && len(ranges) == 0 {
				continue
			}
			in.files = append(in.files, &srcFile{pkg: pi, index: fi, path: path, src: src, sites: sites, ranges: ranges})
			in.Sites = append(in.Sites, sites...)
			for _, s := range sites {
				// They are not removed from s.Mutants, because Write derives the range of IDs of
				// the package from s.Mutants.
				for _, m := range s.Mutants {
					if !skip[m.ID] {
						in.Mutants = append(in.Mutants, m)
					}
				}
			}
		}
	}
	// Files that have only map ranges are kept only if their package has mutants (and therefore
	// gets the runtime file).
	withSites := map[int]bool{}
	for _, f := range in.files {
		if len(f.sites) > 0 {
			withSites[f.pkg] = true
		}
	}
	in.files = slices.DeleteFunc(in.files, func(f *srcFile) bool { return !withSites[f.pkg] })
	return in, nil
}

// OldPackages returns the import paths of the packages that get the runtime file although their
// modules have a language version older than RuntimeLang, in import path order.
// The transformed files only compile if the compiler gets -lang=RuntimeLang for these packages. The
// result does not depend on which sites are embedded.
func (in *Instrumenter) OldPackages() []string {
	var paths []string
	for i, p := range in.pkgs {
		if p.oldLang() && slices.ContainsFunc(in.files, func(f *srcFile) bool { return f.pkg == i && len(f.sites) > 0 }) {
			paths = append(paths, p.PkgPath)
		}
	}
	slices.Sort(paths)
	return paths
}

// oldLang reports whether the go command compiles p with a language version older than RuntimeLang. A
// go.mod without a go line means go 1.16, whether GoVersion says so or is empty. The same goes for a
// module in vendor if vendor/modules.txt does not have its version. A package without a module is
// compiled with the version of the toolchain.
func (p *Package) oldLang() bool {
	if p.GoVersion == "" {
		return p.Module != "" || p.GoMod != ""
	}
	return version.Compare(version.Lang("go"+p.GoVersion), RuntimeLang) < 0
}

// mapRanges returns the edits that wrap the expressions of the map ranges in the file f in
// _gomutator_seq. This makes it possible to run with the map ranges in ascending and descending key
// order, while recording and with a mutant active. The following are not wrapped.
//
//   - Files whose language version is older than go1.23 (range over func is not available).
//   - Ranges whose expression is not of a map type (including type parameters).
//   - Ranges whose body contains a defer (wrapping turns the body into a function, which may add
//     allocations for the defer).
//   - Ranges whose body looks at function boundaries (seesFrame: the recover builtin and the
//     functions of runtime that look at the caller or the stack).
func mapRanges(p *Package, f *ast.File) []wrap {
	v := ""
	if p.GoVersion != "" {
		v = "go" + p.GoVersion
	}
	if p.Info != nil && p.Info.FileVersions != nil {
		if fv := p.Info.FileVersions[f]; fv != "" {
			v = fv
		}
	}
	if v == "" || version.Compare(v, mapOrderGoVersion) < 0 || p.Info == nil {
		return nil
	}
	tf := p.Fset.File(f.Pos())
	var out []wrap
	ast.Inspect(f, func(n ast.Node) bool {
		r, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		t := p.Info.TypeOf(r.X)
		if t == nil {
			return true
		}
		if _, tp := t.(*types.TypeParam); tp {
			return true
		}
		if _, isMap := t.Underlying().(*types.Map); !isMap || seesFrame(p.Info, r.Body) {
			return true
		}
		out = append(out, wrap{start: tf.Offset(r.X.Pos()), end: tf.Offset(r.X.End()), rank: rankRange, open: identSeq + "(", close: ")"})
		return true
	})
	return out
}

// seesFrame reports whether the body b, excluding the inside of function literals, looks at a
// function boundary that wrapping changes. Wrapping turns the body into a separate function (the
// yield function of range over func), so the following change their meaning.
//
//   - defer: it runs when the function that contains the body returns (and may need more
//     allocations).
//   - The recover builtin: it returns nil unless called directly by a deferred function, so it
//     would no longer recover, and the panic would escape. No panic happens in the baseline run, so
//     the fallback of unwrapMapRanges would not notice it, and the only effect would be extra
//     Killed verdicts for mutants that panic.
//   - runtime.Caller, runtime.Callers, runtime.Stack, runtime/debug.Stack, and
//     runtime/debug.PrintStack, which look at the caller or the stack: there is one more function
//     in between.
//
// Calls to these inside other functions (such as helpers that take a call depth) cannot be found
// statically, so such ranges are wrapped (if the baseline run fails because of that,
// unwrapMapRanges removes the wrappers).
func seesFrame(info *types.Info, b *ast.BlockStmt) bool {
	found := false
	ast.Inspect(b, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			found = true
		case *ast.CallExpr:
			found = found || framed(info, n.Fun)
		}
		return !found
	})
	return found
}

// framedFuncs holds the functions that look at the caller or the stack (seesFrame).
var framedFuncs = map[string]bool{
	"runtime.Caller": true, "runtime.Callers": true, "runtime.Stack": true,
	"runtime/debug.Stack": true, "runtime/debug.PrintStack": true,
}

// framed reports whether the called function fun is the recover builtin or one of framedFuncs.
func framed(info *types.Info, fun ast.Expr) bool {
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return false
	}
	switch obj := info.Uses[id].(type) {
	case *types.Builtin:
		return obj.Name() == "recover"
	case *types.Func:
		return obj.Pkg() != nil && framedFuncs[obj.Pkg().Path()+"."+obj.Name()]
	}
	return false
}

// Output describes the files written by Write.
type Output struct {
	// Overlay maps the absolute paths of the original files to the absolute paths of the
	// transformed files. It also includes the added runtime files.
	Overlay map[string]string
	files   map[string]*outFile // keyed by the normalized absolute path of the transformed file
}

type outFile struct {
	content []byte
	spans   []span
}

// span is the range [start, end) that one wrap occupies in the transformed file.
type span struct {
	start, end int
	rank       int
	site       *Site
}

// inner reports whether s is further in than b (narrower, or of the same width with a larger rank).
func (s *span) inner(b *span) bool {
	ws, wb := s.end-s.start, b.end-b.start
	return ws < wb || (ws == wb && s.rank > b.rank)
}

// Write writes files in which only the mutation sites for which include returns true are embedded
// to outDir. A package that has mutation sites gets the runtime file even if none of its sites is
// embedded. outDir must be an empty directory (so that no files of a previous write remain).
func (in *Instrumenter) Write(outDir string, include func(*Site) bool) (*Output, error) {
	out := &Output{Overlay: map[string]string{}, files: map[string]*outFile{}}
	// Range of mutant IDs of each package (for the array used by the record mode of the runtime).
	// IDs are assigned package by package, so they are contiguous.
	first, end := map[int]int{}, map[int]int{}
	for _, f := range in.files {
		for _, s := range f.sites {
			for _, m := range s.Mutants {
				if lo, ok := first[f.pkg]; !ok || m.ID < lo {
					first[f.pkg] = m.ID
				}
				end[f.pkg] = max(end[f.pkg], m.ID+1)
			}
		}
	}
	runtimeDone := map[int]bool{}
	for _, f := range in.files {
		p := in.pkgs[f.pkg]
		pkgOut := filepath.Join(outDir, fmt.Sprintf("p%d", f.pkg))
		if err := os.MkdirAll(pkgOut, 0o755); err != nil {
			return nil, err
		}
		if !runtimeDone[f.pkg] {
			runtimeDone[f.pkg] = true
			rt := filepath.Join(pkgOut, RuntimeFileName)
			if err := os.WriteFile(rt, RuntimeSource(p.Name, first[f.pkg], end[f.pkg]-first[f.pkg]), 0o644); err != nil {
				return nil, err
			}
			out.Overlay[filepath.Join(p.Dir, RuntimeFileName)] = rt
		}
		var sites []*Site
		for _, s := range f.sites {
			if include == nil || include(s) {
				sites = append(sites, s)
			}
		}
		var ranges []wrap
		if !f.rangesOff {
			ranges = f.ranges
		}
		if len(sites) == 0 && len(ranges) == 0 {
			continue
		}
		content, spans := applySites(f.src, sites, ranges)
		dst := filepath.Join(pkgOut, fmt.Sprintf("f%d_%s", f.index, filepath.Base(f.path)))
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			return nil, err
		}
		out.Overlay[f.path] = dst
		out.files[normPath(dst)] = &outFile{content: content, spans: spans}
	}
	return out, nil
}

// SiteAt returns the innermost mutation site that contains line line, column col (counted from 1,
// in bytes) of the transformed file file. file may be the path of either the transformed file or
// the original file. It returns nil if there is none.
func (o *Output) SiteAt(file string, line, col int) *Site {
	f, ok := o.files[normPath(file)]
	if !ok {
		dst, ok2 := o.Overlay[file]
		if !ok2 {
			for k, v := range o.Overlay {
				if normPath(k) == normPath(file) {
					dst, ok2 = v, true
					break
				}
			}
		}
		if !ok2 {
			return nil
		}
		if f, ok = o.files[normPath(dst)]; !ok {
			return nil
		}
	}
	off := offsetOf(f.content, line, col)
	if off < 0 {
		return nil
	}
	var best *span
	for i := range f.spans {
		sp := &f.spans[i]
		if sp.start <= off && off < sp.end && (best == nil || sp.inner(best)) {
			best = sp
		}
	}
	if best == nil {
		return nil
	}
	return best.site
}

// offsetOf returns the byte offset of line line, column col, or -1 if it is out of range.
func offsetOf(content []byte, line, col int) int {
	if line < 1 || col < 1 {
		return -1
	}
	off := 0
	for l := 1; l < line; l++ {
		i := bytes.IndexByte(content[off:], '\n')
		if i < 0 {
			return -1
		}
		off += i + 1
	}
	off += col - 1
	if off > len(content) {
		return -1
	}
	return off
}

func normPath(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// Result is the result of Instrument.
type Result struct {
	Mutants []Mutant
	Overlay map[string]string
}

// Instrument writes files in which all mutants of pkgs are embedded to outDir. It is the same as
// calling New and then Write.
func Instrument(pkgs []*Package, outDir string, opts Options) (*Result, error) {
	in, err := New(pkgs, opts)
	if err != nil {
		return nil, err
	}
	out, err := in.Write(outDir, nil)
	if err != nil {
		return nil, err
	}
	return &Result{Mutants: in.Mutants, Overlay: out.Overlay}, nil
}

// WriteOverlay writes the JSON to pass to -overlay of go build to path.
func WriteOverlay(path string, overlay map[string]string) error {
	b, err := json.MarshalIndent(struct{ Replace map[string]string }{overlay}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// checkCollisions checks that the name and the identifiers of the runtime file do not collide with
// those of the target package. Collisions in test files are not checked here (they show up as a
// build failure).
func checkCollisions(p *Package) error {
	rt := filepath.Join(p.Dir, RuntimeFileName)
	if _, err := os.Stat(rt); err == nil {
		return fmt.Errorf("%s already contains %s, so the runtime file cannot be added", p.Dir, RuntimeFileName)
	}
	for _, name := range runtimeIdents {
		if p.Types.Scope().Lookup(name) != nil {
			return fmt.Errorf("package %s already declares the identifier %s, so mutants cannot be embedded", p.PkgPath, name)
		}
	}
	return nil
}

// planFile examines the places in the file f where mutants can be embedded and returns a list of
// Sites with IDs assigned.
//
// Each mutant gets its MutantKey, which does not contain line and column numbers, and the ScopeHash
// of the scope (top-level declaration) that contains it. scopeNames counts the uses of each scope
// name in the package.
func planFile(p *Package, f *ast.File, src []byte, nextID *int, scopeNames map[string]int, opts Options) ([]*Site, error) {
	tf := p.Fset.File(f.Pos())
	if tf.Size() != len(src) {
		return nil, fmt.Errorf("the file size differs from when it was parsed")
	}
	var sites []*Site
	for _, sc := range identity.Scopes(f) {
		scopeNames[sc.Name]++
		if n := scopeNames[sc.Name]; n > 1 {
			sc.Name = fmt.Sprintf("%s#%d", sc.Name, n)
		}
		sites = append(sites, planScope(p, tf, src, sc, nextID, opts)...)
	}
	return sites, nil
}

// planner examines the places to embed within one scope.
type planner struct {
	p      *Package
	tf     *token.File
	src    []byte
	sc     identity.Scope
	paths  map[ast.Node]string
	nextID *int
	opts   Options
	sites  []*Site
	funcs  []*ast.FuncType // signatures of the enclosing functions (including function literals), innermost last
	// harmless holds the relations between the operands of a comparison that never occur, or for
	// which its result makes no difference, because of the statement that it controls (clamp and
	// countingLoop).
	harmless map[*ast.BinaryExpr]int
	shared   map[*types.Var]bool // sharedVars of the scope; nil until it is needed (private)
}

// planScope examines the places to embed within the scope sc.
func planScope(p *Package, tf *token.File, src []byte, sc identity.Scope, nextID *int, opts Options) []*Site {
	pl := &planner{p: p, tf: tf, src: src, sc: sc, paths: identity.Paths(sc.Node), nextID: nextID, opts: opts, harmless: map[*ast.BinaryExpr]int{}}
	var stack []ast.Node
	ast.Inspect(sc.Node, func(n ast.Node) bool {
		if n == nil {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			switch top.(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				pl.funcs = pl.funcs[:len(pl.funcs)-1]
			}
			return true
		}
		stack = append(stack, n)
		switch n := n.(type) {
		case *ast.FuncDecl:
			pl.funcs = append(pl.funcs, n.Type)
		case *ast.FuncLit:
			pl.funcs = append(pl.funcs, n.Type)
		case *ast.BlockStmt:
			pl.stmts(n.List)
		case *ast.CaseClause:
			pl.stmts(n.Body)
		case *ast.CommClause:
			pl.stmts(n.Body)
		case *ast.IfStmt:
			pl.clamp(n)
			pl.cond(n.Cond)
		case *ast.ForStmt:
			if n.Cond != nil {
				pl.countingLoop(n)
				pl.cond(n.Cond)
			}
		case *ast.AssignStmt:
			pl.assign(n)
		case *ast.ReturnStmt:
			pl.zero(n)
		case *ast.BinaryExpr:
			pl.binary(n)
			pl.logic(n)
		case *ast.UnaryExpr:
			pl.not(n)
		}
		return true
	})
	return pl.sites
}

// add creates and appends a Site whose mutants have IDs assigned. node is the node used for the AST
// path in MutantKey and for the position, pos is the position used for coverage and display, [pos,
// end) is the range that reports show as replaced (operator, condition, statement, or return), and
// [from, to] is the range used for --since.
func (pl *planner) add(node ast.Node, pos, end token.Pos, from, to token.Pos, mutator string, pairs [][2]string, wraps []wrap) *Site {
	s := &Site{ID: *pl.nextID, PkgPath: pl.p.PkgPath, File: pl.tf.Name(), wraps: wraps}
	position, endPosition := pl.tf.PositionFor(pos, false), pl.tf.PositionFor(end, false)
	for _, pr := range pairs {
		s.Mutants = append(s.Mutants, Mutant{
			ID:          *pl.nextID,
			Site:        s.ID,
			Key:         identity.MutantKey(pl.p.PkgPath, pl.sc.Name, pl.paths[node], mutator, pr[0], pr[1]),
			Scope:       pl.sc.Name,
			ScopeHash:   pl.sc.Hash,
			PkgPath:     pl.p.PkgPath,
			File:        pl.tf.Name(),
			Pos:         position,
			End:         endPosition,
			StartLine:   pl.tf.Line(from),
			EndLine:     pl.tf.Line(to),
			Mutator:     mutator,
			Original:    pr[0],
			Replacement: pr[1],
		})
		*pl.nextID++
	}
	pl.sites = append(pl.sites, s)
	return s
}

func (pl *planner) off(pos token.Pos) int { return pl.tf.Offset(pos) }

// opEndPos returns the position just after the operator op that starts at pos.
func opEndPos(pos token.Pos, op token.Token) token.Pos { return pos + token.Pos(len(op.String())) }

// binary examines comparisons (ROR) and arithmetic expressions (AOR). A comparison of ordered types
// is wrapped as _gomutator_cmp(id, op, a , b), and any other == or != becomes ((a == b) !=
// _gomutator_on(id)). Where the result of a comparison of ordered types is used as a named bool
// type, it becomes (_gomutator_cmp(id, op, a , b) == (0 == 0)) to turn the result back into an
// untyped bool (srcTrue).
func (pl *planner) binary(e *ast.BinaryExpr) {
	start, end := pl.off(e.X.Pos()), pl.off(e.Y.End())
	opOff := pl.off(e.OpPos)
	opEnd := opOff + len(e.Op.String())
	if pl.opts.use(mutators.RORName) {
		if ms, kind := mutators.ROR(e, pl.p.Info); len(ms) > 0 {
			pairs, holds := make([][2]string, len(ms)), make([]int, len(ms))
			for i, m := range ms {
				pairs[i] = [2]string{m.Original.String(), m.Replacement.String()}
				holds[i] = relationsOf(m.Replacement)
			}
			id := *pl.nextID
			w := wrap{
				start: start, end: end, hasOp: true, opOff: opOff, opEnd: opEnd, rank: rankCmp,
				open: fmt.Sprintf("%s(%d, %d, ", identCmp, id, mutators.OpIndex(e.Op)), close: ")",
			}
			switch {
			case kind == mutators.ROREquality:
				// Evaluate the original comparison in place and invert the result if the mutant is
				// active. The types of the operands and the order of evaluation stay the same, and
				// the result is an untyped bool, so this compiles even where a named bool type is
				// expected.
				w = wrap{start: start, end: end, rank: rankCmp, open: "((", close: fmt.Sprintf(") != %s(%d))", identOn, id)}
			case !mutators.ResultIsBool(pl.p.Info.TypeOf(e)):
				// The result is used as a named bool type (type MyBool bool). Compare the result of
				// the helper, which returns bool, with true to turn it back into an untyped bool
				// (the result of a comparison is an untyped bool).
				w.open = "(" + w.open
				w.close = ") == " + srcTrue + ")"
			}
			s := pl.add(e, e.OpPos, opEndPos(e.OpPos, e.Op), e.X.Pos(), e.Y.End(), mutators.RORName, pairs, []wrap{w})
			if kind == mutators.ROROrdered {
				pl.markEquivalent(s, e, holds...)
			}
			return
		}
	}
	if pl.opts.use(mutators.AORName) {
		if m, kind, ok := mutators.AOR(e, pl.p.Info); ok {
			helper := identIArith
			if kind == mutators.ArithFloat {
				helper = identFArith
			}
			id := *pl.nextID
			pl.add(e, e.OpPos, opEndPos(e.OpPos, e.Op), e.X.Pos(), e.Y.End(), mutators.AORName, [][2]string{{m.Original.String(), m.Replacement.String()}}, []wrap{{
				start: start, end: end, hasOp: true, opOff: opOff, opEnd: opEnd, rank: rankArith,
				open: fmt.Sprintf("%s(%d, %d, ", helper, id, mutators.ArithIndex(e.Op)), close: ")",
			}})
		}
	}
}

// assign examines the places where the operator of an assignment operator statement (such as x +=
// y) can be replaced (AOR). It turns x += y into _gomutator_iassign(id, op, &x , y). Because the
// address of the left-hand side is passed, its indexes and pointer indirections are evaluated only
// once. The call can appear as a statement and also as the post statement of a for or the init
// statement of an if.
func (pl *planner) assign(s *ast.AssignStmt) {
	if !pl.opts.use(mutators.AORName) {
		return
	}
	m, kind, ok := mutators.AORAssign(s, pl.p.Info)
	if !ok {
		return
	}
	helper := identIAssign
	if kind == mutators.ArithFloat {
		helper = identFAssign
	}
	op, _ := mutators.AssignOp(s.Tok)
	opOff := pl.off(s.TokPos)
	id := *pl.nextID
	pl.add(s, s.TokPos, opEndPos(s.TokPos, s.Tok), s.Pos(), s.End(), mutators.AORName, [][2]string{{m.Original.String(), m.Replacement.String()}}, []wrap{{
		start: pl.off(s.Pos()), end: pl.off(s.End()), hasOp: true, opOff: opOff, opEnd: opOff + len(s.Tok.String()), rank: rankArith,
		open: fmt.Sprintf("%s(%d, %d, &", helper, id, mutators.ArithIndex(op)), close: ")",
	}})
}

// logic examines the logical operators that can be replaced (LOR). It turns a && b into
//
//	_gomutator_logic(id, (0 == 0), _gomutator_left(id, a) && _gomutator_flip(id, b))
//
// and a || b into the same with (0 != 0), which is false, and ||. The operator stays in the source,
// so b is evaluated only if a does not decide the result. If the mutant is active, both operands and
// the result are inverted. That is the replacement by De Morgan's laws, also in which operands are
// evaluated: !(!a && !b) is a || b, and it skips b if a is true.
//
// So for any a, only one of the original and the mutant evaluates b. If that can make a difference
// apart from the result (it is not mutators.Skippable), a is wrapped in _gomutator_not instead of
// _gomutator_left. It does the same, but the mutant is infected as soon as a has been evaluated,
// before b can panic or end the test.
func (pl *planner) logic(e *ast.BinaryExpr) {
	if !pl.opts.use(mutators.LORName) {
		return
	}
	m, ok := mutators.LOR(e, pl.p.Info)
	if !ok {
		return
	}
	id := *pl.nextID
	same := srcFalse
	if e.Op == token.LAND {
		same = srcTrue
	}
	left := identLeft
	if !mutators.Skippable(e.Y, pl.p.Info) {
		left = identNot
	}
	pl.add(e, e.OpPos, opEndPos(e.OpPos, e.Op), e.X.Pos(), e.Y.End(), mutators.LORName, [][2]string{{m.Original.String(), m.Replacement.String()}}, []wrap{
		pl.boolWrap(e, rankLogic, fmt.Sprintf("%s(%d, %s, ", identLogic, id, same)),
		pl.boolWrap(e.X, rankOperand, fmt.Sprintf("%s(%d, ", left, id)),
		pl.boolWrap(e.Y, rankOperand, fmt.Sprintf("%s(%d, ", identFlip, id)),
	})
}

// not examines the places where a ! can be deleted (NOT). It turns !x into !_gomutator_not(id, x),
// which inverts x if the mutant is active.
func (pl *planner) not(e *ast.UnaryExpr) {
	if !pl.opts.use(mutators.NotName) || !mutators.NotTarget(e, pl.p.Info) {
		return
	}
	pl.add(e, e.OpPos, opEndPos(e.OpPos, e.Op), e.Pos(), e.End(), mutators.NotName, [][2]string{{e.Op.String(), "deleted"}}, []wrap{
		pl.boolWrap(e.X, rankOperand, fmt.Sprintf("%s(%d, ", identNot, *pl.nextID)),
	})
}

// boolWrap returns the wrap of the boolean expression e in the call that starts with open, of a
// helper that returns the type of its argument. If e is an untyped bool, the result, which is a
// bool, is compared with true to turn it back into one, because e may be used as a named bool type
// (mutators.UntypedBool).
func (pl *planner) boolWrap(e ast.Expr, rank int, open string) wrap {
	w := wrap{start: pl.off(e.Pos()), end: pl.off(e.End()), rank: rank, open: open, close: ")"}
	if mutators.UntypedBool(e, pl.p.Info) {
		w.open, w.close = "("+open, ") == "+srcTrue+")"
	}
	return w
}

// cond examines the places where the condition of an if or for can be made true and false (COND).
func (pl *planner) cond(c ast.Expr) {
	if !pl.opts.use(mutators.CondName) || !mutators.CondTarget(c, pl.p.Info) {
		return
	}
	id := *pl.nextID
	s := pl.add(c, c.Pos(), c.End(), c.Pos(), c.End(), mutators.CondName, [][2]string{{"condition", "true"}, {"condition", "false"}}, []wrap{{
		start: pl.off(c.Pos()), end: pl.off(c.End()), rank: rankOuter,
		open: fmt.Sprintf("%s(%d, ", identCond, id), close: ")",
	}})
	pl.markCond(s, c)
}

// stmts examines the places where a statement listed in a block or case body can be deleted (STMT).
// The statement is wrapped as if _gomutator_on(id) {} else { original statement }. No closure is
// used.
func (pl *planner) stmts(list []ast.Stmt) {
	if !pl.opts.use(mutators.StmtName) {
		return
	}
	for _, s := range list {
		if !mutators.StmtTarget(s, pl.p.Info) {
			continue
		}
		id := *pl.nextID
		site := pl.add(s, s.Pos(), s.End(), s.Pos(), s.End(), mutators.StmtName, [][2]string{{"statement", "deleted"}}, []wrap{{
			start: pl.off(s.Pos()), end: pl.off(s.End()), rank: rankStmt,
			open: fmt.Sprintf("if %s(%d) {} else { ", identOn, id), close: " }",
		}})
		// Create a site and assign IDs for calls to be left out too, so that the IDs of other
		// mutants do not depend on what is left out. A call is not left out if its receiver or
		// arguments contain something that may have side effects (a function call or a channel
		// receive), because deleting the statement would also remove those side effects, which
		// tests can detect.
		if es, ok := s.(*ast.ExprStmt); ok && pl.opts.SkipCall != nil {
			if call, ok := ast.Unparen(es.X).(*ast.CallExpr); ok {
				if f := mutators.Callee(call, pl.p.Info); f != nil && pl.opts.SkipCall(f) && mutators.PureOperands(call, pl.p.Info) {
					site.skipCall = mutators.CallName(f)
				}
			}
		}
	}
}

// zero examines the places where all results of a return can be made zero values (ZERO).
//
// The type of the zero value is not inferred from the expression. Instead, the result type in the
// signature of the enclosing function is written explicitly. With inference, return 1 (with a
// float64 result) would be a type mismatch, and a function that returns error but returns a pointer
// of a concrete type would return a non-nil error. Bare returns with named results, returns of a
// single call with multiple values, and returns whose values are already all zero are excluded.
func (pl *planner) zero(r *ast.ReturnStmt) {
	if !pl.opts.use(mutators.ZeroName) || len(r.Results) == 0 || len(pl.funcs) == 0 {
		return
	}
	ft := pl.funcs[len(pl.funcs)-1]
	if ft.Results == nil {
		return
	}
	var typs []string
	for _, f := range ft.Results.List {
		t := string(pl.src[pl.off(f.Type.Pos()):pl.off(f.Type.End())])
		n := max(len(f.Names), 1)
		for range n {
			typs = append(typs, t)
		}
	}
	if len(typs) != len(r.Results) {
		return
	}
	allZero := true
	for _, e := range r.Results {
		if !mutators.IsZeroValue(e, pl.p.Info) {
			allZero = false
		}
	}
	if allZero {
		return
	}
	id := *pl.nextID
	var wraps []wrap
	helper := identZero
	for i, e := range r.Results {
		wraps = append(wraps, wrap{
			start: pl.off(e.Pos()), end: pl.off(e.End()), rank: rankOuter,
			open: fmt.Sprintf("%s[%s](%d, ", helper, typs[i], id), close: ")",
		})
		helper = identZeroAlso // the return is one site, so only the first result counts as a hit
	}
	pl.add(r, r.Pos(), r.End(), r.Pos(), r.End(), mutators.ZeroName, [][2]string{{"return", "zero value"}}, wraps)
}

// edit is an insertion or a replacement at the byte offset off.
type edit struct {
	off, end int // range to replace: [off, end); off == end for an insertion
	text     string
	// Values for ordering insertions at the same position. Closing parentheses come first and
	// opening parentheses last. When nested, the outer opening parenthesis comes first and the
	// outer closing parenthesis last.
	order int
	w     *wrap
	site  *Site
	kind  int // editOpen, editOp, or editClose
}

const (
	editOpen = iota
	editOp
	editClose
)

// applySites returns the source with sites and extra (wraps without mutants, for map ranges)
// applied, and the ranges that the wraps of each Site occupy in the transformed source. The edits
// are only insertions into and replacements of the original bytes and add no newlines, so line
// numbers do not change.
func applySites(src []byte, sites []*Site, extra []wrap) ([]byte, []span) {
	var edits []edit
	type group struct {
		site  *Site // nil for extra (not added to spans)
		wraps []wrap
	}
	groups := make([]group, 0, len(sites)+1)
	for _, s := range sites {
		groups = append(groups, group{s, s.wraps})
	}
	groups = append(groups, group{nil, extra})
	for _, g := range groups {
		site := g.site
		for i := range g.wraps {
			w := &g.wraps[i]
			// Wider ones are further out; for the same width, those with a smaller rank are.
			outer := (1<<30-(w.end-w.start))*8 + w.rank
			edits = append(edits,
				edit{off: w.start, end: w.start, text: w.open, order: outer, w: w, site: site, kind: editOpen},
				edit{off: w.end, end: w.end, text: w.close, order: -outer, w: w, site: site, kind: editClose},
			)
			if w.hasOp {
				edits = append(edits, edit{off: w.opOff, end: w.opEnd, text: ",", w: w, site: site, kind: editOp})
			}
		}
	}
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].off != edits[j].off {
			return edits[i].off < edits[j].off
		}
		return edits[i].order < edits[j].order
	})
	var buf bytes.Buffer
	last := 0
	starts := map[*wrap]int{}
	var spans []span
	for _, e := range edits {
		buf.Write(src[last:e.off])
		if e.kind == editOpen {
			starts[e.w] = buf.Len()
		}
		buf.WriteString(e.text)
		if e.kind == editClose && e.site != nil {
			spans = append(spans, span{start: starts[e.w], end: buf.Len(), rank: e.w.rank, site: e.site})
		}
		last = e.end
	}
	buf.Write(src[last:])
	return buf.Bytes(), spans
}
