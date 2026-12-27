package runner

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ethiner/gomutator/internal/diff"
	"github.com/ethiner/gomutator/internal/instrument"
)

// selection narrows the mutants of the target packages to those that a run evaluates and reports:
// the ones that overlap changes (Config.Since) and whose keys are in only (Config.Only). With both,
// a mutant has to satisfy both. The zero value selects everything.
type selection struct {
	changes *diff.Changes   // nil without Config.Since
	only    map[string]bool // nil without Config.Only
}

// newSelection returns the selection for cfg among the mutants of in, and warnings about it.
//
// Config.Only names single mutants, so a run that leaves one out without a word would look as if the
// mutant had been evaluated, and one that evaluates nothing would pass every quality gate. So a key
// that no mutant has is an error. With Config.Since too, a key whose mutant does not overlap the
// changes gives a warning, or an error if that leaves no mutant at all. Keys are checked before git
// runs. Mutants ignored by directives and by Config.SkipCalls have keys too (they are reported as
// Ignored), but those not created because of Config.Mutators or Config.ExcludeFiles do not.
//
// The changes are computed only once per run, so that the ignored mutants and those to evaluate are
// selected with the same ranges.
func newSelection(ctx context.Context, dir string, cfg Config, in *instrument.Instrumenter) (selection, []string, error) {
	var s selection
	all := slices.Concat(in.Mutants, ignoredMutants(in.Ignored))
	if len(cfg.Only) > 0 {
		s.only = map[string]bool{}
		for _, k := range cfg.Only {
			s.only[k] = true
		}
		if missing := missingKeys(cfg.Only, all); len(missing) > 0 {
			return s, nil, fmt.Errorf("--only: no mutant in the target packages has the key %s"+
				" (copy keys from the id fields of --format json or agent; mutants left out by --mutators or --exclude-files cannot be selected)",
				strings.Join(missing, ", "))
		}
	}
	if cfg.Since == "" {
		return s, nil, nil
	}
	var err error
	if s.changes, err = diffChanged(ctx, dir, cfg.Since); err != nil {
		return s, nil, err
	}
	if s.only == nil {
		return s, nil, nil
	}
	left := s.pick(all)
	if len(left) == 0 {
		return s, nil, fmt.Errorf("--only: none of the selected mutants overlap the changes of --since %s, so there is nothing to evaluate", cfg.Since)
	}
	var warnings []string
	for _, k := range missingKeys(cfg.Only, left) {
		warnings = append(warnings, fmt.Sprintf("--only: the mutant with the key %s does not overlap the changes of --since %s, so it is left out", k, cfg.Since))
	}
	return s, warnings, nil
}

// missingKeys returns those of keys, quoted and without duplicates, that no mutant in mutants has.
func missingKeys(keys []string, mutants []instrument.Mutant) []string {
	found := map[string]bool{}
	for _, m := range mutants {
		found[m.Key] = true
	}
	var out []string
	for _, k := range keys {
		if !found[k] {
			found[k] = true
			out = append(out, strconv.Quote(k))
		}
	}
	return out
}

// pick returns only the mutants that s selects.
func (s selection) pick(mutants []instrument.Mutant) []instrument.Mutant {
	if s.changes == nil && s.only == nil {
		return mutants
	}
	var selected []instrument.Mutant
	for _, m := range mutants {
		if (s.only == nil || s.only[m.Key]) && (s.changes == nil || s.changes.Intersects(m.File, m.StartLine, m.EndLine)) {
			selected = append(selected, m)
		}
	}
	return selected
}
