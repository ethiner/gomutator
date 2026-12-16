package instrument

import "github.com/ethiner/gomutator/internal/mutators"

// rorOnly is the mutator list for tests written before the other mutators were added. They
// hard-code the number of mutants, so they are pinned to relational operator replacement alone.
var rorOnly = []string{mutators.RORName}
