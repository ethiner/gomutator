package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// A measurement is the result of one run of gomutator.
type measurement struct {
	turn
	wall     time.Duration
	usage    usage
	verdicts map[string]string // by mutant, as returned by readVerdicts
}

// usage is what a process and its descendants used.
type usage struct {
	known  bool          // false if the operating system does not tell
	cpu    time.Duration // user and system time
	maxRSS int64         // of the largest single process, in bytes
}

// A workspace is where the runs on one target take place. Everything is in dir.
type workspace struct {
	target target
	source source
	dir    string
	opts   options
	stderr io.Writer
}

func (w *workspace) checkout() string  { return filepath.Join(w.dir, "src") }
func (w *workspace) module() string    { return filepath.Join(w.checkout(), w.target.dir) }
func (w *workspace) warmCache() string { return filepath.Join(w.dir, "warm") }

// prepare fills the build cache that each run gets a copy of, and downloads the dependencies.
func (w *workspace) prepare(ctx context.Context) error {
	if err := w.source.export(ctx, w.checkout()); err != nil {
		return err
	}
	cmd := command(ctx, w.module(), "go", append([]string{"test", "-c", "-o", os.DevNull}, w.opts.patterns...)...)
	cmd.Env = append(cmd.Env, "GOCACHE="+w.warmCache())
	_, err := output(cmd)
	return err
}

// run runs gomutator once. The path of the target is the same for every run, because it is part of
// the keys of the build cache.
func (w *workspace) run(ctx context.Context, r revision) (measurement, error) {
	if err := w.source.export(ctx, w.checkout()); err != nil {
		return measurement{}, err
	}
	cache := filepath.Join(w.dir, "cache")
	if err := os.RemoveAll(cache); err != nil {
		return measurement{}, err
	}
	if err := os.CopyFS(cache, os.DirFS(w.warmCache())); err != nil {
		return measurement{}, err
	}
	out := filepath.Join(w.dir, "report.json")
	if err := os.Remove(out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return measurement{}, err
	}
	args := gomutatorArgs(w.opts, r.bin, out)
	cmd := command(ctx, w.module(), args[0], args[1:]...)
	cmd.Env = append(cmd.Env, "GOCACHE="+cache)
	// The warnings and the progress of gomutator.
	cmd.Stdout, cmd.Stderr = w.stderr, w.stderr
	start := time.Now()
	err := cmd.Run()
	wall := time.Since(start)
	if err != nil {
		return measurement{}, err
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return measurement{}, err
	}
	verdicts, err := readVerdicts(b)
	return measurement{wall: wall, usage: usageOf(cmd.ProcessState), verdicts: verdicts}, err
}

// gomutatorArgs returns the command line of one run. It uses only flags that old revisions have too.
func gomutatorArgs(o options, bin, out string) []string {
	var args []string
	if o.cpus > 0 {
		args = append(args, "taskset", "-c", fmt.Sprintf("0-%d", o.cpus-1))
	}
	args = append(args, bin, "run", "--no-cache", "--format", "json", "--output", out)
	if o.parallel > 0 {
		args = append(args, "--parallel", strconv.Itoa(o.parallel))
	}
	return append(args, o.patterns...)
}

// readVerdicts reads the JSON report of gomutator and returns the verdict of each mutant. A mutant
// is identified by its position and mutation, as in "tree.go:12:3 ROR: < → <=", not by the ID in the
// report. The way IDs are made can differ between revisions, while the source of the target is the
// same for both.
func readVerdicts(b []byte) (map[string]string, error) {
	var rep struct {
		Files map[string]struct {
			Mutants []struct {
				MutatorName string `json:"mutatorName"`
				Replacement string `json:"replacement"`
				Description string `json:"description"`
				Status      string `json:"status"`
				Location    struct {
					Start struct{ Line, Column int } `json:"start"`
				} `json:"location"`
			} `json:"mutants"`
		} `json:"files"`
	}
	if err := json.Unmarshal(b, &rep); err != nil {
		return nil, fmt.Errorf("could not read the report of gomutator: %w", err)
	}
	out := map[string]string{}
	for _, file := range slices.Sorted(maps.Keys(rep.Files)) {
		for _, m := range rep.Files[file].Mutants {
			// The descriptions of these mutators contain words, which can be put differently in
			// another revision. The others contain only operators.
			mutation := m.Description
			switch m.MutatorName {
			case "NOT", "STMT", "ZERO": // There is only one kind of replacement.
				mutation = m.MutatorName
			case "COND":
				mutation = "COND: " + m.Replacement
			}
			key := fmt.Sprintf("%s:%d:%d %s", file, m.Location.Start.Line, m.Location.Start.Column, mutation)
			for n, first := 2, key; out[key] != ""; n++ {
				key = fmt.Sprintf("%s (%d)", first, n)
			}
			out[key] = m.Status
		}
	}
	return out, nil
}
