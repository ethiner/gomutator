package instrument

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethiner/gomutator/internal/mutators"
)

// hitsSrc is a source with sites of every mutator, wrapped in every way there is. A call of any
// function evaluates each of its sites once, except as hitsOf says.
const hitsSrc = `package p

func call(v bool) bool {
	defer func() { recover() }()
	return v
}

func Ordered(a, b int) bool { return a < b }

func Equal(p *int) bool { return p == nil }

func Arith(a int, f float64) (int, float64) { return a * 3, f / 2 }

func Assign(a int, f float64) (int, float64) {
	a += 2
	f -= 3
	return a, f
}

func Branch(a bool) int {
	if a {
		return 1
	}
	return 2
}

func Delete(a int) int {
	a++
	return a
}

func And(a, b bool) bool { return a && b }

func Or(a, b bool) bool { return a || b }

func AndCall(a, b bool) bool { return a && call(b) }

func OrCall(a, b bool) bool { return a || call(b) }

func Not(a bool) bool { return !a }

func Nested(a, b bool) bool { return a && b && !a }

// All calls every function once. In 4 calls with consecutive numbers, every input occurs.
func All(i int) {
	a, b := i&1 != 0, i&2 != 0
	Ordered(i, 2)
	Equal(&i)
	Arith(i, 1)
	Assign(i, 1)
	Branch(a)
	Delete(i)
	And(a, b)
	Or(a, b)
	AndCall(a, b)
	OrCall(a, b)
	Not(a)
	Nested(a, b)
}
`

// hitsMain calls p.All as often as its argument says, from several goroutines at the same time. The
// line env shows what a child process would inherit.
const hitsMain = `package main

import (
	"fmt"
	"os"
	"strconv"
	"sync"

	"example.com/hits/p"
)

func main() {
	n, _ := strconv.Atoi(os.Args[1])
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := g; i < n; i += 8 {
				p.All(i)
			}
		}(g)
	}
	wg.Wait()
	fmt.Printf("env %q %q", os.Getenv("GOMUTATOR_HIT_LIMIT"), os.Getenv("GOMUTATOR_HIT_TIME"))
}
`

// hitsOf returns how often n calls of All evaluate the site of m.
func hitsOf(m Mutant, n int) int {
	switch fn := m.Scope[strings.LastIndex(m.Scope, " ")+1:]; {
	case fn == "Branch" && m.Mutator == mutators.ZeroName:
		return n / 2 // each return is for one of the values of a
	case fn == "Nested" && m.Mutator == mutators.NotName:
		return n / 4 // only if a and b are true
	}
	return n // also in call: AndCall calls it if a is true, and OrCall if a is false
}

// TestHits checks for every mutator that a site has one hit for each time that it is evaluated, both
// in the record mode and while one of its mutants is active, also if goroutines evaluate it at the
// same time. With as many hits allowed as there are, the process runs to its end, and with one less,
// it exits with ExitHitLimit, unless the time before which it must not do so has not passed yet.
func TestHits(t *testing.T) {
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	pdir := filepath.Join(dir, "p")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"go.mod": "module example.com/hits\n\ngo 1.18\n", "main.go": hitsMain, "p/p.go": hitsSrc} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Instrument([]*Package{checkPkg(t, pdir, hitsSrc)}, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(t.TempDir(), "overlay.json")
	if err := WriteOverlay(overlay, res.Overlay); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "gm_hits.exe")
	build := exec.Command("go", "build", "-overlay", overlay, "-o", bin, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	// run returns the exit code and the output of the program for n calls of All.
	run := func(n int, env ...string) (int, string) {
		cmd := exec.Command(bin, strconv.Itoa(n))
		cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			return slices.ContainsFunc(EnvVars(), func(own string) bool { return strings.EqualFold(own, name) })
		}), env...)
		out, err := cmd.CombinedOutput()
		if exitErr := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exitErr) {
			t.Error(err)
		}
		return cmd.ProcessState.ExitCode(), string(out)
	}
	// record returns the counts in the hit lines of each site, sorted.
	record := func(n int) map[int][]int {
		file := filepath.Join(t.TempDir(), "rec")
		if code, out := run(n, EnvRecord+"="+file, EnvHitLimit+"=1", EnvHitTime+"=0"); code != 0 {
			t.Fatalf("recording: exit code %d\n%s", code, out)
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		counts := map[int][]int{}
		for _, line := range strings.Split(string(b), "\n") {
			var site, count int
			if _, err := fmt.Sscanf(line, "hit %d %d", &site, &count); err == nil {
				counts[site] = append(counts[site], count)
			}
		}
		for _, c := range counts {
			slices.Sort(c)
		}
		return counts
	}
	powers := func(n int) (out []int) {
		for p := 1; p <= n; p *= 2 {
			out = append(out, p)
		}
		return out
	}

	const calls = 1 << 12
	exact, rough := record(calls), record(calls-4)
	seen := map[string]bool{}
	for _, m := range res.Mutants {
		seen[m.Mutator] = true
		t.Run(fmt.Sprintf("%d %s %s to %s", m.Pos.Line, m.Mutator, m.Original, m.Replacement), func(t *testing.T) {
			t.Parallel()
			hits := hitsOf(m, calls)
			if got := exact[m.Site]; !slices.Equal(got, powers(hits)) {
				t.Errorf("recorded %v, want the powers of 2 up to %d", got, hits)
			}
			if got := rough[m.Site]; !slices.Equal(got, powers(hits-1)) {
				t.Errorf("recorded %v, want the powers of 2 up to %d, because there are fewer than %d hits", got, hits/2, hits)
			}
			for _, tt := range []struct {
				limit int
				ms    string
				code  int
			}{{hits, "0", 0}, {hits - 1, "0", ExitHitLimit}, {hits - 1, "3600000", 0}, {hits - 1, "", 0}, {0, "0", 0}, {-1, "0", 0}} {
				if code, out := run(calls, EnvActive+"="+strconv.Itoa(m.ID), EnvHitLimit+"="+strconv.Itoa(tt.limit), EnvHitTime+"="+tt.ms); code != tt.code {
					t.Errorf("%d hits with a limit of %d after %q ms: exit code %d, want %d\n%s", hits, tt.limit, tt.ms, code, tt.code, out)
				} else if code == 0 && out != `env "" ""` {
					t.Errorf("limit %d after %q ms: %s, want both to be removed", tt.limit, tt.ms, out)
				}
			}
		})
	}
	for _, name := range mutators.All {
		if !seen[name] {
			t.Errorf("hitsSrc has no site of %s", name)
		}
	}
	// The variables are meant for another package.
	if code, out := run(calls, EnvActive+"=99999", EnvHitLimit+"=1", EnvHitTime+"=0"); code != 0 || out != `env "1" "0"` {
		t.Errorf("mutant of another package: exit code %d, %s", code, out)
	}
	// Too many calls to ever end, which exceed the limit of hits long before the time has passed.
	start := time.Now()
	code, out := run(math.MaxInt64/2, EnvActive+"="+strconv.Itoa(res.Mutants[0].ID), EnvHitLimit+"=10", EnvHitTime+"=300")
	if took := time.Since(start); code != ExitHitLimit || took < 300*time.Millisecond {
		t.Errorf("endless loop: exit code %d after %v, want %d after more than 300ms\n%s", code, took, ExitHitLimit, out)
	}
}
