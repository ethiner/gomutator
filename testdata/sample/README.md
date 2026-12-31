# sample

A target module for checking how gomutator works. It has its own `go.mod`, separate from the parent module. Go does not include anything under `testdata` in `./...`, so it does not affect `go test ./...` of gomutator itself.

```bash
cd testdata/sample
go test ./...
```

## Expected results for mutations that shift a boundary

All mutations that reverse the direction of a comparison, such as `<` to `>`, should be Killed. The table below lists only the mutations that shift a boundary by one.

| Place | Mutation | Expected | Reason |
|---|---|---|---|
| `x < lo` in `Clamp` | `<` → `<=` | Survived (equivalent) | When `x == lo`, both return `lo` |
| `x > hi` in `Clamp` | `>` → `>=` | Survived (equivalent) | When `x == hi`, both return `hi` |
| `age >= 18` in `IsAdult` | `>=` → `>` | Survived (gap in the tests) | Exactly 18 is not tested |
| `total >= 10000` in `Discount` | `>=` → `>` | Killed | Exactly 10000 yen is tested |

The two in `Clamp` are equivalent mutants, which no test can detect. They are kept as examples of equivalent mutants (gomutator finds only a few kinds of equivalent mutants from the code, such as those of `if x < lo { x = lo }`, and not these with a `return`, so it runs them. It counts all equivalent mutants as Survived).

## Expected results for other mutations

Besides the replacements of comparison operators (ROR, 20 mutants), there are the following 14, for a total of 34. There are no statements that statement deletion (STMT) applies to, no conditions of `for`, no assignment operators (such as `+=`), and no logical operators (LOR) or `!` (NOT).

| Place | Mutation | Expected | Reason |
|---|---|---|---|
| `if x < lo` in `Clamp` | condition → true | Killed | `Clamp(5, 0, 10)` becomes 0 |
| `if x < lo` in `Clamp` | condition → false | Killed | `Clamp(-5, 0, 10)` becomes -5 |
| `if x > hi` in `Clamp` | condition → true | Killed | `Clamp(5, 0, 10)` becomes 10 |
| `if x > hi` in `Clamp` | condition → false | Killed | `Clamp(15, 0, 10)` becomes 15 |
| `if total >= 10000` in `Discount` | condition → true | Killed | `Discount(9999)` becomes 9000 |
| `if total >= 10000` in `Discount` | condition → false | Killed | `Discount(10000)` becomes 10000 |
| `return lo` in `Clamp` | zero value | Survived (gap in the tests) | The tests always pass 0 as `lo`, so returning 0 makes no difference |
| `return hi` in `Clamp` | zero value | Killed | `Clamp(15, 0, 10)` becomes 0 |
| `return x` in `Clamp` | zero value | Killed | `Clamp(5, 0, 10)` becomes 0 |
| `return age >= 18` in `IsAdult` | zero value | Killed | `IsAdult(20)` becomes false |
| `return total - total/10` in `Discount` | zero value | Killed | `Discount(10000)` becomes 0 |
| `return total` in `Discount` | zero value | Killed | `Discount(9999)` becomes 0 |
| `total - total/10` in `Discount` | `-` → `+` | Killed | `Discount(10000)` becomes 11000 |
| `total/10` in `Discount` | `/` → `*` | Killed | `Discount(10000)` becomes -90000 |

In total, 4 mutants are Survived (3 of ROR and `return lo`), and the rest are Killed.
