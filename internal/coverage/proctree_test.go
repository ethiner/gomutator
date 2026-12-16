package coverage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/proctree/proctreetest"
)

func TestMain(m *testing.M) {
	// When launched with proctreetest.Env, start a grandchild and exit right away (in place of
	// -test.list).
	if proctreetest.Act() {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestStopsGrandchild checks that ListTests and measureOne return quickly and leave no grandchild
// behind, even if a grandchild started by the test binary holds the output pipe and never exits.
func TestStopsGrandchild(t *testing.T) {
	calls := map[string]func(env []string) error{
		"ListTests": func(env []string) error {
			_, err := ListTests(context.Background(), os.Args[0], t.TempDir(), env)
			return err
		},
		// The child exits without writing a profile, so this returns an error that the profile
		// cannot be read. Only the time to return and the grandchild are checked.
		"measureOne": func(env []string) error {
			measureOne(context.Background(), os.Args[0], t.TempDir(), t.TempDir(), "TestNothing", env)
			return nil
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			g := proctreetest.Watch(t, pidFile)
			start := time.Now()
			if err := call(append(os.Environ(), proctreetest.Env(pidFile)...)); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d > time.Minute {
				t.Errorf("took %v; waited for the output without killing the grandchild after the test binary exited", d)
			}
			if !g.Gone(t, 5*time.Second) {
				t.Errorf("the grandchild (PID %d) is still running", g.PID())
			}
		})
	}
}
