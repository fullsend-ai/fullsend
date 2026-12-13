---
title: Single-File Verification
---

# Single-File Verification

These commands lint or type-check one changed file without running the full
suite. Use them while editing. They do not replace `make lint` (stage first)
or `make go-test` before you commit.

## Go

Vet the package that contains the file:

```bash
go vet ./path/to/pkg/
```

`go vet ./path/to/file.go` works only for single-file packages such as
`cmd/fullsend/main.go`. In a multi-file package, Go builds a package from that
one file alone and reports undefined symbols from its siblings.

`internal/mint/`, `internal/mintcore/`, `cmd/mint/`, and `cmd/mint-wasm/` are
separate Go modules. A path into one of them from the repo root does not vet it.
`cd` into the module root first, for example
`(cd internal/mintcore && go vet ./)`.

## Python

Pinned to the same versions and flags as `make check` and the pre-commit hook:

```bash
uvx ruff@0.15.7 check path/to/file.py
uvx ty@0.0.109 check --ignore import-not-found --ignore missing-attribute --ignore missing-union-attribute path/to/file.py
```

## TypeScript

```bash
npx tsc --noEmit path/to/file.ts
```

When you pass a file path, `tsc` ignores the nearest `tsconfig.json`. To check
with the Cloudflare Worker's project settings, run `npm run typecheck` in
`internal/dispatch/cf/workersrc/`.
