# Embedded runtimes

This directory holds what the host embeds to run particles:

  - `runtimes/js/` — the JS runtime build: QuickJS via wasm-rquickjs
    (`runtime.wasm.zst`)
  - `runtimes/python/` — the newest Python runtime build: CPython, as
    the modules a particle's native libraries link with (`engine/`:
    main.wasm, libpython3.X.so, libc.so, libffi.so, wasi-emulated-*,
    and `engine.json`, which lists them), the stdlib (`stdlib.zip`) and
    the runtime's bootstrap (`bootstrap.zip`)
  - `particle-link.wasm.zst`, which links a Python engine with a
    particle's native libraries: `prepare` at `particle build`, `link`
    when the runtime first runs the particle (see
    runtime/python_engine.go)

Each runtime build has a `runtime.json` naming its kind, version, build
number and host API; runtime/runtimes.go describes the layout. Other
builds — older Python versions, newer builds of a version — are
installed with `particle runtime install` from the signed runtime index
(see RELEASING-RUNTIMES.md), and are used in place of these when newer.

Every runtime also implements `particle:runtime/manifest.get-manifest`
(the build pipeline's Phase 5 — no separate introspect component).

The artifacts are committed so a fresh `go build` / `go install`
produces a working binary without first provisioning the
wasm-rquickjs / wasi-sdk / CPython toolchains.

To rebuild them from source (after a runtime source change), run
`go generate ./runtime/` — or `make runtime-embed` — from the repo
root. Commit the regenerated files alongside the source change.
