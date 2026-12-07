package coverage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ethiner/gomutator/internal/proctree"
)

// Block はカバレッジプロファイルの 1 行(1 つのブロック)です。行と列は 1 から数えます。
type Block struct {
	File                string // プロファイルに書かれた名前(通常は「インポートパス/ファイル名」)
	StartLine, StartCol int
	EndLine, EndCol     int
	NumStmt             int
	Count               int
}

// contains は (line, col) がブロックの範囲に入っているかを返します。
func (b Block) contains(line, col int) bool {
	if line < b.StartLine || line > b.EndLine {
		return false
	}
	if line == b.StartLine && col < b.StartCol {
		return false
	}
	if line == b.EndLine && col > b.EndCol {
		return false
	}
	return true
}

// ParseProfile は go test -coverprofile が書き出すテキスト形式のプロファイルを読みます。
func ParseProfile(r io.Reader) ([]Block, error) {
	var blocks []Block
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if first {
			first = false
			if strings.HasPrefix(line, "mode:") {
				continue
			}
		}
		b, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("プロファイルの行を読めません: %q: %w", line, err)
		}
		blocks = append(blocks, b)
	}
	return blocks, sc.Err()
}

// parseLine は「name.go:8.2,8.12 1 1」の形の行を読みます。
// Windows の絶対パスにはコロンが含まれるので、最後のコロンで分けます。
func parseLine(line string) (Block, error) {
	i := strings.LastIndex(line, ":")
	if i < 0 {
		return Block{}, errors.New("コロンがありません")
	}
	var b Block
	b.File = line[:i]
	n, err := fmt.Sscanf(line[i+1:], "%d.%d,%d.%d %d %d",
		&b.StartLine, &b.StartCol, &b.EndLine, &b.EndCol, &b.NumStmt, &b.Count)
	if err != nil || n != 6 {
		return Block{}, fmt.Errorf("形式が違います: %v", err)
	}
	return b, nil
}

// Map は、1 つのテストバイナリのテストごとのカバレッジです。-coverpkg に複数のパッケージを渡したときは、
// それらのブロックをすべて含みます。
type Map struct {
	Tests []string // テストバイナリのトップレベルのテスト(Test、Example、Fuzz)
	// Failed は、単独で実行すると、測定でも、測定のあとの確かめ直しでも失敗したテストです(Measure の順)。確かめ直し
	// でも落ちたテストが出たあとは確かめ直さないので、測定で落ちただけのテストも入ります(どのみちテスト元は全テストを
	// 一緒に実行するため)。空でなければ、テストどうしが依存しているかもしれず、カバレッジから選んだテストだけで判定すると結果を誤る
	// おそれがあります。
	Failed []string
	// Retried は、測定では失敗したが、測定のあとで単独にもう一度だけ実行すると通ったテストです(Measure の順)。
	// カバレッジと時間は、その確かめ直しの回のものです。負荷で揺れたテストの代わりで、
	// Failed には入れません。
	Retried []string
	// RetriedFirst は、Retried のテストの、測定の回(落ちた回)の時間です。上限には、この時間と、確かめ直しの回の時間
	// (Durations)に Parallel を掛けた値の長いほうを使います(LimitDuration)。
	RetriedFirst map[string]time.Duration
	// Parallel は、測定で同時に動かしたテストの数です(LimitDuration で、負荷のない確かめ直しの回の時間に掛ける)。
	Parallel int
	// Durations は、テストを 1 つずつ実行して測ったときの、テストごとの時間です。Measure は、同時に
	// parallel 個まで動かした負荷の下で測ります(起動の時間と、カバレッジの計測の分も入る)。
	Durations map[string]time.Duration
	blocks    []Block // 全ブロック(どのテストにも通られなかったものも含む)
	covered   map[int][]string
	// byName と byPath は、ブロックの添字を、プロファイルのファイル名と、その名前を絶対パスとして比べるときの
	// キー(pathKey)で引く表です。TestsFor が、照合するファイルのブロックだけを見るためのものです
	// (--cross-package では、1 つのマップにリンク先の全パッケージのブロックが入る)。
	byName map[string][]int
	byPath map[string][]int
}

// NewMap は、テスト名からそのテストのプロファイルへの対応から Map を作ります。
// tests の順に、各ブロックを通るテストを並べます。
func NewMap(tests []string, profiles map[string][]Block) *Map {
	m := &Map{Tests: tests, covered: map[int][]string{}, byName: map[string][]int{}, byPath: map[string][]int{}}
	index := map[Block]int{}
	key := func(b Block) Block { b.Count = 0; return b }
	for _, t := range tests {
		for _, b := range profiles[t] {
			k := key(b)
			i, ok := index[k]
			if !ok {
				i = len(m.blocks)
				index[k] = i
				m.blocks = append(m.blocks, k)
				m.byName[k.File] = append(m.byName[k.File], i)
				pk := pathKey(k.File)
				m.byPath[pk] = append(m.byPath[pk], i)
			}
			if b.Count > 0 {
				m.covered[i] = append(m.covered[i], t)
			}
		}
	}
	return m
}

// TestsFor は、パッケージ pkgPath のファイル file の (line, col) を通るテストを返します。
// プロファイルのファイル名は「インポートパス/ファイル名」なので、file のパッケージのパスで照合します。
//
// その位置を含むブロックがプロファイルに 1 つもなければ、known は false です。
// パッケージ変数の初期化式や switch の case の式は、カバレッジの計測対象になりません。
// そうした位置では、どのテストが通るかわからないので、呼び出し側で全テストを実行します。
//
// 見るのは、照合する名前(sameFile の 2 通り)のブロックだけです。マップの全ブロックを順に見ると、
// --cross-package で対象の大きさの 2 乗に近く増えるためです。
func (m *Map) TestsFor(pkgPath, file string, line, col int) (tests []string, known bool) {
	seen := map[string]bool{}
	check := func(idx []int) {
		for _, i := range idx {
			if !m.blocks[i].contains(line, col) {
				continue
			}
			known = true
			for _, t := range m.covered[i] {
				seen[t] = true
			}
		}
	}
	// 1 つのブロックが両方の表に出ても、同じテストを seen に入れるだけなので、二重に数えない。
	check(m.byName[path.Join(pkgPath, filepath.Base(file))])
	check(m.byPath[pathKey(file)])
	// 順番を Tests にそろえる。
	for _, t := range m.Tests {
		if seen[t] {
			tests = append(tests, t)
		}
	}
	return tests, known
}

// sameFile は、プロファイルのファイル名 name が、パッケージ pkgPath の元ファイルの絶対パス file を指すかを返します。
// TestsFor は、同じ照合を、表(byName と byPath)で引いて行います。
func sameFile(pkgPath, name, file string) bool {
	if name == path.Join(pkgPath, filepath.Base(file)) {
		return true
	}
	// モジュールの外などでは、絶対パスが書かれることがある。
	return pathKey(name) == pathKey(file)
}

// pathKey は、ファイル名を絶対パスとして比べるときのキーです。filepath.Clean したもので、Windows では
// 大文字と小文字を区別しない(strings.EqualFold と同じく、各文字を単純な大文字小文字の変換の輪の中で
// いちばん小さい文字にそろえる)。
func pathKey(name string) string {
	p := filepath.Clean(name)
	if runtime.GOOS != "windows" {
		return p
	}
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, p)
}

// Build は、パッケージ pkgPath のカバレッジ付きテストバイナリを out に作ります。計測するのは
// coverPkgs のパッケージです(-coverpkg。空にはしない)。
// overlay は使わず、変換していない元のソースから作ります。
func Build(ctx context.Context, dir, pkgPath string, coverPkgs []string, out string, env []string) error {
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-cover", "-covermode=set",
		"-coverpkg="+strings.Join(coverPkgs, ","), "-o", out, pkgPath)
	cmd.Dir = dir
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s のカバレッジ用テストバイナリをビルドできませんでした: %w\n%s", pkgPath, err, buf.String())
	}
	if _, err := os.Stat(out); err != nil {
		return fmt.Errorf("%s のカバレッジ用テストバイナリが作られませんでした\n%s", pkgPath, buf.String())
	}
	return nil
}

var testNameRE = regexp.MustCompile(`^(Test|Example|Fuzz)[\p{L}\p{N}_]*$`)

// ParseTestList は -test.list の出力からテストの名前を取り出します。
// ベンチマークは -test.run では実行されないので外します。TestMain が書いた行などは無視します。
func ParseTestList(out []byte) []string {
	var tests []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if testNameRE.MatchString(line) {
			tests = append(tests, line)
		}
	}
	return tests
}

// ListTests は、テストバイナリ bin が持つトップレベルのテストの名前を返します。
func ListTests(ctx context.Context, bin, pkgDir string, env []string) ([]string, error) {
	cmd := exec.CommandContext(ctx, bin, "-test.list", ".")
	cmd.Dir = pkgDir
	cmd.Env = env
	out, err := proctree.CombinedOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("テストの一覧を取れませんでした: %w\n%s", err, out)
	}
	return ParseTestList(out), nil
}

// Measure は、テストを 1 つずつ実行してカバレッジを測り、Map を返します。
// プロファイルは workDir に書き出します。同時に parallel(1 以上)個まで実行します。
// 落ちたテストは、全部の測定のあとで、1 本ずつ単独にもう一度だけ実行し、通ったものは Retried、もう一度でも
// 落ちたものは Failed に入れます。もう一度でも落ちたテストが出たら、残りは確かめ直さずに Failed に入れます。
func Measure(ctx context.Context, bin, pkgDir, workDir string, env []string, parallel int) (*Map, error) {
	tests, err := ListTests(ctx, bin, pkgDir, env)
	if err != nil {
		return nil, err
	}
	profiles := make([][]Block, len(tests))
	failed := make([]bool, len(tests))
	took := make([]time.Duration, len(tests))
	errs := make([]error, len(tests))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, t := range tests {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			start := time.Now()
			profiles[i], failed[i], errs[i] = measureOne(ctx, bin, pkgDir, filepath.Join(workDir, strconv.Itoa(i)), t, env)
			took[i] = time.Since(start)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// 落ちたテストは、全部の測定のあとで、1 本ずつ(同時に 1 つだけ)単独にもう一度だけ実行し、通ったら、その回の
	// カバレッジと時間を使います(並列の測定の負荷で揺れたテストを、
	// 単独で落ちるテストとみなさないため)。
	// 確かめ直しでも落ちたテストが 1 本出たら、残りは確かめ直さずに Failed に入れます。テスト元は、どのみち全テストを
	// 一緒に実行する道に入り、残りを確かめ直しても判定は変わらないためです(全部のテストが落ちるテスト元で、全部を
	// 1 本ずつ流し直さない)。確かめ直しの 1 回は retryTimeout で止め、止めたら落ちたとみなします。
	var longest time.Duration
	for _, d := range took {
		longest = max(longest, d)
	}
	retried := make([]bool, len(tests))
	first := map[string]time.Duration{}
	for i, t := range tests {
		if !failed[i] {
			continue
		}
		start := time.Now()
		rctx, cancel := context.WithTimeout(ctx, retryTimeout(longest))
		blocks, again, err := measureOne(rctx, bin, pkgDir, filepath.Join(workDir, strconv.Itoa(i)+"-retry"), t, env)
		cancel()
		if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			again, err = true, nil
		}
		if err != nil {
			return nil, err
		}
		if again {
			break
		}
		first[t] = took[i]
		profiles[i], took[i], failed[i], retried[i] = blocks, time.Since(start), false, true
	}
	byTest := map[string][]Block{}
	durations := make(map[string]time.Duration, len(tests))
	var failedTests, retriedTests []string
	for i, t := range tests {
		byTest[t] = profiles[i]
		durations[t] = took[i]
		if failed[i] {
			failedTests = append(failedTests, t)
		}
		if retried[i] {
			retriedTests = append(retriedTests, t)
		}
	}
	m := NewMap(tests, byTest)
	m.Failed = failedTests
	m.Retried = retriedTests
	m.RetriedFirst = first
	m.Parallel = parallel
	m.Durations = durations
	return m, nil
}

// measureOne はテスト test を単独で実行してカバレッジを測ります。テストが失敗したら failed を
// true にして返します(エラーにはしません)。そのときのカバレッジは使いません。
func measureOne(ctx context.Context, bin, pkgDir, work, test string, env []string) (blocks []Block, failed bool, err error) {
	covDir := filepath.Join(work, "covdata")
	if err := os.MkdirAll(covDir, 0o755); err != nil {
		return nil, false, err
	}
	prof := filepath.Join(work, "cover.out")
	cmd := exec.CommandContext(ctx, bin, "-test.run=^"+test+"$", "-test.coverprofile="+prof, "-test.gocoverdir="+covDir)
	cmd.Dir = pkgDir
	cmd.Env = env
	out, err := proctree.CombinedOutput(cmd)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s を実行できませんでした: %w\n%s", test, err, out)
	}
	f, err := os.Open(prof)
	if err != nil {
		return nil, false, fmt.Errorf("%s のカバレッジを読めません: %w", test, err)
	}
	defer f.Close()
	blocks, err = ParseProfile(f)
	return blocks, false, err
}

// RunPattern は、tests だけを実行する -test.run の正規表現を返します。
func RunPattern(tests []string) string {
	return "^(" + strings.Join(tests, "|") + ")$"
}

// LimitDuration は、テスト test の時間のうち、上限を決めるのに使うものです。確かめ直したテスト(RetriedFirst にある)
// では、測定の回(落ちた回)の時間と、確かめ直しの回の時間(Durations)に測定の並列の数(Parallel)を掛けた値の長い
// ほうで、それ以外は Durations です。確かめ直しの回は同時に 1 つだけで負荷がないので、そのままでは、並列の負荷の下で
// 測ったほかのテストより上限の余裕が小さくなり、終わるはずのものが Timeout になって検出に数えられる(黙って高く出る)
// ためです。並列の数を掛けるのは、同時に Parallel 個のプロセスが動くとき、1 つのプロセスが使える分は少なくとも
// 1/Parallel とみなすためです(落ちた回がすぐ落ちて、その時間が短いときも、余裕が入る)。実行の順と速いテストの
// 線引きには Durations を使います。
func (m *Map) LimitDuration(test string) time.Duration {
	first, ok := m.RetriedFirst[test]
	if !ok {
		return m.Durations[test]
	}
	return max(first, m.Durations[test]*time.Duration(max(m.Parallel, 1)))
}

// retryTimeout は、確かめ直し 1 回の上限です。longest は、測定で測ったテストの時間のうち最も長いものです。
// 確かめ直しを止めて落ちたとみなすと、テスト元は前と同じく全テストを一緒に実行する道に入るだけなので、判定を高く
// 出す向きにはなりません。ゆとりを大きくとります(テストでは短くする)。
var retryTimeout = func(longest time.Duration) time.Duration { return 20*longest + time.Minute }
