//go:build verify

package runner

// このファイルは、判定と前回の結果の使い回しを、決めた範囲のすべての場合で確かめる検査です。
// 次のように使います。
//
//	go test -tags verify -run TestVerifyReuse -count=1 -timeout 60m ./internal/runner
//
// 本物の fingerprints、sourceSet.linking、testHashesFor、reuseAll、pkgRun.run(selectTests、useUnits、runMutants、
// testLimit、togetherLimit、execTest)、cache.Entry.Reusable と WithinLimit、saveSnapshot、cache.Load と Save を使います。
// テストバイナリは、外から与えた結果(合格、不合格、遅いが終わる、止まらない)を返す小さな偽物で、
// 起動のたびに、実行されたミュータントとテストと、どこまで動いたかを記録に残します(台帳)。記録のモード
// (感染で選ぶ)では、外から与えた感染(する、しない、1 回目だけ、2 回目以降だけ、map の順を変えた回だけ、記録が
// 落ちる)を書き、それも台帳に残します。
// 判定の結果と、保存した記録が、台帳で裏付けられるかを確かめます。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// vTestBE と vTestBV は、state の範囲だけで B にあるテストです(どちらも M0 を通る)。TestB が状態を汚し、TestBE が
	// 戻し、TestBV は汚れていると落ちる、という形にできます(vWorld.dirty)。
	vTestBE = "TestBE"
	vTestBV = "TestBV"

	// vDefault は既定の上限です。本物の testLimit と togetherLimit で、変異なしの時間と測ったテストの時間を 0 にした値
	// (3×0+5 秒)です(fast の世界の TestB は 10 ミリ秒で 5.03 秒)。ほかのテスト元(A)のテスト 1 本の起動の上限には、
	// 偽のテストバイナリの記録と単独の確かめの起動の時間(数ミリ秒。switchTook)の 3 倍も入るので、5 秒より少し長く
	// なります(自分のテスト元 B では、その時間を T の 0 で抑えるので入らない)。Timeout の裏付けは上限の下側だけを
	// 比べるので、この差は効きません。A の一緒の起動の上限 3 × max(S, T) + 5 秒も、T(sa.took)を入れないので
	// 5 秒です。
	vDefault = 5 * time.Second
	vShort   = 1000 * time.Millisecond // --timeout を付けたときの上限
	vSlow    = 2500 * time.Millisecond // 「遅いが終わる」の実行時間。--timeout の上限を超え、既定の上限には収まる
	// vAloneTimeout は、変異なしの単独の確かめ 1 回の上限です(止まらないテスト failhang を早く止める)。
	vAloneTimeout = 800 * time.Millisecond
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
	// 記録のモードでの感染(感染で選ぶ): ""(感染する)、no(感染しない)、first(記録の 1 回目だけ感染する)、
	// second(2 回目以降だけ)、order(map の順を変えた回(GOMUTATOR_MAPORDER がある)だけ感染する)、fail(そのテストの
	// 記録の実行が落ちる)、fail1(記録の 1 回目だけが落ち、ほかの回は感染しない)、failhang(記録が落ち、変異なしで
	// 単独に実行すると止まらない。単独の確かめが時間切れになる)、asc と desc(map の順を変えた回のうち、昇順か降順の
	// 回だけ感染する)、map2(自然の順の 1 回目は包んだ map の range に来ず、2 回目と順を変えた回でだけ来て、順を変えた
	// 回だけ感染する。runner は 2 回目を見てから順を変えた回を記録する)、fail2(自然の順の 2 回目の記録だけが落ち、
	// ほかの回は感染しない)。no なら、そのテストの結果は pass です(決定的なテストでは、感染しないならミュータントでも
	// 通る)。first、second、order、fail1 ほかは決定的でないテストの代わりで、結果は何でもよい。
	inf0B, inf0A, inf1A string
	// fast は、TestB をカバレッジの測定で速い(fastTestLimit より短い)と測ったことです。記録で感染しなくても、外さずに
	// 実行します(速いテストは外さない、の 1 段目)。
	fast bool
	// trio は、B に TestB のほかに TestBE と TestBV がある世界です(state の範囲)。3 本とも M0 を通り、M0 の結果と
	// 感染は outBE、infBE と outBV、infBV です。dirty なら、TestB が状態を汚し、TestBE が戻し、TestBV は汚れていると
	// 変異と関係なく落ちます(同じ実行の中で。単独と、宣言の順の全部では通る)。
	trio                       bool
	outBE, outBV, infBE, infBV string
	dirty                      bool
}

// bTests は、B のテストを宣言の順に返します。
func (w vWorld) bTests() []string {
	if w.trio {
		return []string{vTestB, vTestBE, vTestBV}
	}
	return []string{vTestB}
}

// outcome は、ミュータント id を有効にして、テスト t を単独で実行したときの結果です(状態の影響を入れない)。
func (w vWorld) outcome(id int, t string) string {
	switch {
	case id == 0 && t == vTestB:
		return w.out0B
	case id == 0 && t == vTestBE:
		return w.outBE
	case id == 0 && t == vTestBV:
		return w.outBV
	case id == 0 && t == vTestA:
		return w.out0A
	case id == 1 && t == vTestA:
		return w.out1A
	}
	return "pass"
}

func vMode(m string) string {
	if m == "" {
		return "yes"
	}
	return m
}

// srcFiles は、テスト元のディレクトリに置く、偽のテストバイナリが読むファイルです。tests.txt(テストの名前を宣言の
// 順に)、outcome.txt(「ID 結果 テスト名」)、infect.txt(記録のモードでの「ID 感染 テスト名」)、state.txt(テストどうしの
// 状態。「dirty 名前」「clean 名前」「fails 名前」)。
func (w vWorld) srcFiles(dir string, a bool) map[string]string {
	if a {
		return map[string]string{
			filepath.Join(dir, "tests.txt"):   "TestA\n",
			filepath.Join(dir, "outcome.txt"): fmt.Sprintf("0 %s TestA\n1 %s TestA\n", w.out0A, w.out1A),
			filepath.Join(dir, "infect.txt"):  fmt.Sprintf("0 %s TestA\n1 %s TestA\n", vMode(w.inf0A), vMode(w.inf1A)),
		}
	}
	tests := strings.Join(w.bTests(), "\n") + "\n"
	out := fmt.Sprintf("0 %s TestB\n", w.out0B)
	inf := fmt.Sprintf("0 %s TestB\n", vMode(w.inf0B))
	if w.trio {
		out += fmt.Sprintf("0 %s TestBE\n0 %s TestBV\n", w.outBE, w.outBV)
		inf += fmt.Sprintf("0 %s TestBE\n0 %s TestBV\n", vMode(w.infBE), vMode(w.infBV))
	}
	files := map[string]string{
		filepath.Join(dir, "tests.txt"):   tests,
		filepath.Join(dir, "outcome.txt"): out,
		filepath.Join(dir, "infect.txt"):  inf,
	}
	if w.dirty {
		files[filepath.Join(dir, "state.txt")] = "dirty TestB\nclean TestBE\nfails TestBV\n"
	}
	return files
}

// truth は、ミュータント id を、判定に使うべきテストを 1 本ずつ単独で実行したときの判定です(感染で選ばない形。
// 単独の実行なので、テストどうしの状態は入らない)。遅いものと
// 止まらないもののない世界(timeless)でだけ使います。
func (w vWorld) truth(c vConfig, id int) string {
	for _, t := range w.candidates(c, id) {
		if w.outcome(id, t) == "fail" {
			return "Killed"
		}
	}
	return "Survived"
}

// timeless は、遅いものと止まらないもののない世界かを返します。
func (w vWorld) timeless() bool {
	for _, o := range []string{w.out0B, w.out0A, w.out1A, w.outBE, w.outBV} {
		if o == "slow" || o == "hang" {
			return false
		}
	}
	return true
}

// vConfig は 1 回の実行の設定です。
type vConfig struct {
	cross bool // --cross-package
	all   bool // --cross-package=all(cross のときだけ)
	short bool // --timeout 1s(false なら既定の上限)
	only0 bool // --since などで M0 だけを判定する
	noInf bool // --no-infection(感染で選ばない)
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
		ts = append(ts, w.bTests()...)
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
	inf := ""
	if w.inf0B != "" || w.inf0A != "" || w.inf1A != "" {
		mode := func(m string) string {
			if m == "" {
				return "yes"
			}
			return m
		}
		inf = fmt.Sprintf("。感染は M0 が TestB で %s、TestA で %s、M1 が TestA で %s", mode(w.inf0B), mode(w.inf0A), mode(w.inf1A))
	}
	if w.trio {
		inf += fmt.Sprintf("。M0 は TestBE で %s(感染 %s)、TestBV で %s(感染 %s)", w.outBE, vMode(w.infBE), w.outBV, vMode(w.infBV))
		if w.dirty {
			inf += "。TestB が汚し、TestBE が戻し、TestBV は汚れていると落ちる"
		}
	}
	if w.fast {
		inf += "。TestB は速い(記録で感染しなくても実行する)"
	}
	return fmt.Sprintf("F0 は版 %d、B のテストは版 %d、%s、%s、%s。M0 は TestB で %s、TestA で %s。M1 は TestA で %s%s",
		w.sv0, w.tvB, tb, a, g, w.out0B, w.out0A, w.out1A, inf)
}

func (c vConfig) String() string {
	var parts []string
	if c.cross && c.all {
		parts = append(parts, "--cross-package")
	} else if c.cross {
		parts = append(parts, "--cross-package=uncovered")
	}
	if c.short {
		parts = append(parts, "--timeout 1s")
	}
	if c.only0 {
		parts = append(parts, "M0 だけ")
	}
	if c.noInf {
		parts = append(parts, "--no-infection")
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
	// alone は、その起動の -test.run がテスト 1 本だけだったことです。base は、ミュータントを有効にしない、変異なしの
	// 起動(単独の確かめ)です(id は -1)。
	alone, base bool
	// rec は、記録のモードの起動(ミュータントを有効にしない)を表します。そのとき sv0 はその実行の F0 の版、
	// infected は書いた(感染した)ミュータントの ID です。step は、何回目の実行の起動かです(check が入れる)。
	// reordered は、map の順を変えた記録の回(GOMUTATOR_MAPORDER がある)で、order はその順(asc か desc)です。
	// maps は、その記録の回で包んだ map の range に来たか(偽のバイナリの map の行)です。
	rec, reordered, maps bool
	order                string
	sv0                  int
	infected             []int
	step                 int
}

// vFake は偽のテストバイナリです。作業ディレクトリの tests.txt のテストのうち -test.run に合うものを宣言の順に実行し、
// outcome.txt(「ID 結果 テスト名」の行)で結果を、state.txt でテストどうしの状態を決めます。作業ディレクトリに起動ごとの
// ログ(開始、テストごとの始まりと 20ms ごとの経過と結果、終わり)を書きます。記録のモードでは、infect.txt(「ID 感染
// テスト名」の行)の感染を書きます。GOMUTATOR_VERIFY_STALL が start なら、単独の確かめ(変異なしでテスト 1 本だけを
// 実行する起動)では、ログを作ったあと、最初の行を書く前に 1 秒止まります。end なら、通った単独の確かめが、ログの
// 最後の行を書いたあと、終わる前に 1 秒止まります(どちらも機械のファイルの操作が止まった形。TestVerifyReuseAloneStall)。
// 「start TestBE」のようにテストの名前を続けると、そのテストの単独の確かめだけが止まります。
const vFake = `package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

func lines(name string) [][]string {
	data, _ := os.ReadFile(name)
	var out [][]string
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			out = append(out, f)
		}
	}
	return out
}

func main() {
	id := os.Getenv("GOMUTATOR_ACTIVE")
	run := "*"
	failfast := false
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "-test.run="); ok {
			run = v
		}
		if a == "-test.failfast" {
			failfast = true
		}
	}
	var selected []string
	for _, f := range lines("tests.txt") {
		if run == "*" || regexp.MustCompile(run).MatchString(f[0]) {
			selected = append(selected, f[0])
		}
	}
	// broken.txt があれば、このテスト元のテストは変異なしで落ちる(記録でも、変異なしの起動でも)。
	_, err := os.Stat("broken.txt")
	broken := err == nil
	if rec := os.Getenv("GOMUTATOR_RECORD"); rec != "" {
		record(rec, selected, broken)
		return
	}
	outcomes := map[string]string{}
	for _, f := range lines("outcome.txt") {
		if len(f) == 3 && f[0] == id {
			outcomes[f[2]] = f[1]
		}
	}
	// failhang のテストは、変異なしでそのテストだけを実行すると止まらない(単独の確かめの時間切れ)。
	if id == "" && len(selected) == 1 {
		for _, f := range lines("infect.txt") {
			if len(f) == 3 && f[1] == "failhang" && f[2] == selected[0] {
				outcomes[selected[0]] = "hang"
			}
		}
	}
	state := map[string]string{}
	for _, f := range lines("state.txt") {
		if len(f) == 2 {
			state[f[0]] = f[1]
		}
	}
	log, err := os.Create(fmt.Sprintf("x-%d-%d.log", os.Getpid(), time.Now().UnixNano()))
	if err != nil {
		os.Exit(3)
	}
	stall := ""
	if id == "" && run != "*" && len(selected) == 1 {
		pos, only, _ := strings.Cut(os.Getenv("GOMUTATOR_VERIFY_STALL"), " ")
		if only == "" || only == selected[0] {
			stall = pos
		}
	}
	if stall == "start" {
		time.Sleep(time.Second)
	}
	fmt.Fprintf(log, "start %s %s\n", id, run)
	dirty, failed := false, false
	for _, t := range selected {
		fmt.Fprintf(log, "b %s\n", t)
		outcome := outcomes[t]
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
		res := "pass"
		if outcome == "fail" || t == state["fails"] && dirty || broken && id == "" {
			res = "fail"
		}
		if t == state["dirty"] {
			dirty = true
		}
		if t == state["clean"] {
			dirty = false
		}
		fmt.Fprintf(log, "t %s %s\n", t, res)
		if res == "fail" {
			fmt.Printf("--- FAIL: %s (0.00s)\n", t)
			failed = true
			if failfast {
				break
			}
		}
	}
	if failed {
		fmt.Fprintln(log, "end fail")
		log.Close()
		os.Exit(1)
	}
	fmt.Fprintln(log, "end pass")
	if stall == "end" {
		time.Sleep(time.Second)
	}
	log.Close()
}

// record は記録のモードです(テストは 1 つ)。infect.txt のそのテストの感染を rec に書きます。この実行の 1 回目の
// 記録かどうかは、テストごとの印のファイルを先に作れたかで決めます。
func record(rec string, selected []string, broken bool) {
	if len(selected) != 1 {
		os.Exit(4)
	}
	test := selected[0]
	if broken {
		fmt.Println("--- FAIL: " + test + " (0.00s)")
		os.Exit(1)
	}
	first := false
	if f, err := os.OpenFile("recpass-"+test+".mark", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
		f.Close()
		first = true
	}
	log, err := os.Create(fmt.Sprintf("x-%d-%d.log", os.Getpid(), time.Now().UnixNano()))
	if err != nil {
		os.Exit(3)
	}
	defer log.Close()
	order := os.Getenv("GOMUTATOR_MAPORDER")
	if order == "" {
		order = "-"
	}
	fmt.Fprintf(log, "rec %s %s\n", test, order)
	var ids []string
	maps := false
	for _, f := range lines("infect.txt") {
		if len(f) != 3 || f[2] != test {
			continue
		}
		// 感染しない(no)ほかは、包んだ map の range に来るテストとみなす(順を変えた回だけ感染する order は、来なければ
		// ありえない。来ないテストは、runner が順を変えた回を省く)。map2 は、自然の順の 2 回目と順を変えた回でだけ来る
		// (自然の順の 1 回目は来ない)。順を変えた回は、自然の順の 1 回目のあとなので、first にならない。
		reordered := os.Getenv("GOMUTATOR_MAPORDER") != ""
		if f[1] != "no" && (f[1] != "map2" || !first) {
			maps = true
		}
		switch f[1] {
		case "asc", "desc":
			if os.Getenv("GOMUTATOR_MAPORDER") == f[1] {
				ids = append(ids, f[0])
			}
		case "map2":
			if reordered {
				ids = append(ids, f[0])
			}
		case "fail2":
			if !first && !reordered {
				fmt.Println("--- FAIL: " + test + " (0.00s)")
				fmt.Fprintln(log, "end fail")
				log.Close()
				os.Exit(1)
			}
		case "yes":
			ids = append(ids, f[0])
		case "first":
			if first {
				ids = append(ids, f[0])
			}
		case "second":
			if !first {
				ids = append(ids, f[0])
			}
		case "order":
			if os.Getenv("GOMUTATOR_MAPORDER") != "" {
				ids = append(ids, f[0])
			}
		case "fail", "failhang":
			fmt.Println("--- FAIL: " + test + " (0.00s)")
			fmt.Fprintln(log, "end fail")
			log.Close()
			os.Exit(1)
		case "fail1":
			if first {
				fmt.Println("--- FAIL: " + test + " (0.00s)")
				fmt.Fprintln(log, "end fail")
				log.Close()
				os.Exit(1)
		}
		}
	}
	out, err := os.OpenFile(rec, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		os.Exit(3)
	}
	for _, x := range ids {
		fmt.Fprintln(out, x)
		fmt.Fprintf(log, "inf %s\n", x)
	}
	if maps {
		fmt.Fprintln(out, "map")
		fmt.Fprintln(log, "map")
	}
	out.Close()
	fmt.Fprintln(log, "end pass")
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
	var bTest strings.Builder
	fmt.Fprintf(&bTest, "package b\n\nimport \"testing\"\n")
	for _, t := range w.bTests() {
		fmt.Fprintf(&bTest, "\nfunc %s(t *testing.T) { _ = %d }\n", t, w.tvB)
	}
	files := map[string]string{
		filepath.Join(dirB, "b_test.go"): bTest.String(),
		filepath.Join(dirA, "a_test.go"): fmt.Sprintf("package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { _ = %d }\n", w.tvA),
	}
	maps.Copy(files, w.srcFiles(dirB, false))
	maps.Copy(files, w.srcFiles(dirA, true))
	if w.brokenA {
		files[filepath.Join(dirA, "broken.txt")] = "1\n"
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
	bProfiles := map[string][]coverage.Block{}
	for _, t := range w.bTests() {
		bProfiles[t] = []coverage.Block{covBlock(3, covB0), covBlock(4, 0)}
	}
	sb.cov = coverage.NewMap(w.bTests(), bProfiles)
	if w.fast {
		sb.cov.Durations = map[string]time.Duration{vTestB: 10 * time.Millisecond}
	}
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
	cfg := Config{Parallel: 4, CrossPackage: c.cross, CrossUncovered: c.cross && !c.all, NoInfection: c.noInf, aloneTimeout: vAloneTimeout}
	if c.short {
		cfg.Timeout = vShort
	}
	b := &builder{excluded: map[int]string{}}
	tc := &vToolchain{}
	env := &runEnv{cfg: cfg, dir: dir, tmp: dir, rep: &Report{}, b: b, tc: tc}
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
	if c.noInf {
		for i := range results {
			results[i].Uninfected = false
		}
	}
	saved, err := os.ReadFile(snapPath)
	if err != nil {
		return nil, err
	}
	ledgerDirs := map[string]string{dirB: "", dirA: vPkgA + "."}
	execs, err := readLedger(w, ledgerDirs)
	if err != nil {
		return nil, err
	}
	execs = tc.withStops(w, ledgerDirs, execs)
	return &vRun{results: results, fp: fps[vPkgB], snap: saved, execs: execs}, nil
}

// readLedger は、偽のテストバイナリが dirs(ディレクトリ → そのテスト元のテストの ID の接頭辞)に書いたログを読み、
// ミュータントを有効にした実行のテスト 1 つずつと、記録のモードの起動 1 つずつと、変異なしでテスト 1 本だけを
// 実行した起動(単独の確かめ)1 つずつを台帳の行にします。
func readLedger(w vWorld, dirs map[string]string) ([]vExec, error) {
	var execs []vExec
	for dir, prefix := range dirs {
		logs, err := filepath.Glob(filepath.Join(dir, "x-*.log"))
		if err != nil {
			return nil, err
		}
		for _, p := range logs {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			id := -1
			alone := false
			var cur *vExec
			var rec *vExec
			var got []vExec
			for _, line := range strings.Split(string(data), "\n") {
				f := strings.Fields(line)
				switch {
				case len(f) == 3 && f[0] == "rec":
					test := prefix + f[1]
					rec = &vExec{id: -1, test: test, version: w.version(test), result: "timeout", rec: true, reordered: f[2] != "-", order: f[2], sv0: w.sv0}
				case len(f) == 1 && f[0] == "map" && rec != nil:
					rec.maps = true
				case len(f) == 2 && f[0] == "inf" && rec != nil:
					x, err := strconv.Atoi(f[1])
					if err != nil {
						return nil, fmt.Errorf("%s: %q", p, line)
					}
					rec.infected = append(rec.infected, x)
				case len(f) == 2 && f[0] == "end" && rec != nil:
					rec.result = f[1]
				case len(f) == 3 && f[0] == "start":
					id, _ = strconv.Atoi(f[1])
					if f[2] != "*" && !strings.HasPrefix(f[2], "^(") {
						return nil, fmt.Errorf("%s: 想定していない -test.run %q", p, f[2])
					}
					alone = strings.HasPrefix(f[2], "^(") && !strings.Contains(f[2], "|")
				case len(f) == 2 && f[0] == "start":
					id = -1 // 変異なしの起動
					alone = strings.HasPrefix(f[1], "^(") && !strings.Contains(f[1], "|")
				case len(f) == 2 && f[0] == "b":
					if cur != nil {
						got = append(got, *cur)
					}
					test := prefix + f[1]
					cur = &vExec{id: id, test: test, version: w.version(test), result: "timeout"}
				case len(f) == 2 && f[0] == "h" && cur != nil:
					if ms, err := strconv.Atoi(f[1]); err == nil {
						cur.ran = time.Duration(ms) * time.Millisecond
					}
				case len(f) == 3 && f[0] == "t" && cur != nil:
					cur.result = f[2]
					got = append(got, *cur)
					cur = nil
				}
			}
			if cur != nil {
				got = append(got, *cur) // 止められた(timeout のまま)
			}
			if rec != nil {
				execs = append(execs, *rec)
				continue
			}
			if id < 0 {
				// 変異なしの起動。テスト 1 本だけのもの(単独の確かめ)を台帳に入れる。
				if alone && len(got) == 1 {
					e := got[0]
					e.base, e.alone = true, true
					execs = append(execs, e)
				}
				continue
			}
			for _, e := range got {
				e.sv, e.alone = w.sv(e.id), alone
				execs = append(execs, e)
			}
		}
	}
	return execs, nil
}

// vToolchain は本物の toolchain で、単独の確かめ(変異なしでテスト 1 本だけを実行する baseline)が上限で
// 止められたことを覚えます。偽のテストバイナリは起動のたびにログを書きますが、ログを作る前か、最初の行を書く前に
// 止められると、台帳に何も残りません。2026-12-15 に Windows の PC で、ファイルの操作が約 1 秒止まり、上限 0.8 秒
// (vAloneTimeout)の単独の確かめが空のログだけを残しました。runner は設計どおり、そのテストを単独で通ることを
// 裏付けられないとみなして全テストを一緒に実行しますが、台帳からは時間切れが見えず、一緒に実行した判定を
// 裏付けられずに「Killed の裏付け」と「Survived の裏付け」が破れていました。ログの最後の行を書いたあと、終わる前に
// 止められたときは、逆に、runner が時間切れとみなした確かめが、台帳では通ったことになります。
//
// そこで、上限の下側(vAloneTimeout から slack を引いた時間)以上動いてから上限で止められた単独の確かめを、
// 台帳の変異なしの単独の起動の「時間切れ」にします(withStops)。その実行の台帳にそのテストの単独の確かめが
// 通った行があれば、止められた確かめのログなので外し、時間切れの行を足します(runner は単独の確かめの結果を
// testSource.alone に覚え、同じ実行で同じテストを 2 度は確かめない。包みを外してやり直す道は、検査の世界にない)。
// 止められなかった起動は、これまでどおり偽のバイナリのログだけで裏付けます。単独の確かめをせずに一緒に実行する壊し方は、変える行がないので、これまでどおり捕まえます。
// 時間切れを通ったとみなす壊し方は、時間切れの行が増えるだけなので、これまでどおり捕まえます。
type vToolchain struct {
	realToolchain
	mu    sync.Mutex
	stops [][2]string // (作業ディレクトリ, テスト名)
}

func (tc *vToolchain) baseline(ctx context.Context, bin, pkgDir string, args []string) (time.Duration, error) {
	start := time.Now()
	took, err := tc.realToolchain.baseline(ctx, bin, pkgDir, args)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && time.Since(start) >= vAloneTimeout-slack(vAloneTimeout) && len(args) == 1 {
		if pat, ok := strings.CutPrefix(args[0], "-test.run=^("); ok {
			if test, ok := strings.CutSuffix(pat, ")$"); ok && !strings.Contains(test, "|") {
				tc.mu.Lock()
				tc.stops = append(tc.stops, [2]string{pkgDir, test})
				tc.mu.Unlock()
			}
		}
	}
	return took, err
}

// withStops は、1 つの実行の台帳 execs に、上限で止められた単独の確かめを、変異なしの単独の起動(時間切れ)として
// 入れたものを返します。止められたテストの、単独の確かめが通った行は外します。dirs は readLedger と同じ
// (ディレクトリ → そのテスト元のテストの ID の接頭辞)です。
func (tc *vToolchain) withStops(w vWorld, dirs map[string]string, execs []vExec) []vExec {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	for _, st := range tc.stops {
		prefix, ok := dirs[st[0]]
		if !ok {
			continue
		}
		test := prefix + st[1]
		execs = slices.DeleteFunc(execs, func(e vExec) bool {
			return e.base && e.alone && e.test == test && e.result == "pass"
		})
		execs = append(execs, vExec{id: -1, test: test, version: w.version(test), result: "timeout", base: true, alone: true})
	}
	return execs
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
	// narrowed と uninfected は、感染で絞った印(MutantResult.Narrowed と Uninfected)です。
	narrowed, uninfected bool
	// fresh は、この実行で判定した(使い回していない)報告の判定です。
	fresh bool
}

// backed は、判定 v が、いまの w と c で、台帳 ledger に裏付けられるかを確かめます。裏付けられなければ、
// 破れた性質の名前と説明を返します。
//
//   - 判定は、単独の起動で裏付けます(判定もテストを 1 本ずつ単独で実行する。モデルには、単独で落ちるテストの
//     あるテスト元はない)。遅いものと止まらないもののない世界では、Killed と Survived は、判定に使うべきテストを
//     1 本ずつ単独で実行したときの判定(truth)と同じ。
//   - Survived: 判定に使うべきテストが 1 つ以上あり、Tests がちょうどそれで、どのテストもいまの内容で
//     このミュータント(いまのスコープ)に対して単独で実行されて通った。ただし、感染で絞った印(narrowed)があれば、
//     実行しなかったテストは、いまの内容といまのスコープで記録して、このミュータントに感染しなかったこと(uninfected)で
//     代えてよい。uninfected の印があれば、どのテストもそうである。
//   - uninfected の印は Survived にだけ付く(速いテストは感染しなくても実行するので、narrowed とは限らない)。
//     --no-infection の回は、どの判定にも narrowed の印がない(感染で絞って出した判定を使い回さない)。
//   - Killed: 失敗したテストが、いま判定に使うべきテストで、いまの内容で、このミュータントに対して単独で失敗し、
//     いまの内容で変異なしに単独で通ったことがある(自然の順の 2 回の記録か、単独の確かめ)。
//   - 同じテスト元の判定に使うべきテストのどれかが、単独で通ることを裏付けられなかった(記録が落ち、変異なしの単独の
//     確かめも落ちたか時間切れ。判定の起動と同じ実行の台帳で見る。aloneFailedIn)なら、そのテスト元のテストは、
//     単独の起動でなく、テスト元の全テストを一緒に実行した起動で裏付ける(runner の plan は単位の
//     どれか 1 本でも裏付けられなければ単位を一緒に実行する。そのテストを単独で通ったとみなして単独で使う壊し方を
//     捕まえる)。単独の起動で裏付けるのは、同じ実行でも、すべての実行の台帳(aloneFailed)
//     でも、そのテスト元のどのテストも裏付けられなかったとわからないときだけ(ほかの実行で確かめが落ちたテストを、
//     確かめずに単独で使う壊し方を捕まえる)。
//   - Timeout: 判定に使うべきテストのどれかが、いまの内容で、いまの上限以上の時間、終わらなかった。
//   - NoCoverage: 判定に使うべきテストがない。
func backed(w vWorld, c vConfig, v verdict, ledger []vExec) (rule, why string) {
	cand := w.candidates(c, v.id)
	// unitFailed は、test か、test と同じテスト元の判定に使うべきテストのどれかが、failed かです(runner の単位)。
	unitFailed := func(test string, failed func(string) bool) bool {
		return failed(test) || slices.ContainsFunc(cand, func(u string) bool {
			return strings.HasPrefix(u, vPkgA+".") == strings.HasPrefix(test, vPkgA+".") && failed(u)
		})
	}
	ran := func(result, test string, least time.Duration) bool {
		return slices.ContainsFunc(ledger, func(e vExec) bool {
			if e.rec || e.base || e.id != v.id || e.sv != w.sv(v.id) || e.test != test || e.version != w.version(test) ||
				e.result != result || e.ran < least {
				return false
			}
			together := unitFailed(test, func(u string) bool { return aloneFailedIn(w, u, ledger, e.step) })
			if e.alone {
				return !together && !unitFailed(test, func(u string) bool { return aloneFailed(w, u, ledger) })
			}
			return together
		})
	}
	if v.status != "Survived" && v.uninfected {
		return "印の裏付け", fmt.Sprintf("%s なのに Uninfected の印がある", v.status)
	}
	if v.narrowed && c.noInf {
		return "印の裏付け", fmt.Sprintf("--no-infection の回に、感染で絞って出した %s(Narrowed)がある", v.status)
	}
	if v.uninfected && c.noInf {
		return "印の裏付け", fmt.Sprintf("--no-infection の回に、記録の印 Uninfected のある %s がある", v.status)
	}
	// 遅いものと止まらないものがない世界では、この実行で判定したものは、判定に使うべきテストを 1 本ずつ単独で
	// 実行したときと同じでなければならない(絞った組だけが変異と関係なく落ちる穴と、感染しないテストが効き目を
	// 打ち消す穴を捕まえる)。使い回したものと保存した記録は、前の実行の台帳で裏付ける(下)。モデルの変更は、import
	// 先の B を書き換えたときに A の結果も選び直すが、A のテストのハッシュは import 先の編集を追わない近似なので、
	// 使い回した判定は今の世界の結果と違ってよい。
	if v.fresh && w.timeless() && (v.status == "Killed" || v.status == "Survived") && v.status != w.truth(c, v.id) {
		return "単独の実行との一致", fmt.Sprintf("%s だが、判定に使うべきテスト %v を 1 本ずつ単独で実行すると %s", v.status, cand, w.truth(c, v.id))
	}
	switch v.status {
	case "Survived":
		if len(cand) == 0 {
			return "Survived の裏付け", "判定に使えるテストがないのに Survived"
		}
		if !vSameSet(v.tests, cand) {
			return "Survived の裏付け", fmt.Sprintf("Tests が %v で、判定に使うべきテスト %v と違う", v.tests, cand)
		}
		if w.fast && slices.Contains(cand, vTestB) && !ran("pass", vTestB, 0) {
			return "速いテストの実行", fmt.Sprintf("%s は速いのに、いまの内容で、このミュータントに対して実行して通したことがない", vTestB)
		}
		for _, t := range cand {
			switch {
			case v.uninfected:
				if !uninfected(w, v.id, t, ledger) {
					return "印の裏付け", fmt.Sprintf("Uninfected だが、%s を、いまの内容で 4 回記録して、このミュータントに感染しなかったことがない", t)
				}
			case ran("pass", t, 0):
			case v.narrowed && uninfected(w, v.id, t, ledger):
			default:
				return "Survived の裏付け", fmt.Sprintf("%s を、いまの内容で、このミュータントに対して通したことがない(感染しなかった記録もない)", t)
			}
		}
	case "Killed":
		if !slices.Contains(cand, v.killedBy) {
			return "Killed の裏付け", fmt.Sprintf("失敗したテスト %q が、いま判定に使うべきテスト %v にない", v.killedBy, cand)
		}
		if !ran("fail", v.killedBy, 0) {
			return "Killed の裏付け", fmt.Sprintf("%s が、いまの内容で、このミュータントに対して単独で失敗したことがない", v.killedBy)
		}
		if !passedAlone(w, v.killedBy, ledger) && !aloneFailed(w, v.killedBy, ledger) {
			return "単独で通ることの裏付け", fmt.Sprintf("%s が、いまの内容で、変異なしに単独で通ったことがない(2 回の記録も単独の確かめもない)", v.killedBy)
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
	for i, s := range steps {
		for _, e := range s.run.execs {
			e.step = i
			ledger = append(ledger, e)
		}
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
		v := verdict{id: r.ID, status: r.Status.String(), tests: r.Tests, killedBy: r.KilledBy, narrowed: r.Narrowed, uninfected: r.Uninfected, fresh: !r.Reused}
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
			v := verdict{id: id, status: e.Status, tests: e.Tests, killedBy: e.KilledBy, narrowed: e.Narrowed, uninfected: e.Uninfected}
			// 保存した記録は、--no-infection の回でも Narrowed のものが残ってよい(--since の併合で、判定しなかった
			// 記録をそのまま残す。--no-infection の回は、それを使わない)。
			c := last.c
			c.noInf = false
			if rule, why := backed(last.w, c, v, ledger); rule != "" {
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
	return configsInf(crosses, shorts, only0s, offOnly)
}

// configsInf は configs に、--no-infection のあるなし(noInfs)を足したものです。
func configsInf(crosses, shorts, only0s, noInfs []bool) []vConfig {
	var cs []vConfig
	for _, cr := range crosses {
		alls := []bool{false}
		if cr {
			alls = both
		}
		for _, all := range alls {
			for _, sh := range shorts {
				for _, o := range only0s {
					for _, ni := range noInfs {
						cs = append(cs, vConfig{cross: cr, all: all, short: sh, only0: o, noInf: ni})
					}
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
	// secondFor が nil でなければ、1 回目の設定 c と変更 ch での 2 回目の設定を、second の代わりに返します。
	secondFor func(c vConfig, ch vChange) []vConfig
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

// TestVerifyReuseLedger は、手で作った台帳を backed に渡して、単独の確かめの止まりの直し(vToolchain と
// aloneFailedIn。2026-12-15)の 3 つの守りを 1 つずつ確かめます。台帳だけを使うので、時間にも機械にも左右されません。
// 3 つ目の守り(単独の起動を、すべての実行の台帳でも見る)は、範囲と止まりのテストの合否を変えないので、ここだけが
// 押さえます。
//
//  1. 止められた単独の確かめは、その実行の台帳で時間切れにする(withStops。通った行は外す)。
//  2. 一緒の起動は、その起動と同じ実行の台帳で、同じテスト元のテストのどれかが単独で通ることを裏付けられなかった
//     ときだけ認める(ほかのテスト元の止まりでは認めない)。
//  3. 単独の起動は、すべての実行の台帳でも、そのテスト元のどのテストも裏付けられなかったとわからないときだけ認める。
func TestVerifyReuseLedger(t *testing.T) {
	// base は変異なしの単独の確かめの行、run はミュータント id の判定の起動の行です。step は何回目の実行かです。
	base := func(w vWorld, step int, test, result string) vExec {
		return vExec{id: -1, test: test, version: w.version(test), result: result, base: true, alone: true, step: step}
	}
	run := func(w vWorld, step, id int, test, result string, alone bool, ran time.Duration) vExec {
		return vExec{id: id, sv: w.sv(id), test: test, version: w.version(test), result: result, alone: alone, step: step, ran: ran}
	}
	killed := func(by string, tests ...string) verdict {
		return verdict{id: 0, status: "Killed", killedBy: by, tests: tests, fresh: true}
	}
	survived := func(id int, tests ...string) verdict {
		return verdict{id: id, status: "Survived", tests: tests, fresh: true}
	}
	timeout := func(tests ...string) verdict { return verdict{id: 0, status: "Timeout", tests: tests, fresh: true} }
	hangF := vWorld{out0B: "fail", inf0B: "failhang", out0A: "pass", out1A: "pass"}
	hangP := vWorld{out0B: "pass", inf0B: "failhang", out0A: "pass", out1A: "pass"}
	plainF := vWorld{out0B: "fail", out0A: "pass", out1A: "pass"}
	plainP := vWorld{out0B: "pass", out0A: "pass", out1A: "pass"}
	trio := vWorld{trio: true, out0B: "pass", outBE: "pass", outBV: "fail", out0A: "pass", out1A: "pass"}
	crossW := vWorld{out0B: "pass", out0A: "fail", out1A: "pass"}
	const ok = "" // 破れない
	for _, x := range []struct {
		name   string
		w      vWorld
		c      vConfig
		ledger []vExec
		v      verdict
		want   string // 破れる性質
	}{
		// 守り 3: ほかの実行で確かめが時間切れになったか落ちたテストを、この実行で確かめずに単独で使う。
		{"守り 3、Killed", hangF, vConfig{}, []vExec{base(hangF, 0, vTestB, "timeout"), run(hangF, 1, 0, vTestB, "fail", true, 0)},
			killed(vTestB, vTestB), "Killed の裏付け"},
		{"守り 3、Survived", hangP, vConfig{}, []vExec{base(hangP, 0, vTestB, "timeout"), run(hangP, 1, 0, vTestB, "pass", true, 0)},
			survived(0, vTestB), "Survived の裏付け"},
		{"守り 3、A が変異なしで落ちていた実行のあとで直った実行", plainP, vConfig{cross: true},
			[]vExec{base(plainP, 0, vTestA, "fail"), run(plainP, 1, 1, vTestA, "pass", true, 0)}, survived(1, vTestA), "Survived の裏付け"},
		{"守り 3 の対照、同じ実行の時間切れと一緒の起動", hangF, vConfig{},
			[]vExec{base(hangF, 1, vTestB, "timeout"), run(hangF, 1, 0, vTestB, "fail", false, 0)}, killed(vTestB, vTestB), ok},
		// 守り 2(同じ実行): 前の実行で単独で通っても、この実行の確かめが止まれば一緒に実行してよい。
		{"守り 2、同じ実行の止まりで一緒の起動を認める", plainF, vConfig{},
			[]vExec{base(plainF, 0, vTestB, "pass"), base(plainF, 1, vTestB, "timeout"), run(plainF, 1, 0, vTestB, "fail", false, 0)},
			killed(vTestB, vTestB), ok},
		{"守り 2、止まりのない実行の一緒の起動は認めない", plainF, vConfig{},
			[]vExec{base(plainF, 0, vTestB, "pass"), run(plainF, 1, 0, vTestB, "fail", false, 0)}, killed(vTestB, vTestB), "Killed の裏付け"},
		{"守り 2、止まった実行の単独の起動は認めない", plainF, vConfig{},
			[]vExec{base(plainF, 0, vTestB, "pass"), base(plainF, 1, vTestB, "timeout"), run(plainF, 1, 0, vTestB, "fail", true, 0)},
			killed(vTestB, vTestB), "Killed の裏付け"},
		// 守り 2(単位ごと): 同じテスト元のほかのテストの確かめが止まれば一緒に実行してよい。ほかのテスト元では認めない。
		{"守り 2、単位のほかのテストの止まりで一緒の起動を認める", trio, vConfig{},
			[]vExec{base(trio, 0, vTestB, "pass"), base(trio, 0, vTestBE, "timeout"), base(trio, 0, vTestBV, "pass"),
				run(trio, 0, 0, vTestBV, "fail", false, 0)}, killed(vTestBV, vTestB, vTestBE, vTestBV), ok},
		{"守り 2、単位に止まりがなければ一緒の起動は認めない", trio, vConfig{},
			[]vExec{base(trio, 0, vTestB, "pass"), base(trio, 0, vTestBE, "pass"), base(trio, 0, vTestBV, "pass"),
				run(trio, 0, 0, vTestBV, "fail", false, 0)}, killed(vTestBV, vTestB, vTestBE, vTestBV), "Killed の裏付け"},
		{"守り 2、ほかのテスト元の止まりでは一緒の起動を認めない", crossW, vConfig{cross: true, all: true},
			[]vExec{base(crossW, 0, vTestB, "timeout"), base(crossW, 0, vTestA, "pass"), run(crossW, 0, 0, vTestA, "fail", false, 0)},
			killed(vTestA, vTestB, vTestA), "Killed の裏付け"},
		// Timeout: 変異なしの単独の時間切れの行(止まりから足す行も)は、Timeout を裏付けない。一緒の起動の時間切れは、
		// 同じ実行に止まりがあるときだけ認める。
		{"Timeout、変異なしの行だけ(既定の上限)", plainP, vConfig{},
			[]vExec{{id: -1, test: vTestB, version: plainP.version(vTestB), result: "timeout", base: true, alone: true, ran: 6 * time.Second}},
			timeout(vTestB), "Timeout の裏付け"},
		{"Timeout、変異なしの行だけ(--timeout 1s)", plainP, vConfig{short: true},
			[]vExec{{id: -1, test: vTestB, version: plainP.version(vTestB), result: "timeout", base: true, alone: true, ran: 6 * time.Second}},
			timeout(vTestB), "Timeout の裏付け"},
		{"Timeout、単独の起動", plainP, vConfig{}, []vExec{run(plainP, 0, 0, vTestB, "timeout", true, 4900*time.Millisecond)},
			timeout(vTestB), ok},
		{"Timeout、同じ実行の止まりと一緒の起動", plainP, vConfig{},
			[]vExec{base(plainP, 0, vTestB, "timeout"), run(plainP, 0, 0, vTestB, "timeout", false, 4900*time.Millisecond)}, timeout(vTestB), ok},
		{"Timeout、止まりのない一緒の起動", plainP, vConfig{}, []vExec{run(plainP, 0, 0, vTestB, "timeout", false, 4900*time.Millisecond)},
			timeout(vTestB), "Timeout の裏付け"},
		{"Timeout、ほかの実行の止まりと一緒の起動", plainP, vConfig{},
			[]vExec{base(plainP, 0, vTestB, "timeout"), run(plainP, 1, 0, vTestB, "timeout", false, 4900*time.Millisecond)},
			timeout(vTestB), "Timeout の裏付け"},
	} {
		if rule, why := backed(x.w, x.c, x.v, x.ledger); rule != x.want {
			t.Errorf("%s: 破れた性質が「%s」(%s)で、期待は「%s」", x.name, rule, why, x.want)
		}
	}
	// 守り 1: 止められた確かめの通った行を外して時間切れの行を足し、ほかのテストの行は残す。
	tc := &vToolchain{stops: [][2]string{{"dirB", vTestB}}}
	got := tc.withStops(trio, map[string]string{"dirB": "", "dirA": vPkgA + "."},
		[]vExec{base(trio, 0, vTestB, "pass"), base(trio, 0, vTestBE, "pass")})
	if slices.ContainsFunc(got, func(e vExec) bool { return e.test == vTestB && e.result == "pass" }) ||
		!slices.ContainsFunc(got, func(e vExec) bool { return e.test == vTestB && e.base && e.alone && e.result == "timeout" }) ||
		!slices.ContainsFunc(got, func(e vExec) bool { return e.test == vTestBE && e.result == "pass" }) {
		t.Errorf("守り 1: withStops が、止められた TestB の通った行を時間切れに替え、TestBE の行を残していない: %+v", got)
	}
}

// TestVerifyReuseAloneStall は、単独の確かめが上限で止められても(機械のファイルの操作が止まった形)、一緒に実行した
// 判定を台帳で裏付けられることを確かめます(vToolchain)。偽のバイナリは、GOMUTATOR_VERIFY_STALL があると、単独の
// 確かめで 1 秒止まります(上限は 0.8 秒)。start はログの最初の行を書く前(台帳に何も残らない)、end は最後の行を
// 書いたあと(台帳には通ったと残る)です。B に 3 本あり、1 本だけが止まる形(state の範囲の世界)も確かめます。
func TestVerifyReuseAloneStall(t *testing.T) {
	h := newVHarness(t)
	for _, pos := range []string{"start", "end"} {
		t.Setenv("GOMUTATOR_VERIFY_STALL", pos)
		for _, c := range []vConfig{{noInf: true}, {cross: true, noInf: true}} {
			for _, out := range []string{"pass", "fail"} {
				w := vWorld{out0B: out, out0A: "pass", out1A: "pass"}
				r, err := h.run(w, c, nil)
				if err != nil {
					t.Fatal(err)
				}
				// 止まりが効いて、単独の確かめが時間切れになり、M0 を一緒に実行したこと(効いていなければ、この検査は
				// 何も確かめない)。
				if !slices.ContainsFunc(r.results, func(m MutantResult) bool { return m.ID == 0 && m.together }) {
					t.Errorf("%s で止まる。%s。%s: M0 を一緒に実行していない(単独の確かめが止まっていない): %s", pos, c, w, describe(r.results))
				}
				for rule, why := range check([]vStep{{w, c, r}}, false) {
					t.Errorf("%s で止まる。%s。%s: 性質「%s」が破れました: %s", pos, c, w, rule, why)
				}
			}
		}
		// B に 3 本あり、TestBE の単独の確かめだけが止まる形。runner は単位を一緒に実行するので、単独で通った TestB と
		// TestBV の判定も、一緒に実行した起動で裏付ける。
		t.Setenv("GOMUTATOR_VERIFY_STALL", pos+" "+vTestBE)
		for _, out := range []string{"pass", "fail"} {
			w := vWorld{trio: true, dirty: true, out0B: "pass", outBE: "pass", outBV: out, out0A: "pass", out1A: "pass"}
			c := vConfig{noInf: true}
			r, err := h.run(w, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(r.results, func(m MutantResult) bool { return m.ID == 0 && m.together }) {
				t.Errorf("%s で TestBE だけ止まる。%s。%s: M0 を一緒に実行していない: %s", pos, c, w, describe(r.results))
			}
			for rule, why := range check([]vStep{{w, c, r}}, false) {
				t.Errorf("%s で TestBE だけ止まる。%s。%s: 性質「%s」が破れました: %s", pos, c, w, rule, why)
			}
		}
		// 1 回目は止まらずに記録で単独で通り、F0 を書き換えた 2 回目(--no-infection。単独の確かめをする)だけ単独の
		// 確かめが止まる形。2 回目は一緒に実行するので、2 回目の台帳で裏付ける(前の実行で単独で通ったことは使わない)。
		for _, out := range []string{"pass", "fail"} {
			w1 := vWorld{out0B: out, out0A: "pass", out1A: "pass"}
			c1, c2 := vConfig{}, vConfig{noInf: true}
			t.Setenv("GOMUTATOR_VERIFY_STALL", "")
			r1, err := h.run(w1, c1, nil)
			if err != nil {
				t.Fatal(err)
			}
			w2 := w1
			w2.sv0 = 1
			t.Setenv("GOMUTATOR_VERIFY_STALL", pos)
			r2, err := h.run(w2, c2, r1.snap)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(r2.results, func(m MutantResult) bool { return m.ID == 0 && m.together && !m.Reused }) {
				t.Errorf("%s で止まる。%s → %s: 2 回目に M0 を一緒に実行していない: %s", pos, w1, w2, describe(r2.results))
			}
			for rule, why := range check([]vStep{{w1, c1, r1}, {w2, c2, r2}}, false) {
				t.Errorf("%s で止まる。%s → %s: 性質「%s」が破れました: %s", pos, w1, w2, rule, why)
			}
		}
	}
}

func TestVerifyReuse(t *testing.T) {
	h := newVHarness(t)
	for _, sc := range []struct {
		name  string
		scope vScope
	}{
		{"timeless", timelessScope()},
		{"timeouts", timeoutScope()},
		{"infection", infectionScope()},
		{"state", stateScope()},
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
	// GOMUTATOR_VERIFY_FAST があれば、最初に性質が破れたところで、残りの実行をやめる(壊し方を確かめるとき用)。
	fast := os.Getenv("GOMUTATOR_VERIFY_FAST") != ""
	var stopped atomic.Bool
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
			if fast {
				stopped.Store(true)
			}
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
				if stopped.Load() {
					return nil
				}
				r1, err := h.run(w, c, nil)
				if err != nil {
					return fmt.Errorf("1 回目(%s。%s): %w", c, w, err)
				}
				s1 := vStep{w, c, r1}
				record([]vStep{s1}, []string{"キャッシュなしで実行"}, check([]vStep{s1}, false))
				for _, ch := range sc.change(w) {
					second := sc.second
					if sc.secondFor != nil {
						second = sc.secondFor(c, ch)
					}
					for _, c2 := range second {
						firstWG.Add(1)
						go func() {
							jobs <- func() error {
								defer firstWG.Done()
								if stopped.Load() {
									return nil
								}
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

// passedAlone は、テスト t が、いまの内容で、変異なしに単独で通ったことが台帳で裏付けられるかを返します。同じ実行の
// 中で自然の順の 2 回の記録が通ったか(map の順を変えた回は、判定の起動と同じ実行ではないので数えない。fail1 の
// 世界で、順を変えた回だけで裏付けたとみなす壊し方を捕まえる)、変異なしの単独の確かめが通ったときです。
func passedAlone(w vWorld, t string, ledger []vExec) bool {
	recs := map[int]int{}
	for _, e := range ledger {
		if e.test != t || e.version != w.version(t) || e.result != "pass" {
			continue
		}
		if e.base {
			return true
		}
		if e.rec && !e.reordered {
			recs[e.step]++
		}
	}
	for _, n := range recs {
		if n >= 2 {
			return true
		}
	}
	return false
}

// aloneFailedIn は aloneFailed を、実行 step(台帳の行の step)の行だけで見たものです。runner は、単独で通るかを
// 実行ごとに、その実行の記録と単独の確かめで決めるので(testSource.rec と alone)、判定の起動がテストを一緒に
// 実行したか単独で実行したかは、その起動と同じ実行の裏付けで決まります。決定的な世界では、同じ内容のテストの
// 裏付けはどの実行でも同じですが、機械が止まって単独の確かめが時間切れになると(vToolchain)、前の実行で単独で
// 通ったテストでも、その実行では一緒に実行します。
func aloneFailedIn(w vWorld, t string, ledger []vExec, step int) bool {
	var in []vExec
	for _, e := range ledger {
		if e.step == step {
			in = append(in, e)
		}
	}
	return aloneFailed(w, t, in)
}

// aloneFailed は、テスト t が、いまの内容で、単独で通ることを裏付けられなかった(記録がどれも落ちず通ったことがなく、
// 変異なしの単独の確かめが落ちたか時間切れになった)ことが台帳でわかるかを返します。そのテストを使う単位は、テスト元の
// 全テストを一緒に実行して判定します。
func aloneFailed(w vWorld, t string, ledger []vExec) bool {
	if passedAlone(w, t, ledger) {
		return false
	}
	return slices.ContainsFunc(ledger, func(e vExec) bool {
		return e.base && e.test == t && e.version == w.version(t) && e.result != "pass"
	})
}

// uninfected は、テスト t を、いまの内容といまのスコープで記録して、ミュータント id に感染しなかったことが、台帳で
// 裏付けられるかを返します。同じ内容とスコープの記録がどれも落ちておらず、どれも id に感染しておらず、同じ実行の中で
// recordPasses 回(自然の順の 2 回と、map の順を変えた昇順と降順の 2 回)記録しているときです(守り: 回どうしで
// 食い違ったら絞らない。順を変えた回だけの感染も、ここで感染に数える)。自然の順の 2 回がどちらも包んだ map の range に
// 来なかったなら、順を変えた回はなくてよい(順を変えても同じなので、runner は省く)。どちらか 1 回でも来たなら、昇順と
// 降順の両方が要る(片方の順を別の順で代える壊し方と、片方の自然の回だけを見て省く
// 壊し方を捕まえる)。
func uninfected(w vWorld, id int, t string, ledger []vExec) bool {
	natural, maps := map[int]int{}, map[int]bool{}
	reordered := map[int]map[string]bool{}
	for _, e := range ledger {
		if !e.rec || e.test != t || e.version != w.version(t) || id == 0 && e.sv0 != w.sv0 {
			continue
		}
		if e.result != "pass" || slices.Contains(e.infected, id) {
			return false
		}
		if e.reordered {
			if reordered[e.step] == nil {
				reordered[e.step] = map[string]bool{}
			}
			reordered[e.step][e.order] = true
		} else {
			natural[e.step]++
			maps[e.step] = maps[e.step] || e.maps
		}
	}
	for step, n := range natural {
		if n >= 2 && (!maps[step] || reordered[step]["asc"] && reordered[step]["desc"]) {
			return true
		}
	}
	return false
}

// infectionScope は、感染で選ぶ場合です。M0 の TestB と TestA での、M1 の TestA での結果と感染(する、しない、
// 1 回目だけ、2 回目以降だけ、map の順を変えた回だけ、記録が落ちる)の組み合わせと、A が変異なしで落ちる世界を、--cross-package の 3 つと
// --no-infection のあるなしで 1 回目に実行します。変更は、なし、B のテストの書き換え、A のテストの書き換え、F0 の
// 書き換え(感染も選び直す)、A が環境で直る、で、2 回目は、変更なしなら設定のすべて、それ以外は 1 回目と同じ
// --cross-package で --no-infection のあるなしです(感染しない組は、結果が pass のものだけを作る)。
func infectionScope() vScope {
	type pair struct{ out, inf string }
	// {"fail", "fail"} は、記録が落ち、変異なしの単独の確かめで通り、ミュータントで落ちるテスト(単独で通ることの裏付けを通る)。
	// fail1 は、記録の 1 回目だけが落ち、2 回目は感染しないテスト(片方の記録だけで単独で通る・感染しないとみなすと、
	// 守りと単独の確かめを素通りする)。failhang は、記録が落ち、変異なしの単独の確かめが
	// 時間切れになるテスト(時間切れを通ったとみなすと、止まらないテストを単独で使う)。{"fail", "order"} は、
	// 自然の順の記録では感染せず、map の順を変えた回だけで感染し、判定の起動では落ちるテスト(FirstBig の形。順を変えた
	// 回を見ないと、感染しなかったとみなして外す)。
	bPairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}, {"fail", "first"}, {"fail", "second"}, {"fail", "order"}, {"pass", "fail"},
		{"fail", "fail"}, {"pass", "fail1"}, {"fail", "fail1"}, {"pass", "failhang"}, {"fail", "failhang"}}
	a0Pairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}, {"fail", "first"}}
	a1Pairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
	simple := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
	var ws []vWorld
	for _, b := range bPairs {
		for _, a0 := range a0Pairs {
			for _, a1 := range a1Pairs {
				ws = append(ws, vWorld{out0B: b.out, inf0B: b.inf, out0A: a0.out, inf0A: a0.inf, out1A: a1.out, inf1A: a1.inf})
			}
		}
		for _, a0 := range []pair{{"pass", ""}, {"pass", "no"}} {
			ws = append(ws, vWorld{brokenA: true, out0B: b.out, inf0B: b.inf, out0A: a0.out, inf0A: a0.inf, out1A: "pass"})
		}
	}
	// 限った組(時間のため、A は感染しない合格だけで、変更は「変更なし」だけ)。どれも、ほかの世界では捕まえられない
	// 壊し方と対にしてある。asc と desc は、片方の
	// 順を別の順で代える壊し方、map2 は、順を変えた回を自然の順の 1 回目だけで決めて省く壊し方と、3 つ目の波を記録しない
	// 壊し方、fail2 は、単独で通ることを自然の順の 1 回目の記録だけで裏付ける壊し方、fast は、速いテストを外す壊し方と、
	// --no-infection の回に Uninfected の印を出す壊し方(速いテストだけで決めた Survived は Narrowed でないので使い回す)。
	// 先に並べる(GOMUTATOR_VERIFY_FAST で壊し方を確かめるとき、早く当たるように)。
	limited := []pair{{"fail", "asc"}, {"fail", "desc"}, {"fail", "map2"}, {"fail", "fail2"}}
	var lws []vWorld
	for _, b := range limited {
		lws = append(lws, vWorld{out0B: b.out, inf0B: b.inf, out0A: "pass", inf0A: "no", out1A: "pass", inf1A: "no"})
	}
	lws = append(lws, vWorld{fast: true, out0B: "pass", inf0B: "no", out0A: "pass", inf0A: "no", out1A: "pass", inf1A: "no"})
	ws = append(lws, ws...)
	change := func(w vWorld) []vChange {
		cs := []vChange{{"変更なし", w}}
		if w.inf0B == "failhang" || w.fast || slices.ContainsFunc(limited, func(b pair) bool { return b.inf == w.inf0B }) {
			// 止まらないテストのある世界は、単独の確かめのたびに上限まで待つので、変更なしだけにする(時間のため)。
			// 限った組も同じ。
			return cs
		}
		for _, b := range bPairs {
			if b.inf == "failhang" {
				continue // 変更の先には入れない(同じ理由)
			}
			n := w
			n.tvB, n.out0B, n.inf0B = w.tvB+1, b.out, b.inf
			cs = append(cs, vChange{"B のテストを書き換える", n})
		}
		for _, a0 := range a0Pairs {
			for _, a1 := range a1Pairs {
				n := w
				n.tvA, n.out0A, n.inf0A, n.out1A, n.inf1A = w.tvA+1, a0.out, a0.inf, a1.out, a1.inf
				cs = append(cs, vChange{"A のテストを書き換える", n})
			}
		}
		for _, b := range simple {
			for _, a0 := range simple {
				n := w
				n.sv0, n.out0B, n.inf0B, n.out0A, n.inf0A = 1-w.sv0, b.out, b.inf, a0.out, a0.inf
				cs = append(cs, vChange{"F0 を書き換える", n})
			}
		}
		if w.brokenA {
			n := w
			n.brokenA = false
			cs = append(cs, vChange{"A が環境で直る", n})
		}
		return cs
	}
	first := configsInf(both, offOnly, offOnly, both)
	secondFor := func(c vConfig, ch vChange) []vConfig {
		if ch.name == "変更なし" {
			return first
		}
		var cs []vConfig
		for _, ni := range both {
			c2 := c
			c2.noInf = ni
			cs = append(cs, c2)
		}
		return cs
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
}

// stateScope は、B のテストが 3 本(TestB、TestBE、TestBV。どれも M0 を通る)の場合です。1 回目は、3 本それぞれの
// M0 の結果と感染(感染して合格、感染して不合格、感染せずに合格)のすべてと、テストどうしの状態(TestB が汚し、TestBE が
// 戻し、TestBV は汚れていると落ちる)のあるなしを、--cross-package のなしと全部の範囲、--no-infection のあるなしで
// 実行します。絞った組が空でなく単位より小さい道と、絞った組だけが変異と関係なく落ちる道を通ります。
// 変更は、なし、B のテストの書き換え(状態のあるなし、TestBE の感染、TestBV の結果を入れ替える)で、2 回目は、変更なしなら
// 設定のすべて、それ以外は 1 回目と同じ --cross-package で --no-infection のあるなしです。
func stateScope() vScope {
	type pair struct{ out, inf string }
	pairs := []pair{{"pass", ""}, {"fail", ""}, {"pass", "no"}}
	var ws []vWorld
	for _, d := range pairs {
		for _, e := range pairs {
			for _, v := range pairs {
				for _, dirty := range both {
					ws = append(ws, vWorld{trio: true, dirty: dirty, out0B: d.out, inf0B: d.inf, outBE: e.out, infBE: e.inf,
						outBV: v.out, infBV: v.inf, out0A: "pass", out1A: "pass"})
				}
			}
		}
	}
	change := func(w vWorld) []vChange {
		cs := []vChange{{"変更なし", w}}
		n := w
		n.tvB, n.dirty = w.tvB+1, !w.dirty
		cs = append(cs, vChange{"B のテストを書き換える(状態)", n})
		n = w
		n.tvB = w.tvB + 1
		if n.infBE == "no" {
			n.infBE = ""
		} else {
			n.infBE, n.outBE = "no", "pass"
		}
		cs = append(cs, vChange{"B のテストを書き換える(TestBE の感染)", n})
		if w.infBV == "" {
			n = w
			n.tvB = w.tvB + 1
			if w.outBV == "pass" {
				n.outBV = "fail"
			} else {
				n.outBV = "pass"
			}
			cs = append(cs, vChange{"B のテストを書き換える(TestBV の結果)", n})
		}
		return cs
	}
	first := []vConfig{{}, {noInf: true}, {cross: true, all: true}, {cross: true, all: true, noInf: true}}
	secondFor := func(c vConfig, ch vChange) []vConfig {
		if ch.name == "変更なし" {
			return first
		}
		c1, c2 := c, c
		c1.noInf, c2.noInf = false, true
		return []vConfig{c1, c2}
	}
	return vScope{first: ws, firstCfg: first, change: change, secondFor: secondFor}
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
