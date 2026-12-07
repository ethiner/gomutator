package instrument

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mapRangeSrc は、包む range と包まない range を並べたパッケージです。x < 0 はミュータントの場所(ファイルを残すため)。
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

// TestMapRanges は、言語のバージョンが go1.23 以上のファイルで、map の range の式だけを _gomutator_seq で包むことを
// 確かめます。スライス、配列、型パラメーターの range と、本体に defer がある range は包みません(関数リテラルの中の
// defer は数えない)。DropMapRanges のあとは包みません。包んだソースは、ランタイムファイルと合わせて型検査を通ります。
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
		t.Errorf("go 1.22 で包んだ range = %d, want 0", n)
	}
	if src := write(in); strings.Contains(src, identSeq) {
		t.Errorf("go 1.22 なのに包んでいます:\n%s", src)
	}

	p.GoVersion = "1.23"
	in, err = New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if n := in.MapRanges(); n != 6 {
		t.Errorf("包んだ range = %d, want 6", n)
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
			t.Errorf("変換後のソースに %q がありません:\n%s", want, src)
		}
	}
	// 行番号は変わらない。
	if strings.Count(src, "\n") != strings.Count(mapRangeSrc, "\n") {
		t.Errorf("行の数が変わりました")
	}
	// ミュータントの場所は包みがあっても引け、包みの場所はミュータントの場所にならない。
	lines := strings.Split(src, "\n")
	if s := out.SiteAt(out.Overlay[orig], 27, strings.Index(lines[26], "x ")+1); s == nil {
		t.Errorf("x < 0 の場所が見つかりません: %q", lines[26])
	}
	if s := out.SiteAt(out.Overlay[orig], 6, strings.Index(lines[5], identSeq)+1); s != nil {
		t.Errorf("包みの場所がミュータントの場所 %d になりました", s.ID)
	}

	if in.DropMapRanges("example.com/other") != nil || in.MapRanges() != 6 {
		t.Errorf("ほかのパッケージの包みを外したのに、このパッケージの包みが %d になりました", in.MapRanges())
	}
	restore := in.DropMapRanges("example.com/p")
	if restore == nil || in.MapRanges() != 0 || in.DropMapRanges("") != nil {
		t.Fatalf("包みを外せません(残り %d)", in.MapRanges())
	}
	if src := write(in); strings.Contains(src, identSeq+"(") {
		t.Errorf("包みを外したのに包んでいます:\n%s", src)
	}
	// 包みの中の位置は、包みを囲むミュータントの場所(H の return の関数リテラルのゼロ値)を指す(包みを範囲に
	// 入れると、一番内側の範囲が場所のない包みになり、ビルドのエラーの位置から場所を引けない)。
	all, err := New([]*Package{p}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	allLines := strings.Split(write(all), "\n")
	ln := slices.IndexFunc(allLines, func(l string) bool {
		return strings.Contains(l, "range _gomutator_seq(m) {") && strings.HasPrefix(l, "\t\t")
	})
	if ln < 0 {
		t.Fatalf("H の包みがありません")
	}
	if s := out.SiteAt(out.Overlay[orig], ln+1, strings.Index(allLines[ln], identSeq)+1); s == nil {
		t.Errorf("包みの中の位置で、囲む場所が見つかりません: %q", allLines[ln])
	}
	// 外しても直らなかったときは戻せる。
	restore()
	if in.MapRanges() != 6 || !strings.Contains(write(in), "range _gomutator_seq(m2)") {
		t.Errorf("戻したのに包みが %d です", in.MapRanges())
	}
}

// mapOrderProgram は、_gomutator_seq で回した順を 1 行ずつ出す main です。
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

// longest は、本体が大きく、break と continue と return があり、キーが文字列の range です。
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

// TestMapOrderRuntime は、_gomutator_seq が、環境変数 EnvMapOrder がなければ map をそのまま回し、asc ならキーの昇順、
// desc なら降順に回すことを確かめます。キーは整数、名前付きの map、構造体、interface(nil を含む)、NaN を含む浮動小数点数
// です。回すあいだに消したキーは飛ばし、書き換えた値はその値で回します。
func TestMapOrderRuntime(t *testing.T) {
	if testing.Short() {
		t.Skip("go build を使う")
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
	run := func(order string) map[string]string {
		t.Helper()
		cmd := exec.Command(bin)
		// 外の gomutator の変数は継がない(gomutator を自分に当てた記録の回で、外の GOMUTATOR_MAPORDER を継ぐと、自然の
		// 順の行が並んだ順になって落ちた。2026-12-07 の全体の実行)。
		for _, kv := range os.Environ() {
			if name, _, _ := strings.Cut(kv, "="); !strings.EqualFold(name, EnvMapOrder) && !strings.EqualFold(name, EnvRecord) &&
				!strings.EqualFold(name, EnvActive) {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		if order != "" {
			cmd.Env = append(cmd.Env, EnvMapOrder+"="+order)
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s で実行: %v", order, err)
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
			"float":  "NaN NaN -2 3 1 1", // NaN の 2 つの順は写した順(決まらない)なので、値を外して比べる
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
		got := run(order)
		got["float"] = strings.NewReplacer("NaN 2", "NaN", "NaN 4", "NaN").Replace(got["float"])
		for name, w := range want[order] {
			if got[name] != w {
				t.Errorf("%s の %s = %q, want %q", order, name, got[name], w)
			}
		}
	}
	// 自然の順は並べないが、同じキーを回す。
	got := run("")
	fields := strings.Fields(got["ints"])
	if len(fields) != 13 || got["named"] == "" {
		t.Errorf("自然の順: %v", got)
	}
	// 自然の順では、包んだ range は割り当てを増やさない(_gomutator_seq と返す関数がインライン化される)。
	if got["allocs"] != "0 0 0" {
		t.Errorf("自然の順で、包んだ range 1 回の割り当て = %s, want 0", got["allocs"])
	}
}

// mapVisitProgram は、引数 range のときだけ包んだ map の range を回す main です(2 回回し、子プロセスでも回す)。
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
	_gomutator_on(5) // 感染の行を 1 つ書く(map の行と並ぶことを確かめる)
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

// TestRecordMapRange は、記録のモードで、包んだ map の range を回したテストだけが、記録のファイルに map の行を
// 1 プロセスに 1 回だけ書くことを確かめます(感染の ID の行と並ぶ。runner は、自然の順の 2 回のどちらでも map の行が
// なければ、map の順を変えた回を省く)。記録しないときは何も書きません。
func TestRecordMapRange(t *testing.T) {
	if testing.Short() {
		t.Skip("go build を使う")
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
		lines := strings.Fields(string(b))
		slices.Sort(lines)
		return strings.Join(lines, " ")
	}
	for _, tc := range []struct{ arg, order, want string }{
		// 親と子の 2 プロセスで、それぞれ 1 回だけ書く。
		{"range", "", "5 map map"},
		{"range", "asc", "5 map map"},
		{"none", "", "5"},
		{"none", "desc", "5"},
	} {
		if got := run(tc.arg, tc.order); got != tc.want {
			t.Errorf("%s(順 %q): 記録 %q, want %q", tc.arg, tc.order, got, tc.want)
		}
	}
}

// frameSrc は、本体が関数の境目を見る map の range を並べたパッケージです。x < 0 はミュータントの場所。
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
		x += k + max(runtime.Stack(nil, false), len(make([]int, 1))) // 後ろの引数の呼び出しで、見つけた印を消さない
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

// TestMapRangesFrame は、本体が(関数リテラルの中を除いて)関数の境目を見る map の range を包まないことを確かめます。
// 組み込みの recover(defer した関数から直接呼ばないと nil を返す)と、呼び出し元や
// スタックを見る runtime.Caller、runtime.Callers、runtime.Stack、runtime/debug.Stack、runtime/debug.PrintStack です。
// 関数リテラルの中の recover と、runtime のほかの名前は数えません。
func TestMapRangesFrame(t *testing.T) {
	dir := t.TempDir()
	p := checkPkg(t, dir, frameSrc)
	p.GoVersion = "1.23"
	in, err := New([]*Package{p}, Options{Mutators: rorOnly})
	if err != nil {
		t.Fatal(err)
	}
	if n := in.MapRanges(); n != 1 {
		t.Errorf("包んだ range = %d, want 1(関数リテラルの中の recover だけ)", n)
	}
}
