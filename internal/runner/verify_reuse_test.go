//go:build verify

package runner

// このファイルは、判定と前回の結果の使い回しを、決めた範囲のすべての場合で確かめる検査です。
// 次のように使います。
//
//	go test -tags verify -run TestVerifyReuse -count=1 -timeout 30m ./internal/runner
//
// 本物の fingerprints、sourceSet.linking、testHashesFor、reuseAll、pkgRun.run(selectTests、useUnits、runMutants、
// defaultLimit、execTest)、cache.Entry.Reusable と WithinLimit、saveSnapshot、cache.Load と Save を使います。
// テストバイナリは、外から与えた結果(合格、不合格、遅いが終わる、止まらない)を返す小さな偽物で、
// 起動のたびに、実行されたミュータントとテストと、どこまで動いたかを記録に残します(台帳)。
// 判定の結果と、保存した記録が、台帳で裏付けられるかを確かめます。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
)

const (
	vPkgA = "ex/a"
	vPkgB = "ex/b"
	// テストは、MutantResult.Tests と同じ形で持つ。B のミュータントの判定に使う B のテストは名前だけ、
	// A のテストは「パッケージパス.テスト名」。
	vTestA = "ex/a.TestA"
	vTestB = "TestB"

	// vDefault は既定の上限です。本物の defaultLimit で、変異なしの時間と測ったテストの時間を 0 にした値
	// (3×0+5 秒)です。
	vDefault = 5 * time.Second
	vShort   = 1000 * time.Millisecond // --timeout を付けたときの上限
	vSlow    = 2500 * time.Millisecond // 「遅いが終わる」の実行時間。--timeout の上限を超え、既定の上限には収まる
)

// vWorld は、1 回の実行のときの対象のソースとテストと、テストの結果です。
//
// パッケージ B(ex/b)に M0(F0 の比較、ID 0)と M1(F1 の比較、ID 1)があり、テスト元は B(TestB)と
// A(ex/a、TestA。A のコードは B を import する)です。TestB は M0 だけを通ります。TestA は M1 を通り、
// A のコードが版 0 なら M0 も通ります。
type vWorld struct {
	sv0     int  // F0(M0 のスコープ)の版
	tvB     int  // B のテストファイルの版
	tvA     int  // A のテストファイルの版
	brokenA bool // A のテストが変異なしで落ちる(A のテストファイルに書かれている)
	acode   int  // A のテストでないコードの版。0 なら A の G が F0 を呼ぶ(TestA が M0 を通る)
	// bver は B の別の関数(F2。ミュータントは使わない)の版です。1 なら TestB は M0 を通らない(TestB が F2 を
	// 通って F0 を呼んでいた、という形の代わり)。B の自分のテストのハッシュには B のコードが入らないので、
	// TestB の内容は変わらずに、通る位置だけが変わる。
	bver int
	// テストの結果: pass、fail、slow(上限を延ばせば終わる)、hang(止まらない)
	out0B, out0A, out1A string
}

// vConfig は 1 回の実行の設定です。
type vConfig struct {
	cross bool // --cross-package
	all   bool // --cross-package=all(cross のときだけ)
	short bool // --timeout 1s(false なら既定の上限)
	only0 bool // --since などで M0 だけを判定する
}

func (w vWorld) scopeHash(id int) string {
	if id == 0 {
		return fmt.Sprintf("F0-v%d", w.sv0)
	}
	return "F1"
}

func (w vWorld) sv(id int) int {
	if id == 0 {
		return w.sv0
	}
	return 0
}

// version はテストの内容の版です。A のテストには、A のテストでないコードの版も入れます(B の判定に使う A のテストの
// ハッシュには A 自身のコードが入る。import 先の B のコードは入らないので、
// F0 と F2 の版は入れない)。
// A が変異なしで落ちるかどうかは入れません(環境のせいで落ちるとみなし、ファイルには書かない)。
func (w vWorld) version(test string) string {
	if test == vTestA {
		return fmt.Sprintf("a%d-c%d", w.tvA, w.acode)
	}
	return fmt.Sprintf("b%d", w.tvB)
}

// candidates は、ミュータント id の判定に使うべきテストです。変異なしで落ちるテスト元のテストは入りません。
// 速い範囲(--cross-package)では、B のテストが通るミュータントは B のテストだけで判定します。
func (w vWorld) candidates(c vConfig, id int) []string {
	var ts []string
	ownCovers := id == 0 && w.bver == 0
	if ownCovers {
		ts = append(ts, vTestB)
	}
	if c.cross && (c.all || !ownCovers) && !w.brokenA && (id == 1 || w.acode == 0) {
		ts = append(ts, vTestA)
	}
	return ts
}

func (w vWorld) String() string {
	a := fmt.Sprintf("A のテスト(版 %d)は変異なしで通る", w.tvA)
	if w.brokenA {
		a = fmt.Sprintf("A のテスト(版 %d)は変異なしで落ちる", w.tvA)
	}
	g := "A のコードは F0 を呼ぶ"
	if w.acode != 0 {
		g = "A のコードは F0 を呼ばない"
	}
	tb := "TestB は M0 を通る"
	if w.bver != 0 {
		tb = "TestB は M0 を通らない"
	}
	return fmt.Sprintf("F0 は版 %d、B のテストは版 %d、%s、%s、%s。M0 は TestB で %s、TestA で %s。M1 は TestA で %s",
		w.sv0, w.tvB, tb, a, g, w.out0B, w.out0A, w.out1A)
}

func (c vConfig) String() string {
	var parts []string
	if c.cross && c.all {
		parts = append(parts, "--cross-package=all")
	} else if c.cross {
		parts = append(parts, "--cross-package")
	}
	if c.short {
		parts = append(parts, "--timeout 1s")
	}
	if c.only0 {
		parts = append(parts, "M0 だけ")
	}
	if len(parts) == 0 {
		return "フラグなし"
	}
	return strings.Join(parts, "、")
}

func (c vConfig) limit() time.Duration {
	if c.short {
		return vShort
	}
	return vDefault
}

// vExec は台帳の 1 行で、偽のテストバイナリの起動 1 回です。
type vExec struct {
	id, sv  int
	test    string // テスト ID
	version string
	result  string // pass、fail、timeout(終わる前に止められた)
	ran     time.Duration
}

// vFake は偽のテストバイナリです。作業ディレクトリの outcome.txt(「ID 結果 テスト名」の行)で結果を決め、
// 作業ディレクトリに起動ごとのログ(開始、20ms ごとの経過、終わり)を書きます。
const vFake = `package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	id := os.Getenv("GOMUTATOR_ACTIVE")
	run := "*"
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "-test.run="); ok {
			run = v
		}
	}
	outcome, test := "pass", ""
	data, _ := os.ReadFile("outcome.txt")
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == id {
			outcome, test = f[1], f[2]
		}
	}
	log, err := os.Create(fmt.Sprintf("x-%d-%d.log", os.Getpid(), time.Now().UnixNano()))
	if err != nil {
		os.Exit(3)
	}
	fmt.Fprintf(log, "start %s %s\n", id, run)
	start := time.Now()
	var sleep time.Duration
	switch outcome {
	case "slow":
		sleep = SLOWMS * time.Millisecond
	case "hang":
		sleep = time.Hour
	}
	for time.Since(start) < sleep {
		time.Sleep(20 * time.Millisecond)
		fmt.Fprintf(log, "h %d\n", time.Since(start).Milliseconds())
	}
	if outcome == "fail" {
		fmt.Printf("--- FAIL: %s (0.00s)\n", test)
		fmt.Fprintln(log, "end fail")
		log.Close()
		os.Exit(1)
	}
	fmt.Fprintln(log, "end pass")
	log.Close()
}
`

// vHarness は、読み込んだパッケージと偽のテストバイナリを持ちます。
type vHarness struct {
	root string
	fake string
	mu   sync.Mutex
	pkgs map[[3]int][]*instrument.Package // (F0 の版, A のコードの版, F2 の版) → 読み込んだパッケージ
	dirs map[[3]int]string
	n    int
}

func newVHarness(t *testing.T) *vHarness {
	root := t.TempDir()
	h := &vHarness{root: root, pkgs: map[[3]int][]*instrument.Package{}, dirs: map[[3]int]string{}}
	src := filepath.Join(root, "fake")
	writeModule(t, src, map[string]string{
		"go.mod":  "module fake\n\ngo 1.22\n",
		"main.go": strings.Replace(vFake, "SLOWMS", strconv.FormatInt(vSlow.Milliseconds(), 10), 1),
	})
	h.fake = filepath.Join(root, "fake.test")
	if runtime.GOOS == "windows" {
		h.fake += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", h.fake, ".")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("偽のテストバイナリをビルドできません: %v\n%s", err, out)
	}
	for sv0 := 0; sv0 < 2; sv0++ {
		for acode := 0; acode < 2; acode++ {
			for bver := 0; bver < 2; bver++ {
				dir := filepath.Join(root, fmt.Sprintf("src-%d-%d-%d", sv0, acode, bver))
				g := "return b.F0(x) && b.F1(x)"
				if acode != 0 {
					g = "return b.F1(x)"
				}
				writeModule(t, dir, map[string]string{
					"go.mod": "module ex\n\ngo 1.22\n",
					// 3 行目が F0(M0)、4 行目が F1(M1)。
					"b/b.go": fmt.Sprintf("package b\n\nfunc F0(x int) bool { return x > %d }\nfunc F1(x int) bool { return x < 9 }\nfunc F2() int { return %d }\n", sv0, bver),
					"a/a.go": fmt.Sprintf("package a\n\nimport \"ex/b\"\n\nfunc G(x int) bool { %s }\n", g),
				})
				pkgs, err := instrument.Load(dir, []string{"./..."})
				if err != nil {
					t.Fatal(err)
				}
				h.pkgs[[3]int{sv0, acode, bver}] = pkgs
				h.dirs[[3]int{sv0, acode, bver}] = dir
			}
		}
	}
	return h
}

func (h *vHarness) newDir() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n++
	return filepath.Join(h.root, "run", strconv.Itoa(h.n))
}

func (h *vHarness) mutants(w vWorld) []instrument.Mutant {
	file := filepath.Join(h.dirs[[3]int{w.sv0, w.acode, w.bver}], "b", "b.go")
	var ms []instrument.Mutant
	for id := 0; id < 2; id++ {
		ms = append(ms, instrument.Mutant{
			ID: id, Site: id, Key: fmt.Sprintf("k%d", id), ScopeHash: w.scopeHash(id), PkgPath: vPkgB, File: file,
			Pos: token.Position{Filename: file, Line: 3 + id, Column: 30}, StartLine: 3 + id, EndLine: 3 + id,
		})
	}
	return ms
}

func covBlock(line, count int) coverage.Block {
	return coverage.Block{File: "ex/b/b.go", StartLine: line, StartCol: 1, EndLine: line, EndCol: 80, NumStmt: 1, Count: count}
}

// vRun は 1 回の実行の結果です。
type vRun struct {
	results []MutantResult
	fp      string
	snap    []byte
	execs   []vExec
}

// run は、runner.go の Run の 1 段目と 2 段目と保存(パッケージ 1 つの分)を
// なぞって、w と c で 1 回実行します。prevSnap は前回のスナップショット(なければ nil)です。
func (h *vHarness) run(w vWorld, c vConfig, prevSnap []byte) (*vRun, error) {
	dir := h.newDir()
	dirB, dirA := filepath.Join(dir, "b"), filepath.Join(dir, "a")
	files := map[string]string{
		filepath.Join(dirB, "b_test.go"):   fmt.Sprintf("package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { _ = %d }\n", w.tvB),
		filepath.Join(dirA, "a_test.go"):   fmt.Sprintf("package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = %d }\n", w.tvA),
		filepath.Join(dirB, "outcome.txt"): fmt.Sprintf("0 %s TestB\n", w.out0B),
		filepath.Join(dirA, "outcome.txt"): fmt.Sprintf("0 %s TestA\n1 %s TestA\n", w.out0A, w.out1A),
	}
	for p, s := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			return nil, err
		}
	}
	snapPath := filepath.Join(dir, "snapshot.json")
	if prevSnap != nil {
		if err := os.WriteFile(snapPath, prevSnap, 0o644); err != nil {
			return nil, err
		}
	}

	// 読み込んだパッケージは実行をまたいで使い回すので、写しのディレクトリを、この実行のテストファイルの
	// ディレクトリにする(fingerprints はテストのハッシュをパッケージのディレクトリから読む)。
	var pkgs []*instrument.Package
	var pkgB *instrument.Package
	for _, p := range h.pkgs[[3]int{w.sv0, w.acode, w.bver}] {
		q := *p
		switch q.PkgPath {
		case vPkgB:
			q.Dir, pkgB = dirB, &q
		case vPkgA:
			q.Dir = dirA
		}
		pkgs = append(pkgs, &q)
	}
	mutants := h.mutants(w)
	sb := &testSource{path: vPkgB, dir: dirB, index: 0, links: []string{vPkgB}}
	sa := &testSource{path: vPkgA, dir: dirA, index: 1, links: []string{vPkgA}}
	if c.cross {
		sa.links = []string{vPkgA, vPkgB} // A のテストバイナリは B をリンクする
	}
	// sourcesFor の代わり(go list を使わない)。
	sources := &sourceSet{cross: c.cross, all: c.all, byPath: map[string]*testSource{vPkgA: sa, vPkgB: sb}, sorted: []*testSource{sa, sb}}
	fps, testHashes, err := fingerprints(depSums{}, pkgs, "env", sources)
	if err != nil {
		return nil, err
	}
	// カバレッジ(runEnv.measure の代わり)と、切り替え用のバイナリと変異なしの実行(builder.build と
	// runEnv.baseline の代わり)を先に入れておく。
	covA0 := 0
	if w.acode == 0 {
		covA0 = 1
	}
	covB0 := 1
	if w.bver != 0 {
		covB0 = 0
	}
	sb.cov = coverage.NewMap([]string{"TestB"}, map[string][]coverage.Block{"TestB": {covBlock(3, covB0), covBlock(4, 0)}})
	sa.cov = coverage.NewMap([]string{"TestA"}, map[string][]coverage.Block{"TestA": {covBlock(3, covA0), covBlock(4, 1)}})
	sb.bin, sb.baselined = h.fake, true
	sa.bin = h.fake
	if w.brokenA {
		sa.baselineErr = fmt.Errorf("%s: %w", vPkgA, errBaselineFailed)
		sa.baselineWarning = baselineFailureWarning(vPkgA, "TestA")
	} else {
		sa.baselined = true
	}

	snap := cache.Load(snapPath, "env")
	selected := mutants
	if c.only0 {
		selected = mutants[:1]
	}
	partial := map[string]bool{vPkgB: len(selected) < len(mutants)}
	cfg := Config{Parallel: 4, CrossPackage: c.cross, CrossAll: c.all}
	if c.short {
		cfg.Timeout = vShort
	}
	b := &builder{excluded: map[int]string{}}
	env := &runEnv{cfg: cfg, dir: dir, tmp: dir, rep: &Report{}, b: b, tc: realToolchain{}}
	var results []MutantResult
	var warnings []string
	done, dropped := false, false
	if prev := snap.Packages[vPkgB]; prev != nil {
		if rs, ok := reuseAll(selected, prev, b.excluded, fps[vPkgB], cfg.Timeout, cfg.NoInfection); ok {
			results, warnings, done = rs, prev.Warnings, true
		}
	}
	if !done {
		linking := sources.linking(vPkgB)
		pr := pkgRun{env: env, p: pkgB, sources: linking, mutants: selected, prev: snap.Packages[vPkgB], testHashes: testHashesFor(testHashes, vPkgB, linking)}
		if results, warnings, err = pr.run(context.Background()); err != nil {
			return nil, err
		}
		dropped = pr.dropped
	}
	saveSnapshot(snap, results, map[string][]string{vPkgB: warnings}, fps, partial, map[string]bool{vPkgB: dropped})
	if err := snap.Save(snapPath); err != nil {
		return nil, err
	}
	saved, err := os.ReadFile(snapPath)
	if err != nil {
		return nil, err
	}
	execs, err := readLedger(w, map[string]string{dirB: vTestB, dirA: vTestA})
	if err != nil {
		return nil, err
	}
	return &vRun{results: results, fp: fps[vPkgB], snap: saved, execs: execs}, nil
}

// readLedger は、偽のテストバイナリが dirs(ディレクトリ → そのテスト元のテスト)に書いたログを読みます。
func readLedger(w vWorld, dirs map[string]string) ([]vExec, error) {
	var execs []vExec
	for dir, test := range dirs {
		logs, err := filepath.Glob(filepath.Join(dir, "x-*.log"))
		if err != nil {
			return nil, err
		}
		for _, p := range logs {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			e := vExec{id: -1, test: test, version: w.version(test), result: "timeout"}
			for _, line := range strings.Split(string(data), "\n") {
				f := strings.Fields(line)
				switch {
				case len(f) == 3 && f[0] == "start":
					e.id, _ = strconv.Atoi(f[1])
					if f[2] != "*" && f[2] != "^("+test[strings.LastIndex(test, ".")+1:]+")$" {
						return nil, fmt.Errorf("%s: 想定していない -test.run %q", p, f[2])
					}
				case len(f) == 2 && f[0] == "h":
					if ms, err := strconv.Atoi(f[1]); err == nil {
						e.ran = time.Duration(ms) * time.Millisecond
					}
				case len(f) == 2 && f[0] == "end":
					e.result = f[1]
				}
			}
			if e.id < 0 {
				continue // 変異なしの起動(この検査ではしない)か、書く前に止められた起動
			}
			e.sv = w.sv(e.id)
			execs = append(execs, e)
		}
	}
	return execs, nil
}

// slack は、上限 l で止められた起動が、台帳に l よりどれだけ短く残りうるかです(起動にかかる時間と、
// 20ms ごとの記録の分)。いまの上限で止められた起動と、その半分以下の上限で止められた起動を取り違えない
// 大きさです(400ms → 200ms、1s → 250ms、2s → 500ms)。
func slack(l time.Duration) time.Duration {
	return max(200*time.Millisecond, l/4)
}

// verdict は、ミュータント id の判定(結果の 1 つか、保存した記録の 1 つ)です。
type verdict struct {
	id       int
	status   string
	tests    []string
	killedBy string
}

// backed は、判定 v が、いまの w と c で、台帳 ledger に裏付けられるかを確かめます。裏付けられなければ、
// 破れた性質の名前と説明を返します。
//
//   - Survived: 判定に使うべきテストが 1 つ以上あり、Tests がちょうどそれで、どのテストもいまの内容で
//     このミュータント(いまのスコープ)に対して実行されて通った。
//   - Killed: 失敗したテストが、いま判定に使うべきテストで、いまの内容で、このミュータントに対して失敗した。
//   - Timeout: 判定に使うべきテストのどれかが、いまの内容で、いまの上限以上の時間、終わらなかった。
//   - NoCoverage: 判定に使うべきテストがない。
func backed(w vWorld, c vConfig, v verdict, ledger []vExec) (rule, why string) {
	cand := w.candidates(c, v.id)
	ran := func(result, test string, least time.Duration) bool {
		return slices.ContainsFunc(ledger, func(e vExec) bool {
			return e.id == v.id && e.sv == w.sv(v.id) && e.test == test && e.version == w.version(test) &&
				e.result == result && e.ran >= least
		})
	}
	switch v.status {
	case "Survived":
		if len(cand) == 0 {
			return "Survived の裏付け", "判定に使えるテストがないのに Survived"
		}
		if !vSameSet(v.tests, cand) {
			return "Survived の裏付け", fmt.Sprintf("Tests が %v で、判定に使うべきテスト %v と違う", v.tests, cand)
		}
		for _, t := range cand {
			if !ran("pass", t, 0) {
				return "Survived の裏付け", fmt.Sprintf("%s を、いまの内容で、このミュータントに対して通したことがない", t)
			}
		}
	case "Killed":
		if !slices.Contains(cand, v.killedBy) {
			return "Killed の裏付け", fmt.Sprintf("失敗したテスト %q が、いま判定に使うべきテスト %v にない", v.killedBy, cand)
		}
		if !ran("fail", v.killedBy, 0) {
			return "Killed の裏付け", fmt.Sprintf("%s が、いまの内容で、このミュータントに対して失敗したことがない", v.killedBy)
		}
	case "Timeout":
		l := c.limit()
		if !slices.ContainsFunc(cand, func(t string) bool { return ran("timeout", t, l-slack(l)) }) {
			return "Timeout の裏付け", fmt.Sprintf("判定に使うべきテスト %v のどれも、いまの上限 %v のあいだ終わらなかったことがない", cand, l)
		}
	case "NoCoverage":
		if len(cand) > 0 {
			return "NoCoverage の裏付け", fmt.Sprintf("判定に使うべきテスト %v があるのに NoCoverage", cand)
		}
	default:
		return "判定の種類", "想定していない判定 " + v.status
	}
	return "", ""
}

// vStep は、1 回の実行の世界と設定と、その結果です。
type vStep struct {
	w   vWorld
	c   vConfig
	run *vRun
}

// check は、steps の最後の実行の結果と、保存した記録を確かめます。破れた性質を返します。
func check(steps []vStep, idle bool) map[string]string {
	last := steps[len(steps)-1]
	var ledger []vExec
	for _, s := range steps {
		ledger = append(ledger, s.run.execs...)
	}
	broken := map[string]string{}
	fail := func(rule, why string) {
		if _, ok := broken[rule]; !ok {
			broken[rule] = why
		}
	}
	want := 2
	if last.c.only0 {
		want = 1
	}
	if len(last.run.results) != want {
		fail("判定の数", fmt.Sprintf("判定が %d 個(%d 個のはず)", len(last.run.results), want))
	}
	for _, r := range last.run.results {
		v := verdict{id: r.ID, status: r.Status.String(), tests: r.Tests, killedBy: r.KilledBy}
		if rule, why := backed(last.w, last.c, v, ledger); rule != "" {
			fail(rule, fmt.Sprintf("報告した M%d の %s: %s", r.ID, v.status, why))
		}
	}
	// 1 段目は、記録のパッケージのハッシュが今回と同じなら、何も確かめずに使う。だから、今回のハッシュの付いた
	// 記録(スコープが今回と同じもの)は、どれも今回の世界で裏付けられていなければならない。
	snap := &cache.Snapshot{}
	if err := json.Unmarshal(last.run.snap, snap); err != nil {
		fail("保存", err.Error())
		return broken
	}
	if p := snap.Packages[vPkgB]; p != nil {
		for id := 0; id < 2; id++ {
			e, ok := p.Mutants[fmt.Sprintf("k%d", id)]
			if !ok || e.Fingerprint != last.run.fp || e.ScopeHash != last.w.scopeHash(id) {
				continue
			}
			v := verdict{id: id, status: e.Status, tests: e.Tests, killedBy: e.KilledBy}
			if rule, why := backed(last.w, last.c, v, ledger); rule != "" {
				fail(rule, fmt.Sprintf("今回のハッシュで保存した M%d の記録 %s: %s", id, v.status, why))
			}
		}
	}
	// 変異なしで落ちるテスト元 A を外した記録は、1 段目で使わず 2 段目で確かめ直すので(環境のせいなら直っているかも
	// しれない)、--cross-package で A が落ちているあいだは、何も変えなくてもテストバイナリを起動することがある。
	if idle && !(last.c.cross && last.w.brokenA) && len(last.run.execs) > 0 {
		fail("何も変えなければ何も実行しない", fmt.Sprintf("前回と同じ世界と設定なのに、テストバイナリを %d 回起動した", len(last.run.execs)))
	}
	return broken
}

// vChange は、2 回の実行のあいだの変更です。
type vChange struct {
	name string
	w    vWorld
}

func passFail() []string { return []string{"pass", "fail"} }

// changes は、w からの変更をすべて返します。変更で結果が変わりうるテストの結果は、合格か不合格に選び直します
// (2 回目の実行では、新しく止まらない結果は作らない)。
func changes(w vWorld) []vChange {
	cs := []vChange{{"変更なし", w}}
	for _, o0B := range passFail() {
		for _, o0A := range passFail() {
			n := w
			n.sv0, n.out0B, n.out0A = 1-w.sv0, o0B, o0A
			cs = append(cs, vChange{"F0 を書き換える", n})
		}
	}
	for _, o0B := range passFail() {
		n := w
		n.tvB, n.out0B = w.tvB+1, o0B
		cs = append(cs, vChange{"B のテストを書き換える", n})
	}
	for _, br := range []bool{false, true} {
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				n := w
				n.tvA, n.brokenA, n.out0A, n.out1A = w.tvA+1, br, o0A, o1A
				cs = append(cs, vChange{"A のテストを書き換える", n})
			}
		}
	}
	for _, o0A := range passFail() {
		for _, o1A := range passFail() {
			n := w
			n.acode, n.out0A, n.out1A = 1-w.acode, o0A, o1A
			cs = append(cs, vChange{"A のコードを書き換える", n})
		}
	}
	// B の別の関数(F2)を書き換えて、TestB が M0 を通るかどうかを変える(TestB の内容は同じ)。
	for _, o0A := range passFail() {
		n := w
		n.bver, n.out0A = 1-w.bver, o0A
		cs = append(cs, vChange{"B の別の関数を書き換える", n})
	}
	// ファイルを変えずに、変異なしで落ちていた A が直る(環境のせいで落ちていた)。逆の向き(ファイルを変えずに
	// A が落ちるようになる)は、環境を追わない近似の範囲なので
	// 作らない。前の結果は、そのときの環境で実際に実行したテストで裏付けられている。
	if w.brokenA {
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				n := w
				n.brokenA, n.out0A, n.out1A = false, o0A, o1A
				cs = append(cs, vChange{"A が環境で直る", n})
			}
		}
	}
	return cs
}

// configs は、--cross-package のなし、速い範囲、全部の範囲(crosses が true のときの 2 つ)と、上限と、判定する
// ミュータントの組み合わせです。
func configs(crosses, shorts, only0s []bool) []vConfig {
	var cs []vConfig
	for _, cr := range crosses {
		alls := []bool{false}
		if cr {
			alls = both
		}
		for _, all := range alls {
			for _, sh := range shorts {
				for _, o := range only0s {
					cs = append(cs, vConfig{cross: cr, all: all, short: sh, only0: o})
				}
			}
		}
	}
	return cs
}

var (
	both    = []bool{false, true}
	offOnly = []bool{false}
)

// vScope は、確かめる範囲です。1 回目の世界と設定、2 回目の変更と設定のすべての組み合わせを実行します。
type vScope struct {
	first    []vWorld
	firstCfg []vConfig
	change   func(vWorld) []vChange
	second   []vConfig
}

// timelessScope は、テストがすぐ終わる場合です。1 回目は M0 の B での結果、A のテストが変異なしで落ちるか、
// A のコードの版、A での結果のすべて、2 回目は上の変更のすべてです。
func timelessScope() vScope {
	var ws []vWorld
	for _, o0B := range passFail() {
		for _, br := range both {
			for acode := 0; acode < 2; acode++ {
				for _, o0A := range passFail() {
					for _, o1A := range passFail() {
						ws = append(ws, vWorld{brokenA: br, acode: acode, out0B: o0B, out0A: o0A, out1A: o1A})
					}
				}
			}
		}
	}
	return vScope{first: ws, firstCfg: configs(both, offOnly, both), change: changes, second: configs(both, offOnly, both)}
}

// timeoutScope は、M0 が B のテストで遅いか止まらない場合と、M0 か M1 が A のテストで遅いか止まらない場合です。
// 上限(既定か --timeout)と --cross-package を、1 回目と 2 回目で組み合わせます。遅いものは、--timeout では
// Timeout になり、既定の上限では終わります。
func timeoutScope() vScope {
	var ws []vWorld
	for _, slow := range []string{"slow", "hang"} {
		for _, a := range []vWorld{
			{out0A: "pass", out1A: "pass"},
			{out0A: "fail", out1A: "pass"},
			{brokenA: true, out0A: "pass", out1A: "pass"},
		} {
			a.out0B = slow
			ws = append(ws, a)
		}
		// A のテスト元(ほかのパッケージのテスト元)で遅いか止まらない。M0 は B を通り抜けて A に来る。
		ws = append(ws, vWorld{out0B: "pass", out0A: slow, out1A: "pass"}, vWorld{out0B: "pass", out0A: "pass", out1A: slow})
	}
	change := func(w vWorld) []vChange {
		cs := []vChange{{"変更なし", w}}
		for _, o0B := range passFail() {
			n := w
			n.tvB, n.out0B = w.tvB+1, o0B
			cs = append(cs, vChange{"B のテストを書き換える", n})
		}
		for _, o0A := range passFail() {
			for _, o1A := range passFail() {
				n := w
				n.tvA, n.out0A, n.out1A = w.tvA+1, o0A, o1A
				cs = append(cs, vChange{"A のテストを書き換える", n})
			}
		}
		return cs
	}
	return vScope{first: ws, firstCfg: configs(both, both, offOnly), change: change, second: configs(both, both, offOnly)}
}

func TestVerifyReuse(t *testing.T) {
	h := newVHarness(t)
	for _, sc := range []struct {
		name  string
		scope vScope
	}{
		{"timeless", timelessScope()},
		{"timeouts", timeoutScope()},
	} {
		t.Run(sc.name, func(t *testing.T) {
			verifyScope(t, h, sc.scope)
		})
	}
}

func verifyScope(t *testing.T, h *vHarness, sc vScope) {
	workers := max(2, runtime.NumCPU()/2)
	type job func() error
	jobs := make(chan job)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	found := map[string]string{} // 破れた性質 → 最初の反例
	transitions := 0
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if err := j(); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		}()
	}
	record := func(steps []vStep, names []string, broken map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		transitions++
		for rule, why := range broken {
			if _, ok := found[rule]; ok {
				continue
			}
			var b strings.Builder
			for i, s := range steps {
				fmt.Fprintf(&b, "\n  %d. %s。%s。%s\n     結果: %s", i+1, names[i], s.c, s.w, describe(s.run.results))
			}
			found[rule] = fmt.Sprintf("%s\n  破れたところ: %s", b.String(), why)
		}
	}
	// 1 回目を並べて実行し、終わったものから 2 回目を並べる。
	var firstWG sync.WaitGroup
	for _, w := range sc.first {
		for _, c := range sc.firstCfg {
			firstWG.Add(1)
			jobs <- func() error {
				defer firstWG.Done()
				r1, err := h.run(w, c, nil)
				if err != nil {
					return fmt.Errorf("1 回目(%s。%s): %w", c, w, err)
				}
				s1 := vStep{w, c, r1}
				record([]vStep{s1}, []string{"キャッシュなしで実行"}, check([]vStep{s1}, false))
				for _, ch := range sc.change(w) {
					for _, c2 := range sc.second {
						firstWG.Add(1)
						go func() {
							jobs <- func() error {
								defer firstWG.Done()
								r2, err := h.run(ch.w, c2, r1.snap)
								if err != nil {
									return fmt.Errorf("2 回目(%s → %s。%s): %w", c, ch.name, c2, err)
								}
								steps := []vStep{s1, {ch.w, c2, r2}}
								idle := ch.name == "変更なし" && c2 == c
								record(steps, []string{"キャッシュなしで実行", ch.name + "、実行"}, check(steps, idle))
								return nil
							}
						}()
					}
				}
				return nil
			}
		}
	}
	firstWG.Wait()
	close(jobs)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d 通りの実行の列を確かめました", transitions)
	rules := make([]string, 0, len(found))
	for r := range found {
		rules = append(rules, r)
	}
	slices.Sort(rules)
	for _, r := range rules {
		t.Errorf("性質「%s」が破れました。最短ではないが、最初に見つかった例:%s", r, found[r])
	}
}

func vSameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

func describe(rs []MutantResult) string {
	var parts []string
	for _, r := range rs {
		s := fmt.Sprintf("M%d は %s", r.ID, r.Status)
		if r.Status == Killed {
			s += "(" + r.KilledBy + ")"
		}
		if r.Reused {
			s += "、使い回し"
		}
		s += fmt.Sprintf("、Tests %v", r.Tests)
		parts = append(parts, s)
	}
	return strings.Join(parts, "。")
}
