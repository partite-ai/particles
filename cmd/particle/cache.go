package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// defaultWasmCacheDir returns the OS-standard user cache dir with a
// `particle/wasm` suffix. The platform-specific path layout follows
// [os.UserCacheDir]:
//
//	Linux:   ~/.cache/particle/wasm
//	macOS:   ~/Library/Caches/particle/wasm
//	Windows: %LocalAppData%\particle\wasm
//
// We use the cache dir (not the config dir where state.db lives)
// because wasm-cache entries are derived artifacts — safe to wipe,
// rebuilt on next use. Mixing them with state.db would invite
// "rm -rf ~/.config/particle" from a user trying to free space and
// accidentally nuking their credential / registry state.
func defaultWasmCacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache dir: %w", err)
	}
	return filepath.Join(dir, "particle", "wasm"), nil
}

// wasmCacheDir returns the directory compiled wasm is kept in —
// [defaultWasmCacheDir], shared by every command, so a runtime
// compiled during `particle build` is reused at run time. A
// process that finds a component's compiled code there loads it in
// milliseconds instead of compiling it for seconds.
//
// All failure modes downgrade to "no cache" via a returned "" — a
// build or run shouldn't fail because a cache dir couldn't be
// created. Caller may log the returned error as a warning.
func wasmCacheDir() (string, error) {
	path, err := defaultWasmCacheDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", fmt.Errorf("create wasm cache dir %s: %w", path, err)
	}
	return path, nil
}
