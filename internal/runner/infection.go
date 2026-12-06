package runner

// 感染で選ぶ方式です。テスト元の切り替え用のバイナリで、通るテストを 1 つずつ
// 記録のモード(instrument.EnvRecord)で 2 回実行し、ミュータントごとに、値が元と変わった(感染した)テストだけを、
// 1 本ずつ単独で実行します(「判定もテストを単独で実行する」)。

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

// recordTest は、切り替え用のバイナリ bin で、テスト test だけを記録のモードで 1 回実行し、感染したミュータントを
// 返します(toolchain.record の本物)。テストが落ちたとき、上限 timeout を過ぎたとき、記録を読めないときは nil です。
func recordTest(ctx context.Context, bin, dir, test, file string, timeout time.Duration) (infections, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	defer os.Remove(file)
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, bin, "-test.run="+coverage.RunPattern([]string{test}))
	cmd.Dir = dir
	cmd.Env = append(environ(-1), instrument.EnvRecord+"="+file)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	err := proctree.Run(cmd)
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case tctx.Err() != nil, errors.As(err, &exitErr):
		return nil, nil // 時間切れか、落ちた
	case err != nil:
		return nil, fmt.Errorf("テストバイナリを実行できませんでした: %w", err)
	}
	return readRecord(file), nil
}

// readRecord は、記録のファイル(感染したミュータントの ID が 1 行に 1 つ)を読みます。ファイルがなければ、どの
// ミュータントにも感染していません。読めないときと、行が壊れているとき(書きかけで止まった最後の行は、改行で
// 終わらない。短い数として読むと、本当の ID を落とす)は nil です。
func readRecord(file string) infections {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return idSet{}
	}
	if err != nil || len(data) > 0 && data[len(data)-1] != '\n' {
		return nil
	}
	var set idSet
	if len(data) == 0 {
		return set
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		id, err := strconv.Atoi(line)
		if err != nil || id < 0 {
			return nil
		}
		set.add(id)
	}
	return set
}

// testRecord は、テスト元のテスト 1 つの記録です(記録のモードで 2 回実行した結果)。runs のどちらかが nil なら、
// その回は落ちたか、時間切れか、記録を読めませんでした。
type testRecord struct {
	runs [2]infections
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
// 記録していないものを 1 つずつ記録のモードで 2 回実行します(テストごとに 1 回の Run で 1 回。1 回目を全部
// 終えてから 2 回目を始める)。s に単独で落ちるテストがあるなら絞らないので、記録しません。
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
	errs := make([]error, 2*len(tests))
	sem := make(chan struct{}, e.cfg.Parallel)
	// 1 回目を全部終えてから 2 回目を始める。同じテストの 2 回を同時に走らせると、時刻で分かれるテストが 2 回とも
	// 同じ向きにそろいやすく、守りが効かない。
	for pass := 0; pass < 2; pass++ {
		var wg sync.WaitGroup
		for i, t := range tests {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				file := filepath.Join(work, fmt.Sprintf("%d.%d.txt", len(s.rec)+i, pass))
				recs[i].runs[pass], errs[2*i+pass] = e.tc.record(ctx, s.bin, s.dir, t, file, recordTimeout(s.cov.Durations[t]))
			}()
		}
		wg.Wait()
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%s: 感染の記録: %w", s.path, err)
	}
	e.rep.RecordRuns += 2 * len(tests)
	if s.rec == nil {
		s.rec = map[string]*testRecord{}
	}
	for i, t := range tests {
		s.rec[t] = &recs[i]
	}
	return nil
}

// recordedAlone は、テスト元 s のテスト t の 2 回の記録が、どちらも通ったかを返します(記録は、切り替え用の
// バイナリで変異なしに t だけを実行するので、単独で通ることの裏付けになる)。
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
			_, err := e.tc.baseline(tctx, s.bin, s.dir, []string{"-test.run=" + coverage.RunPattern([]string{t})})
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
		s.alone = map[string]bool{}
	}
	for j, t := range tests {
		s.alone[t] = ok[j]
	}
	return nil
}

// plan は、テスト元 s でのミュータント r の単位で、実行するテストを決めます(u.pick、u.picked、u.together)。
//
//   - 単独で落ちるテストのあるテスト元か、単独で通ることを裏付けられないテスト(記録も単独の確かめも落ちた)を
//     使う単位は、together(テスト元の全テストを 1 つのプロセスで一緒に実行する。テストを単独で実行する前と同じ実行)にします。
//   - それ以外は、通るテストのうち、2 回の記録がどちらも r に感染しなかったものを外し(noInf なら外さない)、残りを
//     カバレッジの測定で測った時間の短い順に(同じなら名前の順に)pick に並べます。外したものがあれば picked です。
//   - 守り: 単位のどれかのテストで 2 回の記録が r について食い違ったら、その単位では何も外しません。食い違いは、
//     その位置の値が map の順や時刻で変わる印で、2 回とも感染しなかったテストも、判定の起動では感染して落ちることが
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
		if recorded && s.rec[t].runs[0].infects(r.Mutant) != s.rec[t].runs[1].infects(r.Mutant) {
			mixed = true
		}
	}
	var pick, kept []string
	for _, t := range cands {
		if !noInf && !mixed && s.recordedAlone(t) && !s.rec[t].runs[0].infects(r.Mutant) && !s.rec[t].runs[1].infects(r.Mutant) {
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
// テストは、感染したテストのあとに 1 本ずつ実行する)。map の順や時刻で決まる場所では、2 回の記録がどちらも感染を
// 見落とし、判定の起動では感染して落ちることがあるので、起動 1 回の費用が小さいテストは、
// 外さずに確かめます。0.5 秒にした根拠は、gomutator 自身のテストの時間です
// (テストの中の時間が 50 ミリ秒未満か 1 秒以上かに分かれ、測った時間には起動の
// 費用も入る)。測っていない時間(0。偽の世界と verify の模型)は速いとみなしません。
const fastTestLimit = 500 * time.Millisecond
