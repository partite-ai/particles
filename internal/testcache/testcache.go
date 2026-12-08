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
