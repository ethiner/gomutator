package runner

// 感染で選ぶ方式です。テスト元の切り替え用のバイナリで、通るテストを 1 つずつ
// 記録のモード(instrument.EnvRecord)で 4 回(map の range を自然の順で 2 回と、キーの昇順と降順で 1 回ずつ)実行し、
// ミュータントごとに、値が元と変わった(感染した)テストだけを、1 本ずつ単独で実行します(「判定もテストを単独で
// 実行する」)。

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/coverage"
	"github.com/ethiner/gomutator/internal/instrument"
	"github.com/ethiner/gomutator/internal/proctree"
)

// idSet は、感染したミュータントの ID の集合です(本物の記録 1 回分)。
type idSet []uint64

func (s *idSet) add(id int) {
	for len(*s) <= id/64 {
		*s = append(*s, 0)
	}
	(*s)[id/64] |= 1 << (id % 64)
}

func (s idSet) infects(m instrument.Mutant) bool {
	return m.ID/64 < len(s) && s[m.ID/64]&(1<<(m.ID%64)) != 0
}

// recordTest は、切り替え用のバイナリ bin で、テスト test だけを記録のモードで 1 回実行し、感染したミュータントと、
// かかった時間(起動から終わるまでの壁時計)を返します(toolchain.record の本物)。order が空でなければ、map の range を
// その順(asc か desc)で回します(instrument.EnvMapOrder)。テストが落ちたとき、上限 timeout を過ぎたとき、記録を
// 読めないときは nil です。
func recordTest(ctx context.Context, bin, dir, test, file, order string, timeout time.Duration) (infections, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	defer os.Remove(file)
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, "-test.run="+coverage.RunPattern([]string{test}))
	cmd.Dir = dir
	cmd.Env = append(environ(-1), instrument.EnvRecord+"="+file)
	if order != "" {
		cmd.Env = append(cmd.Env, instrument.EnvMapOrder+"="+order)
	}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	start := time.Now()
	err := proctree.Run(cmd)
	took := time.Since(start)
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, 0, ctx.Err()
	case tctx.Err() != nil, errors.As(err, &exitErr):
		return nil, took, nil // 時間切れか、落ちた
	case err != nil:
		return nil, 0, fmt.Errorf("テストバイナリを実行できませんでした: %w", err)
	}
	return readRecord(file), took, nil
}

// recordSet は、本物の記録 1 回分です。ids は感染したミュータントの ID、maps は包んだ map の range に来たか
// (記録のファイルの map の行)です。
type recordSet struct {
	ids  idSet
	maps bool
}

func (r recordSet) infects(m instrument.Mutant) bool { return r.ids.infects(m) }

func (r recordSet) reachedMap() bool { return r.maps }

// readRecord は、記録のファイル(感染したミュータントの ID が 1 行に 1 つと、包んだ map の range に来たら map の行)を
// 読みます。ファイルがなければ、どのミュータントにも感染せず、包んだ range にも来ていません。読めないときと、行が
// 壊れているとき(書きかけで止まった最後の行は、改行で終わらない。短い数として読むと、本当の ID を落とす)は nil です。
func readRecord(file string) infections {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return recordSet{}
	}
	if err != nil || len(data) > 0 && data[len(data)-1] != '\n' {
		return nil
	}
	var set recordSet
	if len(data) == 0 {
		return set
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "map" {
			set.maps = true
			continue
		}
		id, err := strconv.Atoi(line)
		if err != nil || id < 0 {
			return nil
		}
		set.ids.add(id)
	}
	return set
}

// recordPasses は、テスト 1 つを記録する回数です。passOrders は回ごとの map の range の順です(空は自然の順)。
//
// 自然の順の 2 回は、時刻やゴルーチンで分かれる場所の守りです(2 回で食い違ったら絞らない)。小さな map の range は
// 入れた順の輪をどこから始めるかだけが乱数で決まるので、自然の順の 2 回はほとんど同じ順しか見ません。昇順と降順の
// 2 回で、2 要素の順で決まる感染は
// 必ず見えます。判定の起動は自然の順のままです。
const recordPasses = 4

var passOrders = [recordPasses]string{"", "", "asc", "desc"}

// testRecord は、テスト元のテスト 1 つの記録です(記録のモードで recordPasses 回実行した結果)。runs のどれかが
// nil なら、その回は落ちたか、時間切れか、記録を読めませんでした。orderSkipped なら、map の順を変えた回を省きました
// (自然の順の 2 回がどちらも通り、どちらも包んだ map の range に来なかった。runs[2:] は nil)。took は回ごとの
// かかった時間です(runs が nil でない回だけ使う)。
type testRecord struct {
	runs         [recordPasses]infections
	took         [recordPasses]time.Duration
	orderSkipped bool
}

// passes は、判定に使う回の記録です(順を変えた回を省いたなら、自然の順の 2 回だけ)。
func (rec *testRecord) passes() []infections {
	if rec.orderSkipped {
		return rec.runs[:2]
	}
	return rec.runs[:]
}

// skipOrder は、map の順を変えた回を省いてよいかを返します。自然の順の 2 回 a、b がどちらも通り、どちらも包んだ
// map の range に来なかったときだけです。包んだ range に来ないなら、順を変えても値の列は自然の順と同じです。
// 自然の順の回が落ちたら(来たかがわからない)、2 回のどちらかだけ来たら(来なかった回がたまたまかもしれない)省きません。
func skipOrder(a, b infections) bool {
	return a != nil && b != nil && !a.reachedMap() && !b.reachedMap()
}

// clean は、使う回の記録がそろっていて(落ちていない)、どの回もミュータント m に感染しなかったかを返します
// (テストを外してよい)。
func (rec *testRecord) clean(m instrument.Mutant) bool {
	for _, r := range rec.passes() {
		if r == nil || r.infects(m) {
			return false
		}
	}
	return true
}

// mixed は、そろった回の記録のあいだで、m に感染したかが食い違うかを返します(plan の守り)。
func (rec *testRecord) mixed(m instrument.Mutant) bool {
	seen, inf := false, false
	for _, r := range rec.passes() {
		if r == nil {
			continue
		}
		if i := r.infects(m); !seen {
			seen, inf = true, i
		} else if i != inf {
			return true
		}
	}
	return false
}

// recordTimeout は、テスト 1 つの記録の上限です。カバレッジの測定で測った時間 took から決めます。超えたら、
// そのテストはどのミュータントにも感染したとみなす(絞らない)だけなので、長めにとります。
func recordTimeout(took time.Duration) time.Duration {
	return 20*took + 60*time.Second
}

// candidates は、テスト元 u.src での単位 u の、絞る前のテストです(全テストの単位なら全テスト)。
func (u *runUnit) candidates() []string {
	if u.all {
		return u.src.cov.Tests
	}
	return u.tests
}

// record は、テスト元 s で束 batch(results の添字)のミュータントを絞るために、単位の和集合のテストのうち、まだ
// 記録していないものを 1 つずつ記録のモードで recordPasses 回実行します(テストごとに 1 回の Run で 1 回。自然の順の
// 1 回目を全部終えてから、残りの回を始める。自然の順の 2 回がどちらも通り、包んだ map の range に来なかったテストは、
// 順を変えた 2 回を省く。skipOrder)。s に単独で落ちるテストがあるなら絞らないので、記録しません。
func (e *runEnv) record(ctx context.Context, s *testSource, results []MutantResult, batch []int) error {
	if len(s.cov.Failed) > 0 {
		return nil
	}
	var tests []string
	seen := map[string]bool{}
	for _, i := range batch {
		for _, t := range results[i].unit(s).candidates() {
			if _, done := s.rec[t]; !done && !seen[t] {
				seen[t] = true
				tests = append(tests, t)
			}
		}
	}
	if len(tests) == 0 {
		return nil
	}
	work := filepath.Join(e.tmp, "rec", strconv.Itoa(s.index))
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	recs := make([]testRecord, len(tests))
	errs := make([]error, recordPasses*len(tests))
	sem := make(chan struct{}, e.cfg.Parallel)
	runs := 0
	// wave は、テストの添字と回の組を、並べて記録します。
	type job struct{ i, pass int }
	wave := func(jobs []job) {
		var wg sync.WaitGroup
		for _, j := range jobs {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				t := tests[j.i]
				file := filepath.Join(work, fmt.Sprintf("%d.%d.txt", len(s.rec)+j.i, j.pass))
				recs[j.i].runs[j.pass], recs[j.i].took[j.pass], errs[recordPasses*j.i+j.pass] = e.tc.record(ctx, s.bin, s.dir, t, file, passOrders[j.pass], recordTimeout(s.cov.Durations[t]))
			}()
		}
		wg.Wait()
		runs += len(jobs)
	}
	// 自然の順の 1 回目を全部終えてから、残りの回を始める。同じテストの自然の順の 2 回を同時に走らせると、時刻で
	// 分かれるテストが 2 回とも同じ向きにそろいやすく、守りが効かない。順を変えた 2 回は、
	// 自然の順の回が落ちたか、包んだ map の range に来たテストだけです。1 回目でそうなったテストは 2 回目と一緒に、
	// そうでないテストは 2 回目を見てから記録し、2 回とも通って来なかったテストでは省きます(skipOrder)。
	var first, second, third []job
	for i := range tests {
		first = append(first, job{i, 0})
	}
	wave(first)
	early := make([]bool, len(tests))
	for i := range tests {
		second = append(second, job{i, 1})
		if r := recs[i].runs[0]; r == nil || r.reachedMap() {
			early[i] = true
			second = append(second, job{i, 2}, job{i, 3})
		}
	}
	wave(second)
	for i := range tests {
		switch {
		case early[i]:
		case skipOrder(recs[i].runs[0], recs[i].runs[1]):
			recs[i].orderSkipped = true
			e.rep.RecordSkips += recordPasses - 2
		default:
			third = append(third, job{i, 2}, job{i, 3})
		}
	}
	wave(third)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%s: 感染の記録: %w", s.path, err)
	}
	e.rep.RecordRuns += runs
	if s.rec == nil {
		s.rec = map[string]*testRecord{}
	}
	for i, t := range tests {
		s.rec[t] = &recs[i]
	}
	return nil
}

// recordedAlone は、テスト元 s のテスト t の自然の順の 2 回の記録が、どちらも通ったかを返します(記録は、切り替え用の
// バイナリで変異なしに t だけを実行するので、単独で通ることの裏付けになる。順を変えた回は、判定の起動と同じ実行では
// ないので使わない)。
func (s *testSource) recordedAlone(t string) bool {
	rec := s.rec[t]
	return rec != nil && rec.runs[0] != nil && rec.runs[1] != nil
}

// checkAlone は、テスト元 s で、束 batch(results の添字)の単位のテストのうち、単独で通ることがまだ裏付けられて
// いないもの(記録が落ちたか、時間切れか、読めなかったテストと、記録しない --no-infection ではすべて)を、切り替え用の
// バイナリで変異なしに 1 本ずつ単独で実行して確かめ、s.alone に覚えます
// (テストごとに 1 回の Run で 1 回)。単独で落ちるテストのあるテスト元では、一緒に実行するので何もしません。
// 上限は記録と同じで(recordTimeout)、超えたら落ちたとみなします。取り消しと起動の失敗はエラーです。
func (e *runEnv) checkAlone(ctx context.Context, s *testSource, results []MutantResult, batch []int) error {
	if len(s.cov.Failed) > 0 {
		return nil
	}
	var tests []string
	seen := map[string]bool{}
	for _, i := range batch {
		for _, t := range results[i].unit(s).candidates() {
			if _, done := s.alone[t]; done || seen[t] || s.recordedAlone(t) {
				continue
			}
			seen[t] = true
			tests = append(tests, t)
		}
	}
	if len(tests) == 0 {
		return nil
	}
	ok := make([]bool, len(tests))
	took := make([]time.Duration, len(tests))
	errs := make([]error, len(tests))
	sem := make(chan struct{}, e.cfg.Parallel)
	var wg sync.WaitGroup
	for j, t := range tests {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			tctx, cancel := context.WithTimeout(ctx, cmp.Or(e.cfg.aloneTimeout, recordTimeout(s.cov.Durations[t])))
			defer cancel()
			var err error
			took[j], err = e.tc.baseline(tctx, s.bin, s.dir, []string{"-test.run=" + coverage.RunPattern([]string{t})})
			var exitErr *exec.ExitError
			switch {
			case ctx.Err() != nil:
				errs[j] = ctx.Err()
			case err == nil:
				ok[j] = true
			case tctx.Err() != nil, errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr):
				// 時間切れか、落ちた。
			default:
				errs[j] = fmt.Errorf("%s: テスト %s の単独の確かめ: %w", s.path, t, err)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	e.rep.AloneChecks += len(tests)
	if s.alone == nil {
		s.alone, s.aloneTook = map[string]bool{}, map[string]time.Duration{}
	}
	for j, t := range tests {
		s.alone[t] = ok[j]
		if ok[j] {
			s.aloneTook[t] = took[j]
		}
	}
	return nil
}

// switchTook は、テスト元 s のテスト t を、切り替え用のバイナリ(判定の起動と同じバイナリ)で変異なしに単独で実行して
// 通った回の時間のうち、いちばん短いものです(記録の通った回と単独の確かめ。どちらもなければ 0)。カバレッジの測定は
// 計装のない(-cover の)バイナリなので、計装の重いテストでは、判定のバイナリのほうが何倍も遅くなります。テスト 1 本の
// 起動の上限は、この時間を下限にします(testLimit)。記録のモードは判定の起動より重い(場所ごとに
// ミュータントの値も計算する)ので、記録の時間は判定の起動の時間より長めに出ます(上限を延ばす向き)。
//
// 単独で実行するテストは、記録の自然の順の 2 回が通ったか(recordedAlone)、単独の確かめで通ったもの(plan)なので、
// 判定の起動の前に、どちらかの時間が必ずあります。記録と単独の確かめは、包みを外してビルドし直すと捨てて取り直すので
// (unwrapMapRanges)、時間もいまのバイナリのものです。
func (s *testSource) switchTook(t string) time.Duration {
	var best time.Duration
	use := func(d time.Duration) {
		if d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	if rec := s.rec[t]; rec != nil {
		for i, r := range rec.runs {
			if r != nil {
				use(rec.took[i])
			}
		}
	}
	if s.alone[t] {
		use(s.aloneTook[t])
	}
	return best
}

// plan は、テスト元 s でのミュータント r の単位で、実行するテストを決めます(u.pick、u.picked、u.together)。
//
//   - 単独で落ちるテストのあるテスト元か、単独で通ることを裏付けられないテスト(記録も単独の確かめも落ちた)を
//     使う単位は、together(テスト元の全テストを 1 つのプロセスで一緒に実行する。テストを単独で実行する前と同じ実行)にします。
//   - それ以外は、通るテストのうち、記録の 4 回がそろっていて、どの回も r に感染しなかったものを外し(noInf なら
//     外さない。速いテストは外さずに後ろに回す)、残りをカバレッジの測定で測った時間の短い順に(同じなら名前の順に)
//     pick に並べます。外したものがあれば picked です。
//   - 守り: 単位のどれかのテストで、そろった回の記録が r について食い違ったら、その単位では何も外しません。食い違いは、
//     その位置の値が map の順や時刻で変わる印で、どの回も感染しなかったテストも、判定の起動では感染して落ちることが
//     あるためです(2026-12-06 の計測で、そのテストだけを残す形では、map の順で決まる sort の変異を、テストを
//     外した回に取りこぼすことがあった)。
//
// 外すかどうかは、単位のテストの記録と確かめだけで決めます(同じミュータントの判定が、一緒に判定するミュータントで
// 変わらないように)。
func plan(s *testSource, r *MutantResult, noInf bool, keepFast time.Duration) {
	u := r.unit(s)
	u.pick, u.picked, u.together = nil, false, false
	if len(s.cov.Failed) > 0 {
		u.together = true
		return
	}
	cands := u.candidates()
	mixed := false
	for _, t := range cands {
		recorded := s.recordedAlone(t)
		if !recorded && !s.alone[t] {
			u.together = true
			return
		}
		if rec := s.rec[t]; rec != nil && rec.mixed(r.Mutant) {
			mixed = true
		}
	}
	var pick, kept []string
	for _, t := range cands {
		if !noInf && !mixed && s.recordedAlone(t) && s.rec[t].clean(r.Mutant) {
			// 記録でどの回も感染しなかった。速いテストは外さずに、感染したテストのあとで実行する(fastTestLimit)。
			if d := s.cov.Durations[t]; d > 0 && d < keepFast {
				kept = append(kept, t)
			}
			continue
		}
		pick = append(pick, t)
	}
	byTime := func(a, b string) int {
		return cmp.Or(cmp.Compare(s.cov.Durations[a], s.cov.Durations[b]), strings.Compare(a, b))
	}
	slices.SortStableFunc(pick, byTime)
	slices.SortStableFunc(kept, byTime)
	// 記録で感染したテストがない(noInf でも、守りで外さなかったのでもない)なら uninfected。
	u.uninfected = !noInf && len(pick) == 0
	pick = append(pick, kept...)
	u.pick, u.picked = pick, len(pick) < len(cands)
}

// fastTestLimit は、記録で感染しなくても外さないテストの、カバレッジの測定で測った時間の上限です(これより短い
// テストは、感染したテストのあとに 1 本ずつ実行する)。map の順や時刻で決まる場所では、記録がどの回も感染を
// 見落とし、判定の起動では感染して落ちることがあるので、起動 1 回の費用が小さいテストは、
// 外さずに確かめます。0.5 秒にした根拠は、gomutator 自身のテストの時間です
// (テストの中の時間が 50 ミリ秒未満か 1 秒以上かに分かれ、測った時間には起動の
// 費用も入る)。測っていない時間(0。偽の世界と verify の模型)は速いとみなしません。
const fastTestLimit = 500 * time.Millisecond
