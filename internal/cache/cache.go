package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ethiner/gomutator/internal/identity"
)

// FormatVersion はスナップショットの形式の版です。形式や再利用の条件を変えたら上げます。
// gomutator のコードの変更は、ToolID(リリース版は版と sum、開発中のビルドは実行ファイルのハッシュ)で捨てます。
// 9 は、判定もテストを 1 本ずつ単独で実行する形にして、Killed の意味を
// 変えたときです。2026-12-12 に、Timeout の Limit と DefaultLimit を、ミュータント 1 個の上限から、
// 時間切れになった起動の上限に変えましたが、形と WithinLimit の比べ方は同じなので、上げていません(前の記録は
// ToolID で捨てる)。
const FormatVersion = 9

// FileName はスナップショットのファイル名です。
const FileName = "snapshot.json"

// Entry は 1 つのミュータントの前回の結果です。
type Entry struct {
	// Fingerprint は、この結果を判定した(または確かめ直した)ときの、パッケージのハッシュです。
	// パッケージのハッシュが今回と同じなら、何も実行せずにこの結果を使えます(1 段目)。
	// --since で判定しなかったミュータントの記録は、前の値のまま残ります。
	Fingerprint string `json:",omitempty"`
	ScopeHash   string
	Status      string   // "Killed"、"Survived"、"Timeout"、"NoCoverage"、"CompileError"
	Tests       []string `json:",omitempty"` // 判定に使ったテスト(ほかのパッケージのテストは「パッケージパス.テスト名」)
	AllTests    bool     `json:",omitempty"`
	KilledBy    string   `json:",omitempty"` // 失敗したテスト。わからなければ空
	// TestHashes は Tests の各テストの、判定したときのハッシュです。
	TestHashes map[string]string `json:",omitempty"`
	Reason     string            `json:",omitempty"` // CompileError の理由
	// Limit と DefaultLimit は Timeout のときだけ記録します。Limit は、その回に時間切れになったテストバイナリの起動の
	// 上限(--timeout か、その起動の既定の上限)、DefaultLimit は、その起動の既定の上限です(上限は起動ごとに、その
	// 起動で実行するテストから決まる)。
	Limit        time.Duration `json:",omitempty"`
	DefaultLimit time.Duration `json:",omitempty"`
	// Narrowed は、Tests の一部を、記録で値が変わらなかった(感染しなかった)ので実行せずに判定したこと、Uninfected は
	// Survived のとき、記録でどのテストも感染しなかったことです(遅いテストは実行せず、
	// 速いテストは実行して通った)。
	// 感染で選ばない回(--no-infection)は、Narrowed の記録を使いません。
	Narrowed   bool `json:",omitempty"`
	Uninfected bool `json:",omitempty"`
	// NoInfection は、感染で選ばない回(--no-infection)に判定した Survived に付けます。感染で選ぶ回は、この記録を
	// 使いません(使い回すと、「記録では値が変わらない」の印が付かないまま残るため)。
	NoInfection bool `json:",omitempty"`
	// Together は、どれかのテスト元で、テストを 1 本ずつ単独でなく、全テストを 1 つのプロセスで一緒に実行して
	// 判定したことです(単独で落ちるテストのあるテスト元など)。
	// Killed の意味が単独の実行と違うので、2 段目では、今回も同じ形で判定するときだけ使います(runner が決める)。
	Together bool `json:",omitempty"`
}

// ReusableIn は、記録 e を、感染で選ぶか(noInfection が false)選ばないか(true)の回で使えるかを返します。
// 感染で選ばない回は、感染で絞って出した判定(Narrowed)を使いません。感染で選ぶ回は、感染で選ばない回の
// Survived(NoInfection)を使いません。どちらも、判定は同じはずですが、印と、切り分けの意味を保つためです。
func (e Entry) ReusableIn(noInfection bool) bool {
	if noInfection {
		return !e.Narrowed
	}
	return !e.NoInfection
}

// Package は 1 つのパッケージの前回の結果です。
type Package struct {
	Mutants  map[string]Entry // MutantKey → 結果
	Warnings []string         `json:",omitempty"` // 使い回すときに出し直す警告
	// Kept は、一部のミュータントしか判定しなかった回(runner の partial)に、判定しなかった記録のために残した、
	// テストの確かめ直しの警告です。Warnings と違って 1 段目では出さず、2 段目でその記録を使い回すときだけ
	// 出し直します(runner の retryWarnings。1 段目で出すと、同じ入力の 2 回で警告が食い違う)。
	Kept []string `json:",omitempty"`
}

// Snapshot は保存する結果の全体です。
type Snapshot struct {
	Format   int
	Env      string
	Packages map[string]*Package
}

// New は空のスナップショットを返します。
func New(env string) *Snapshot {
	return &Snapshot{Format: FormatVersion, Env: env, Packages: map[string]*Package{}}
}

// Load は path のスナップショットを読みます。ファイルがない、読めない、形式の版か env が違う
// ときは、空のスナップショットを返します(すべて無効にする)。
func Load(path, env string) *Snapshot {
	b, err := os.ReadFile(path)
	if err != nil {
		return New(env)
	}
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil || s.Format != FormatVersion || s.Env != env || s.Packages == nil {
		return New(env)
	}
	return &s
}

// Save は s を path に書きます。途中で止まっても壊れたファイルが残らないよう、
// 一時ファイルに書いてから名前を変えます。ディレクトリには、中身を Git に入れない
// .gitignore も置きます。
func (s *Snapshot) Save(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); err != nil {
		if err := os.WriteFile(ignore, []byte("# gomutator のキャッシュです。\n*\n"), 0o644); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, FileName+".*.tmp")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// ToolID は、実行中の gomutator を表す値です。EnvKey に入れて、gomutator が変わったら前回の結果を
// すべて捨てます。求めるのはプロセスで 1 回です。テストで差し替えられるよう変数にしています。
var ToolID = sync.OnceValues(func() (string, error) {
	bi, _ := debug.ReadBuildInfo()
	return toolID(bi, exeHash)
})

// toolID は、ビルド情報 bi から gomutator を表す値を決めます(リリース版と開発中のビルドの二本立て)。
//
//   - リリース版: モジュールの sum があるビルド(go install …@版 で、モジュールのキャッシュから作ったもの)は、
//     モジュールのパス、版、sum と、ビルドに使った Go の版で決めます。実行ファイルを読まないので、
//     入れた場所やマシンが違っても同じ値になります。依存の版は、その版の go.mod で決まります。
//   - 開発中のビルド: それ以外(手元の checkout からの go build など)は、実行ファイルのハッシュで決めます。
//     手元のビルドにはタグから版が付くこと(v0.9.0+dirty など)がありますが、sum は付かないので、
//     コミットしていない変更も見落としません。
func toolID(bi *debug.BuildInfo, exe func() (string, error)) (string, error) {
	if bi != nil && bi.Main.Sum != "" {
		return "release " + identity.Hash(bi.Main.Path, bi.Main.Version, bi.Main.Sum, bi.GoVersion), nil
	}
	h, err := exe()
	if err != nil {
		return "", err
	}
	return "exe " + h, nil
}

// exeHash は、実行中のプログラム(gomutator。テストではテストバイナリ)の実行ファイルのハッシュを返します。
func exeHash() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// EnvKey は、変わったらすべての結果を無効にするもののハッシュを返します。
// Go のバージョンと GOOS などのビルドの設定(goEnv。対象のディレクトリで実行した go env の値)、
// goMods(go.mod)とその go.sum の中身、goWork(go.work。空なら使わない)の中身、gomutator のバージョン、
// gomutator を表す値(tool。ToolID)、スナップショットの形式の版です。
//
// ワークスペースでは、呼び出し側は goMods を空にします。読み込んだパッケージの go.mod はパターンで変わるためです
// (go.mod が効く言語の版と選ばれる版は、呼び出し側がパッケージごとに入れる)。
//
// go.work.sum は入れません。go はワークスペースのモードで、go list のたびに、読み込むパッケージが要る sum を
// go.work.sum に書き足すので、中身がパターンで変わります。選ばれる版は呼び出し側がパッケージごとに入れるので、
// sum は版の中身を確かめるだけです。
func EnvKey(goEnv map[string]string, goMods []string, goWork, toolVersion, tool string) (string, error) {
	parts := []string{fmt.Sprint(FormatVersion), toolVersion, tool}
	for _, k := range slices.Sorted(maps.Keys(goEnv)) {
		parts = append(parts, k+"="+goEnv[k])
	}
	mods := slices.Clone(goMods)
	sort.Strings(mods)
	var files []string
	for _, m := range slices.Compact(mods) {
		files = append(files, m, filepath.Join(filepath.Dir(m), "go.sum"))
	}
	if goWork != "" {
		files = append(files, goWork)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil && !os.IsNotExist(err) {
			return "", err
		}
		parts = append(parts, f, string(b))
	}
	return identity.Hash(parts...), nil
}

// TestHashes は、ディレクトリ dir のテストファイルにあるトップレベルのテスト(Test、Example、Fuzz)の
// ハッシュと、テストファイル全体のハッシュを返します。
//
// files は読むテストファイルの名前(dir からの相対)で、go list の TestGoFiles と XTestGoFiles(今のビルドの設定で
// ビルド制約を満たすもの)を渡します。外れるファイルまで読むと、反対のタグを持つ 2 つのファイルにある同じ名前の
// テストが、使うほうのハッシュを上書きしたり(書き換えたテストを実行せずに前回の判定を使い回す)、//go:build ignore の
// 壊れたファイルで止まったりするためです。空(nil でない)なら何も読みません。nil なら(go list の結果がないとき)、
// ディレクトリの *_test.go のうち、go がいつも無視する _ と . で始まる名前のもの以外をすべて読みます。
//
// テストのハッシュには、テスト関数そのもの(Example は // Output: のコメントも)に加え、
// テストファイルのほかの宣言(ヘルパー、TestMain、変数、import)と dir/testdata の中身を含めます。
// ヘルパーやテスト用のデータを変えたら、そのパッケージのテストはすべて変わったとみなします。
//
// extra は、テストの共通部分に足すハッシュです(テストだけが import するパッケージや、
// go:embed で埋め込むファイルのハッシュ。呼び出し側で求める)。
//
// 同じ名前のテストが 2 つ以上あれば(go list の結果がないときの反対のタグのファイルなど)、どれを変えてもそのテストが
// 変わったとみなすよう、ファイルの名前の順にまとめてハッシュします。1 つだけの名前のハッシュは変わりません。
func TestHashes(dir string, files []string, extra string) (tests map[string]string, all string, err error) {
	var paths []string
	if files == nil {
		m, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			return nil, "", err
		}
		for _, path := range m {
			if name := filepath.Base(path); !strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".") {
				paths = append(paths, path)
			}
		}
	} else {
		for _, name := range files {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	sort.Strings(paths)
	fset := token.NewFileSet()
	type fn struct{ name, hash string }
	var fns []fn
	var support []string
	for _, path := range paths {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return nil, "", fmt.Errorf("%s を読めません: %w", path, err)
		}
		support = append(support, "package "+f.Name.Name)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && isTestFunc(fd) {
				h := identity.HashNode(fd)
				if strings.HasPrefix(fd.Name.Name, "Example") {
					// 出力の比較は // Output: のコメントにあるので、ソースの文字列も入れる。
					tf := fset.File(fd.Pos())
					h = identity.Hash(h, string(src[tf.Offset(fd.Pos()):tf.Offset(fd.End())]))
				}
				fns = append(fns, fn{fd.Name.Name, h})
				continue
			}
			support = append(support, identity.HashNode(d))
		}
	}
	td, err := HashDir(filepath.Join(dir, "testdata"))
	if err != nil {
		return nil, "", err
	}
	supportHash := identity.Hash(append(support, td, extra)...)
	same := map[string][]string{}
	for _, f := range fns {
		same[f.name] = append(same[f.name], f.hash)
	}
	tests = map[string]string{}
	allParts := []string{supportHash}
	for _, f := range fns {
		if _, ok := tests[f.name]; !ok {
			h := f.hash
			if hs := same[f.name]; len(hs) > 1 {
				h = identity.Hash(hs...)
			}
			tests[f.name] = identity.Hash(h, supportHash)
		}
		allParts = append(allParts, f.name, tests[f.name])
	}
	return tests, identity.Hash(allParts...), nil
}

// isTestFunc は、fd が go test の実行するトップレベルのテストかを返します。
// 名前の接頭辞だけでなく引数の形も見ます。TestMain(*testing.M を取る)や、Fuzz で始まる
// ヘルパーなどはテストではなく、ほかのテストのハッシュに入る共通部分として扱います。
func isTestFunc(fd *ast.FuncDecl) bool {
	if fd.Recv != nil || fd.Type.TypeParams != nil {
		return false
	}
	name, params, results := fd.Name.Name, fd.Type.Params.List, fd.Type.Results
	switch {
	case hasTestPrefix(name, "Test"):
		return results == nil && oneParam(params, "T")
	case hasTestPrefix(name, "Fuzz"):
		return results == nil && oneParam(params, "F")
	case hasTestPrefix(name, "Example"):
		return len(params) == 0 && results == nil
	}
	return false
}

// hasTestPrefix は go test と同じく、接頭辞のすぐ後ろが小文字でないかも確かめます
// (Testing や Fuzzy はテストではない)。
func hasTestPrefix(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	if rest == "" {
		return true
	}
	r := []rune(rest)[0]
	return !unicode.IsLower(r)
}

// oneParam は、引数が *pkg.typ の 1 つだけかを返します(pkg は testing の別名でもよい)。
func oneParam(params []*ast.Field, typ string) bool {
	if len(params) != 1 || len(params[0].Names) > 1 {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == typ
}

// HashDir は、ディレクトリ dir の中のファイルの名前と中身のハッシュを返します。なければ空文字列です。
//
// テストはリンク(シンボリックリンクと Windows のジャンクション)をたどって読むので、リンクもたどります
// (dir の外を指すものも)。たどったリンクの行き先のパスは入れません(ジャンクションの行き先は絶対パスで、
// 機械ごとに変わる)。祖先に戻るリンクは、たどらずに何段上の祖先かを入れます。たどれないリンクと、
// 通常のファイルでもディレクトリでもないもの(名前付きパイプなど)は、名前と os.Readlink の値だけを入れます。
func HashDir(dir string) (string, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return "", nil
	}
	var parts []string
	if err := hashTree(dir, "", []os.FileInfo{fi}, &parts); err != nil {
		return "", err
	}
	return identity.Hash(parts...), nil
}

// hashTree は、ディレクトリ path(HashDir の dir からの相対は rel)の中を名前の順にたどり、名前と中身を
// parts に足します。chain は、dir から path までの祖先のディレクトリ(path を含む)です。
//
// ループはリンクに入るときだけ調べます。リンクのない木はループしないためです。祖先には普通のディレクトリも
// 入れます。リンクの行き先だけにすると、普通のディレクトリの祖先に戻るリンクは 1 周してから切れ、それが
// 入れ子の段ごとに重なって、たどる量が深さの指数で増えます(実測)。
func hashTree(path, rel string, chain []os.FileInfo, parts *[]string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p, r := filepath.Join(path, e.Name()), e.Name()
		if rel != "" {
			r = rel + "/" + e.Name()
		}
		// ジャンクションは ModeIrregular になる。
		if e.Type()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
			switch {
			case e.IsDir():
				var fi os.FileInfo
				if fi, err = e.Info(); err == nil {
					err = hashTree(p, r, append(chain, fi), parts)
				}
			case e.Type().IsRegular():
				err = hashFile(p, r, parts)
			default:
				*parts = append(*parts, r, "irregular "+e.Type().String())
			}
			if err != nil {
				return err
			}
			continue
		}
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			target, _ := os.Readlink(p)
			*parts = append(*parts, r, "-> "+target)
		case fi.IsDir():
			if up := ancestor(chain, fi); up > 0 {
				*parts = append(*parts, r, fmt.Sprintf("loop %d", up))
			} else if err := hashTree(p, r, append(chain, fi), parts); err != nil {
				return err
			}
		case fi.Mode().IsRegular():
			if err := hashFile(p, r, parts); err != nil {
				return err
			}
		default:
			target, _ := os.Readlink(p)
			*parts = append(*parts, r, "-> "+target+" "+fi.Mode().String())
		}
	}
	return nil
}

func hashFile(path, rel string, parts *[]string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	*parts = append(*parts, rel, identity.Hash(string(b)))
	return nil
}

// ancestor は、fi が chain の何番目に同じディレクトリとしてあるかを、最後を 1 として返します。なければ 0 です。
func ancestor(chain []os.FileInfo, fi os.FileInfo) int {
	for i := len(chain) - 1; i >= 0; i-- {
		if os.SameFile(chain[i], fi) {
			return len(chain) - i
		}
	}
	return 0
}

// WithinLimit は、前回の結果 e を、今回の上限 timeout(--timeout。0 なら既定の上限)で使い回せるかを返します。
// Timeout でなければ、上限によらず true です。
//
// Timeout は「時間切れになった起動が、その上限では終わらなかった」という結果なので、今回のその起動の上限のほうが
// 長ければ使い回しません。既定の上限は測定と変異なしの実行のあとでしか決まらない
// ので、今回が既定なら、前回の時間切れになった起動の既定の上限(DefaultLimit)を今回の値とみなします。そのため、
// 既定どうしでは、実行のたびの揺れを比べずに使い回します。時間切れになった起動より前の起動は、前回その上限の
// 中で通ったので、今回の上限が短くて時間切れになっても、判定は Timeout のままです。
func (e Entry) WithinLimit(timeout time.Duration) bool {
	if e.Status != "Timeout" {
		return true
	}
	if timeout == 0 {
		timeout = e.DefaultLimit
	}
	return e.Limit > 0 && timeout <= e.Limit
}

// Reusable は、カバレッジを測り直したあとで、前回の結果 e をそのまま使えるかを返します。
//
//   - ScopeHash が変わっていたら使えません。
//   - CompileError と NoCoverage は、実行せずに求め直せるので使いません。
//   - Killed で失敗したテストがわかっているなら、そのテストが今もこの位置を通り、
//     内容が変わっていなければ使えます。
//   - それ以外(Survived、Timeout、失敗したテストがわからない Killed)は、通るテストの集合が
//     同じで、どのテストの内容も変わっていなければ使えます。Timeout は、さらに WithinLimit が要ります。
//
// tests と allTests は今回の判定で使うテスト、testHashes は今回のテストのハッシュ、
// timeout は今回の --timeout の値(0 なら起動ごとの既定の上限。WithinLimit)です。
func (e Entry) Reusable(scopeHash string, tests []string, allTests bool, testHashes map[string]string, timeout time.Duration) bool {
	if e.ScopeHash != scopeHash || !e.WithinLimit(timeout) {
		return false
	}
	switch e.Status {
	case "Killed":
		if e.KilledBy != "" {
			h, ok := testHashes[e.KilledBy]
			return ok && h == e.TestHashes[e.KilledBy] && slices.Contains(tests, e.KilledBy)
		}
	case "Survived", "Timeout":
	default:
		return false
	}
	if allTests != e.AllTests || !sameSet(tests, e.Tests) {
		return false
	}
	for _, t := range tests {
		h, ok := testHashes[t]
		if !ok || h != e.TestHashes[t] {
			return false
		}
	}
	return true
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}
