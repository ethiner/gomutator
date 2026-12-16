// Package coverage measures per-test coverage and finds the tests that cover each mutant.
//
// With the standard toolchain, the only way to get per-test coverage is to run one test at a time.
// The binary is built only once with go test -c -cover -covermode=set -coverpkg=..., and then each
// test listed by -test.list is run with -test.run=^Name$ -test.coverprofile. After all
// measurements, each test that failed is run alone once more, and if it passes, the coverage and
// time of that run are used (Map.Retried). A test that fails again goes to Map.Failed. What such a
// test covers when all tests run together is found by counting how often each block is executed with
// and without it, with a second binary built with -covermode=atomic (failedBlocks).
//
// The coverage binary is built from the original, untransformed sources and is separate from the
// switch binary, because go test -cover does not apply the overlay to the non-test files of the
// packages being measured.
package coverage
