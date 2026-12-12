package embedzstd

import (
	"fmt"
	"io/fs"
	"sync"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"

	"github.com/partite-ai/particles/internal/compcache"
)

// LazyComponent wraps FS lookup → zstd decompression →
// compilation in a [sync.Once] cell. Construction just records the
// path; the first Get call does the heavy work. Subsequent calls
// return the cached result with no work.
//
// Used by `runtime` and `internal/build/components` to skip loading
// components a particular invocation never touches — e.g. a JS
// `particle build` doesn't need particle-link, a
// `particle run` doesn't need any of the build-time wasms.
//
// Compiling goes through [compcache]: with a cache directory, a
// process that finds the compiled code there loads it in milliseconds
// without even decompressing the wasm.
type LazyComponent struct {
	path string
	once sync.Once
	comp *component.Component
	err  error
}

// NewLazyComponent returns a [LazyComponent] that will load `path`
// (a zstd-compressed wasm) from `fs` on first Get. `fs` is the embed
// FS the caller passes to every Get — it's not stored here because
// embed.FS values are cheap and the calling package's go:embed
// directive owns its lifetime.
func NewLazyComponent(path string) *LazyComponent {
	return &LazyComponent{path: path}
}

// Get returns the compiled component. The first call compiles it for
// e, through the cache in cacheDir ("" for none); later calls return
// the same component. Concurrent callers see consistent results via
// sync.Once.
//
// `fs`, `e` and `cacheDir` must be the same on every call — they're
// arguments rather than fields so callers don't have to maintain a
// circular reference between Components and its lazy cells.
func (lc *LazyComponent) Get(fsys fs.FS, e *watigo.Engine, cacheDir string) (*component.Component, error) {
	lc.once.Do(func() {
		compressed, err := fs.ReadFile(fsys, lc.path)
		if err != nil {
			lc.err = fmt.Errorf("read %s: %w", lc.path, err)
			return
		}
		comp, err := compcache.CompileKeyed(e, cacheDir, compressed, func() ([]byte, error) {
			return Read(fsys, lc.path)
		})
		if err != nil {
			lc.err = fmt.Errorf("load %s: %w", lc.path, err)
			return
		}
		lc.comp = comp
	})
	return lc.comp, lc.err
}

// Close releases the component, if Get compiled one; Get then fails.
func (lc *LazyComponent) Close() error {
	lc.once.Do(func() { lc.err = fmt.Errorf("load %s: closed", lc.path) })
	if lc.comp == nil {
		return nil
	}
	c := lc.comp
	lc.comp, lc.err = nil, fmt.Errorf("load %s: closed", lc.path)
	return c.Close()
}

// LazyModule is [LazyComponent] for a core module: FS lookup → zstd
// decompression → compilation in a [sync.Once] cell, through
// [compcache] like a component.
type LazyModule struct {
	path string
	once sync.Once
	mod  *watigo.Module
	err  error
}

// NewLazyModule returns a [LazyModule] that will load `path` (a
// zstd-compressed core wasm module) on first Get.
func NewLazyModule(path string) *LazyModule {
	return &LazyModule{path: path}
}

// Get returns the compiled module, compiling it on the first call as
// [LazyComponent.Get] does.
func (lm *LazyModule) Get(fsys fs.FS, e *watigo.Engine, cacheDir string) (*watigo.Module, error) {
	lm.once.Do(func() {
		compressed, err := fs.ReadFile(fsys, lm.path)
		if err != nil {
			lm.err = fmt.Errorf("read %s: %w", lm.path, err)
			return
		}
		mod, err := compcache.CompileModule(e, cacheDir, compressed, func() ([]byte, error) {
			return Read(fsys, lm.path)
		})
		if err != nil {
			lm.err = fmt.Errorf("load %s: %w", lm.path, err)
			return
		}
		lm.mod = mod
	})
	return lm.mod, lm.err
}

// Close releases the module, if Get compiled one; Get then fails.
func (lm *LazyModule) Close() error {
	lm.once.Do(func() { lm.err = fmt.Errorf("load %s: closed", lm.path) })
	if lm.mod == nil {
		return nil
	}
	m := lm.mod
	lm.mod, lm.err = nil, fmt.Errorf("load %s: closed", lm.path)
	return m.Close()
}
