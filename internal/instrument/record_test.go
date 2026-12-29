package instrument

import (
	"errors"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/mutators"
)

// recordProgram returns a main that calls the runtime helpers directly. IDs start at 100 (to check
// the array for the ID range of the package).
func recordProgram() string {
	lt := strconv.Itoa(mutators.OpIndex(token.LSS))
	eq := strconv.Itoa(mutators.OpIndex(token.EQL))
	add, mul := strconv.Itoa(mutators.ArithIndex(token.ADD)), strconv.Itoa(mutators.ArithIndex(token.MUL))
	quo, sub := strconv.Itoa(mutators.ArithIndex(token.QUO)), strconv.Itoa(mutators.ArithIndex(token.SUB))
	return `package main

import (
	"errors"
	"math"
	"os"
	"os/exec"
)

type pair struct {
	a int8
	b int64
}

type named bool

type small float32

func main() {
	if len(os.Args) > 1 {
		// Child process: infections of a child that inherits the environment go to the same file.
		_gomutator_on(190)
		return
	}
	_gomutator_cmp(100, ` + lt + `, 1, 2) // 100..104: 1 < 2 is true
	_gomutator_cmp(100, ` + lt + `, 1, 2) // not written the second time
	_gomutator_cmp(105, ` + eq + `, "a", "a") // 105..109: a == a is true
	_gomutator_cmp(110, ` + lt + `, math.NaN(), 1.0) // 110..114: every ordered comparison with NaN is false, only != is true
	_gomutator_iarith(120, ` + mul + `, 3, 0) // * → /: infects because the replacement panics (division by zero)
	_gomutator_iarith(121, ` + add + `, 3, 0) // + → -: same value
	func() {
		defer func() { recover() }()
		_gomutator_iarith(122, ` + quo + `, 3, 0) // / → *: infects because the original panics and the replacement does not
	}()
	_gomutator_iarith(123, ` + sub + `, uint8(5), 0) // - → +: same value
	_gomutator_farith(124, ` + add + `, 0.0, math.Copysign(0, -1)) // 0+(-0)=+0, 0-(-0)=+0: same
	_gomutator_farith(125, ` + add + `, math.Copysign(0, -1), 0.0) // -0+0=+0, -0-0=-0: different
	_gomutator_farith(126, ` + add + `, small(1), small(0)) // 1+0=1-0 in float32
	_gomutator_cond(130, true)          // 130 (to true) is the same, 131 (to false) differs
	_gomutator_cond(132, named(false)) // 132 (to true) differs, 133 (to false) is the same
	_gomutator_zero(140, 0)
	_gomutator_zero(141, []int{})
	_gomutator_zero(142, math.Copysign(0, -1))
	_gomutator_zero(143, pair{})
	_gomutator_zero[error](144, nil)
	_gomutator_zero[error](145, errors.New("x"))
	_gomutator_zero(146, [2]float32{0, 0})
	_gomutator_zero(147, pair{b: 1})
	_gomutator_zero[*int](148, nil)
	_gomutator_zero(149, "")
	_gomutator_on(150)
	x := 5
	_gomutator_iassign(160, ` + add + `, &x, 0)
	_gomutator_iassign(161, ` + add + `, &x, 2)
	f := 1.5
	_gomutator_fassign(162, ` + mul + `, &f, 1)
	_gomutator_fassign(163, ` + mul + `, &f, 2)
	_gomutator_on(999) // IDs outside the package's range are written too
	cmd := exec.Command(os.Args[0], "child")
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		panic(err)
	}
}
`
}

// TestRecordInfection checks that, in record mode, every helper writes the ID of a mutant whose
// value changed (an infection) on its own line, and only the first time. The module uses go 1.18
// (the runtime must build with that version).
func TestRecordInfection(t *testing.T) {
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":        "module example.com/rec\n\ngo 1.18\n",
		RuntimeFileName: string(RuntimeSource("main", 100, 100)),
		"main.go":       recordProgram(),
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "rec.exe")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	rec := filepath.Join(dir, "rec.txt")
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), EnvRecord+"="+rec)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	data, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if strings.HasPrefix(line, "hit ") {
			continue // see TestHits
		}
		id, err := strconv.Atoi(line)
		if err != nil {
			t.Fatalf("unexpected line %q", line)
		}
		got = append(got, id)
	}
	if n := len(got); len(slices.Compact(slices.Sorted(slices.Values(got)))) != n {
		t.Errorf("the same ID was written twice: %v", got)
	}
	// Compare 1 < 2 (true) with the results of its replacements. The same goes for a == a (true)
	// and NaN < 1 (false).
	want := []int{120, 122, 125, 131, 132, 141, 142, 145, 147, 150, 161, 163, 190, 999}
	for d, r := range mutators.RORReplacements(token.LSS) {
		if r == token.LEQ || r == token.NEQ { // 1 <= 2 and 1 != 2 are also true
			continue
		}
		want = append(want, 100+d)
	}
	for d, r := range mutators.RORReplacements(token.EQL) {
		if r == token.LEQ || r == token.GEQ { // a <= a and a >= a are also true
			continue
		}
		want = append(want, 105+d)
	}
	for d, r := range mutators.RORReplacements(token.LSS) {
		if r == token.NEQ { // only NaN != 1 is true
			want = append(want, 110+d)
		}
	}
	slices.Sort(want)
	if got := slices.Sorted(slices.Values(got)); !slices.Equal(got, want) {
		t.Errorf("infected IDs:\n got %v\nwant %v", got, want)
	}
}

// TestRecordOff checks that, without the recording environment variable, the helpers write nothing
// and return the original values.
func TestRecordOff(t *testing.T) {
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	main := `package main

import "fmt"

func main() {
	fmt.Println(_gomutator_cmp(0, 0, 1, 2), _gomutator_iarith(5, 0, 3, 4), _gomutator_cond(6, false), _gomutator_zero(8, 7), _gomutator_on(9))
}
`
	files := map[string]string{
		"go.mod":        "module example.com/rec\n\ngo 1.18\n",
		RuntimeFileName: string(RuntimeSource("main", 0, 10)),
		"main.go":       main,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	var env []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !strings.EqualFold(name, EnvRecord) && !strings.EqualFold(name, EnvActive) {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go run: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "true 7 false 7 false" {
		t.Errorf("output = %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*.txt")); len(m) > 0 {
		t.Errorf("a recording file was created: %v", m)
	}
}

// TestRecordFailExits checks that, when the recording file cannot be opened, the runtime stops the
// process with exit code 3 instead of panicking (a recover in the code under test would swallow the
// panic, and the infection that could not be written would be read as "not infected". The runner
// treats the stopped test as one whose recording failed and does not leave it out).
func TestRecordFailExits(t *testing.T) {
	if testing.Short() {
		t.Skip("uses go build")
	}
	dir := t.TempDir()
	main := `package main

import "fmt"

func main() {
	func() {
		defer func() { recover() }()
		_gomutator_on(0)
	}()
	fmt.Println("kept running")
}
`
	files := map[string]string{
		"go.mod":        "module example.com/rec\n\ngo 1.18\n",
		RuntimeFileName: string(RuntimeSource("main", 0, 1)),
		"main.go":       main,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "rec.exe")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	cmd.Dir = dir
	// A directory cannot be opened for writing.
	cmd.Env = append(os.Environ(), EnvRecord+"="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 || strings.Contains(string(out), "kept running") {
		t.Errorf("err = %v, output %q; want exit code 3", err, out)
	}
}
