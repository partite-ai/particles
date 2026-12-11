# Embedded runtime wasms

This directory holds the two engines the host can instantiate per
particle, picked by the manifest's `runtime` field, each zstd-compressed:

  - `particle-js-runtime.wasm` — QuickJS via wasm-rquickjs
  - `python-engine/` — CPython, as the modules a particle's native
    libraries link with (main.wasm, libpython3.15.so, libc.so, libffi.so,
    wasi-emulated-*) and `engine.json`, which lists them

and `particle-link.wasm`, which links the Python engine with a
particle's native libraries: `prepare` at `particle build`, `link` when
the runtime first runs the particle (see runtime/python_engine.go). The
Python stdlib and the runtime's bootstrap are the two zips.

Both engines also implement `particle:runtime/manifest.get-manifest`
(the build pipeline's Phase 5 — no separate introspect component).

The artifacts are committed so a fresh `go build` / `go install`
produces a working binary without first provisioning the
wasm-rquickjs / wasi-sdk / CPython toolchains.

To rebuild them from source (after a runtime source change), run
`go generate ./runtime/` — or `make runtime-embed` — from the repo
root. Commit the regenerated files alongside the source change.
