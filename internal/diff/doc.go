// Package diff は、git diff から変更された範囲を取り出し、対象のミュータントを選びます。
//
// --since <ref> で使います。git merge-base で基準を決め、git diff -U0 で変更行の範囲を取ります。
// ミュータントの選択は、行の一致ではなく、変更範囲とミュータントの範囲の交差で判定します。
package diff
