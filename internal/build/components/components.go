// Package components runs the build pipeline's WASM-backed phases on
// watigo. It owns the lifecycle of the build-time wasm
// components — deno-npm.wasm, pip-resolve.wasm, and TypeScript's tsc.wasm
// — and exposes a narrow Go API the build orchestrator drives directly:
// TypeCheck, ResolveAndFetch, PipResolveAndFetch, ExtractManifest.
//
// Component loads are lazy: each per-phase wasm goes through embed-
// FS read → zstd decompress → compile (or load from the cache) only on
// first use. A `particle build` for JS never pays the price of
// pip-resolve / python-runtime; a `particle build --component foo`
// pays for neither typecheck nor deno-npm.
//
// Manifest extraction goes through the runtime's
// particle:runtime/manifest export (see ExtractManifest, which
// delegates to runtime.Runtime.IntrospectParticle); the build wasms
// embedded here cover only the npm/pip/typecheck phases.
//
// The type check runs TypeScript's own compiler, tsc.wasm, as a WASI
// preview 1 core module (see TypeCheck and package wasip1).
//
// The wasm artifacts are baked into the binary via go:embed (see
// embed/). Run `go generate ./internal/build/components/` (or `make embed`
// from the repo root) to populate that directory before the first
// build.
package components

//go:generate make -C ../../.. embed

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi"

	"github.com/partite-ai/particles/credentials"
	gen_logging "github.com/partite-ai/particles/internal/bindings/wasi/logging/logging"
	"github.com/partite-ai/particles/internal/embedzstd"
	"github.com/partite-ai/particles/internal/wasip1"
	"github.com/partite-ai/particles/runtime"
)

// Options configure a Components value at construction time.
type Options struct {
	// CacheDir is the directory compiled code is kept in: the build
	// components and language runtimes, compiled once, load from it
	// in milliseconds in later processes. Empty compiles in every
	// process, which takes seconds per component. The CLI uses a
	// directory in the user cache dir. The directory is trusted:
	// what's in it runs as native code.
	CacheDir string

	// RuntimesDir is where language runtime builds are installed (see
	// runtime.Config.RuntimesDir). A particle is built with the newest
	// runtime of its language found there or embedded.
	RuntimesDir string
}

// embeddedWasm holds the three build-pipeline wasms baked into the
// binary at compile time. The wasms are committed under embed/ so a
// fresh `go build` produces a working binary without the Rust + npm +
// wasm-rquickjs toolchain on hand; `make embed` (driven by the
// //go:generate directive above) regenerates them after a component
// source change.
//
// `all:embed` is used so the directive succeeds even if the .wasm
// files are absent (e.g., someone wiped them locally) — the phase
// reports a clear error at runtime in that case.
//
//go:embed all:embed
var embeddedWasm embed.FS

// Embedded paths point at zstd-compressed .wasm.zst artifacts —
// tools/embedcompress writes them, internal/embedzstd reads them.
const (
	embeddedDenoNpm        = "embed/deno-npm.wasm.zst"
	embeddedPipResolve     = "embed/pip-resolve.wasm.zst"
	embeddedTSC            = "embed/tsc.wasm.zst"
	embeddedTypecheckTypes = "embed/typecheck-types.json.zst"
)

// Components owns the lifecycle of the wasm engine + lazy-loaded
// per-phase components + the runtime. Construct with New, drive via
// the TypeCheck / ResolveAndFetch / PipResolveAndFetch /
// ExtractManifest methods, Close when done.
type Components struct {
	engine   *watigo.Engine
	cacheDir string

	// linker defines what the phase components import: WASI, and a
	// wasi:logging that discards.
	linker *component.Linker

	// Lazy per-phase wasm components. Each compiles on first use;
	// phases that aren't reached during a given invocation never pay
	// for it.
	denoNpm    phase
	pipResolve phase

	// The typecheck phase: tsc.wasm, TypeScript 7's compiler built for
	// WASI preview 1 (see the Makefile's typecheck target), a core
	// module that wasip1 links; and the declarations served beside the
	// source (typecheck-types.json, decoded once).
	tsc       *embedzstd.LazyModule
	wasip1    *watigo.Linker
	typesOnce sync.Once
	types     map[string]string
	typesErr  error

	// runtime serves manifest extraction. Constructing it is cheap
	// because its language runtimes are lazy too.
	runtime *runtime.Runtime
}

// phase is a build-time component: compiled and resolved against the
// linker on first use.
type phase struct {
	comp *embedzstd.LazyComponent
	once sync.Once
	pre  *component.InstancePre
	err  error
}

// New constructs a Components value with default options (no
// compilation cache). Equivalent to NewWithOptions(ctx, Options{}).
func New(ctx context.Context) (*Components, error) {
	return NewWithOptions(ctx, Options{})
}

// NewWithOptions constructs a Components value with the given options:
// an engine, each per-phase wasm's lazy cell, and the runtime. No wasm
// is compiled here — the first call to TypeCheck / ResolveAndFetch /
// PipResolveAndFetch / ExtractManifest pays for the wasms it touches
// (and writes their compiled forms to the cache, if configured).
func NewWithOptions(_ context.Context, opts Options) (*Components, error) {
	// Parallel compilation matters for tsc.wasm (34 MB): its first
	// compile, before the cache has it, is otherwise single-threaded.
	e, err := watigo.NewEngine(watigo.WithParallelCompilation(0))
	if err != nil {
		return nil, fmt.Errorf("components: new engine: %w", err)
	}
	l := component.NewLinker(e)
	err = errors.Join(
		wasi.Define(l),
		gen_logging.Define(l, func(*watigo.Store) gen_logging.Impl { return discardLog{} }),
	)
	if err != nil {
		l.Close()
		return nil, fmt.Errorf("components: define imports: %w", err)
	}
	core := watigo.NewLinker()
	if err := wasip1.Define(core); err != nil {
		l.Close()
		return nil, fmt.Errorf("components: define imports: %w", err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      e,
		CacheDir:    opts.CacheDir,
		RuntimesDir: opts.RuntimesDir,
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		l.Close()
		return nil, fmt.Errorf("components: build runtime: %w", err)
	}
	return &Components{
		engine:     e,
		cacheDir:   opts.CacheDir,
		linker:     l,
		denoNpm:    phase{comp: embedzstd.NewLazyComponent(embeddedDenoNpm)},
		pipResolve: phase{comp: embedzstd.NewLazyComponent(embeddedPipResolve)},
		tsc:        embedzstd.NewLazyModule(embeddedTSC),
		wasip1:     core,
		runtime:    rt,
	}, nil
}

// Close releases the compiled components and the runtime. Safe to call
// multiple times.
func (c *Components) Close(_ context.Context) error {
	if c.linker == nil {
		return nil
	}
	errs := []error{c.runtime.Close()}
	errs = append(errs, c.tsc.Close())
	for _, p := range []*phase{&c.denoNpm, &c.pipResolve} {
		p.once.Do(func() { p.err = errors.New("components: closed") })
		if p.pre != nil {
			errs = append(errs, p.pre.Close())
		}
		errs = append(errs, p.comp.Close())
	}
	errs = append(errs, c.linker.Close())
	c.linker = nil
	return errors.Join(errs...)
}

// instantiate instantiates the phase's component in a new store whose
// WASI is cfg's, compiling the component on first use. The caller
// closes the store, which releases the instance.
//
// A phase that sets no HTTPClient gets the host's network
// (http.DefaultClient): the resolvers fetch from package registries.
func (c *Components) instantiate(ctx context.Context, p *phase, cfg wasi.Config, stderr *bytes.Buffer, label string) (*watigo.Store, *component.Instance, error) {
	p.once.Do(func() {
		comp, err := p.comp.Get(embeddedWasm, c.engine, c.cacheDir)
		if err != nil {
			p.err = fmt.Errorf("components: embedded component missing — run `go generate ./internal/build/components/` (or `make embed`) to build it: %w", err)
			return
		}
		p.pre, p.err = c.linker.InstantiatePre(comp)
	})
	if p.err != nil {
		return nil, nil, p.err
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	cfg.Stderr = stderr
	s := watigo.NewStore(c.engine, wasi.WithConfig(cfg))
	inst, err := p.pre.Instantiate(ctx, s)
	if err != nil {
		s.Close()
		return nil, nil, withStderr(err, stderr, "instantiate "+label)
	}
	return s, inst, nil
}

// discardLog is the build phases' wasi:logging: their log output
// isn't wanted.
type discardLog struct{}

func (discardLog) Log(context.Context, gen_logging.Level, string, string) {}
