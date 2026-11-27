package runner

import (
	"flag"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

// rorOnly は、ほかの mutator を足す前に書いたテストで使う mutator です。ミュータントの個数を決め打ちしているので、
// 比較演算子の置き換えだけに固定します。
var rorOnly = []string{mutators.RORName}

// runSlots は、Run を呼ぶテストを同時にいくつまで動かすかです。testParallel は、本物の go を通す
// テストで、1 回の Run が同時に起動するテストバイナリの数です。
//
// gomutator を自分に当てると、このパッケージのテストバイナリが --parallel の数だけ同時に動きます。
// 上限がないと、1 本の中で数百のプロセスを起こし、2026-11-27 に 20 本同時でページングファイルが
// 足りなくなって、ほとんどのテストが失敗しました。
//
// 枠の数は、環境変数 GOMUTATOR_TEST_SLOTS(1 以上の整数)で変えられます。既定は 4 です。
// gomutator を自分に当てるときは 1 にします。Timeout の上限は、変異なしの実行を 1 本だけで測った時間から
// 決まるので、テストを並べて速くするほど上限が縮み、同時に動かしたときに上限を
// 超えるためです。gomutator は親の環境変数をテストバイナリに渡すので、
// 変異なしの実行とミュータントの実行の両方に効きます。
var runSlots = make(chan struct{}, slotCount())

func slotCount() int {
	if n, err := strconv.Atoi(os.Getenv("GOMUTATOR_TEST_SLOTS")); err == nil && n > 0 {
		return n
	}
	return 4
}

const testParallel = 4

// failed は、parallelRun で動かしたテストのどれかが失敗したことを表します。
var failed atomic.Bool

// parallelRun は t を t.Parallel にし、Run を呼ぶテストの枠が空くまで待ちます。
//
// -test.failfast は、t.Parallel で止まっているテストを止めません。gomutator はミュータントを
// -test.failfast で実行するので、ほかのテストが失敗したあとに枠が空いたテストは飛ばします
// (飛ばさないと、Killed のミュータントでも全テストを待つ)。
func parallelRun(t *testing.T) {
	t.Helper()
	t.Parallel()
	runSlots <- struct{}{}
	t.Cleanup(func() {
		if t.Failed() {
			failed.Store(true)
		}
		<-runSlots
	})
	if f := flag.Lookup("test.failfast"); failed.Load() && f != nil && f.Value.String() == "true" {
		t.Skip("-test.failfast: ほかのテストが失敗したので飛ばす")
	}
}
