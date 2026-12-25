package runner

import (
	"slices"
	"strings"
	"testing"
)

// equivalentModule has a comparison with an equivalent replacement (== → <=) in Empty and in Unused.
var equivalentModule = map[string]string{
	"go.mod": "module example.com/eq\n\ngo 1.22\n",
	"eq.go": `package eq

func Empty(s []int) bool { return len(s) == 0 }

func Unused(s []int) bool { return len(s) == 0 }
`,
	"eq_test.go": `package eq

import "testing"

func TestA(t *testing.T) {}

func TestB(t *testing.T) {}
`,
}

// TestRunEquivalent checks that an equivalent mutant is Survived without any launch if a test covers
// it, and that the other mutants are run as usual. The tests of this world would detect every mutant
// of Empty, and no test covers Unused. A test that fails alone, which makes the other mutants that
// survive run with all tests together, makes no difference.
func TestRunEquivalent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tests []*fakeTest
		noInf bool
	}{
		{"default", []*fakeTest{{name: "TestA", covers: []string{"Empty"}}}, false},
		{"--no-infection", []*fakeTest{{name: "TestA", covers: []string{"Empty"}}}, true},
		{"fails alone", []*fakeTest{{name: "TestA", covers: []string{"Empty"}, alone: true}, {name: "TestB"}}, false},
		{"fails alone only with mutants embedded", []*fakeTest{{name: "TestA", covers: []string{"Empty"}, soloBroken: true}, {name: "TestB"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelRun(t)
			c := newFakeEnv(t, equivalentModule, map[string][]*fakeTest{"example.com/eq": tc.tests})
			cfg := c.config()
			cfg.NoInfection = tc.noInf
			for _, reused := range []bool{false, true} {
				_, got := c.runConfig(cfg)
				for name, r := range byName(got) {
					want := Killed
					switch {
					case strings.HasPrefix(name, "Unused "):
						want = NoCoverage
					case name == "Empty ==→<=":
						want = Survived
					}
					if r.Status != want || r.Undetectable() != (want == Survived) || r.Reused != reused {
						t.Errorf("%s: %s, Undetectable %v, Reused %v; want %s, %v, %v", name, r.Status, r.Undetectable(), r.Reused, want, want == Survived, reused)
					}
				}
				r := byName(got)["Empty ==→<="]
				if !slices.Equal(r.Tests, []string{"TestA"}) || r.Narrowed || r.Uninfected {
					t.Errorf("Empty ==→<=: Tests %v, Narrowed %v, Uninfected %v; want [TestA], false, false", r.Tests, r.Narrowed, r.Uninfected)
				}
				if l := c.f.allLaunches("Empty ==→<="); len(l) != 0 {
					t.Errorf("Empty ==→<=: launches %v, want none", l)
				}
			}
		})
	}
}
