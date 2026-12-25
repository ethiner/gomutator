# gomutator

A diff-driven mutation testing tool for Go. Before you start working, read "How mutants are evaluated" in README.md and the package comments (mostly in `doc.go`) of the packages you are going to change.

## Commands

- Build: `go build ./...`
- Checks (lint and all tests, the same as CI): `go run ./tools/check`. Run it before you commit.
- Lint only: `go run ./tools/check -lint`
- Lint and the tests of some packages: `go run ./tools/check ./internal/runner`
- Benchmark of two revisions on gin and chi: `go run ./tools/bench` (by hand, not in CI; commit first; takes more than half an hour; on Windows, run it in WSL). To try it: `go run ./tools/bench --targets sample`
- Sample target: `cd testdata/sample && go test ./...` (a separate module)

## Rules

- Write comments, documents, CLI messages, commit messages, and PRs in English.
- Depend only on the standard library and golang.org/x/tools. If you add anything else, give the reason in the commit message and the PR.
- Never modify the source files of the target project. Pass changes through an overlay.
- The development machine runs Windows. Do not assume Unix for paths, `.exe`, or terminating processes.
- Check the license before reusing code from another tool (mutest has no license file).
