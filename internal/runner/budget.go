package runner

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethiner/gomutator/internal/instrument"
)

// This file holds what stops a run whose time is up (Config.TimeBudget).
//
// A run that is out of time ends like any other one. It only does not start anything new: no package, no
// test source, and no mutant. Nothing is killed, because a launch that is stopped has no result, and a
// build that is stopped can leave the builder with mutation sites excluded that it would have put back.
// So a mutant is either evaluated with everything that its verdict depends on, or it is Pending
// (MutantResult.outOfTime), and what is saved is as good as after a run without a budget.

// budget is the time that a run may take. The zero value has no limit.
type budget struct {
	limit time.Duration
	start time.Time
	now   func() time.Time
}

// newBudget returns the budget for cfg of a run that starts now.
func newBudget(cfg Config) budget {
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	return budget{limit: max(0, cfg.TimeBudget), start: now(), now: now}
}

func (b budget) limited() bool { return b.limit > 0 }

// allows reports whether there is time left to start something new, if what has been started still needs
// about the time owed.
func (b budget) allows(owed time.Duration) bool {
	return !b.limited() || b.now().Sub(b.start)+owed < b.limit
}

// spent reports whether the time is up. Once it is, it stays so.
func (b budget) spent() bool { return !b.allows(0) }

// errOutOfTime says that the time was up before any mutant that it is about was started. It never ends a
// run.
var errOutOfTime = errors.New("the time budget is spent")

// outOfTime makes r Pending because the time was up before its evaluation was complete. It drops
// everything that was found out about it until then, which says nothing without a verdict.
func (r *MutantResult) outOfTime() {
	*r = MutantResult{Mutant: r.Mutant, Status: Pending, PendingReason: OutOfTime}
}

// cheapestFirst returns pkgs in the order in which a run with a budget evaluates them: those with the
// fewest mutants to evaluate first, and by path if there are as many. So that as many packages as possible
// are complete when the time is up, this goes by what is known without building anything.
func cheapestFirst(pkgs []*instrument.Package, mutants map[string][]instrument.Mutant) []*instrument.Package {
	return slices.SortedFunc(slices.Values(pkgs), func(a, b *instrument.Package) int {
		return cmp.Or(cmp.Compare(len(mutants[a.PkgPath]), len(mutants[b.PkgPath])), cmp.Compare(a.PkgPath, b.PkgPath))
	})
}

// sortByCost sorts batch (indexes into results), whose tests with the test source s have been decided
// (plan), by how long they take if none of them detects the mutant, the shortest time first, and by key if
// it is the same.
func sortByCost(s *testSource, results []MutantResult, batch []int, own bool) {
	costs := map[int]time.Duration{}
	for _, i := range batch {
		u := results[i].unit(s)
		for _, t := range u.pick {
			costs[i] += testTook(s, t, own)
		}
		if u.together {
			costs[i] += s.took
		}
	}
	slices.SortStableFunc(batch, func(i, j int) int {
		return cmp.Or(cmp.Compare(costs[i], costs[j]), cmp.Compare(results[i].Key, results[j].Key))
	})
}

// budgetWarning is the warning for when left mutants of all that were to be evaluated were not, because
// the time limit was up. ran means that this run got as far as running mutants, and saved that the next one
// can reuse their verdicts.
func budgetWarning(limit time.Duration, left, all int, ran, saved bool) string {
	next := ""
	switch {
	case !ran:
		next = ". This run did not get as far as running a mutant, so use a longer budget"
	case saved:
		next = ". The verdicts so far are saved, so run the same command again to go on"
	}
	return fmt.Sprintf("the time budget of %s (--time-budget) was reached, so %d of %d mutants were not evaluated. They are Pending and not part of the score%s",
		limit, left, all, next)
}
