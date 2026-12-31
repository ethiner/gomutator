---
name: mutation-test-loop
description: Close the test gaps of a Go branch or pull request with gomutator, by finding undetected mutants, adding or strengthening tests, and checking each one again. Use when asked to improve or verify the tests of a Go change, raise a mutation score, or fix surviving mutants.
---

# Mutation test loop

Find the changes to the code that no test would notice, and add tests until every one is noticed or shown to be unobservable. The `gomutator` skill describes the tool itself.

Change tests, not the code under test. If a gap reveals a bug, report it instead of writing a test that expects the wrong behavior.

## 1. Find the gaps

Run from the module root, with the base branch of the change:

```bash
gomutator run --since main --format agent ./...
```

- Exit code `4`: the tests fail without any mutation. Fix them first.
- `summary.gapsTotal` is large: add `--max-gaps 20` to get the most useful gaps first. While `gapsShown` is less than `gapsTotal`, there are more: repeat this step after handling these. Gaps that stay open are listed again, so use a higher number then.
- `gaps` is empty: there is nothing to do. If `summary.total` is 0, too, no mutant is on the changed lines; say so. If `summary.equivalent` is not 0 and the project uses a quality gate, go on with step 6.

## 2. Triage by `gapKind`

Read the function that the gap is in (its `source` is in `functions`, under the key `enclosingFunction.ref`) and `coveringTests`, and then the tests themselves. Handle the gaps of one function together, because one good test often closes several; they are next to each other in `gaps`.

| `gapKind` | Action |
|---|---|
| `equivalent` | Skip it. No test can detect it. These are not listed by default, only counted in `summary.equivalent` |
| `not_reached` | Add a test or a table case that runs the line and checks the result |
| `not_infected` | Add an input for which `original` and `replacement` differ: the exact boundary for `<` and `<=`, the other branch for a condition, a result that is not zero for a return value |
| `not_detected` | An input already reaches the difference, or may do so. Strengthen the assertion: compare the whole result, the error, or the side effect |

## 3. Write the tests

- Extend the existing tests in their style, table cases first.
- Assert what the code is supposed to do, from its documentation and callers. Do not copy whatever it returns now.
- Do not mention mutants in the names of tests. Name the behavior.

Then run the tests of the package:

```bash
go test ./path/to/package
```

## 4. Check the gaps again

```bash
gomutator run --only <id> --format agent ./...
```

Join several ids with commas. The gap is closed if `gaps` is empty. Otherwise, look at `gapKind` again: a gap that goes from `not_infected` to `not_detected` now has the right input but lacks the assertion, or cannot be observed (step 5).

An id stays valid while tests and other functions change. After changing the function itself, get new ids with step 1.

## 5. Ignore what cannot be observed

If no caller can see the difference for any input, and you can say why, add a directive with the reason:

```go
if x < lo { //gomutator:ignore ROR:<→<= same result when x == lo
	return lo
}
```

The `hint` of a `not_detected` gap contains the directive for that mutant. Never ignore a mutant only because it is hard to test; report it as an open gap instead.

## 6. Finish

Run everything once more, because a new test can also change other results:

```bash
go test ./...
gomutator run --since main ./...
```

If the project uses a quality gate, add its flags (`--fail-on-survived` or `--min-score`). It also counts the `equivalent` gaps, so those need a directive then. If `summary.equivalent` is not 0, list them, and take the directive from the `hint` of each:

```bash
gomutator run --since main --format agent --gap-kind equivalent ./...
```

Report the score before and after, the tests added, the mutants ignored with their reasons, and the gaps that are still open.
