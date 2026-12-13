// Package testcache gives tests a directory to keep compiled wasm in
// across test runs, so that only the first run after a component
// changes pays seconds to compile it. It is separate from the CLI's
// cache, so tests never touch what the user's particle commands made.
package testcache

import (
	"os"
	"path/filepath"
	"testing"
)

// Dir returns the tests' compiled-wasm cache directory, or "" (no
// cache) if there is no user cache directory.
func Dir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.UserCacheDir()
	if err != nil {
		tb.Logf("no wasm cache for tests: %v", err)
		return ""
	}
	return filepath.Join(dir, "particle", "wasm-test")
}

// WasmExample returns the path of the wasm-example fixture component:
// WASM_EXAMPLE_COMPONENT if set, otherwise where `make wasm-example`
// builds it (under PARTICLE_CACHE, default ~/.cache/particle, as in the
// Makefile). Tests that need it skip when the file is missing.
func WasmExample() string {
	if p := os.Getenv("WASM_EXAMPLE_COMPONENT"); p != "" {
		return p
	}
	cache := os.Getenv("PARTICLE_CACHE")
	if cache == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		cache = filepath.Join(home, ".cache", "particle")
	}
	return filepath.Join(cache, "build", "wasm-example", "wasm32-wasip2", "release", "wasm_example_component.wasm")
}
