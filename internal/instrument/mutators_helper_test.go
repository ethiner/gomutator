package instrument

import "github.com/ethiner/gomutator/internal/mutators"

// rorOnly は、ほかの mutator を足す前に書いたテストで使う mutator です。ミュータントの個数を決め打ちしているので、
// 比較演算子の置き換えだけに固定します。
var rorOnly = []string{mutators.RORName}
