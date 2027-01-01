# gomutator

A diff-driven mutation testing tool for Go. Before you start working, read "How It Works" in README.md and the package comments (mostly in `doc.go`) of the packages you are going to change.

## Commands

- Build: `go build ./...`
- Checks (lint and all tests, the same as CI): `go run ./tools/check`. Run it before you commit.
- Lint only: `go run ./tools/check -lint`
- Lint and the tests of some packages: `go run ./tools/check ./internal/runner`
- The linters are in `.golangci.yml` and the version of golangci-lint is in `.golangci-lint-version`. `tools/check` installs it if needed. To silence a finding, use `//nolint:<linter> // <reason>`.
- Benchmark of two revisions on gin and chi: `go run ./tools/bench` (by hand, not in CI; commit first; takes more than half an hour; on Windows, run it in WSL). To try it: `go run ./tools/bench --targets sample`
- Sample target: `cd testdata/sample && go test ./...` (a separate module)
- Model check of the reuse of cached results (needs Java): `go run ./tools/modelcheck`. Run it when you change `internal/cache` or how `internal/runner` reuses previous results, and follow `.agents/skills/verify-cache-soundness/SKILL.md`.

## Rules

- Write comments, documents, CLI messages, commit messages, and PRs in English.
- Depend only on the standard library, golang.org/x/tools, and go.yaml.in/yaml/v3 (for the configuration file). If you add anything else, give the reason in the commit message and the PR.
- Never modify the source files of the target project. Pass changes through an overlay.
- The development machine runs Windows. Do not assume Unix for paths, `.exe`, or terminating processes.
- Check the license before reusing code from another tool (mutest has no license file).
