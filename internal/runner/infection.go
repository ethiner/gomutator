package runner

// 感染で選ぶ方式です。テスト元の切り替え用のバイナリで、通るテストを 1 つずつ
// 記録のモード(instrument.EnvRecord)で 2 回実行し、ミュータントごとに、値が元と変わった(感染した)テストだけを
// 実行します。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
// 記録していないものを 1 つずつ記録のモードで 2 回実行します(テストごとに 1 回の Run で 1 回。2 回分を一緒に
// 並べる)。s に単独で落ちるテストがあるなら絞らないので、記録しません。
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

// checkPicks は、テスト元 s で、束 batch(results の添字)のうち、絞った組(u.picked)で検出した(Killed か Timeout)
// ミュータントについて、その組を変異なしで実行して確かめ、組が変異なしでも落ちたものの添字を返します(呼び出し側が
// 絞らずに実行し直す)。
//
// 絞った組は、変異なしで一緒に実行したことのない組です。汚すテスト、戻すテスト、汚れていると落ちるテストがあり、
// 戻すテストだけが感染しないと、絞った組だけが変異と関係なく落ちて、通るテスト全部なら Survived のものが Killed に
// なります(高く出る向き)。組の結果は s.pickChecks に覚え、同じ組は 1 回だけ実行します。
// 上限は、その組を使うミュータントの上限の最大で、超えたら落ちたとみなします。取り消しと起動の失敗はエラーです。
func (e *runEnv) checkPicks(ctx context.Context, s *testSource, results []MutantResult, batch []int) ([]int, error) {
	limits := map[string]time.Duration{}
	var order []string
	for _, i := range batch {
		r := &results[i]
		u := r.unit(s)
		if !u.picked || r.Status != Killed && r.Status != Timeout {
			continue
		}
		p := coverage.RunPattern(u.pick)
		if _, done := s.pickChecks[p]; done {
			continue
		}
		if _, seen := limits[p]; !seen {
			order = append(order, p)
		}
		limits[p] = max(limits[p], r.limit)
	}
	e.rep.PickChecks += len(order)
	ok := make([]bool, len(order))
	errs := make([]error, len(order))
	sem := make(chan struct{}, e.cfg.Parallel)
	var wg sync.WaitGroup
	for j, p := range order {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			tctx, cancel := context.WithTimeout(ctx, limits[p])
			defer cancel()
			_, err := e.tc.baseline(tctx, s.bin, s.dir, []string{"-test.run=" + p})
			var exitErr *exec.ExitError
			switch {
			case ctx.Err() != nil:
				errs[j] = ctx.Err()
			case err == nil:
				ok[j] = true
			case tctx.Err() != nil, errors.Is(err, errBaselineFailed) && errors.As(err, &exitErr):
				// 時間切れか、落ちた。
			default:
				errs[j] = fmt.Errorf("%s: 絞った組の変異なしの確かめ: %w", s.path, err)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if s.pickChecks == nil {
		s.pickChecks = map[string]bool{}
	}
	for j, p := range order {
		s.pickChecks[p] = ok[j]
	}
	var redo []int
	for _, i := range batch {
		r := &results[i]
		u := r.unit(s)
		if u.picked && (r.Status == Killed || r.Status == Timeout) && !s.pickChecks[coverage.RunPattern(u.pick)] {
			redo = append(redo, i)
		}
	}
	return redo, nil
}

// narrow は、テスト元 s でのミュータント r の単位を、記録で感染したテストに絞ります(u.pick)。絞れないとき
// (単独で落ちるテストがある、単位のテストの記録が落ちたか時間切れか読めない、2 回の記録で感染が食い違った)と、
// どのテストも外れないときは、絞りません(u.picked が false。通るテストをすべて実行する)。
func narrow(s *testSource, r *MutantResult) {
	u := r.unit(s)
	u.pick, u.picked = nil, false
	if len(s.cov.Failed) > 0 {
		return
	}
	cands := u.candidates()
	var pick []string
	for _, t := range cands {
		rec := s.rec[t]
		if rec == nil || rec.runs[0] == nil || rec.runs[1] == nil {
			return
		}
		inf := rec.runs[0].infects(r.Mutant)
		if inf != rec.runs[1].infects(r.Mutant) {
			return // 守り: 2 回の記録で食い違った
		}
		if inf {
			pick = append(pick, t)
		}
	}
	// 絞った組の正規表現が長すぎるときは、全テストを実行することになるので、絞らなかったことにする(印を付けない)。
	if len(pick) < len(cands) && len(coverage.RunPattern(pick)) <= maxRunPattern {
		u.pick, u.picked = pick, true
	}
}
