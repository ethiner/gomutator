# sample

gomutator の動作確認用の対象モジュールです。親のモジュールとは別の `go.mod` を持っています。Go は `testdata` 配下を `./...` に含めないので、gomutator 本体の `go test ./...` には影響しません。

```bash
cd testdata/sample
go test ./...
```

## 境界をずらす変異で期待する結果

`<` を `>` に変えるなど、向きを反対にする変異はすべて Killed になるはずです。下の表は、境界を 1 つずらす変異だけを挙げています。

| 場所 | 変異 | 期待 | 理由 |
|---|---|---|---|
| `Clamp` の `x < lo` | `<` → `<=` | Survived(等価) | `x == lo` のとき、どちらも `lo` を返す |
| `Clamp` の `x > hi` | `>` → `>=` | Survived(等価) | `x == hi` のとき、どちらも `hi` を返す |
| `IsAdult` の `age >= 18` | `>=` → `>` | Survived(テストの抜け) | 18 歳ちょうどを試していない |
| `Discount` の `total >= 10000` | `>=` → `>` | Killed | 10000 円ちょうどを試している |

`Clamp` の 2 つは、どんなテストを書いても検出できない等価ミュータントです。等価ミュータントの例として残しています(等価ミュータントを除外する仕組みはなく、Survived として数えます)。

## ほかの変異で期待する結果

比較演算子の置き換え(ROR、20 個)のほかに、次の 14 個ができます。全部で 34 個です。文の削除(STMT)の対象になる文と、`for` の条件と代入演算子(`+=` など)はありません。

| 場所 | 変異 | 期待 | 理由 |
|---|---|---|---|
| `Clamp` の `if x < lo` | 条件を true | Killed | `Clamp(5, 0, 10)` が 0 になる |
| `Clamp` の `if x < lo` | 条件を false | Killed | `Clamp(-5, 0, 10)` が -5 になる |
| `Clamp` の `if x > hi` | 条件を true | Killed | `Clamp(5, 0, 10)` が 10 になる |
| `Clamp` の `if x > hi` | 条件を false | Killed | `Clamp(15, 0, 10)` が 15 になる |
| `Discount` の `if total >= 10000` | 条件を true | Killed | `Discount(9999)` が 9000 になる |
| `Discount` の `if total >= 10000` | 条件を false | Killed | `Discount(10000)` が 10000 になる |
| `Clamp` の `return lo` | ゼロ値 | Survived(テストの抜け) | テストは `lo` にいつも 0 を渡すので、0 を返しても同じ |
| `Clamp` の `return hi` | ゼロ値 | Killed | `Clamp(15, 0, 10)` が 0 になる |
| `Clamp` の `return x` | ゼロ値 | Killed | `Clamp(5, 0, 10)` が 0 になる |
| `IsAdult` の `return age >= 18` | ゼロ値 | Killed | `IsAdult(20)` が false になる |
| `Discount` の `return total - total/10` | ゼロ値 | Killed | `Discount(10000)` が 0 になる |
| `Discount` の `return total` | ゼロ値 | Killed | `Discount(9999)` が 0 になる |
| `Discount` の `total - total/10` | `-` → `+` | Killed | `Discount(10000)` が 11000 になる |
| `Discount` の `total/10` | `/` → `*` | Killed | `Discount(10000)` が -90000 になる |

全体では Survived が 4 個(ROR の 3 個と `return lo`)、ほかは Killed です。
