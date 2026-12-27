package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

// A reportWriter writes the parts of the report to stdout, and all parts so far to the file at path
// (if it is not empty).
type reportWriter struct {
	stdout io.Writer
	path   string
	all    string
}

func (r *reportWriter) add(part string) error {
	r.all += part
	if _, err := io.WriteString(r.stdout, part); err != nil || r.path == "" {
		return err
	}
	return os.WriteFile(r.path, []byte(r.all), 0o644)
}

func header(o options, revs [2]revision) string {
	var b strings.Builder
	b.WriteString("# gomutator benchmark\n\n")
	for _, r := range revs {
		fmt.Fprintf(&b, "- %s: `%s` (%.12s)\n", r.name, r.ref, r.commit)
	}
	cpus := fmt.Sprintf("%d CPUs", runtime.NumCPU())
	if o.cpus > 0 {
		cpus = fmt.Sprintf("%d of %s", o.cpus, cpus)
	}
	parallel := "default of each revision"
	if o.parallel > 0 {
		parallel = fmt.Sprint(o.parallel)
	}
	fmt.Fprintf(&b, "- machine: %s/%s, %s, %s\n", runtime.GOOS, runtime.GOARCH, cpus, runtime.Version())
	fmt.Fprintf(&b, "- packages: `%s`, runs of each revision: %d, `--parallel`: %s\n", strings.Join(o.patterns, " "), o.runs, parallel)
	return b.String()
}

// statuses are the verdicts that get a column.
var statuses = []string{"Killed", "Survived", "Timeout", "NoCoverage", "CompileError", "Ignored"}

// A column is one of the numbers that are compared.
type column struct {
	name   string
	value  func(measurement) (float64, bool) // false if it is not known
	format func(float64) string
	change func(base, head float64) string
}

func columns() []column {
	seconds := func(v float64) string { return fmt.Sprintf("%.1f s", v) }
	percent := func(base, head float64) string {
		if base == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%+.1f%%", (head-base)/base*100)
	}
	count := func(v float64) string { return fmt.Sprintf("%g", v) } // A median can end in .5.
	difference := func(base, head float64) string {
		if base == head {
			return "0"
		}
		return fmt.Sprintf("%+g", head-base)
	}
	cols := []column{
		{"Wall", func(m measurement) (float64, bool) { return m.wall.Seconds(), true }, seconds, percent},
		{"CPU", func(m measurement) (float64, bool) { return m.usage.cpu.Seconds(), m.usage.known }, seconds, percent},
		{"Max RSS", func(m measurement) (float64, bool) { return float64(m.usage.maxRSS), m.usage.known },
			func(v float64) string { return fmt.Sprintf("%.0f MiB", v/(1<<20)) }, percent},
		{"Mutants", func(m measurement) (float64, bool) { return float64(len(m.verdicts)), true }, count, difference},
	}
	for _, s := range statuses {
		cols = append(cols, column{s, func(m measurement) (float64, bool) { return float64(m.count(s)), true }, count, difference})
	}
	return append(cols, column{"Score", measurement.score,
		func(v float64) string { return fmt.Sprintf("%.1f%%", v) },
		func(base, head float64) string { return fmt.Sprintf("%+.1f", head-base) }}) // in percentage points
}

func (m measurement) count(statuses ...string) int {
	n := 0
	for _, s := range m.verdicts {
		if slices.Contains(statuses, s) {
			n++
		}
	}
	return n
}

// score returns the percentage of detected mutants, as gomutator defines it.
func (m measurement) score() (float64, bool) {
	detected := m.count("Killed", "Timeout")
	scored := detected + m.count("Survived", "NoCoverage")
	if scored == 0 {
		return 0, false
	}
	return 100 * float64(detected) / float64(scored), true
}

// section returns the part of the report about one target. runs is in the order in which they ran.
func section(t target, runs []measurement) string {
	var b strings.Builder
	if t.url == "" {
		fmt.Fprintf(&b, "\n## %s (%s of head)\n\n", t.name, t.dir)
	} else {
		fmt.Fprintf(&b, "\n## %s (%s, %s)\n\n", t.name, strings.TrimPrefix(t.url, "https://"), t.version)
	}
	b.WriteString(table(numbers(runs)))
	b.WriteString("\nCPU is the user and system time of all processes. Max RSS is that of the largest single process.\n\n")
	b.WriteString(verdictChanges(runs))
	return b.String()
}

// numbers returns the rows of the table: one per run, the medians if there are several runs, and the
// change from base to head.
func numbers(runs []measurement) [][]string {
	names := []string{"base", "head"}
	several := len(runs) > 2
	cols := columns()
	rows := [][]string{{""}}
	for _, m := range runs {
		name := names[m.rev]
		if several {
			name += fmt.Sprintf(" %d", m.n)
		}
		rows = append(rows, []string{name})
	}
	if several {
		rows = append(rows, []string{"base (median)"}, []string{"head (median)"})
	}
	rows = append(rows, []string{"change"})
	for _, c := range cols {
		cells := []string{c.name}
		var values [2][]float64
		for _, m := range runs {
			v, ok := c.value(m)
			if !ok {
				cells = append(cells, "n/a")
				continue
			}
			cells = append(cells, c.format(v))
			values[m.rev] = append(values[m.rev], v)
		}
		known := len(values[0]) > 0 && len(values[1]) > 0
		if !known {
			for len(cells) < len(rows) {
				cells = append(cells, "n/a")
			}
		} else {
			base, head := median(values[0]), median(values[1])
			if several {
				cells = append(cells, c.format(base), c.format(head))
			}
			cells = append(cells, c.change(base, head))
		}
		for i := range rows {
			rows[i] = append(rows[i], cells[i])
		}
	}
	return rows
}

func median(v []float64) float64 {
	v = slices.Sorted(slices.Values(v))
	return (v[(len(v)-1)/2] + v[len(v)/2]) / 2
}

// table formats rows as a Markdown table that is also readable as plain text. The first row is the
// head of the table.
func table(rows [][]string) string {
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	var b strings.Builder
	for n, row := range rows {
		for i, cell := range row {
			if i == 0 {
				fmt.Fprintf(&b, "| %-*s ", widths[i], cell)
			} else {
				fmt.Fprintf(&b, "| %*s ", widths[i], cell)
			}
		}
		b.WriteString("|\n")
		if n == 0 {
			for i, w := range widths {
				if i == 0 {
					fmt.Fprintf(&b, "|%s", strings.Repeat("-", w+2))
				} else {
					fmt.Fprintf(&b, "|%s:", strings.Repeat("-", w+1))
				}
			}
			b.WriteString("|\n")
		}
	}
	return b.String()
}

// absent stands for the verdict of a mutant that is not in the report of a run.
const absent = "(none)"

// A difference is a mutant that did not get the same verdict in all runs.
type difference struct {
	mutant   string
	verdicts [2][]string // of the runs of base and of head
}

// stable reports whether the verdicts of each revision agree with each other, so that the difference
// is one between the revisions.
func (d difference) stable() bool {
	return len(slices.Compact(slices.Clone(d.verdicts[0]))) == 1 && len(slices.Compact(slices.Clone(d.verdicts[1]))) == 1
}

// compare returns the number of mutants in any run, and those whose verdicts differ, in the order of
// their positions.
func compare(runs []measurement) (int, []difference) {
	mutants := map[string]bool{}
	for _, m := range runs {
		for k := range m.verdicts {
			mutants[k] = true
		}
	}
	var out []difference
	for _, k := range slices.SortedFunc(maps.Keys(mutants), comparePositions) {
		d := difference{mutant: k}
		var all []string
		for _, m := range runs {
			v := cmp.Or(m.verdicts[k], absent)
			d.verdicts[m.rev] = append(d.verdicts[m.rev], v)
			all = append(all, v)
		}
		if len(slices.Compact(all)) > 1 {
			out = append(out, d)
		}
	}
	return len(mutants), out
}

// comparePositions compares mutants by file, line, and column.
func comparePositions(a, b string) int {
	split := func(s string) (file string, line, col int) {
		pos, _, _ := strings.Cut(s, " ")
		file, rest, _ := strings.Cut(pos, ":")
		_, _ = fmt.Sscanf(rest, "%d:%d", &line, &col)
		return file, line, col
	}
	af, al, ac := split(a)
	bf, bl, bc := split(b)
	return cmp.Or(cmp.Compare(af, bf), cmp.Compare(al, bl), cmp.Compare(ac, bc), cmp.Compare(a, b))
}

// verdictChanges lists every mutant whose verdicts differ.
func verdictChanges(runs []measurement) string {
	total, diffs := compare(runs)
	groups := map[string][]string{} // mutants by "Killed → Survived"
	var unstable []string
	changed := 0
	for _, d := range diffs {
		if !d.stable() {
			unstable = append(unstable, fmt.Sprintf("%s: base %s; head %s", d.mutant,
				strings.Join(d.verdicts[0], ", "), strings.Join(d.verdicts[1], ", ")))
			continue
		}
		changed++
		k := d.verdicts[0][0] + " → " + d.verdicts[1][0]
		groups[k] = append(groups[k], d.mutant)
	}
	var b strings.Builder
	list := func(title string, lines []string) {
		fmt.Fprintf(&b, "\n%s (%d):\n\n```text\n%s\n```\n", title, len(lines), strings.Join(lines, "\n"))
	}
	fmt.Fprintf(&b, "Verdicts that differ between base and head: %d of %d mutants.\n", changed, total)
	if changed > 0 && len(runs) == 2 {
		b.WriteString("Tests that are not deterministic can cause such differences too. Use `--runs` to tell them apart.\n")
	}
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		list(k, groups[k])
	}
	if len(unstable) > 0 {
		list("Verdicts that differ between runs of the same revision", unstable)
	}
	return b.String()
}
