// Package runner は、テストバイナリをビルドし、ミュータントごとに実行して判定します。
//
// パッケージごとに go test -c -overlay=... でバイナリを 1 回だけ作ります。
// 各ミュータントは、そのミュータントを有効にする環境変数を付けて、
// -test.run(通るテストだけ)と -test.failfast を指定して起動します。通るテストは
// internal/coverage で、元のソースから作ったカバレッジ用のバイナリを使って求めます。
//
// 判定:
//   - 通るテストがない: NoCoverage(実行しない)
//   - テストが失敗した: Killed
//   - テストがすべて通った: Survived
//   - 時間切れ: Timeout(プロセスごと終了させる)
//   - 埋め込むとビルドできない: CompileError(実行しない。スコアに含めない)
//
// 切り替え用のビルドが失敗したら、エラーの位置から原因の変異の場所(Site。比較、算術、条件、文、return の
// どれか)を特定して外し、ビルドし直します。
// 位置で特定できなければ二分探索で探します(build.go)。
//
// 時間切れの上限は、ミュータントごとに、変異なしの実行時間と、そのミュータントが動かすテストを
// カバレッジの測定で測った時間の合計の、長いほうの 3 倍に 5 秒を足した値です(defaultLimit)。
// 測定はミュータントの実行と同じ数を同時に動かすので、並列の負荷による遅れが上限に入ります。
// Config.Timeout(CLI の --timeout)で、全パッケージに同じ値を指定できます。
// 同時に実行する数は CPU の数の半分で、6 までです(DefaultParallel)。Config.Parallel(CLI の --parallel)で
// 変えられます。
//
// go env と go list -deps -test はパッケージの読み込みと、前回の記録がないパッケージの切り替え用のビルドは
// カバレッジ用のビルドと測定と、同時に走らせます(job)。
//
// テストバイナリは internal/proctree で起動し、時間切れのときも普通に終わったときも、テストが起こした
// 子孫のプロセスまで止めます(Windows は Job Object、Unix はプロセスグループ)。
//
// go コマンドとテストバイナリの起動は、toolchain の継ぎ目(toolchain.go)を通します。既定は本物の実装です。
// テストでは、判断のロジック(キャッシュの使い回し、--since の選び方、上限と Timeout の記録、単独で失敗する
// テスト、変異なしの失敗、ビルドの失敗から変異の場所を外すこと)を、偽の実装(fake_test.go)で確かめます
// (logic_test.go)。偽の実装は、テストが決めた「テストの世界」から結果を返し、プロセスを起こしません。
// Run を呼ぶテストは同時に 4 つまで動かします。gomutator を自分に当てるときは、環境変数
// GOMUTATOR_TEST_SLOTS=1 で 1 つずつにします(Timeout の上限の下限が、テストを並べて測った変異なしの
// 実行時間から決まるため)。
//
// 本物の go を通すテストは、偽の実装では確かめられない、go コマンドとテストバイナリの事実に頼るものだけです。
//   - TestRunSample と TestRunSampleAllMutators: testdata/sample の全体。README の表どおりに判定し、元のファイルを書き換えない
//   - TestRunTricky: カバレッジがどの位置を測るか(パッケージ変数の初期化と case の式は測らない)と、テストのない
//     パッケージをビルドしないこと
//   - TestRunNamedBoolDefault、TestRunEquality、TestRunAllMutatorsTraps: 埋め込んだコードがビルドでき、変異が
//     手で導いたとおりに効くこと
//   - TestRunZeroShadowedType: 本物のコンパイラのエラーの位置から、原因の変異の場所を特定して外すこと
//   - TestRunLoopsAndAssign: 止まらない変異を、本物のテストバイナリで上限まで待って打ち切ること(Timeout)
//   - TestRunSince: 本物の git と go で --since を通すこと(偽の実装のテストでも、git は本物)
//   - TestExecTest: テストバイナリの判定と、時間切れと普通の終了のあとに孫プロセスが残らないこと
package runner
