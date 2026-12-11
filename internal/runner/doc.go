// Package runner は、テストバイナリをビルドし、ミュータントごとに実行して判定します。
//
// テストを使うパッケージ(テスト元)ごとに go test -c -overlay=... でバイナリを 1 回だけ作ります。
// ミュータントは、そのパッケージのテストで判定します。Config.CrossPackage(CLI の --cross-package)なら、
// 今回の対象のうちそのパッケージをリンクするほかのテスト元(テストファイルだけのパッケージを含む)のテストでも、
// 自分のパッケージを先に、テスト元を 1 つずつ判定します(sources.go。まだ検出されていないものがあるテスト元だけを
// ビルドする)。Config.CrossUncovered(--cross-package=uncovered)なら、ほかのテスト元で判定するのは、自分の
// パッケージのテストが通らないミュータントだけです(速い範囲)。
// 各ミュータントは、そのミュータントを有効にする環境変数を付けて、通るテストのうち感染したものを 1 本ずつ
// 単独で(-test.run=^(TestX)$)、カバレッジの測定で測った時間の短い順に起動し、最初に落ちたところで止めます
// (Killed は「通るテストのどれかを、ミュータントを有効にして
// 単独で実行すると落ちる」)。通るテストは internal/coverage で、元のソースから作ったカバレッジ用のバイナリを
// 使って求めます。
//
// 感染で選ぶ(infection.go): 切り替え用のバイナリで、通るテストを 1 つずつ
// 記録のモード(instrument.EnvRecord)で 2 回か 4 回(map の range を自然の順で 2 回と、キーの昇順と降順で 1 回ずつ。自然の順の
// 2 回がどちらも通り、包んだ map の range に来なかったテストは、昇順と降順の回を省く)実行し、
// 変異の場所で値が元と変わった(感染した)ミュータントをテストごとに集めます。ミュータントは、通るテストのうち感染した
// ものと速いもの(fastTestLimit)で判定し、どのテストも感染しなければ、遅いテストを実行せずに Survived にして、
// MutantResult.Uninfected の印を付けます。記録の回どうしで感染が食い違ったテストがあれば、その単位では何も外しません。記録が落ちたか時間切れか読めないテストは、変異なしで単独に 1 回確かめてから使い
// (checkAlone。名前を警告に出す)、確かめでも落ちるか時間切れになるテストを使う単位は、テスト元の全テストを 1 つの
// プロセスで一緒に実行します(テストを単独で実行する前と同じ実行。Tests とテストのハッシュも全テストにする)。単独で失敗するテストの
// あるテスト元も、全テストを一緒に実行します。単独で失敗するテストは、カバレッジの測定で落ち、測定のあとの確かめ
// 直しでも落ちたもの(coverage.Map.Failed)で、確かめ直しで通ったもの(coverage.Map.Retried)は、ほかのテストと
// 同じく使い、名前を警告に出します(coverRetryWarning)。上限、Tests、テストのハッシュは外す前の単位で決めます。
// Config.NoInfection(CLI の --no-infection)で、感染の選び方だけを外し、通るテストをすべて 1 本ずつ単独で
// 実行できます。
//
// 判定:
//   - 通るテストがない: NoCoverage(実行しない)
//   - 通るテストはあるが、どのテストも感染しない: Survived(遅いテストは実行せず、速いテストは実行して通った。
//     Uninfected。--no-infection の回は、使い回した判定にも印を出さない)
//   - テストのどれかが、単独の実行で失敗した: Killed
//   - テストがすべて、単独の実行で通った: Survived
//   - 時間切れ: Timeout(プロセスごと終了させる)
//   - 埋め込むとビルドできない: CompileError(実行しない。スコアに含めない)
//
// 切り替え用のビルドが失敗したら、エラーの位置から原因の変異の場所(Site。比較、算術、条件、文、return の
// どれか)を特定して外し、ビルドし直します。
// 位置で特定できなければ二分探索で探します(build.go)。
//
// 時間切れの上限は、ミュータントとテスト元ごとに決めます(defaultLimit)。
// Config.Timeout(CLI の --timeout)で、全ミュータントに同じ値を指定できます。
// 同時に実行する数は CPU の数の半分で、6 までです(DefaultParallel)。Config.Parallel(CLI の --parallel)で
// 変えられます。
//
// go env と go list -deps -test は、パッケージの読み込みと同時に走らせます。前回の記録がないパッケージでは、
// 切り替え用のバイナリのビルドを、カバレッジ用のビルドと測定と同時に走らせます(job)。
//
// テストバイナリは internal/proctree で起動し、時間切れのときも普通に終わったときも、テストが起こした
// 子孫のプロセスまで止めます(Windows は Job Object、Unix はプロセスグループ)。
//
// go コマンドとテストバイナリの起動は、toolchain の継ぎ目(toolchain.go)を通します。既定は本物の実装です。
// テストでは、判断のロジック(キャッシュの使い回し、--since の選び方、上限と Timeout の記録、単独で失敗する
// テスト、変異なしの失敗、ビルドの失敗から変異の場所を外すこと、感染で選ぶこと)を、偽の実装(fake_test.go)で
// 確かめます(logic_test.go、infection_test.go)。偽の実装の記録は、既定ではどのテストもどのミュータントにも感染する
// (前の方式と同じ実行になる)ので、感染しない組はテストが指定します。偽の実装は、テストが決めた「テストの世界」から結果を返し、プロセスを起こしません。
// パッケージの読み込み(instrument.Load)も継ぎ目を通り、偽の実装は go コマンドを起こさずに読み込みます
// (srcload_test.go)。本物と同じ結果になることは TestSrcLoadMatchesLoad で確かめます。replace、vendor、
// go.work、cgo を使うテスト(TestRunCacheReplace、TestRunCacheCgo など)だけは、偽の読み込みがほかのモジュールの
// import と cgo を扱えないので、本物の読み込みを使います。TestRunCacheWorkspaceRequire は go env も本物です
// (tracked_test.go)。TestRunCacheWorkspacePatterns は、ワークスペースのモジュールごとに偽の読み込みを呼びます。
// Run を呼ぶテストは同時に 4 つまで動かします。gomutator を自分に当てるときは、環境変数
// GOMUTATOR_TEST_SLOTS=1 で 1 つずつにします(既定の上限の下限は変異なしの実行時間か、カバレッジの測定で測ったテストの時間から決まり、テストを
// t.Parallel で並べて速くするほど縮むため)。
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
//   - TestRunCrossPackageReal: --cross-package で、-coverpkg に複数を渡したときのプロファイルのファイル名、
//     テストファイルだけのパッケージの go list の出力、ほかのテスト元のバイナリに変換後のコードが入ること
//   - TestRunInfectionReal: 本物のランタイムの記録で選んだ判定が、通るテストをすべて実行した判定と同じになり、
//     印が手で導いたミュータントにだけ付くこと(パッケージ変数の初期化、case の式、短絡評価、テストが自分を
//     再実行した子プロセスの中の感染を含む)
//   - TestRunMapOrderFirstBig: map の順を変えた記録の回で、2 要素の map の順で決まる感染を見ることと、包んだ map の
//     range に来ないテストの順を変えた回を省くこと
//   - TestRunMapRangeFallback: 呼び出し元の関数の名前を見るテストが、map の range を包むと変異なしで落ちるので、
//     包みを外してビルドし直し、止めずに判定すること
//   - TestRunMapRangeRecover: defer した関数の中の map の range の本体が recover を直接呼ぶとき、包まないので
//     recover でき、ミュータントの panic で Killed にならないこと
//   - TestRunBuildConstraintsReal: タグの付いたテストしかないパッケージを、タグを付けずに回すと、go list が
//     テストファイルを返さないので、テストのないパッケージとして判定し(実行全体は止まらない)、警告を出すこと
//     (キャッシュのあるなしの両方)
package runner
