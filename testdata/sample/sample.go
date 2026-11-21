// Package sample は gomutator の動作確認用の対象パッケージです。
//
// テストには境界値の抜けをわざと残しています。期待する結果は README.md を参照してください。
package sample

// Clamp は x を [lo, hi] の範囲に収めます。
func Clamp(x, lo, hi int) int {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

// IsAdult は年齢が 18 歳以上なら true を返します。
func IsAdult(age int) bool {
	return age >= 18
}

// Discount は合計金額が 10000 円以上なら 1 割引きした金額を返します。
func Discount(total int) int {
	if total >= 10000 {
		return total - total/10
	}
	return total
}
