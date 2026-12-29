package mutators

import "slices"

// byProductivity holds the names of all mutators, those first whose undetected mutants are the most
// likely to show something that the tests should check.
//
//   - Changes of a decision come first. A surviving ROR is a boundary or a case for which there is no
//     test, and a surviving COND a branch that makes no difference to any test.
//   - Then come the other operators, each of which changes one step of a calculation or of a condition.
//   - ZERO replaces a whole result, which almost any assertion on it notices, so it says little that the
//     others on the same line do not.
//   - STMT comes last. What survives there is often only a side effect that nobody wants to test, such as
//     a metric or a cache.
var byProductivity = []string{RORName, CondName, AORName, LORName, NotName, ZeroName, StmtName}

// Rank returns the place of the mutator name by productivity: 0 for the one to prefer if only some of the
// mutants of a line are evaluated. A name that is not in All comes after all others.
func Rank(name string) int {
	if i := slices.Index(byProductivity, name); i >= 0 {
		return i
	}
	return len(byProductivity)
}
