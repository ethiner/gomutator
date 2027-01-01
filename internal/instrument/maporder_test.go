package instrument

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mapRangeSrc is a package with ranges that are wrapped and ranges that are not. x < 0 is a
// mutation site (so that the file is kept).
const mapRangeSrc = `package p

type M map[string]int

func F(m map[int]int, n M, s []int, a [2]int) (x int) {
	for k, v := range m {
		x += k * v
	}
	for k := range n {
		x += len(k)
	}
	for range m {
		x++
	}
	for _, v := range s {
		x += v
	}
	for range a {
	}
	for k := range m {
		defer func() { x += k }()
	}
	for k := range m {
		func() { defer func() {}() }()
		x += k
	}
	if x < 0 {
		return 0
	}
	return x
}

func G[K comparable, V any, MM ~map[K]V](mm MM, m2 map[K]V) int {
	n := 0
	for range mm {
		n++
	}
	for range m2 {
		n++
	}
	return n
}

func H(m map[int]int) func() int {
	return func() int {
		n := 0
		for k := range m {
			n += k
		}
		return n
	}
}
`

// TestMapRanges checks that, in files whose language version is go1.23 or later, only the
// expressions of map ranges are wrapped in _gomutator_seq. Ranges over slices, arrays and type
// parameters, and ranges with a defer in the body, are not wrapped (a defer inside a function
// literal does not count). Nothing is wrapped after DropMapRanges. The wrapped source type-checks
// together with the runtime file.
func TestMapRanges(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, mapRangeSrc)
	orig := filepath.Join(dir, "p.go")
	var out *Output
	write := func(in *Instrumenter) string {
		t.Helper()
		var err error
		out, err = in.Write(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		src, err := os.ReadFile(out.Overlay[orig])
		if err != nil {
			t.Fatal(err)
		}
		rt, err := os.ReadFile(out.Overlay[filepath.Join(dir, RuntimeFileName)])
		if err != nil {
			t.Fatal(err)
		}
		typeCheck(t, map[string][]byte{"p.go": src, RuntimeFileName: rt})
		return string(src)
	}

	p.GoVersion = "1.22"
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if n := in.MapRanges(); n != 0 {
		t.Errorf("got %d wrapped ranges with go 1.22, want 0", n)
	}
	if in.HasMapRanges() {
		t.Error("HasMapRanges = true with go 1.22, want false")
	}
	if src := write(in); strings.Contains(src, identSeq) {
		t.Errorf("ranges are wrapped with go 1.22:\n%s", src)
	}

	p.GoVersion = "1.23"
	in, err = New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if n := in.MapRanges(); n != 6 {
		t.Errorf("got %d wrapped ranges, want 6", n)
	}
	src := write(in)
	for _, want := range []string{
		"for k, v := range _gomutator_seq(m) {",
		"for k := range _gomutator_seq(n) {",
		"for range _gomutator_seq(m) {",
		"for _, v := range s {",
		"for range a {",
		"for k := range m {\n\t\tdefer",
		"for k := range _gomutator_seq(m) {\n\t\tfunc()",
		"for range mm {",
		"for range _gomutator_seq(m2) {",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the transformed source does not contain %q:\n%s", want, src)
		}
	}
	// Line numbers do not change.
	if strings.Count(src, "\n") != strings.Count(mapRangeSrc, "\n") {
		t.Errorf("the number of lines changed")
	}
	// Mutation sites can still be looked up when there are wraps, and the position of a wrap is not
	// a mutation site.
	lines := strings.Split(src, "\n")
	if s := out.SiteAt(out.Overlay[orig], 27, strings.Index(lines[26], "x ")+1); s == nil {
		t.Errorf("no site found for x < 0: %q", lines[26])
	}
	if s := out.SiteAt(out.Overlay[orig], 6, strings.Index(lines[5], identSeq)+1); s != nil {
		t.Errorf("the position of a wrap resolves to mutation site %d", s.ID)
	}

	if in.DropMapRanges("example.com/other") != nil || in.MapRanges() != 6 {
		t.Errorf("unwrapping another package left this package with %d wraps", in.MapRanges())
	}
	restore := in.DropMapRanges("example.com/p")
	if restore == nil || in.MapRanges() != 0 || in.DropMapRanges("") != nil {
		t.Fatalf("the ranges were not unwrapped (%d left)", in.MapRanges())
	}
	if !in.HasMapRanges() {
		t.Error("HasMapRanges = false after unwrapping, want true (a binary built before may still have them)")
	}
	if src := write(in); strings.Contains(src, identSeq+"(") {
		t.Errorf("ranges are still wrapped after unwrapping:\n%s", src)
	}
	// A position inside a wrap points to the mutation site around the wrap (the zero value of the
	// function literal that H returns). If wraps counted as ranges, the innermost range would be a
	// wrap without a site, and the site could not be looked up from the position of a build error.
	all, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	allLines := strings.Split(write(all), "\n")
	ln := slices.IndexFunc(allLines, func(l string) bool {
		return strings.Contains(l, "range _gomutator_seq(m) {") && strings.HasPrefix(l, "\t\t")
	})
	if ln < 0 {
		t.Fatalf("no wrap found in H")
	}
	if s := out.SiteAt(out.Overlay[orig], ln+1, strings.Index(allLines[ln], identSeq)+1); s == nil {
		t.Errorf("no enclosing site found for a position inside a wrap: %q", allLines[ln])
	}
	// The wraps can be restored when unwrapping did not help.
	restore()
	if in.MapRanges() != 6 || !strings.Contains(write(in), "range _gomutator_seq(m2)") {
		t.Errorf("got %d wraps after restoring them", in.MapRanges())
	}
}

// mapOrderProgram is a main that prints the orders in which _gomutator_seq iterates, one per line.
const mapOrderProgram = `package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

type key struct {
	a int8
	b string
}

type M map[int]string

func sum(m map[int]int) int {
	n := 0
	for k, v := range _gomutator_seq(m) {
		n += k * v
	}
	return n
}

// longest has a range with a large body, break, continue and return, and string keys.
func longest(m map[string]int, limit int) (string, int) {
	best, n := "", 0
	for k, v := range _gomutator_seq(m) {
		if v < 0 {
			continue
		}
		if len(k) > limit {
			return k, -1
		}
		if len(k) > len(best) || len(k) == len(best) && k < best {
			best = k
		}
		n += v
		if n > 1000 {
			break
		}
	}
	return best, n
}

func structKeys(m map[key]int) int {
	n := 0
	for k, v := range _gomutator_seq(m) {
		n += int(k.a) + len(k.b) + v
	}
	return n
}

func line(parts ...any) string { return strings.TrimSpace(fmt.Sprintln(parts...)) }

func main() {
	ints := map[int]bool{}
	for i := 0; i < 13; i++ {
		ints[(i*7)%13-4] = true
	}
	var s []any
	for k := range _gomutator_seq(ints) {
		s = append(s, k)
	}
	fmt.Println("ints", line(s...))

	s = nil
	for k, v := range _gomutator_seq(M{2: "b", 1: "a", 3: "c"}) {
		s = append(s, fmt.Sprint(k, v))
	}
	fmt.Println("named", line(s...))

	s = nil
	for k := range _gomutator_seq(map[key]int{{1, "b"}: 0, {1, "a"}: 0, {-1, "z"}: 0}) {
		s = append(s, fmt.Sprint(k.a, k.b))
	}
	fmt.Println("struct", line(s...))

	s = nil
	for k := range _gomutator_seq(map[any]int{nil: 0, 2: 0, 1: 0, "x": 0}) {
		s = append(s, fmt.Sprint(k))
	}
	fmt.Println("any", line(s...))

	fl := map[float64]int{1: 1, math.NaN(): 2, -2: 3}
	fl[math.NaN()] = 4
	s = nil
	for k, v := range _gomutator_seq(fl) {
		s = append(s, fmt.Sprint(k, v))
	}
	fmt.Println("float", line(s...))

	m := map[int]int{1: 1, 2: 2, 3: 3, 4: 4, 5: 5}
	s = nil
	for k, v := range _gomutator_seq(m) {
		if k == 1 {
			delete(m, 3)
			m[2] = 20
		}
		s = append(s, fmt.Sprint(k, v))
		if k == 4 {
			break
		}
	}
	fmt.Println("edit", line(s...))

	m = map[int]int{1: 2, 3: 4}
	ms := map[string]int{"ab": 1, "c": 2, "def": 3}
	mk := map[key]int{{1, "a"}: 1, {2, "b"}: 2}
	fmt.Println("allocs", testing.AllocsPerRun(100, func() { sum(m) }), testing.AllocsPerRun(100, func() { longest(ms, 10) }),
		testing.AllocsPerRun(100, func() { structKeys(mk) }))
}
`

// TestMapOrderRuntime checks that _gomutator_seq iterates over a map as is without the environment
// variable EnvMapOrder, in ascending key order with asc, and in descending key order with desc. The
// cases are integer keys, a named map type, struct keys, interface keys (including nil) and
// floating-point keys including NaN. Keys deleted during the iteration are skipped, and values
// overwritten during it are seen with their new value. It is the same with a mutant active, as in a launch that
// evaluates one.
func TestMapOrderRuntime(t *testing.T) {
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":        "module example.com/order\n\ngo 1.23\n",
		RuntimeFileName: string(RuntimeSource("main", 0, 1)),
		"main.go":       mapOrderProgram,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "order.exe")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	run := func(order, active string) map[string]string {
		t.Helper()
		cmd := exec.Command(bin)
		// Do not inherit the variables of an outer gomutator (in a recording pass of gomutator run
		// on itself, inheriting the outer GOMUTATOR_MAPORDER made the natural-order lines come out
		// sorted, and the test failed).
		for _, kv := range os.Environ() {
			if name, _, _ := strings.Cut(kv, "="); !strings.EqualFold(name, EnvMapOrder) && !strings.EqualFold(name, EnvRecord) &&
				!strings.EqualFold(name, EnvActive) {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		if order != "" {
			cmd.Env = append(cmd.Env, EnvMapOrder+"="+order)
		}
		if active != "" {
			cmd.Env = append(cmd.Env, EnvActive+"="+active)
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("run (order %s, mutant %s): %v", order, active, err)
		}
		got := map[string]string{}
		for _, l := range strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n") {
			name, rest, _ := strings.Cut(l, " ")
			got[name] = rest
		}
		return got
	}
	want := map[string]map[string]string{
		"asc": {
			"ints":   "-4 -3 -2 -1 0 1 2 3 4 5 6 7 8",
			"named":  "1a 2b 3c",
			"struct": "-1z 1a 1b",
			"any":    "<nil> 1 2 x",
			"float":  "NaN NaN -2 3 1 1", // the two NaNs come in copy order (unspecified), so compare without their values
			"edit":   "1 1 2 20 4 4",
		},
		"desc": {
			"ints":   "8 7 6 5 4 3 2 1 0 -1 -2 -3 -4",
			"named":  "3c 2b 1a",
			"struct": "1b 1a -1z",
			"any":    "x 2 1 <nil>",
			"float":  "1 1 -2 3 NaN NaN",
			"edit":   "5 5 4 4",
		},
	}
	for _, order := range []string{"asc", "desc"} {
		for _, active := range []string{"", "0"} {
			got := run(order, active)
			got["float"] = strings.NewReplacer("NaN 2", "NaN", "NaN 4", "NaN").Replace(got["float"])
			for name, w := range want[order] {
				if got[name] != w {
					t.Errorf("%s, mutant %q: %s = %q, want %q", order, active, name, got[name], w)
				}
			}
		}
	}
	// The natural order is not sorted, but it visits the same keys.
	got := run("", "")
	fields := strings.Fields(got["ints"])
	if len(fields) != 13 || got["named"] == "" {
		t.Errorf("natural order: %v", got)
	}
	// In natural order a wrapped range adds no allocations (_gomutator_seq and the function it
	// returns are inlined).
	if got["allocs"] != "0 0 0" {
		t.Errorf("allocations per wrapped range in natural order = %s, want 0", got["allocs"])
	}
}

// mapVisitProgram is a main that iterates over wrapped map ranges only when its argument is range
// (twice, and also in a child process).
const mapVisitProgram = `package main

import (
	"os"
	"os/exec"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "child" {
		for range _gomutator_seq(map[int]int{1: 1}) {
		}
		return
	}
	_gomutator_on(5) // writes one infection line (to check that it appears next to the map lines)
	if len(os.Args) > 1 && os.Args[1] == "range" {
		for range _gomutator_seq(map[int]int{1: 1, 2: 2}) {
		}
		for range _gomutator_seq(map[string]bool{"a": true}) {
		}
		cmd := exec.Command(os.Args[0], "child")
		cmd.Env = os.Environ()
		if err := cmd.Run(); err != nil {
			panic(err)
		}
	}
}
`

// TestRecordMapRange checks that, in record mode, only a test that iterates over a wrapped map
// range writes the map line to the recording file, and only once per process (next to the lines
// with infected IDs; the runner skips the passes that vary the map order if neither of the two
// natural-order passes has a map line).
func TestRecordMapRange(t *testing.T) {
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":        "module example.com/visit\n\ngo 1.23\n",
		RuntimeFileName: string(RuntimeSource("main", 0, 10)),
		"main.go":       mapVisitProgram,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "visit.exe")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	run := func(arg, order string) string {
		t.Helper()
		rec := filepath.Join(t.TempDir(), "rec.txt")
		cmd := exec.Command(bin, arg)
		for _, kv := range os.Environ() {
			if name, _, _ := strings.Cut(kv, "="); !strings.EqualFold(name, EnvMapOrder) && !strings.EqualFold(name, EnvRecord) &&
				!strings.EqualFold(name, EnvActive) {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(cmd.Env, EnvRecord+"="+rec)
		if order != "" {
			cmd.Env = append(cmd.Env, EnvMapOrder+"="+order)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %s: %v\n%s", arg, order, err, out)
		}
		b, err := os.ReadFile(rec)
		if err != nil {
			t.Fatal(err)
		}
		lines := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(b)), "\n"), func(l string) bool { return strings.HasPrefix(l, "hit ") })
		slices.Sort(lines)
		return strings.Join(lines, " ")
	}
	for _, tc := range []struct{ arg, order, want string }{
		// Two processes, the parent and the child, write it once each.
		{"range", "", "5 map map"},
		{"range", "asc", "5 map map"},
		{"none", "", "5"},
		{"none", "desc", "5"},
	} {
		if got := run(tc.arg, tc.order); got != tc.want {
			t.Errorf("%s (order %q): recorded %q, want %q", tc.arg, tc.order, got, tc.want)
		}
	}
}

// frameSrc is a package with map ranges whose body looks at function boundaries. x < 0 is a
// mutation site.
const frameSrc = `package p

import (
	"runtime"
	"runtime/debug"
)

func R(m map[int]int) (x int) {
	defer func() {
		for k := range m {
			if e := recover(); e != nil {
				x = k
			}
		}
	}()
	for k := range m {
		_, _, line, _ := runtime.Caller(0)
		x += k + line
	}
	for k := range m {
		pcs := make([]uintptr, 4)
		x += k + runtime.Callers(0, pcs)
	}
	for k := range m {
		x += k + len(debug.Stack())
	}
	for k := range m {
		x += k + max(runtime.Stack(nil, false), len(make([]int, 1))) // the call in the later argument must not clear the mark already found
	}
	for k := range m {
		debug.PrintStack()
		x += k
	}
	for k := range m {
		func() { _ = recover() }()
		x += k + len(runtime.GOOS)
	}
	if x < 0 {
		return 0
	}
	return x
}
`

// TestMapRangesFrame checks that map ranges whose body (outside function literals) looks at
// function boundaries are not wrapped. These are the built-in recover (it returns nil unless the
// deferred function calls it directly) and the functions that look at the caller or the stack:
// runtime.Caller, runtime.Callers, runtime.Stack, runtime/debug.Stack and runtime/debug.PrintStack.
// A recover inside a function literal and other names in runtime do not count.
func TestMapRangesFrame(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, frameSrc)
	p.GoVersion = "1.23"
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if n := in.MapRanges(); n != 1 {
		t.Errorf("got %d wrapped ranges, want 1 (only the one with recover inside a function literal)", n)
	}
}
