package runner

import (
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

// rorOnly は、ほかの mutator を足す前に書いたテストで使う mutator です。ミュータントの個数を決め打ちしているので、
// 比較演算子の置き換えだけに固定します。
var rorOnly = []string{mutators.RORName}

// runSlots は、Run を呼ぶテストを同時にいくつまで動かすかです。testParallel は、本物の go を通す
// テストで、1 回の Run が同時に起動するテストバイナリの数です。
//
// gomutator を自分に当てると、このパッケージのテストバイナリが CPU の数だけ同時に動きます。
// 上限がないと、1 本の中で数百のプロセスを起こし、2026-11-27 に 20 本同時でページングファイルが
// 足りなくなって、ほとんどのテストが失敗しました。
var runSlots = make(chan struct{}, 4)

const testParallel = 4

// parallelRun は t を t.Parallel にし、Run を呼ぶテストの枠が空くまで待ちます。
func parallelRun(t *testing.T) {
	t.Helper()
	t.Parallel()
	runSlots <- struct{}{}
	t.Cleanup(func() { <-runSlots })
}
