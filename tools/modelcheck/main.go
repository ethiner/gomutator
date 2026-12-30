// Command modelcheck runs the model checks of this repository: a TLA+ model, the configurations to check it
// with, and what each check is expected to find, which are in a directory under formal (see its README.md):
//
//	go run ./tools/modelcheck                 # the fast checks of formal/cache
//	go run ./tools/modelcheck -deep           # also those with larger bounds, which take minutes
//	go run ./tools/modelcheck -run gap        # only the checks whose names match the regular expression
//	go run ./tools/modelcheck -keep <dir>     # keep the configurations and the output of TLC in <dir>
//
// A check is a configuration of the model, optionally with guards of the code taken out (Break) or with
// changes to the code tried out (Fix), and its expected result: no error, or a violation of one invariant
// with a counterexample of a given length. modelcheck fails if any check does something else. So it
// notices a model that has stopped failing where it should as well as one that has started to fail.
//
// The checker is TLC, which needs Java 11 or later (-java, or java in PATH). Its version is pinned by the
// SHA-256 of tla2tools.jar. Without -jar, the file is looked for in the user cache directory, and downloaded
// to it once from the release of the TLA+ tools.
//
// modelcheck also says which of the files that the model describes have changed since the commit at which it
// was last compared with them (checks.json). This is only a hint, and not a failure.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethiner/gomutator/internal/proctree"
)

const (
	// The release of the TLA+ tools that the expected results were recorded with (TLC 2.19).
	tlaVersion = "1.7.4"
	tlaURL     = "https://github.com/tlaplus/tlaplus/releases/download/v" + tlaVersion + "/tla2tools.jar"
	tlaSHA256  = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
)

// manifest is the content of checks.json.
type manifest struct {
	Spec string `json:"spec"` // the module, in the same directory
	// Sync is the commit at which the model was last compared with the files in Covers, which are relative to
	// the root of the repository.
	Sync   string   `json:"sync"`
	Covers []string `json:"covers"`
	Checks []check  `json:"checks"`
}

// check is one run of TLC and what it has to find.
type check struct {
	Name   string   `json:"name"`
	Config string   `json:"config"` // the configuration file, which has the lines "Break = {}" and "Fix = {}"
	Break  []string `json:"break"`  // the value of Break
	Fix    []string `json:"fix"`    // the value of Fix
	// Violates is the invariant that has to be violated, and Steps the number of steps of the shortest
	// counterexample. Without Violates, TLC has to find no error.
	Violates string `json:"violates"`
	Steps    int    `json:"steps"`
	// Finding is set if the violation is one of the code as it is, and not of a variant made to fail. It
	// refers to the README.md of the model.
	Finding string `json:"finding"`
	Deep    bool   `json:"deep"` // only with -deep
}

// result is what TLC found.
type result struct {
	violated string   // the invariant that was violated, or empty
	trace    []string // the actions of the counterexample
	// generated, distinct and depth are the last numbers that TLC reports: of the whole state graph if there
	// was no error, and of the part that it had searched otherwise.
	generated, distinct, depth int
	failure                    string // why there is no result, or empty
	took                       time.Duration
}

type options struct {
	dir, run, keep, java, jar string
	deep, list                bool
	jobs, workers             int
	timeout                   time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.dir, "dir", filepath.Join("formal", "cache"), "the directory of the model, with checks.json")
	flag.BoolVar(&o.deep, "deep", false, "also run the checks with larger bounds")
	flag.StringVar(&o.run, "run", "", "run only the checks whose names match this regular expression")
	flag.BoolVar(&o.list, "list", false, "list the checks and do not run them")
	flag.StringVar(&o.keep, "keep", "", "keep the configurations and the output of TLC in this directory")
	flag.StringVar(&o.java, "java", "java", "the java command")
	flag.StringVar(&o.jar, "jar", "", "tla2tools.jar (default: in the user cache directory, downloaded if needed)")
	flag.IntVar(&o.jobs, "jobs", max(1, min(4, runtime.NumCPU()/4)), "how many checks to run at the same time")
	flag.IntVar(&o.workers, "workers", 0, "the workers of TLC for a check that is expected to find no error (default: 2, and more for those of -deep)")
	flag.DurationVar(&o.timeout, "timeout", 30*time.Minute, "the time limit of one check")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "modelcheck: unexpected argument", flag.Arg(0))
		os.Exit(2)
	}
	ok, err := run(o, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "modelcheck:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

func run(o options, out io.Writer) (ok bool, err error) {
	// The number of jobs is the size of a channel and a divisor.
	if o.jobs <= 0 {
		return false, errors.New("-jobs must be positive")
	}
	m, err := readManifest(filepath.Join(o.dir, "checks.json"))
	if err != nil {
		return false, err
	}
	checks, err := selectChecks(m.Checks, o.run, o.deep)
	if err != nil {
		return false, err
	}
	if o.list {
		for _, c := range checks {
			fmt.Fprintf(out, "%s: %s\n", c.Name, c.expectation())
		}
		return true, nil
	}
	if len(checks) == 0 {
		return false, errors.New("no check matches")
	}
	modules, err := filepath.Glob(filepath.Join(o.dir, "*.tla"))
	if err != nil {
		return false, err
	}
	jar, err := findJar(o.jar, out)
	if err != nil {
		return false, err
	}
	version, err := javaVersion(o.java)
	if err != nil {
		return false, fmt.Errorf("TLC needs Java 11 or later (-java): %w", err)
	}
	fmt.Fprintf(out, "TLC of tla2tools.jar %s, %s\n", tlaVersion, version)
	fmt.Fprintln(out, drift(m))
	tmp, err := os.MkdirTemp("", "modelcheck")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	if o.keep != "" {
		if err := os.MkdirAll(o.keep, 0o755); err != nil {
			return false, err
		}
	}

	// The checks run at the same time, and their results are printed in the order of checks.json.
	results := make([]result, len(checks))
	done := make([]chan struct{}, len(checks))
	slots := make(chan struct{}, o.jobs)
	var wg sync.WaitGroup
	for i, c := range checks {
		done[i] = make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done[i])
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i] = runCheck(o, c, m, modules, jar, filepath.Join(tmp, strconv.Itoa(i)))
		}()
	}
	failed := 0
	var findings []string
	for i, c := range checks {
		<-done[i]
		r := results[i]
		problem := c.judge(r)
		status := "ok  "
		if problem != "" {
			status = "FAIL"
			failed++
		} else if c.Finding != "" {
			findings = append(findings, fmt.Sprintf("finding %s (%s)", c.Finding, c.Name))
		}
		fmt.Fprintf(out, "%s %-58s %s\n", status, c.Name, r.summary())
		if problem != "" {
			fmt.Fprintf(out, "     %s\n", problem)
			if len(r.trace) > 0 {
				fmt.Fprintf(out, "     the counterexample: %s\n", strings.Join(r.trace, ", "))
			}
		}
	}
	wg.Wait()
	if len(findings) > 0 {
		fmt.Fprintf(out, "Still there, as recorded in %s: %s.\n", filepath.Join(o.dir, "README.md"), strings.Join(findings, "; "))
	}
	if failed > 0 {
		fmt.Fprintf(out, "%d of %d checks did not do what checks.json says. Run again with -keep <dir> and read the output of TLC there.\n", failed, len(checks))
		return false, nil
	}
	fmt.Fprintf(out, "All %d checks did what checks.json says.\n", len(checks))
	return true, nil
}

func readManifest(path string) (manifest, error) {
	var m manifest
	b, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// selectChecks returns those of checks that are to be run.
func selectChecks(checks []check, pattern string, deep bool) ([]check, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("-run: %w", err)
	}
	var out []check
	for _, c := range checks {
		if (deep || !c.Deep) && re.MatchString(c.Name) {
			out = append(out, c)
		}
	}
	return out, nil
}

// expectation says what c has to find.
func (c check) expectation() string {
	if c.Violates == "" {
		return "no error"
	}
	return fmt.Sprintf("%s violated after %d steps", c.Violates, c.Steps)
}

// judge returns what is wrong with r as the result of c, or an empty string.
func (c check) judge(r result) string {
	switch {
	case r.failure != "":
		return r.failure
	case c.Violates == "" && r.violated == "":
		return ""
	case c.Violates == "":
		return fmt.Sprintf("%s is violated. If the model is right about the code, this is a bug in the code. -workers 1 finds the shortest counterexample", r.violated)
	case r.violated == "" && c.Finding != "":
		return fmt.Sprintf("finding %s is gone: there is no error, but %s", c.Finding, c.expectation())
	case r.violated == "":
		return "no error, so the model does not notice this change to the code any more. Expected: " + c.expectation()
	case r.violated != c.Violates || len(r.trace)-1 != c.Steps:
		return fmt.Sprintf("%s violated after %d steps, expected: %s", r.violated, len(r.trace)-1, c.expectation())
	}
	return ""
}

func (r result) summary() string {
	if r.failure != "" {
		return "no result"
	}
	took := r.took.Round(time.Second)
	if r.violated != "" {
		return fmt.Sprintf("%s violated after %d steps (%d states, %d distinct, depth %d, %s)", r.violated, len(r.trace)-1, r.generated, r.distinct, r.depth, took)
	}
	return fmt.Sprintf("no error (%d states, %d distinct, depth %d, %s)", r.generated, r.distinct, r.depth, took)
}

// runCheck runs TLC for c in the new directory dir, on copies of the modules, so that TLC leaves nothing in
// the directory of the model.
func runCheck(o options, c check, m manifest, modules []string, jar, dir string) result {
	start := time.Now()
	fail := func(err error) result { return result{failure: err.Error(), took: time.Since(start)} }
	base, err := os.ReadFile(filepath.Join(o.dir, c.Config))
	if err != nil {
		return fail(err)
	}
	cfg, err := configure(string(base), c)
	if err != nil {
		return fail(fmt.Errorf("%s: %w", c.Config, err))
	}
	// TLC unpacks its standard modules to the temporary directory of Java, so each run gets its own.
	javaTmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(javaTmp, 0o755); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "check.cfg"), []byte(cfg), 0o644); err != nil {
		return fail(err)
	}
	for _, module := range modules {
		text, err := os.ReadFile(module)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, filepath.Base(module)), text, 0o644)
		}
		if err != nil {
			return fail(err)
		}
	}
	// One worker finds the shortest counterexample, and the same one every time.
	workers := 1
	switch {
	case c.Violates != "":
	case o.workers > 0:
		workers = o.workers
	case c.Deep:
		workers = max(2, runtime.NumCPU()/o.jobs)
	default:
		workers = 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.java, "-XX:+UseParallelGC", "-Djava.io.tmpdir="+javaTmp, "-cp", jar, "tlc2.TLC",
		"-config", "check.cfg", "-workers", strconv.Itoa(workers), "-metadir", filepath.Join(dir, "states"), m.Spec)
	cmd.Dir = dir
	// TLC exits with an error code for a violation too, so the output decides. The java command can be a
	// launcher that starts the real one, so at the time limit the whole tree has to be stopped.
	output, runErr := proctree.CombinedOutput(cmd)
	if o.keep != "" {
		name := filepath.Join(o.keep, fileName(c.Name))
		if err := errors.Join(os.WriteFile(name+".cfg", []byte(cfg), 0o644), os.WriteFile(name+".out", output, 0o644)); err != nil {
			return fail(err)
		}
	}
	if errors.Is(runErr, proctree.ErrKilled) || ctx.Err() != nil {
		return fail(fmt.Errorf("no result after %s (-timeout)", o.timeout))
	}
	r := parseOutput(string(output))
	r.took = time.Since(start)
	if r.failure != "" && runErr != nil && !strings.Contains(string(output), "TLC2 Version") {
		r.failure = fmt.Sprintf("could not run TLC of %s: %v", m.Spec, runErr)
	}
	return r
}

// configure returns the configuration base with the values of Break and Fix of c.
func configure(base string, c check) (string, error) {
	for name, values := range map[string][]string{"Break": c.Break, "Fix": c.Fix} {
		empty := name + " = {}"
		if strings.Count(base, empty) != 1 {
			return "", fmt.Errorf("want one line %q", empty)
		}
		quoted := make([]string, len(values))
		for i, v := range values {
			quoted[i] = strconv.Quote(v)
		}
		base = strings.Replace(base, empty, name+" = {"+strings.Join(quoted, ", ")+"}", 1)
	}
	return base, nil
}

// fileName returns name as the name of a file.
func fileName(name string) string {
	return regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(name, "_")
}

var (
	violatedRE = regexp.MustCompile(`(?m)^Error: Invariant (\S+) is violated\.`)
	stateRE    = regexp.MustCompile(`(?m)^State \d+: <(\w+)`)
	statesRE   = regexp.MustCompile(`(?m)^(\d+) states generated, (\d+) distinct states found`)
	depthRE    = regexp.MustCompile(`The depth of the complete state graph search is (\d+)`)
	errorRE    = regexp.MustCompile(`(?m)^Error: (.*)$`)
)

// parseOutput reads the output of TLC. A run counts only if TLC says that it found no error, or names the
// invariant that is violated: anything else, such as an error in the model or a deadlock, is a failure.
func parseOutput(out string) result {
	var r result
	if m := statesRE.FindAllStringSubmatch(out, -1); len(m) > 0 {
		last := m[len(m)-1]
		r.generated, _ = strconv.Atoi(last[1])
		r.distinct, _ = strconv.Atoi(last[2])
	}
	if m := depthRE.FindStringSubmatch(out); m != nil {
		r.depth, _ = strconv.Atoi(m[1])
	}
	if m := violatedRE.FindStringSubmatch(out); m != nil {
		r.violated = m[1]
		for _, s := range stateRE.FindAllStringSubmatch(out, -1) {
			r.trace = append(r.trace, s[1])
		}
		if len(r.trace) == 0 {
			r.failure = "TLC did not print the counterexample"
		}
		return r
	}
	if strings.Contains(out, "Model checking completed. No error has been found.") {
		return r
	}
	r.failure = "TLC stopped without a result"
	if m := errorRE.FindStringSubmatch(out); m != nil {
		r.failure = "TLC: " + strings.TrimSpace(m[1])
	}
	return r
}

// javaVersion returns the first line of what java -version prints.
func javaVersion(java string) (string, error) {
	out, err := exec.Command(java, "-version").CombinedOutput()
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line), nil
}

// findJar returns the path of tla2tools.jar: jar if it is set, or else the file in the user cache directory,
// which is downloaded if it is not there. Only the latter has to be the pinned version.
func findJar(jar string, out io.Writer) (string, error) {
	if jar != "" {
		sum, err := fileSHA256(jar)
		if err != nil {
			return "", err
		}
		if sum != tlaSHA256 {
			fmt.Fprintf(out, "note: %s is not tla2tools.jar %s, with which the expected results were recorded\n", jar, tlaVersion)
		}
		return filepath.Abs(jar)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("no user cache directory for tla2tools.jar (use -jar): %w", err)
	}
	path := filepath.Join(cache, "gomutator-formal", "tla2tools-"+tlaVersion+".jar")
	if sum, err := fileSHA256(path); err == nil && sum == tlaSHA256 {
		return path, nil
	}
	fmt.Fprintf(out, "downloading %s to %s\n", tlaURL, path)
	if err := download(tlaURL, path, tlaSHA256); err != nil {
		return "", fmt.Errorf("could not download tla2tools.jar (use -jar): %w", err)
	}
	return path, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// download saves the file at url to path if its SHA-256 is sum.
func download(url, path, sum string) error {
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("%s has the SHA-256 %s, want %s", url, got, sum)
	}
	return os.Rename(tmp.Name(), path)
}

// drift says which of the files that the model describes differ from the commit at which it was last
// compared with them.
func drift(m manifest) string {
	args := append([]string{"diff", "--name-only", m.Sync, "--"}, m.Covers...)
	out, err := exec.Command("git", args...).Output()
	short := m.Sync[:min(len(m.Sync), 7)]
	if err != nil {
		return fmt.Sprintf("note: could not compare the code with %s, the commit that the model describes", short)
	}
	changed := strings.Fields(string(out))
	if len(changed) == 0 {
		return fmt.Sprintf("The code that the model describes is as at %s.", short)
	}
	return fmt.Sprintf("note: changed since %s, the commit that the model describes: %s. The results are about the code at that commit until the model is compared with these changes.", short, strings.Join(changed, ", "))
}
