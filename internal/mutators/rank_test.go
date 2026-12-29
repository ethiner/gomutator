package mutators

import (
	"cmp"
	"slices"
	"testing"
)

// TestRank checks the order of the mutators, and that a new one cannot be forgotten in it.
func TestRank(t *testing.T) {
	got := slices.SortedStableFunc(slices.Values(append([]string{"NEW"}, All...)), func(a, b string) int {
		return cmp.Compare(Rank(a), Rank(b))
	})
	if want := []string{"ROR", "COND", "AOR", "LOR", "NOT", "ZERO", "STMT", "NEW"}; !slices.Equal(got, want) {
		t.Errorf("mutators by rank = %q, want %q", got, want)
	}
	ranks := map[int]bool{}
	for _, name := range All {
		ranks[Rank(name)] = true
	}
	if len(ranks) != len(All) {
		t.Errorf("%d different ranks for %d mutators", len(ranks), len(All))
	}
}
