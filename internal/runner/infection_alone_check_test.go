package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/cache"
)

// 感染で選ぶ方式の細かい場合(判定に残すテスト、警告、時間切れ、一緒に実行した印)を確かめるテストです。

// TestRunAloneTogetherTests は、単独の確かめでも落ちるテストを使う単位(全テストを一緒に実行する)の判定の Tests、
// AllTests、テストのハッシュが、実際に実行した全テストになることを確かめます(表示と JSON の coveredBy が KilledBy を
// 含む)。
func TestRunAloneTogetherTests(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].soloBroken = true // TestB: 単独でだけ落ちる
	c := newFakeEnv(t, infModule, world)
	_, got := c.run()
	r := byName(got)["Pos >→<"]
	if r.Status != Killed || r.KilledBy != "TestB" {
		t.Fatalf("Pos >→<: %s(%s), want Killed(TestB)", r.Status, r.KilledBy)
	}
	all := []string{"TestA", "TestB", "TestC"}
	if !sameStrings(r.Tests, all) || !r.AllTests {
		t.Errorf("Pos >→<: Tests %v、AllTests %v, want %v、true(全テストを一緒に実行した)", r.Tests, r.AllTests, all)
	}
	snap := readSnapshot(t, c.cacheDir)
	for _, pkg := range snap.Packages {
		for _, e := range pkg.Mutants {
			if e.Status == "Killed" && e.KilledBy == "TestB" && e.Together {
				var keys []string
				for k := range e.TestHashes {
					keys = append(keys, k)
				}
				if !sameStrings(keys, all) || !e.AllTests {
					t.Errorf("保存した記録のテストのハッシュ %v、AllTests %v, want %v、true", keys, e.AllTests, all)
				}
			}
		}
	}
}

// TestRunAloneNoInfectionWarning は、--no-infection で、変異なしの単独の確かめで落ちたテストの警告が、記録していない
// 「感染の記録」に触れないことを確かめます。
func TestRunAloneNoInfectionWarning(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].soloBroken = true
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.NoInfection = true
	rep, _ := c.runConfig(cfg)
	want := aloneFailureWarning("example.com/inf", "TestB", true)
	if !slices.Equal(rep.Warnings, []string{want}) || strings.Contains(want, "記録") {
		t.Errorf("警告 = %q, want [%q](記録に触れない)", rep.Warnings, want)
	}
}

// TestRunAloneRecheckWarning は、記録のモードで落ちて、変異なしの単独の確かめで通ったテストの名前を警告に出すことを
// 確かめます(単独でときどき落ちるテストなら、変異と関係なく Killed になりうる)。
func TestRunAloneRecheckWarning(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].recordFail = true // TestB
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	rep, _ := c.run()
	if want := recheckWarning("example.com/inf", "TestB"); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("警告 = %q, want [%q]", rep.Warnings, want)
	}
}

// TestRunAloneCheckTimeout は、変異なしの単独の確かめが時間切れになったテストを、通ったとみなさないことを確かめます
// (止まらないテストを判定に使わない。一緒に実行する単位にして警告を出す)。
func TestRunAloneCheckTimeout(t *testing.T) {
	parallelRun(t)
	world := infWorld()
	world["example.com/inf"][1].recordFail = true // TestB: 記録が落ち、
	world["example.com/inf"][1].aloneHang = true  // 変異なしで単独に実行すると止まらない
	c := newFakeEnv(t, infModule, world)
	c.cacheDir = ""
	cfg := c.config()
	cfg.aloneTimeout = 300 * time.Millisecond
	rep, _ := c.runConfig(cfg)
	if l := c.f.launches("Pos >→<"); !slices.Equal(l, []string{"*"}) {
		t.Errorf("Pos >→< の起動 %v, want [*](単独で通ることを裏付けられないので、全テストを一緒に)", l)
	}
	if want := aloneFailureWarning("example.com/inf", "TestB", false); !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("警告 = %q, want [%q]", rep.Warnings, want)
	}
}

// TestRunCrossPackageAloneWarningOnce は、ほかのテスト元の、単独の確かめで落ちたテストの警告を、テストごとに 1 回だけ
// 出すことを確かめます(束ごとに失敗したテストを足していくと、同じテストの警告が 2 回出た)。
// TestOne は b.Pos を、TestTwo は b.Unused を通り、どちらも単独でだけ落ちます。
func TestRunCrossPackageAloneWarningOnce(t *testing.T) {
	parallelRun(t)
	module := map[string]string{}
	for k, v := range crossModule {
		module[k] = v
	}
	module["e2e/e2e_test.go"] = `package e2e

import (
	"testing"

	"example.com/cross/b"
)

func TestOne(t *testing.T) { _ = b.Pos(1) }

func TestTwo(t *testing.T) { _ = b.Unused(1) }
`
	world := crossWorld()
	world["example.com/cross/e2e"] = []*fakeTest{
		{name: "TestOne", covers: []string{"example.com/cross/b.Pos"}, soloBroken: true},
		{name: "TestTwo", covers: []string{"example.com/cross/b.Unused"}, soloBroken: true},
	}
	c := newFakeEnv(t, module, world)
	c.cacheDir = ""
	c.f.list = memoList(realToolchain{}.listDeps)
	rep, _ := c.runConfig(c.crossConfig(true, "./..."))
	want := []string{aloneFailureWarning("example.com/cross/e2e", "TestOne", false), aloneFailureWarning("example.com/cross/e2e", "TestTwo", false)}
	if got := slices.Sorted(slices.Values(rep.Warnings)); !slices.Equal(got, want) {
		t.Errorf("警告 = %q, want %q(テストごとに 1 回)", got, want)
	}
}

// TestRunCrossPackageDroppedTogether は、変異なしで落ちて外したテスト元(単独で落ちるテストがある)のために、一緒に
// 実行していない判定に、一緒に実行した印(Entry.Together)を残さないことを確かめます。
func TestRunCrossPackageDroppedTogether(t *testing.T) {
	parallelRun(t)
	c := newCrossEnv(t)
	c.f.test("example.com/cross/e2e", "TestZero").broken = true
	cfg := c.config("./...")
	cfg.Mutators, cfg.CrossPackage = nil, true
	c.runConfig(cfg)
	snap := readSnapshot(t, c.cacheDir)
	n := 0
	for _, pkg := range snap.Packages {
		for key, e := range pkg.Mutants {
			if e.Together {
				t.Errorf("%s: %s(%s) に Together の印(e2e は外したので、一緒に実行していない)", key, e.Status, e.KilledBy)
			}
			n++
		}
	}
	if n == 0 {
		t.Fatal("記録がありません")
	}
}

// readSnapshot は、キャッシュのディレクトリ dir のスナップショットを読みます。
func readSnapshot(t *testing.T, dir string) cache.Snapshot {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, cache.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var s cache.Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// sameStrings は、a と b が順を問わず同じかを返します。
func sameStrings(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}
