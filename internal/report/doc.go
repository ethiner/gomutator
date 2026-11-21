// Package report は、runner.Report を利用者に見せる形で書き出します。
//
// 形式は 3 つです。
//   - Text: 1 行に 1 ミュータントずつと、最後にスコア(既定)
//   - JSON: mutation-testing-elements の形式(schemaVersion 2)。HTML のビューアで読めます
//   - GitHub: GitHub Actions のワークフローコマンド。検出できなかったミュータントを、ソースの行に
//     警告として付けます
//
// JSON と GitHub の列は、バイトではなく UTF-16 の単位で数えます(ビューアは JavaScript の文字列の
// 位置で扱うため)。そのためにソースを読み直します。
package report
