// Package cache は、前回の結果をスナップショットとして保存し、再利用できるかを判定します。
//
// 再利用の条件:
//   - Killed: ScopeHash が同じで、前回 kill したテストが残っていて変わっていない
//   - Survived: ScopeHash と、通るテストの集合とその内容が同じ
//   - NoCoverage: ScopeHash が同じで、今回も通るテストがない
//
// Go のバージョン、go.mod と go.sum、gomutator のバージョン、mutator の種類が変わったら、
// すべて無効にします。保存先は対象プロジェクトの .gomutator/ です。
package cache
