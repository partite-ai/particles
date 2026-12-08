// Package compcache compiles components, keeping their compiled code in
// a directory so that later processes load it instead of compiling
// again: compiling a language runtime takes seconds, loading its
// compiled code milliseconds.
//
// Entries are named by a hash of the wasm and the engine's artifact
// version, so builds of gotime whose artifacts differ keep theirs apart.
// An entry that doesn't load is compiled again and replaced. The
// directory is trusted: its entries are loaded as native code.
//
// It is not gotime's own cache (gotime.WithCache) because it keys an
// embedded component by its compressed bytes (see [CompileKeyed]): a
// process that finds the compiled code doesn't decompress the wasm.
package compcache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"

	"github.com/mpoindexter/gotime"
	"github.com/mpoindexter/gotime/component"
)

// Compile compiles wasm for e, through the cache in dir. An empty dir
// compiles without a cache.
func Compile(e *gotime.Engine, dir string, wasm []byte) (*component.Component, error) {
	return CompileKeyed(e, dir, wasm, func() ([]byte, error) { return wasm, nil })
}

// CompileKeyed compiles the wasm load returns for e, through the cache
// in dir. key identifies the wasm (its hash names the entry): load is
// called only if there is no usable entry, so a caller holding the wasm
// compressed can key it by the compressed bytes and skip decompressing
// it. An empty dir compiles without a cache.
func CompileKeyed(e *gotime.Engine, dir string, key []byte, load func() ([]byte, error)) (*component.Component, error) {
	if dir == "" {
		wasm, err := load()
		if err != nil {
			return nil, err
		}
		return component.Compile(e, wasm)
	}
	path := entry(dir, key, "-"+e.ArtifactVersion()+".cwasm")
	if b, err := os.ReadFile(path); err == nil {
		if c, err := component.Deserialize(e, b); err == nil {
			return c, nil
		}
	}
	wasm, err := load()
	if err != nil {
		return nil, err
	}
	b, err := component.Precompile(e, wasm)
	if err != nil {
		return nil, err
	}
	// The cache is best-effort: failing to write it costs the next
	// process a compile, not this one its component.
	_ = writeFile(dir, path, b)
	return component.Deserialize(e, b)
}

// CompileModule compiles the core module load returns for e, through the
// cache in dir. key identifies the module, as in [CompileKeyed]. An
// empty dir compiles without a cache.
func CompileModule(e *gotime.Engine, dir string, key []byte, load func() ([]byte, error)) (*gotime.Module, error) {
	if dir == "" {
		wasm, err := load()
		if err != nil {
			return nil, err
		}
		return e.CompileModule(wasm)
	}
	path := entry(dir, key, "-"+e.ArtifactVersion()+".module.cwasm")
	if b, err := os.ReadFile(path); err == nil {
		if m, err := e.DeserializeModule(b); err == nil {
			return m, nil
		}
	}
	wasm, err := load()
	if err != nil {
		return nil, err
	}
	b, err := e.Precompile(wasm)
	if err != nil {
		return nil, err
	}
	_ = writeFile(dir, path, b)
	return e.DeserializeModule(b)
}

// Get returns the entry for key with the given suffix, written by Put,
// or false if there is none.
func Get(dir string, key []byte, suffix string) ([]byte, bool) {
	if dir == "" {
		return nil, false
	}
	b, err := os.ReadFile(entry(dir, key, suffix))
	return b, err == nil
}

// Put keeps b as the entry for key with the given suffix, for Get. It
// is best-effort: an entry that can't be written is left out.
func Put(dir string, key []byte, suffix string, b []byte) {
	if dir != "" {
		_ = writeFile(dir, entry(dir, key, suffix), b)
	}
}

// entry is the path of the entry for key: named by its hash, with
// suffix.
func entry(dir string, key []byte, suffix string) string {
	sum := sha256.Sum256(key)
	return filepath.Join(dir, hex.EncodeToString(sum[:])+suffix)
}

// writeFile writes path atomically: through a temporary file renamed
// into place, so a concurrent reader never sees part of an entry.
func writeFile(dir, path string, b []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(f.Name(), path)
	}
	if werr != nil {
		os.Remove(f.Name())
	}
	return werr
}
