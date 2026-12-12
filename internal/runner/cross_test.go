package runner

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
)

// crossModule は、テストのない b を、a のテストだけが通るモジュールです。e2e はテストファイルだけのパッケージで、
// b.Pos(0) を確かめます。
var crossModule = map[string]string{
	"go.mod": "module example.com/cross\n\ngo 1.22\n",
	"b/b.go": `package b

func Pos(x int) bool { return x > 0 }

func Unused(x int) int { return x + 1 }
`,
	"a/a.go": `package a

import "example.com/cross/b"

func Sign(x int) int {
	if b.Pos(x) {
		return 1
	}
	return 0
}
`,
	"a/a_test.go": `package a

import "testing"

func TestSign(t *testing.T) {
	if Sign(5) != 1 || Sign(-5) != 0 {
		t.Fatal("Sign")
	}
}
`,
	"e2e/e2e_test.go": `package e2e

import (
	"testing"

	"example.com/cross/b"
)

func TestZero(t *testing.T) {
	if b.Pos(0) {
		t.Fatal("Pos(0)")
	}
}
`,
}

// crossWorld は crossModule のテストの世界です(本物のテストで手で導いた判定と同じ)。a.TestSign は Sign と b.Pos を
// 通り、Pos の >→>= は Sign(5) と Sign(-5) では結果が同じなので通り抜ける。e2e.TestZero は b.Pos を通る。
func crossWorld() map[string][]*fakeTest {
	return map[string][]*fakeTest{
		"example.com/cross/a": {
			{name: "TestSign", covers: []string{"Sign", "example.com/cross/b.Pos"}, survive: []string{"example.com/cross/b.Pos >→>="}},
		},
		"example.com/cross/e2e": {
			{name: "TestZero", covers: []string{"example.com/cross/b.Pos"}},
		},
	}
}

// crossWant は、crossModule の 1 個のミュータントの期待です。
type crossWant struct {
	status   Status
	killedBy string // KilledBy。example.com/cross/ は省く
}

// crossKey は、ミュータントを「パッケージ/関数:元→置換」で表します(コメントを足しても変わらないよう、行を入れない)。
func crossKey(r MutantResult) string {
	return strings.TrimPrefix(r.PkgPath, "example.com/cross/") + "/" + strings.TrimPrefix(r.Scope, "func ") + ":" + r.Original + "→" + r.Replacement
}

// checkCross は、ミュータントの判定と、失敗したテストを確かめます。
func checkCross(t *testing.T, step string, rep *Report, want map[string]crossWant) {
	t.Helper()
	if len(rep.Results) != len(want) {
		t.Errorf("%s: ミュータントの数 = %d, want %d", step, len(rep.Results), len(want))
	}
	for _, r := range rep.Results {
		w, ok := want[crossKey(r)]
		if !ok {
			t.Errorf("%s: 思っていないミュータント %s", step, crossKey(r))
			continue
		}
		if killedBy := strings.TrimPrefix(r.KilledBy, "example.com/cross/"); r.Status != w.status || killedBy != w.killedBy {
			t.Errorf("%s: %s: %s(%s), want %s(%s)", step, crossKey(r), r.Status, r.KilledBy, w.status, w.killedBy)
		}
	}
}

// crossAll は、--cross-package を付けた ./... の期待です(手で導いた値)。a の 3 個はそのパッケージのテストなので
// 名前だけ。b の Pos の >→>= 以外の 5 個は a.TestSign で、>→>= は a.TestSign を通り抜けて e2e.TestZero で検出する。
// Unused はどのテストも通らない。
var crossAll = map[string]crossWant{
	"a/Sign:条件→true":      {Killed, "TestSign"},
	"a/Sign:条件→false":     {Killed, "TestSign"},
	"a/Sign:return→ゼロ値":   {Killed, "TestSign"},
	"b/Pos:>→<":           {Killed, "a.TestSign"},
	"b/Pos:>→<=":          {Killed, "a.TestSign"},
	"b/Pos:>→>=":          {Killed, "e2e.TestZero"},
	"b/Pos:>→==":          {Killed, "a.TestSign"},
	"b/Pos:>→!=":          {Killed, "a.TestSign"},
	"b/Pos:return→ゼロ値":    {Killed, "a.TestSign"},
	"b/Unused:+→-":        {NoCoverage, ""},
	"b/Unused:return→ゼロ値": {NoCoverage, ""},
}

// withoutE2E は、crossAll から e2e のテストを使わなかったときの期待です。>→>= は a.TestSign を通り抜けて Survived。
func withoutE2E() map[string]crossWant {
	want := maps.Clone(crossAll)
	want["b/Pos:>→>="] = crossWant{Survived, ""}
	return want
}

// crossOff は、--cross-package を付けないときの ./... の期待です。b にはテストがないので、8 個とも NoCoverage。
func crossOff() map[string]crossWant {
	want := map[string]crossWant{}
	for k, w := range crossAll {
		if strings.HasPrefix(k, "b/") {
			w = crossWant{NoCoverage, ""}
		}
		want[k] = w
	}
	return want
}

// results は、rep の結果を MutantKey から引けるようにします。
func results(rep *Report) map[string]MutantResult {
	got := map[string]MutantResult{}
	for _, r := range rep.Results {
		got[r.Key] = r
	}
	return got
}

func newCrossEnv(t *testing.T) *fakeEnv {
	c := newFakeEnv(t, crossModule, crossWorld())
	// テスト元とリンク先は go list から決めるので、本物を使う。テストの中の編集は import とファイルの一覧を
	// 変えないので、パターンごとに 1 回だけ起こして使い回す(ファイルの中身は depHashes が毎回読む)。
	c.f.list = memoList(realToolchain{}.listDeps)
	return c
}

// memoList は、go list の出力をパターンごとに覚えて返します。
func memoList(list func(ctx context.Context, dir string, patterns []string) ([]byte, error)) func(ctx context.Context, dir string, patterns []string) ([]byte, error) {
	var mu sync.Mutex
	seen := map[string][]byte{}
	return func(ctx context.Context, dir string, patterns []string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.Join(patterns, " ")
		if out, ok := seen[key]; ok {
			return out, nil
		}
		out, err := list(ctx, dir, patterns)
		if err == nil {
			seen[key] = out
		}
		return out, err
	}
}

// crossConfig は、全 mutator で、キャッシュなしの設定です。
func (c *fakeEnv) crossConfig(cross bool, patterns ...string) Config {
	cfg := c.config(patterns...)
	cfg.Mutators, cfg.CacheDir, cfg.CrossPackage = nil, "", cross
	return cfg
}

// TestRunCrossPackage は、--cross-package を付けたとき、テストのない b のミュータントを、b をリンクする a と、
// テストファイルだけのパッケージ e2e のテストで判定することと、パターンに入れていないパッケージのテストは
// 使わないことを確かめます。付けなければ、自分のパッケージのテストだけで判定します(go list は、キャッシュを
// 使わなくても、テスト元のテストファイルをビルド制約で数えるために起こす)。
func TestRunCrossPackage(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	listed := 0
	c.f.list = memoList(func(ctx context.Context, dir string, patterns []string) ([]byte, error) {
		listed++
		return realToolchain{}.listDeps(ctx, dir, patterns)
	})

	// フラグなしの ./...: ビルドは a の 1 回ずつ、実行は a の 3 個。キャッシュを使わなくても go list は起こす。
	rep, _ := c.runConfig(c.crossConfig(false, "./..."))
	checkCross(t, "フラグなし", rep, crossOff())
	expectRuns(t, "フラグなし", rep, 1, 1, 3)
	if listed != 1 {
		t.Errorf("フラグなし: go list を %d 回起こした, want 1", listed)
	}
	if score, _, _ := rep.Score(); score < 27.2 || score > 27.3 {
		t.Errorf("フラグなし: スコア = %.1f%%, want 27.3%%(11 個中 3 個)", score)
	}

	// ./...: 切り替え用とカバレッジ用のビルドは a と e2e の 2 回ずつ。実行は a の 3 個、b の Pos の 5 個(a で検出)、
	// >→>= の 2 回(a で通り抜け、e2e で検出)で 10 回。
	c.f.takeRuns()
	rep, _ = c.runConfig(c.crossConfig(true, "./..."))
	checkCross(t, "./...", rep, crossAll)
	expectRuns(t, "./...", rep, 2, 2, 10)
	if listed != 1 {
		t.Errorf("./...: go list を %d 回起こした, want 1(同じパターンなので、前の回の結果を使う)", listed)
	}
	if score, _, _ := rep.Score(); score < 81.8 || score > 81.9 {
		t.Errorf("./...: スコア = %.1f%%, want 81.8%%(11 個中 9 個)", score)
	}
	// b の Pos のミュータントは、a.TestSign と e2e.TestZero の両方が通る(テスト元の順に並ぶ)。
	for _, r := range rep.Results {
		if strings.HasSuffix(r.Scope, " Pos") {
			if got := strings.Join(r.Tests, ","); got != "example.com/cross/a.TestSign,example.com/cross/e2e.TestZero" || r.AllTests {
				t.Errorf("./...: %s: 判定に使ったテスト = %q(全テスト=%v)", crossKey(r), got, r.AllTests)
			}
		}
	}
	// >→>= だけが e2e のバイナリで動く。
	var e2e []string
	for _, run := range c.f.runs {
		if run.src == "example.com/cross/e2e" {
			e2e = append(e2e, run.name)
		}
	}
	if !slices.Equal(e2e, []string{"Pos 3:>→>="}) {
		t.Errorf("./...: e2e で実行したミュータント = %q", e2e)
	}

	// ./a ./b: e2e を使わないので、>→>= は Survived。ビルドは a の 1 回ずつ、実行は a の 3 個と Pos の 6 個。
	rep, _ = c.runConfig(c.crossConfig(true, "./a", "./b"))
	checkCross(t, "./a ./b", rep, withoutE2E())
	expectRuns(t, "./a ./b", rep, 1, 1, 9)

	// ./b だけ: b をリンクするテスト元がないので、8 個とも NoCoverage で、何もビルドしない。
	rep, _ = c.runConfig(c.crossConfig(true, "./b"))
	onlyB := map[string]crossWant{}
	for k := range crossAll {
		if strings.HasPrefix(k, "b/") {
			onlyB[k] = crossWant{NoCoverage, ""}
		}
	}
	checkCross(t, "./b", rep, onlyB)
	expectRuns(t, "./b", rep, 0, 0, 0)
}

// TestRunCrossPackageStaged は、手前のテスト元で全部を検出したら、後ろのテスト元のバイナリをビルドしないことを
// 確かめます(カバレッジは、判定に使うテストを決めるので測る)。
func TestRunCrossPackageStaged(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/a", "TestSign").survive = nil
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	want := maps.Clone(crossAll)
	want["b/Pos:>→>="] = crossWant{Killed, "a.TestSign"}
	checkCross(t, "./...", rep, want)
	// 切り替え用のビルドは a だけ、カバレッジ用は a と e2e。実行は a の 3 個と Pos の 6 個。
	expectRuns(t, "./...", rep, 1, 2, 9)
}

// TestRunCrossPackageCache は、ほかのパッケージのテストで判定した結果を、どこまで使い回すかを確かめます。
func TestRunCrossPackageCache(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	run := func(patterns ...string) *Report {
		t.Helper()
		cfg := c.config(patterns...)
		cfg.Mutators, cfg.CrossPackage = nil, true
		rep, _ := c.runConfig(cfg)
		return rep
	}
	rep := run("./...")
	checkCross(t, "1 回目", rep, crossAll)

	// 何も変えなければ、何もビルドも実行もしない。
	rep = run("./...")
	expectRuns(t, "2 回目", rep, 0, 0, 0)
	checkCross(t, "2 回目", rep, crossAll)

	// b にコメントを足すと、a は 1 段目で使い回す(a のコードのハッシュは AST なので変わらない)。b は e2e のテストだけの
	// 依存で、テストだけの依存は生のファイルで追うので、e2e のテストが変わったとみなす。b は 2 段目に入り、a.TestSign で
	// 検出した 5 個は使い回し、e2e.TestZero で検出した >→>= を実行し直す(a で通り抜け、e2e で検出)。
	c.edit("b/b.go", "package b\n", "// Package b はテスト用です。\npackage b\n")
	rep = run("./...")
	checkCross(t, "b のコメント", rep, crossAll)
	expectRuns(t, "b のコメント", rep, 2, 2, 2)
	got := results(rep)
	if r, n := countReused(got, "Sign"); r != 3 || n != 3 {
		t.Errorf("b のコメント: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}
	if r, n := countReused(got, "Pos"); r != 5 || n != 6 {
		t.Errorf("b のコメント: Pos の使い回し %d / %d, want 5 / 6", r, n)
	}

	// e2e のテストを変えても、同じく >→>= だけを実行し直す。
	c.edit("e2e/e2e_test.go", "\tif b.Pos(0) {", "\t_ = b.Pos(1)\n\tif b.Pos(0) {")
	rep = run("./...")
	checkCross(t, "e2e の編集", rep, crossAll)
	expectRuns(t, "e2e の編集", rep, 2, 2, 2)

	// a のテストでないコードを変える(Sign は変えないので、a の 3 個は使い回す)。a.TestSign で判定した b の結果は、
	// a のコードが変わると当てにならないので、使い回さずに実行し直す(a.TestSign で検出した Pos の 5 個)。
	// e2e.TestZero で検出した >→>= は、e2e のテストもコードも変わっていないので使い回す。
	c.edit("a/a.go", "func Sign", "var _ = 0\n\nfunc Sign")
	rep = run("./...")
	checkCross(t, "a のコードの編集", rep, crossAll)
	expectRuns(t, "a のコードの編集", rep, 1, 2, 5)
	got = results(rep)
	if r, n := countReused(got, "Sign"); r != 3 || n != 3 {
		t.Errorf("a のコードの編集: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}
	if r, n := countReused(got, "Pos"); r != 1 || n != 6 {
		t.Errorf("a のコードの編集: Pos の使い回し %d / %d, want 1 / 6", r, n)
	}

	// ./b だけを実行すると、a と e2e のテストを使わないので、それで判定した記録は使わない。
	rep = run("./b")
	if n := rep.Count(NoCoverage); n != 8 || rep.Reused != 0 {
		t.Errorf("./b: NoCoverage %d 個、使い回し %d 個, want 8 と 0", n, rep.Reused)
	}
	expectRuns(t, "./b", rep, 0, 0, 0)
	// そのあとの ./... は、a を 1 段目で使い回し、b の Pos の 6 個を実行し直して、もとの判定に戻る
	// (カバレッジ用と切り替え用は a と e2e、実行は 5 個が a で 1 回ずつ、>→>= が 2 回)。
	rep = run("./...")
	checkCross(t, "./b のあとの ./...", rep, crossAll)
	expectRuns(t, "./b のあとの ./...", rep, 2, 2, 7)
	if r, n := countReused(results(rep), "Sign"); r != 3 || n != 3 {
		t.Errorf("./b のあとの ./...: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}
}

// TestRunCrossPackageToggle は、--cross-package を付け替えたとき、キャッシュでフラグのあるなしの結果を
// 混ぜないことを確かめます。パッケージのハッシュに印が入るので 1 段目は使えず、2 段目の条件で判定し直します。
func TestRunCrossPackageToggle(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	run := func(cross bool) *Report {
		t.Helper()
		cfg := c.config("./...")
		cfg.Mutators, cfg.CrossPackage = nil, cross
		rep, _ := c.runConfig(cfg)
		return rep
	}
	rep := run(false)
	checkCross(t, "フラグなし", rep, crossOff())
	expectRuns(t, "フラグなし", rep, 1, 1, 3)

	// フラグを付けると、どちらのパッケージも 1 段目では使わない。a の 3 個は、通るテストが同じなので 2 段目で
	// 使い回す。b の 6 個は、前は NoCoverage(使い回さない)なので実行する(a で 6 回、通り抜けた >→>= を e2e で 1 回)。
	rep = run(true)
	checkCross(t, "フラグあり", rep, crossAll)
	expectRuns(t, "フラグあり", rep, 2, 2, 7)
	if r, n := countReused(results(rep), "Sign"); r != 3 || n != 3 {
		t.Errorf("フラグあり: Sign の使い回し %d / %d, want 3 / 3", r, n)
	}

	// 外すと、また 1 段目では使わない。a は 2 段目で使い回し、b は NoCoverage に戻る。
	rep = run(false)
	checkCross(t, "フラグなしに戻す", rep, crossOff())
	expectRuns(t, "フラグなしに戻す", rep, 0, 1, 0)
	if rep.Reused != 3 {
		t.Errorf("フラグなしに戻す: 使い回し %d 個, want 3", rep.Reused)
	}
}

// TestRunCrossPackageBrokenSource は、ほかのパッケージの判定のためだけに使うテスト元(e2e)が変異なしで落ちたら、
// 警告を出してそのテスト元を外し、自分のパッケージのテストが落ちるときはこれまでどおり止めることを確かめます。
func TestRunCrossPackageBrokenSource(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").broken = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e が落ちる", rep, withoutE2E())
	// e2e は単独でも落ちる(カバレッジを信用しない)ので、その警告も出る。
	wantWarn := baselineFailureWarning("example.com/cross/e2e", "TestZero")
	if !slices.Contains(rep.Warnings, wantWarn) || !slices.Contains(rep.Warnings, isolatedFailureWarning("example.com/cross/e2e", []string{"TestZero"}, true)) {
		t.Errorf("警告 = %q", rep.Warnings)
	}
	// 外したテスト元のテストは、判定に使ったテストに残さない。
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→>=" && strings.Join(r.Tests, ",") != "example.com/cross/a.TestSign" {
			t.Errorf(">→>=: 判定に使ったテスト = %q", r.Tests)
		}
	}
	// 落ちたテスト元を外した記録は 1 段目で使わない(環境のせいで落ちたのなら、直ったかもしれない)。2 段目で、
	// a で検出した 5 個は使い回し、>→>= は通るテストの集合(e2e を含む)が記録と違うので、a で実行し直す。
	// e2e はまた落ちるので外し、警告もまた出す。
	rep, _ = c.runConfig(cfg)
	checkCross(t, "2 回目", rep, withoutE2E())
	expectRuns(t, "2 回目", rep, 2, 2, 1)
	if !slices.Contains(rep.Warnings, wantWarn) {
		t.Errorf("2 回目: 警告 = %q", rep.Warnings)
	}

	// 自分のパッケージ a のテストが落ちるなら、エラーで止める。
	c.f.test("example.com/cross/e2e", "TestZero").broken = false
	c.f.test("example.com/cross/a", "TestSign").broken = true
	cfg.CacheDir = ""
	if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "example.com/cross/a: ") {
		t.Errorf("a が落ちるときのエラー = %v", err)
	}
}

// TestRunCrossPackageReal は、本物の go で、--cross-package の判定を確かめます。偽の実装では確かめられない
// 次のことに頼るためです: -coverpkg に複数のパッケージを渡したときのプロファイルのファイル名、テストファイルだけの
// パッケージが go list にどう出るか、a と e2e のテストバイナリに b の変換後のコードが入ること。
func TestRunCrossPackageReal(t *testing.T) {
	if testing.Short() {
		t.Skip("go test -c を実行するので -short では飛ばす")
	}
	parallelRun(t)
	dir := t.TempDir()
	writeModule(t, dir, crossModule)
	// 本物のテストはどれも速いので、速いテストを外さない決まり(fastTestLimit)を切り、外す道を確かめる。
	rep, err := Run(context.Background(), Config{Parallel: testParallel, Dir: dir, CrossPackage: true, keepFast: -1})
	if err != nil {
		t.Fatal(err)
	}
	checkCross(t, "./...", rep, crossAll)
	// b.Pos の >→>= は、a.TestSign(Sign(5) と Sign(-5))では値が変わらないので a では実行せず、e2e.TestZero
	// (Pos(0))で実行して検出する(前の方式なら 10 回)。
	expectRuns(t, "./...", rep, 2, 2, 9)
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→>=" && (r.Uninfected || !r.Narrowed) {
			t.Errorf("b.Pos >→>=: Uninfected %v、Narrowed %v; want false、true(a のテストを省いて Killed)", r.Uninfected, r.Narrowed)
		}
	}
}

// TestRunCrossPackageBrokenSourceRecovers は、変異なしで落ちたテスト元(e2e)を外して判定したあと、ファイルを
// 変えずに e2e が直ったら(環境のせいで落ちていた)、外した結果を使い回さずに e2e で判定し直すことを確かめます。
func TestRunCrossPackageBrokenSourceRecovers(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").broken = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	rep, _ := c.runConfig(cfg)
	checkCross(t, "e2e が落ちる", rep, withoutE2E())
	c.f.test("example.com/cross/e2e", "TestZero").broken = false
	rep, _ = c.runConfig(cfg)
	checkCross(t, "e2e が直った", rep, crossAll)
	if len(rep.Warnings) != 0 {
		t.Errorf("e2e が直った: 警告 = %q", rep.Warnings)
	}
	// a は 1 段目で使い回す。b は 2 段目で、a で検出した 5 個を使い回し、>→>= を a と e2e で実行し直す。
	expectRuns(t, "e2e が直った", rep, 2, 2, 2)
	if r, n := countReused(results(rep), "Pos"); r != 5 || n != 6 {
		t.Errorf("e2e が直った: Pos の使い回し %d / %d, want 5 / 6", r, n)
	}
}

// TestRunCrossPackagePatternAndImports は、ほかのテスト元 a のテストで判定した b の結果を、a の import 先(c)の
// 表し方や中身が変わっても使い回すことを確かめます。B の判定に使う a のテストのハッシュに足すのは a 自身のコード
// だけで、import 先は入れません(自分のパッケージのテストが、呼び出し先の編集を追わないのと同じ近似)。
// c は宣言だけで、ミュータントを持ちません。
func TestRunCrossPackagePatternAndImports(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(crossModule)
	module["c/c.go"] = "package c\n\ntype T struct{}\n"
	module["a/a.go"] = strings.Replace(module["a/a.go"], `import "example.com/cross/b"`,
		"import (\n\t\"example.com/cross/b\"\n\t\"example.com/cross/c\"\n)\n\nvar _ c.T", 1)
	c := newFakeEnv(t, module, crossWorld())
	c.f.list = memoList(realToolchain{}.listDeps)
	run := func(patterns ...string) *Report {
		t.Helper()
		cfg := c.config(patterns...)
		cfg.Mutators, cfg.CrossPackage = nil, true
		rep, _ := c.runConfig(cfg)
		return rep
	}
	rep := run("./...")
	checkCross(t, "1 回目", rep, crossAll)

	// ファイルを変えずにパターンだけを替えると、c を読み込まなくなり(a のコードのハッシュでの c の表し方が、
	// 宣言の AST からファイルの中身に変わる)、b は 1 段目で使えないが、2 段目で全部を使い回す。戻しても同じ。
	for _, patterns := range [][]string{{"./a", "./b", "./e2e"}, {"./..."}} {
		step := strings.Join(patterns, " ")
		rep = run(patterns...)
		checkCross(t, step, rep, crossAll)
		if rep.TestRuns != 0 {
			t.Errorf("%s: 実行 %d 回, want 0", step, rep.TestRuns)
		}
		if r, n := countReused(results(rep), "Pos"); r != 6 || n != 6 {
			t.Errorf("%s: Pos の使い回し %d / %d, want 6 / 6", step, r, n)
		}
	}

	// a の import 先の c を変えても、a のテストで判定した b の結果は使い回す。
	c.edit("c/c.go", "type T struct{}", "type T struct{ X int }")
	rep = run("./...")
	checkCross(t, "c の編集", rep, crossAll)
	if rep.TestRuns != 0 {
		t.Errorf("c の編集: 実行 %d 回, want 0", rep.TestRuns)
	}
}

// TestRunCrossPackageOwnTimeout は、自分のパッケージのテストで Timeout になったものを、後ろのテスト元では
// 実行しないことを確かめます(検出したものは、そこで判定が決まる)。
func TestRunCrossPackageOwnTimeout(t *testing.T) {
	parallelRun(t)
	module := maps.Clone(crossModule)
	module["b/b_test.go"] = "package b\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n"
	world := crossWorld()
	// b 自身の TestPos は Pos の >→< で止まらない。a.TestSign はそれを落とす。
	world["example.com/cross/b"] = []*fakeTest{{name: "TestPos", covers: []string{"Pos"}, hang: []string{"Pos >→<"}, survive: []string{"Pos >→>=", "Pos >→!="}}}
	c := newFakeEnv(t, module, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	rep, _ := c.runConfig(c.crossConfig(true, "./b", "./a", "./e2e"))
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→<" && (r.Status != Timeout || r.KilledBy != "") {
			t.Errorf("b/Pos:>→<: %s(%s), want Timeout", r.Status, r.KilledBy)
		}
	}
	for _, run := range c.f.runs {
		if run.name == "Pos 3:>→<" && run.src != "example.com/cross/b" {
			t.Errorf("b/Pos:>→< を %s のテストでも実行しました", run.src)
		}
	}
}

// TestRunCrossPackageCanceled は、ほかのパッケージのテスト元の変異なしの実行の途中で取り消されたとき、テストが
// 落ちたと取り違えてそのテスト元を外したり、外した結果を保存したりせずに、エラーで止まることを確かめます。
func TestRunCrossPackageCanceled(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// e2e は単独で実行するテスト元なので、変異なしの全テストの実行はなく、記録の起動で取り消す。
	stop := func(pkg string) {
		if pkg == "example.com/cross/e2e" {
			cancel()
		}
	}
	c.f.onBaseline, c.f.onRecord = stop, stop
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	if _, err := Run(ctx, cfg); err == nil {
		t.Fatal("取り消したのにエラーになりません")
	}
	// 何も保存していないので、次の実行は全部を判定し直し、e2e も使う。
	c.f.onBaseline, c.f.onRecord = nil, nil
	c.f.takeRuns()
	rep, _ := c.runConfig(cfg)
	checkCross(t, "取り消しのあと", rep, crossAll)
	if rep.Reused != 0 || len(rep.Warnings) != 0 {
		t.Errorf("取り消しのあと: 使い回し %d 個、警告 %q", rep.Reused, rep.Warnings)
	}
}

// TestRunCrossPackageLongCoverPkg は、リンク先をカンマでつなぐと -coverpkg の上限を超えるとき、読み込みに使った
// パターンを渡し、判定が変わらないことを確かめます(Windows のコマンドラインは 32767 文字まで)。
func TestRunCrossPackageLongCoverPkg(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	cfg := c.crossConfig(true, "./...")
	cfg.coverPkgLimit = len("example.com/cross/a") // 1 つなら収まり、2 つ以上つなぐと超える
	rep, _ := c.runConfig(cfg)
	checkCross(t, "./...", rep, crossAll)
	expectRuns(t, "./...", rep, 2, 2, 10)
	// a はリンク先が a と b なのでパターンで、e2e は b だけなのでそのまま渡す。
	want := map[string][]string{"example.com/cross/a": {"./..."}, "example.com/cross/e2e": {"example.com/cross/b"}}
	got := map[string][]string{}
	for bin, links := range c.f.covLinks {
		got[c.f.covPkgs[bin]] = links
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("-coverpkg = %q, want %q", got, want)
	}
}

// TestRunCrossPackageBrokenCover は、ほかのパッケージの判定のためだけに使うテスト元(e2e)のカバレッジ用のビルドか、
// テストの一覧の取得が失敗したら、変異なしで落ちたときと同じく、警告を出してそのテスト元を外して続けることを
// 確かめます。外した記録は 1 段目で使わず、直ったら e2e で判定し直します。自分のパッケージのテスト元が失敗したら
// これまでどおり止め、取り消しは失敗と取り違えません。
func TestRunCrossPackageBrokenCover(t *testing.T) {
	parallelRun(t)
	for _, stage := range []string{"build", "list"} {
		t.Run(stage, func(t *testing.T) {
			c := newCrossEnv(t)
			c.f.coverFail = map[string]string{"example.com/cross/e2e": stage}
			cfg := c.config("./...")
			cfg.Mutators, cfg.CrossPackage = nil, true
			wantWarn := coverFailureWarning("example.com/cross/e2e", map[string]string{"build": "カバレッジ用のビルド", "list": "テストの一覧の取得"}[stage])
			for _, step := range []string{"1 回目", "2 回目"} {
				c.f.takeRuns()
				rep, _ := c.runConfig(cfg)
				checkCross(t, step, rep, withoutE2E())
				if !slices.Equal(rep.Warnings, []string{wantWarn}) {
					t.Errorf("%s: 警告 = %q, want %q", step, rep.Warnings, wantWarn)
				}
				for _, r := range rep.Results {
					if crossKey(r) == "b/Pos:>→>=" && strings.Join(r.Tests, ",") != "example.com/cross/a.TestSign" {
						t.Errorf("%s: >→>=: 判定に使ったテスト = %q", step, r.Tests)
					}
				}
				// 外した記録は 1 段目で使わないので、2 回目も b は 2 段目に入り、e2e のカバレッジをまた試す。
				if !slices.Contains(c.f.coverBuilds, "example.com/cross/e2e") {
					t.Errorf("%s: e2e のカバレッジ用のビルドを試していません(%q)", step, c.f.coverBuilds)
				}
			}
			// 直ったら、e2e で判定し直す。
			c.f.coverFail = nil
			rep, _ := c.runConfig(cfg)
			checkCross(t, "直った", rep, crossAll)
			if len(rep.Warnings) != 0 {
				t.Errorf("直った: 警告 = %q", rep.Warnings)
			}
		})
	}

	// go やテストバイナリを起動できないのは、テスト元の失敗ではないので、外して続けずにエラーで止める
	// (外して続けると、NoCoverage が増えた結果を保存する)。
	for _, stage := range []string{"build-start", "list-start"} {
		t.Run(stage, func(t *testing.T) {
			c := newCrossEnv(t)
			c.f.coverFail = map[string]string{"example.com/cross/e2e": stage}
			cfg := c.config("./...")
			cfg.Mutators, cfg.CrossPackage = nil, true
			if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "起動できません") {
				t.Fatalf("e2e を起動できないときのエラー = %v", err)
			}
			// 何も保存していないので、起動できるようになったら、e2e で判定する。
			c.f.coverFail = nil
			rep, _ := c.runConfig(cfg)
			checkCross(t, "起動できるようになった", rep, crossAll)
			if rep.Reused != 0 || len(rep.Warnings) != 0 {
				t.Errorf("起動できるようになった: 使い回し %d 個、警告 %q", rep.Reused, rep.Warnings)
			}
		})
	}

	t.Run("自分のパッケージ", func(t *testing.T) {
		c := newCrossEnv(t)
		c.f.coverFail = map[string]string{"example.com/cross/a": "build"}
		if _, err := Run(context.Background(), c.crossConfig(true, "./...")); err == nil || !strings.Contains(err.Error(), "example.com/cross/a") {
			t.Errorf("a のカバレッジ用のビルドが失敗したときのエラー = %v", err)
		}
	})

	t.Run("取り消し", func(t *testing.T) {
		c := newCrossEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c.f.onCover = func(_ context.Context, pkg string) {
			if pkg == "example.com/cross/e2e" {
				cancel()
			}
		}
		cfg := c.config("./...")
		cfg.Mutators, cfg.CrossPackage = nil, true
		if _, err := Run(ctx, cfg); err == nil {
			t.Fatal("取り消したのにエラーになりません")
		}
		// 何も保存していないので、次の実行は全部を判定し直し、e2e も使う。
		c.f.onCover = nil
		rep, _ := c.runConfig(cfg)
		checkCross(t, "取り消しのあと", rep, crossAll)
		if rep.Reused != 0 || len(rep.Warnings) != 0 {
			t.Errorf("取り消しのあと: 使い回し %d 個、警告 %q", rep.Reused, rep.Warnings)
		}
	})
}

// TestRunCrossPackagePartialBaseline は、ほかのパッケージの判定に使うテスト元(e2e)で、使わないテスト(TestOther)が
// 変異なしで落ちても e2e を外さず、使うテスト(TestZero)が落ちるときだけ、これまでどおり外して警告を出すことを
// 確かめます。e2e は単独で実行するテスト元なので、使うテストは記録で単独に通ることを裏付け、変異なしで一緒に実行
// しません。TestZero が落ちるときは、記録も単独の確かめも落ちるので一緒に実行する単位になり、その組を変異なしで
// 実行して落ちるので外します。
func TestRunCrossPackagePartialBaseline(t *testing.T) {
	parallelRun(t)
	world := func(broken string) map[string][]*fakeTest {
		w := crossWorld()
		w["example.com/cross/e2e"] = append(w["example.com/cross/e2e"], &fakeTest{name: "TestOther", covers: []string{"example.com/cross/a.Sign"}})
		for _, ft := range w["example.com/cross/e2e"] {
			ft.baselineBroken = ft.name == broken
		}
		return w
	}
	run := func(broken string) (*Report, *fakeToolchain) {
		t.Helper()
		c := newFakeEnv(t, crossModule, world(broken))
		c.f.list = memoList(realToolchain{}.listDeps)
		rep, _ := c.runConfig(c.crossConfig(true, "./..."))
		return rep, c.f
	}

	// 使わないテストが落ちる: e2e は変異なしで一緒に実行せず(TestZero は記録で単独に通る)、>→>= を検出する。
	rep, f := run("TestOther")
	checkCross(t, "TestOther が落ちる", rep, crossAll)
	if len(rep.Warnings) != 0 {
		t.Errorf("TestOther が落ちる: 警告 = %q", rep.Warnings)
	}
	var e2e []string
	for _, b := range f.baselines {
		if b.pkg == "example.com/cross/e2e" {
			e2e = append(e2e, b.args)
		}
	}
	if len(e2e) != 0 {
		t.Errorf("e2e の変異なしの実行 = %q, want なし", e2e)
	}

	// 使うテストが落ちる: これまでどおり e2e を外す。
	rep, _ = run("TestZero")
	checkCross(t, "TestZero が落ちる", rep, withoutE2E())
	// TestZero は記録も単独の確かめも落ちるが、e2e は外したので、一緒に実行する警告は出さない
	// (外す警告と食い違う)。
	if want := []string{baselineFailureWarning("example.com/cross/e2e", "TestZero")}; !slices.Equal(rep.Warnings, want) {
		t.Errorf("TestZero が落ちる: 警告 = %q, want %q", rep.Warnings, want)
	}
}

// TestDefaultLimitPartialBaseline は、起動ごとの既定の上限を確かめます。
//
//   - 単独の起動(testLimit)は、そのテストの測った時間(切り替え用のバイナリで変異なしに通った時間のほうが長ければ、
//     そちら)の 3 倍に 5 秒で、テスト元や全テストの実行によりません。
//   - ほかのテスト元(判定するミュータントのパッケージ自身のテスト元でない)で全テストを一緒に実行する起動
//     (togetherLimit)は、測った全テストの時間の合計 S と、全テストの変異なしの実行の時間 T の長いほうから、
//     3 × max(S, T) + 5 秒です。並列の数によりません。一緒の起動の前には全テストの実行が必ず通っているので、T は
//     いつもあります(T がなければ S だけ)。自分のテスト元の式(P × T)は当てず、今の 3 × S + 5 秒より短くしません。
//   - 自分のテスト元で一緒に実行する起動は、3 × min(P × T, max(T, S)) + 5 秒です(T は全テストの変異なしの実行の時間)。
func TestDefaultLimitPartialBaseline(t *testing.T) {
	s := &testSource{cov: &coverage.Map{Tests: []string{"TestA", "TestB", "TestC"},
		Durations: map[string]time.Duration{"TestA": time.Second, "TestB": 2 * time.Second, "TestC": 4 * time.Second}}}
	for _, own := range []bool{false, true} {
		if got, want := testLimit(s, "TestB", own), 3*2*time.Second+5*time.Second; got != want {
			t.Errorf("単独の起動(own %v): 上限 = %v, want %v(TestB の 2 秒の 3 倍に 5 秒)", own, got, want)
		}
	}
	if got, want := togetherLimit(s, false, 2), 3*7*time.Second+5*time.Second; got != want {
		t.Errorf("全テストの実行なし: 上限 = %v, want %v(合計 7 秒の 3 倍に 5 秒)", got, want)
	}
	s.took, s.baselined = 3*time.Second, true
	for _, p := range []int{1, 2, 6} {
		if got, want := togetherLimit(s, false, p), 3*7*time.Second+5*time.Second; got != want {
			t.Errorf("ほかのテスト元、T < S、並列 %d: 上限 = %v, want %v(並列によらず S。P × T では縮めない)", p, got, want)
		}
	}
	for _, own := range []bool{false, true} {
		// 自分のテスト元で T(3 秒)があっても、測った時間 2 秒は下げない(T で抑えるのは切り替え用のバイナリの時間だけ)
		if got, want := testLimit(s, "TestB", own), 3*2*time.Second+5*time.Second; got != want {
			t.Errorf("単独の起動、全テストの実行あり(own %v): 上限 = %v, want %v", own, got, want)
		}
	}
	for _, tc := range []struct {
		parallel int
		want     time.Duration
	}{
		{0, 3*3*time.Second + 5*time.Second}, // 並列の数がなければ 1 とみなす(T)
		{1, 3*3*time.Second + 5*time.Second}, // P × T = 3 秒
		{2, 3*6*time.Second + 5*time.Second}, // P × T = 6 秒
		{6, 3*7*time.Second + 5*time.Second}, // P × T = 18 秒は max(T, S) = 7 秒を超えない
	} {
		if got := togetherLimit(s, true, tc.parallel); got != tc.want {
			t.Errorf("自分のテスト元、並列 %d: 上限 = %v, want %v", tc.parallel, got, tc.want)
		}
	}
	// T が S より長いときは、P × T を T までしか縮めない(3T+5 より短くしない)。
	s.took = 10 * time.Second
	if got, want := togetherLimit(s, true, 2), 3*10*time.Second+5*time.Second; got != want {
		t.Errorf("自分のテスト元、T > S: 上限 = %v, want %v(T の 3 倍に 5 秒)", got, want)
	}
	// ほかのテスト元でも、T が S より長ければ T を使う(切り替え用のバイナリで全テストが S の 3 倍を超えても、変異なし
	// の一緒の起動を時間切れにしない)。
	for _, p := range []int{1, 2, 6} {
		if got, want := togetherLimit(s, false, p), 3*10*time.Second+5*time.Second; got != want {
			t.Errorf("ほかのテスト元、T > S、並列 %d: 上限 = %v, want %v(T の 3 倍に 5 秒)", p, got, want)
		}
	}
}

// scopeModule は、crossModule の b に、Pos を通る自分のテスト TestPos を足したモジュールです。TestPos は Pos の
// >→>= を見逃し(a.TestSign も見逃し、e2e.TestZero は検出する)。Unused は、b のテストは通らず、a.TestSign が通って
// 検出します(偽の世界の決めごと)。
func scopeModule() (map[string]string, map[string][]*fakeTest) {
	module := maps.Clone(crossModule)
	module["b/b_test.go"] = "package b\n\nimport \"testing\"\n\nfunc TestPos(t *testing.T) {\n\tif !Pos(1) {\n\t\tt.Fatal(\"Pos\")\n\t}\n}\n"
	world := crossWorld()
	world["example.com/cross/b"] = []*fakeTest{{name: "TestPos", covers: []string{"Pos"}, survive: []string{"Pos >→>="}}}
	world["example.com/cross/a"][0].covers = append(world["example.com/cross/a"][0].covers, "example.com/cross/b.Unused")
	return module, world
}

// TestRunCrossPackageScope は、--cross-package の 2 つの範囲を確かめます。全部の範囲(既定)では、自分のテストで
// 生き残ったものも、ほかのテスト元で判定します。速い範囲(Config.CrossUncovered。--cross-package=uncovered)では、
// 自分のテストが通るミュータントは自分のテストだけで判定し(生き残ってもほかのテスト元で実行しない)、ほかのテスト元の
// カバレッジも測りません。
// 範囲を付け替えたら、前の範囲の結果を黙って使いません(1 段目は範囲ごとに分け、2 段目は判定に使うテストの集合で
// 確かめ直す)。
func TestRunCrossPackageScope(t *testing.T) {
	parallelRun(t)
	module, world := scopeModule()
	c := newFakeEnv(t, module, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	run := func(all bool) *Report {
		t.Helper()
		cfg := c.config("./b", "./a", "./e2e")
		// 全部の範囲は既定(CrossUncovered を付けない)。
		cfg.Mutators, cfg.CrossPackage, cfg.CrossUncovered = nil, true, !all
		c.f.takeRuns()
		rep, _ := c.runConfig(cfg)
		return rep
	}
	ownWant := map[string]crossWant{
		"b/Pos:>→<": {Killed, "TestPos"}, "b/Pos:>→<=": {Killed, "TestPos"}, "b/Pos:>→==": {Killed, "TestPos"},
		"b/Pos:>→!=": {Killed, "TestPos"}, "b/Pos:return→ゼロ値": {Killed, "TestPos"},
		"b/Unused:+→-": {Killed, "a.TestSign"}, "b/Unused:return→ゼロ値": {Killed, "a.TestSign"},
		"a/Sign:条件→true": {Killed, "TestSign"}, "a/Sign:条件→false": {Killed, "TestSign"}, "a/Sign:return→ゼロ値": {Killed, "TestSign"},
	}
	fast := maps.Clone(ownWant)
	fast["b/Pos:>→>="] = crossWant{Survived, ""}
	all := maps.Clone(ownWant)
	all["b/Pos:>→>="] = crossWant{Killed, "e2e.TestZero"}
	ranElsewhere := func() []string {
		var out []string
		for _, r := range c.f.runs {
			if strings.HasPrefix(r.name, "Pos ") && r.src != "example.com/cross/b" {
				out = append(out, r.src)
			}
		}
		return out
	}

	// 速い範囲で、自分のテストが全部を通るとき(ROR だけ。Pos のミュータントだけになる)は、ほかのテスト元の
	// カバレッジを測らない(e2e は b の判定にしか使わない)。キャッシュは使わない。
	cfg := c.crossConfig(true, "./b", "./e2e")
	cfg.Mutators, cfg.CrossUncovered = []string{"ROR"}, true
	c.f.takeRuns()
	c.runConfig(cfg)
	if slices.Contains(c.f.coverBuilds, "example.com/cross/e2e") {
		t.Errorf("速い範囲(ROR だけ): e2e のカバレッジを測った(%q)", c.f.coverBuilds)
	}

	// 速い範囲: >→>= は TestPos だけで判定して Survived。自分のテストが通る Pos のミュータントは、ほかのテスト元で
	// 実行しない。自分のテストが通らない Unused は、a のテストで判定する。
	rep := run(false)
	checkCross(t, "速い範囲", rep, fast)
	if got := ranElsewhere(); len(got) != 0 {
		t.Errorf("速い範囲: b のミュータントを %q で実行した", got)
	}
	for _, r := range rep.Results {
		if crossKey(r) == "b/Pos:>→>=" && strings.Join(r.Tests, ",") != "TestPos" {
			t.Errorf("速い範囲: >→>= の判定に使ったテスト = %q, want TestPos だけ", r.Tests)
		}
	}

	// 全部の範囲に付け替える: >→>= を a と e2e で判定し直し、e2e で検出する(速い範囲の Survived を使い回さない)。
	rep = run(true)
	checkCross(t, "全部の範囲", rep, all)
	if got := ranElsewhere(); !slices.Equal(got, []string{"example.com/cross/a", "example.com/cross/e2e"}) {
		t.Errorf("全部の範囲: b のミュータントをほかで実行したテスト元 = %q", got)
	}

	// 速い範囲に戻す: e2e で検出した Killed を使い回さず、TestPos だけで判定し直して Survived。
	rep = run(false)
	checkCross(t, "速い範囲に戻す", rep, fast)
	if got := c.f.takeRuns(); !slices.Equal(got, []string{"Pos 3:>→>="}) {
		t.Errorf("速い範囲に戻す: 実行したミュータント = %q, want >→>= だけ", got)
	}
}

// orderModule は、テストのない b と c を、テストファイルだけのパッケージ e2e のテストが通るモジュールです。
var orderModule = map[string]string{
	"go.mod": "module example.com/order\n\ngo 1.22\n",
	"b/b.go": "package b\n\nfunc Pos(x int) bool { return x > 0 }\n",
	"c/c.go": "package c\n\nfunc Neg(x int) bool { return x < 0 }\n",
	"e2e/e2e_test.go": "package e2e\n\nimport (\n\t\"testing\"\n\n\t\"example.com/order/b\"\n\t\"example.com/order/c\"\n)\n\n" +
		"func TestSetup(t *testing.T) { b.Pos(1); c.Neg(1) }\n\nfunc TestUse(t *testing.T) { c.Neg(1) }\n\nfunc TestOther(t *testing.T) {}\n",
}

// TestRunCrossPackageOrderAcrossBatches は、ほかのテスト元のテストどうしが順に依存していても、判定はテストを
// 1 本ずつ単独で実行するので、順の依存で落ちないことを確かめます。e2e の
// TestUse は、TestSetup のあとに動くと落ちます(どちらも単独では通る)。前の形(一緒に実行する)では、c の束で
// TestUse が変異と関係なく落ちるので、警告を出して c の判定に e2e を使いませんでした。いまは TestUse を単独で実行し、
// 変異で落ちたときだけ Killed にします(TestUse は c の変異をどれも検出する)。
func TestRunCrossPackageOrderAcrossBatches(t *testing.T) {
	parallelRun(t)
	world := map[string][]*fakeTest{
		"example.com/order/e2e": {
			{name: "TestSetup", covers: []string{"example.com/order/b.Pos", "example.com/order/c.Neg"}, weak: true},
			{name: "TestUse", covers: []string{"example.com/order/c.Neg"}, after: "TestSetup"},
			{name: "TestOther"},
		},
	}
	c := newFakeEnv(t, orderModule, world)
	c.f.list = memoList(realToolchain{}.listDeps)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	for _, r := range rep.Results {
		switch {
		case r.PkgPath == "example.com/order/c" && (r.Status != Killed || r.KilledBy != "example.com/order/e2e.TestUse"):
			t.Errorf("c のミュータント %s: %s(%s), want Killed(example.com/order/e2e.TestUse。単独で実行して変異で落ちる)", crossKey(r), r.Status, r.KilledBy)
		case r.PkgPath == "example.com/order/b" && r.Status != Survived:
			t.Errorf("b のミュータント %s: %s, want Survived(TestSetup は単独で通り、何も検出しない)", crossKey(r), r.Status)
		}
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("警告 = %q, want なし(一緒に実行しない)", rep.Warnings)
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for _, run := range c.f.runs {
		if strings.Contains(run.tests, ",") || run.tests == "*" {
			t.Errorf("%s をテスト %q と一緒に実行しました(1 本ずつのはず)", run.name, run.tests)
		}
	}
}

// TestRunCrossPackageOrderCacheMatchesNoCache は、テストどうしが順に依存するテスト元があっても、キャッシュありの
// 判定が --no-cache と同じになることを確かめます。e2e の TestOrder は、
// TestUnused のあとに動くと落ちます。1 回目は ROR だけ(Pos のミュータントだけで、束は TestZero だけを使う)、
// 2 回目はファイルを変えずに全部を判定します。同じミュータントの判定が、一緒に判定するミュータントで変わっては
// いけません(Pos のミュータントは TestZero で、Unused のミュータントは TestOrder と TestUnused を 1 本ずつ単独で
// 実行して判定する。前の形では、Unused のミュータントは一緒に実行すると落ちるので、警告を出して e2e を使わなかった)。
func TestRunCrossPackageOrderCacheMatchesNoCache(t *testing.T) {
	parallelRun(t)
	world := func() map[string][]*fakeTest {
		w := crossWorld()
		delete(w, "example.com/cross/a")
		w["example.com/cross/e2e"] = append(w["example.com/cross/e2e"],
			&fakeTest{name: "TestUnused", covers: []string{"example.com/cross/b.Unused"}},
			&fakeTest{name: "TestOrder", covers: []string{"example.com/cross/b.Unused"}, after: "TestUnused"})
		return w
	}
	statuses := func(rep *Report) map[string]string {
		out := map[string]string{}
		for _, r := range rep.Results {
			out[crossKey(r)] = r.Status.String() + " " + r.KilledBy
		}
		return out
	}
	c := newFakeEnv(t, crossModule, world())
	c.f.list = memoList(realToolchain{}.listDeps)
	cfg := c.config("./b", "./e2e") // ROR だけ
	cfg.CrossPackage = true
	c.runConfig(cfg)
	cfg.Mutators = nil
	cached, _ := c.runConfig(cfg)

	c2 := newFakeEnv(t, crossModule, world())
	c2.f.list = memoList(realToolchain{}.listDeps)
	fresh, _ := c2.runConfig(c2.crossConfig(true, "./b", "./e2e"))

	if got, want := statuses(cached), statuses(fresh); !maps.Equal(got, want) {
		t.Errorf("キャッシュあり = %v\n--no-cache = %v", got, want)
	}
	for _, r := range fresh.Results {
		if strings.HasPrefix(crossKey(r), "b/Pos:") && r.Status != Killed {
			t.Errorf("%s: %s, want Killed(TestZero だけなら変異なしで通る)", crossKey(r), r.Status)
		}
		if strings.HasPrefix(crossKey(r), "b/Unused:") && r.Status != Killed {
			t.Errorf("%s: %s, want Killed(TestUnused と TestOrder は単独なら通り、変異で落ちる)", crossKey(r), r.Status)
		}
	}
	for _, rep := range []*Report{cached, fresh} {
		if len(rep.Warnings) != 0 {
			t.Errorf("警告 = %q, want なし(一緒に実行しない)", rep.Warnings)
		}
	}
}
