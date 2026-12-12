# Embedded build-pipeline wasms

This directory holds the WASM the build pipeline embeds:

- `deno-npm.wasm` — Phase 2 npm dep resolver
- `pip-resolve.wasm` — Python dependency resolver
- `tsc.wasm` — Phase 3 TypeScript checker: TypeScript 7's command-line
  compiler, built from its source for WASI preview 1
- `typecheck-types.json` — the declarations served to it

The artifacts are committed so a fresh `go build` / `go install`
produces a working binary without first provisioning the Rust and npm
toolchains.

To rebuild them from source (after a component source change), run
`go generate ./internal/build/components/` — or `make embed` — from the
repo root. Commit the regenerated files alongside the source change.
