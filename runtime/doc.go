// This file holds the runtime package's //go:generate directive.
// Package documentation lives in runtime.go.
//
// It builds the runtime wasms (`make -C ../ runtime-embed`):
// particle-js-runtime.wasm (wasm-rquickjs), the Python engine's
// modules in python-engine/ (CPython) and particle-link.wasm, which
// links them with a particle's native libraries; a fresh checkout
// running this populates runtime/embed/ so the //go:embed in
// runtime.go picks them up. The Go bindings for what they import and export are
// generated in internal/bindings.
//
//go:generate make -C ../ runtime-embed

package runtime
