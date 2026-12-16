package runner

import (
	"flag"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

// rorOnly is the list of mutators for tests written before the other mutators were added. They
// hard-code the number of mutants, so they are limited to replacing comparison operators.
var rorOnly = []string{mutators.RORName}

// runSlots limits how many tests that call Run may run at the same time. testParallel is the number
// of test binaries that one Run launches at the same time, in tests that go through the real go.
//
// When gomutator is run on itself, as many test binaries of this package as --parallel run at the
// same time. Without a limit, each of them starts hundreds of processes. On 2026-11-27, with 20 of
// them at once, the page file ran out and most of the tests failed.
//
// The number of slots can be changed with the environment variable GOMUTATOR_TEST_SLOTS (an integer
// of at least 1). The default is 4. Set it to 1 when running gomutator on itself. The floor of the
// default limit comes from the time of a baseline run measured with only one binary running, so the
// faster the tests become by running in parallel, the lower the floor gets, and the limit is
// exceeded when several binaries run at the same time. gomutator passes the environment variables
// of its parent to the test binaries, so the setting applies both to the baseline run and to the
// runs with a mutant active.
var runSlots = make(chan struct{}, slotCount())

func slotCount() int {
	if n, err := strconv.Atoi(os.Getenv("GOMUTATOR_TEST_SLOTS")); err == nil && n > 0 {
		return n
	}
	return 4
}

const testParallel = 4

// failed is set when any test started with parallelRun has failed.
var failed atomic.Bool

// parallelRun makes t a parallel test (t.Parallel) and waits until a slot for tests that call Run
// is free.
//
// -test.failfast does not stop tests that are paused in t.Parallel. gomutator runs mutants with
// -test.failfast, so tests that get a slot after another test has failed are skipped (otherwise
// even a Killed mutant would wait for all tests).
func parallelRun(t *testing.T) {
	t.Helper()
	t.Parallel()
	runSlots <- struct{}{}
	t.Cleanup(func() {
		if t.Failed() {
			failed.Store(true)
		}
		<-runSlots
	})
	if f := flag.Lookup("test.failfast"); failed.Load() && f != nil && f.Value.String() == "true" {
		t.Skip("-test.failfast: skipped because another test failed")
	}
}
