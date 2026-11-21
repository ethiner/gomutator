// Package coverage は、テストごとのカバレッジを測り、各ミュータントを通るテストを求めます。
//
// 標準のツールチェーンでテスト単位のカバレッジを取るには、1 テストずつ実行するしかありません。
// そこで go test -c -cover -covermode=set -coverpkg=... でバイナリを 1 回だけ作り、
// -test.list で取ったテストごとに -test.run=^Name$ -test.coverprofile を実行します。
//
// カバレッジ用のバイナリは、変換していない元のソースから作ります。overlay で変換した
// ソースのカバレッジ位置が元のソースと対応するかは、
// まだ確かめていないためです。
package coverage
