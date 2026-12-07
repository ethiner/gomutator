// Package report は、runner.Report を利用者に見せる形で書き出します。
//
// 形式は 3 つです。
//   - Text: 1 行に 1 ミュータントずつと、最後にスコア(既定)
//   - JSON: mutation-testing-elements の形式(schemaVersion 2)。HTML のビューアで読めます
//   - GitHub: GitHub Actions のワークフローコマンド。検出できなかったミュータントを、ソースの行に
//     警告として付けます
//
// 通るテストはあるが、どのテストでも変異の場所の値が一度も元と変わらなかった(感染しなかった)ので実行せずに
// Survived にしたミュータント(runner.MutantResult.Uninfected)は、どの形式でもそのことを書きます(Text は行の末尾と
// 最後の数の行、JSON は statusReason、GitHub は警告のメッセージ)。通るテストの一部だけを実行した Survived
// (runner.MutantResult.Narrowed)も、「テストがすべて通った」とは書かず、記録で値が変わったものだけを実行したと
// 書きます(Text は行の末尾、JSON は statusReason、GitHub は警告のメッセージ)。
//
// JSON と GitHub の列は、バイトではなく UTF-16 の単位で数えます(ビューアは JavaScript の文字列の
// 位置で扱うため)。そのためにソースを読み直します。
package report
