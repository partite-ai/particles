// Package runtime hosts the particle JS runtime — the QuickJS-based
// WASM component that executes a particle's tool handlers.
//
// A [Runtime] owns the shared host-side state: the watigo engine,
// the compiled language runtimes, the linker that defines what
// particles import, and the credentials Manager. Per-particle state
// — which Store backs the credentials and kv host shims, who
// handles outbound HTTP, where log lines land — is passed at
// [Runtime.NewParticle] time, the Stores as positional parameters
// and the optional knobs as [ParticleOption]s.
//
// Capability checks are enforced per-particle: the build phase
// (internal/importscan) already rejects particles whose source
// imports a particle:* capability they don't declare in their
// manifest, and NewParticle additionally requires the host to
// pass non-nil Store views for both credentials and kv.
//
// The runtime.wasm artifact is embedded into the binary at compile
// time; see runtime/embed and the //go:generate directive in
// doc.go.
package runtime

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi"

	"github.com/partite-ai/particles/credentials"
	"github.com/partite-ai/particles/internal/compcache"
	"github.com/partite-ai/particles/internal/embedzstd"
)

// HTTPDoer is the interface the runtime accepts for handling a
// particle's outbound HTTP requests. *http.Client satisfies it
// (its `Do` method matches), as does any custom transport the
// host wants to inject — useful for stubbing in tests,
// inspecting / mutating requests, or routing through a proxy.
type HTTPDoer = wasi.HTTPDoer

//go:embed all:embed
var embeddedRuntime embed.FS

// jsRuntimeFile is the JS runtime's component in a JS runtime build: a
// zstd-compressed .wasm.zst — tools/embedcompress writes it,
// internal/embedzstd reads it. Compression cuts the binary's wasm
// footprint by ~60%.
const jsRuntimeFile = "runtime.wasm.zst"

// Config configures a [Runtime] — the shared, process-wide host
// state. Per-particle wiring (Stores, HTTP client, log sink) is
// passed at [Runtime.NewParticle] time.
type Config struct {
	// Engine compiles and runs particles. Required.
	Engine *watigo.Engine

	// CacheDir is the directory compiled code is kept in: the
	// language runtimes and wasm particles, compiled once, load from
	// it in milliseconds in later processes. Empty compiles in every
	// process, which takes seconds per language runtime. The
	// directory is trusted: what's in it runs as native code.
	CacheDir string

	// Credentials serves the credential, oauth, and signing
	// capabilities. Required — the runtimes import those
	// interfaces unconditionally, and they must be satisfied at
	// instantiation. Per-particle Stores are passed as the
	// credStore argument to [Runtime.NewParticle].
	Credentials *credentials.Manager

	// RuntimesDir is where runtime builds are installed (see
	// [Installer]). A particle runs on the newest build of its runtime
	// found there or embedded in the binary. Empty uses only the
	// embedded runtimes.
	RuntimesDir string

	// MemoryLimit caps the linear memory each particle may use, in
	// bytes, across all of its memories. Zero is watigo's default,
	// watigo.DefaultMemoryBytes (4 GiB). A particle that would grow
	// past it sees the growth fail, which its language runtime
	// reports as running out of memory.
	MemoryLimit uint64
}

// Runtime is the entry point: hosts construct one per engine and
// credentials Manager and spin Particles off of it.
//
// One Runtime carries lazy handles to the two language runtimes — the
// JS runtime (QuickJS via wasm-rquickjs) and the Python runtime
// (CPython, linked with each particle's native libraries) — plus
// on-demand loading for native-WASM particles. Each language runtime
// is compiled (or loaded from [Config.CacheDir]) only when the first
// particle of that kind is built or instantiated. Per-particle state lives entirely in the
// [Particle] handle.
type Runtime struct {
	cfg    Config
	linker *component.Linker
	python *pythonEngine

	mu     sync.Mutex
	closed bool
	builds map[string]*loadedBuild // runtime builds opened, by RuntimeBuild.key
	js     map[string]*image       // JS runtimes, by RuntimeBuild.key
}

// loadedBuild is a runtime build's files, open while the Runtime is.
type loadedBuild struct {
	build RuntimeBuild
	fs    fs.FS
	close func() error
}

// loadBuild opens b's files, once per Runtime.
func (r *Runtime) loadBuild(b RuntimeBuild) (*loadedBuild, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("runtime: closed")
	}
	if lb := r.builds[b.key()]; lb != nil {
		return lb, nil
	}
	fsys, closer, err := openRuntimeBuild(b)
	if err != nil {
		return nil, err
	}
	lb := &loadedBuild{build: b, fs: fsys, close: closer}
	r.builds[b.key()] = lb
	return lb, nil
}

// image is a language runtime: its component, compiled and resolved
// against the runtime's linker on first use.
type image struct {
	fs   fs.FS // the runtime build
	comp *embedzstd.LazyComponent
	once sync.Once
	pre  *component.InstancePre
	err  error
}

// jsImage returns the JS runtime of build lb.
func (r *Runtime) jsImage(lb *loadedBuild) *image {
	r.mu.Lock()
	defer r.mu.Unlock()
	img := r.js[lb.build.key()]
	if img == nil {
		img = &image{fs: lb.fs, comp: embedzstd.NewLazyComponent(jsRuntimeFile)}
		r.js[lb.build.key()] = img
	}
	return img
}

// instancePre returns the image ready to instantiate, compiling it on
// the first call.
func (r *Runtime) instancePre(img *image) (*component.InstancePre, error) {
	img.once.Do(func() {
		comp, err := img.comp.Get(img.fs, r.cfg.Engine, r.cfg.CacheDir)
		if err != nil {
			img.err = err
			return
		}
		img.pre, img.err = r.linker.InstantiatePre(comp)
	})
	return img.pre, img.err
}

// preloadedInstancePre returns the shared language runtime spec names,
// ready to instantiate a particle in particleFS: for Python, the engine
// linked with the particle's native libraries. It returns the build it
// chose too. Returns a nil InstancePre for RuntimeWasm, whose particles
// bring their own component (see [Runtime.loadWasmComponent]).
func (r *Runtime) preloadedInstancePre(ctx context.Context, spec RuntimeSpec, particleFS fs.FS) (*component.InstancePre, *loadedBuild, error) {
	switch spec.Kind() {
	case RuntimeWasm:
		return nil, nil, nil // not preloaded — loadWasmComponent handles this kind
	case RuntimeJS, RuntimePython:
	default:
		return nil, nil, fmt.Errorf("runtime: unknown runtime kind %q", spec.Kind())
	}
	b, err := r.ResolveRuntime(spec)
	if err != nil {
		return nil, nil, err
	}
	lb, err := r.loadBuild(b)
	if err != nil {
		return nil, nil, err
	}
	switch spec.Kind() {
	case RuntimeJS:
		pre, err := r.instancePre(r.jsImage(lb))
		if err != nil {
			return nil, nil, fmt.Errorf("runtime: load the JS runtime (%s): %w", b, err)
		}
		return pre, lb, nil
	default:
		pre, err := r.python.instancePre(ctx, r.linker, r.python.build(lb), particleFS)
		if err != nil {
			return nil, nil, fmt.Errorf("runtime: load the Python runtime (%s): %w", b, err)
		}
		return pre, lb, nil
	}
}

// loadWasmComponent reads `particle.wasm` from the artifact FS,
// compiles it (through the cache) and resolves it against the
// runtime's linker. Used for RuntimeWasm particles where the artifact
// IS the runtime — no shared image, the author's component implements
// particle:runtime directly. The caller owns both results.
func (r *Runtime) loadWasmComponent(particleFS fs.FS) (*component.Component, *component.InstancePre, error) {
	data, err := fs.ReadFile(particleFS, "particle.wasm")
	if err != nil {
		return nil, nil, fmt.Errorf("read particle.wasm: %w", err)
	}
	comp, err := compcache.Compile(r.cfg.Engine, r.cfg.CacheDir, data)
	if err != nil {
		return nil, nil, fmt.Errorf("load particle.wasm: %w", err)
	}
	pre, err := r.linker.InstantiatePre(comp)
	if err != nil {
		comp.Close()
		return nil, nil, fmt.Errorf("link particle.wasm: %w", err)
	}
	return comp, pre, nil
}

// New constructs a Runtime. Validates the required dependencies so
// a missing Manager produces an error here rather than at the first
// NewParticle call. No language runtime is compiled at this point —
// the JS and Python runtimes are lazy.
func New(cfg Config) (*Runtime, error) {
	if cfg.Engine == nil {
		return nil, errors.New("runtime: New: Engine is required")
	}
	if cfg.Credentials == nil {
		return nil, errors.New("runtime: New: Credentials manager is required")
	}
	linker, err := newLinker(cfg.Engine)
	if err != nil {
		return nil, fmt.Errorf("runtime: New: define host imports: %w", err)
	}
	return &Runtime{
		cfg:    cfg,
		linker: linker,
		python: newPythonEngine(cfg.Engine, cfg.CacheDir),
		builds: map[string]*loadedBuild{},
		js:     map[string]*image{},
	}, nil
}

// Close releases the runtime's compiled language runtimes and linker.
// Particles already made keep working until each is closed.
func (r *Runtime) Close() error {
	var errs []error
	r.mu.Lock()
	r.closed = true
	for _, img := range r.js {
		img.once.Do(func() { img.err = errors.New("runtime: closed") })
		if img.pre != nil {
			errs = append(errs, img.pre.Close())
		}
		errs = append(errs, img.comp.Close())
	}
	r.js = nil
	builds := r.builds
	r.builds = nil
	r.mu.Unlock()
	errs = append(errs, r.python.close(), r.linker.Close())
	for _, lb := range builds {
		errs = append(errs, lb.close())
	}
	return errors.Join(errs...)
}

// stderrSinkBytes returns whatever the runtime's wasi-cli/stderr
// captured, formatted for inclusion in error messages. Used by the
// adapter wrappers when a wasm trap surfaces — without the captured
// stderr the user sees only "wasm error: unreachable".
func stderrSinkBytes(buf *stderrTail) string {
	if buf == nil {
		return ""
	}
	s := buf.String()
	return strings.TrimRight(s, "\n")
}
