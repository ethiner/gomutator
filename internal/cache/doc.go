// Package cache は、前回の結果をスナップショットとして保存し、再利用できるかを判定します。
//
// 判定は 2 段です(呼び出し側は internal/runner)。
//
//  1. パッケージのハッシュ(テストでないソース、テストファイルと testdata、今回読み込んだ
//     import 先のコード、環境)が前回と同じなら、ビルドもテストも実行せずに全部を使い回します。
//  2. 違うなら、カバレッジを測り直し、ミュータントごとに Entry.Reusable で判定します。
//
// 2 段目の再利用の条件:
//   - Killed: ScopeHash が同じで、前回 kill したテストが残っていて変わっておらず、今もその位置を通る
//     (kill したテストがわからないときは Survived と同じ条件)
//   - Survived、Timeout: ScopeHash と、通るテストの集合とその内容が同じ
//   - NoCoverage、CompileError: 実行せずに求め直せるので使わない
//
// テストの内容には、テストファイルのほかの宣言(ヘルパー、TestMain など)、testdata の中身、
// テストだけが import するメインモジュールのパッケージ、go:embed で埋め込むファイルも含めます。
//
// Go のバージョン、GOOS などのビルドの設定、go.mod と go.sum、gomutator のバージョン、
// mutator の種類、スナップショットの形式の版が変わったら、すべて無効にします。
// 保存先は、CLI では対象プロジェクトの .gomutator/ です(中に .gitignore を置きます)。
package cache
