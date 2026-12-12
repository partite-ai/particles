package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi"

	"github.com/partite-ai/particles/internal/compcache"
	"github.com/partite-ai/particles/internal/embedzstd"
	"github.com/partite-ai/particles/internal/memfs"
)

// The Python engine is not one component but the modules a particle's
// native libraries link with — the runtime's main module, libpython,
// libc and the rest — listed in engine.json, in a Python runtime
// build's engine/ directory. particle-link links them with a
// particle's libraries into a component whose every module is an
// import named by its content (sha256-x<hex>): the wiring. The runtime
// compiles each module once, whichever particles and builds use it,
// and defines it on its linker; a particle's wiring is all that is its
// own.
const (
	pythonEngineDir          = "engine"
	embeddedParticleLinkPath = "embed/particle-link.wasm.zst"

	// librariesPath is where a Python particle's native libraries are
	// listed, as particle-link prepare wrote them at build time. A
	// particle without native libraries has none.
	librariesPath = "_deps/libraries.json"

	// sitePackagesPath is where a Python particle's packages are, in its
	// artifact. The guest sees the artifact at /particle.
	sitePackagesPath = "_deps/site-packages"
)

// pythonEngine links Python particles with the engine of a Python
// runtime build, and keeps what it linked: the modules it defined on
// the runtime's linker, and each particle's wiring, by what it was
// linked from. One serves every Python build.
type pythonEngine struct {
	engine   *watigo.Engine
	cacheDir string

	buildsMu sync.Mutex
	builds   map[string]*pythonBuild // by RuntimeBuild.key

	tool     *embedzstd.LazyComponent // particle-link
	toolOnce sync.Once
	toolPre  *component.InstancePre
	toolCmd  *wasi.Command
	toolLink *component.Linker
	toolErr  error

	mu      sync.Mutex
	closed  bool
	defined map[string]bool          // modules defined on the runtime's linker
	linked  map[string]*linkedWiring // by key (see instancePre)
}

// linkedWiring is a particle's wiring, compiled and resolved.
type linkedWiring struct {
	comp *component.Component
	pre  *component.InstancePre
}

func newPythonEngine(e *watigo.Engine, cacheDir string) *pythonEngine {
	return &pythonEngine{
		engine:   e,
		cacheDir: cacheDir,
		builds:   map[string]*pythonBuild{},
		tool:     embedzstd.NewLazyComponent(embeddedParticleLinkPath),
		defined:  map[string]bool{},
		linked:   map[string]*linkedWiring{},
	}
}

// pythonBuild is a Python runtime build's engine, standard library and
// bootstrap, read from its files on first use.
type pythonBuild struct {
	build RuntimeBuild
	src   fs.FS // the build's files

	loadOnce sync.Once
	id       []byte // a hash of the engine
	fs       fs.FS  // the engine, decompressed, and an empty manifest
	err      error

	filesOnce sync.Once
	stdlib    fs.FS
	bootstrap fs.FS
	filesErr  error
}

// build returns the Python build of lb.
func (p *pythonEngine) build(lb *loadedBuild) *pythonBuild {
	p.buildsMu.Lock()
	defer p.buildsMu.Unlock()
	pb := p.builds[lb.build.key()]
	if pb == nil {
		pb = &pythonBuild{build: lb.build, src: lb.fs}
		p.builds[lb.build.key()] = pb
	}
	return pb
}

// stdlibMountPath is where the guest sees the build's standard library,
// as PYTHONHOME=/usr/local implies.
func (pb *pythonBuild) stdlibMountPath() string {
	return pythonStdlibMountPath(pb.build.Version)
}

// noLibraries is the manifest of a particle without native libraries.
const noLibraries = "no-libraries.json"

// load hashes the build's engine and decompresses it into memory, once.
func (pb *pythonBuild) load() error {
	pb.loadOnce.Do(func() {
		entries, err := fs.ReadDir(pb.src, pythonEngineDir)
		if err != nil {
			pb.err = err
			return
		}
		h := sha256.New()
		files := memfs.FS{noLibraries: {Data: []byte(`{"libraries": []}` + "\n")}}
		for _, e := range entries {
			name := path.Join(pythonEngineDir, e.Name())
			b, err := fs.ReadFile(pb.src, name)
			if err != nil {
				pb.err = err
				return
			}
			fmt.Fprintf(h, "%s %d\n", e.Name(), len(b))
			h.Write(b)
			if base, ok := strings.CutSuffix(e.Name(), ".zst"); ok {
				if b, err = embedzstd.Read(pb.src, name); err != nil {
					pb.err = err
					return
				}
				files[base] = &memfs.File{Data: b}
			} else {
				files[e.Name()] = &memfs.File{Data: b}
			}
		}
		pb.id, pb.fs = h.Sum(nil), files
	})
	return pb.err
}

// files returns the build's standard library and bootstrap, once.
func (pb *pythonBuild) files() (stdlib, bootstrap fs.FS, err error) {
	pb.filesOnce.Do(func() {
		if pb.stdlib, pb.filesErr = openZip(pb.src, pythonStdlibFile); pb.filesErr != nil {
			return
		}
		pb.bootstrap, pb.filesErr = openZip(pb.src, pythonBootstrapFile)
	})
	return pb.stdlib, pb.bootstrap, pb.filesErr
}

// instancePre returns the Python engine linked with particleFS's native
// libraries, ready to instantiate. Particles with the same libraries
// share it. Linking runs particle-link, which takes a second or so; with
// a cache directory, it happens once per set of libraries, not once per
// process.
func (p *pythonEngine) instancePre(ctx context.Context, linker *component.Linker, pb *pythonBuild, particleFS fs.FS) (*component.InstancePre, error) {
	if err := pb.load(); err != nil {
		return nil, fmt.Errorf("load the Python engine: %w", err)
	}
	manifest, err := fs.ReadFile(particleFS, librariesPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, err := wiringKey(pb.id, particleFS, manifest)
	if err != nil {
		return nil, fmt.Errorf("link the Python engine: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("runtime: closed")
	}
	if w := p.linked[string(key)]; w != nil {
		return w.pre, nil
	}

	// A fresh link, made only if the cache can't supply something.
	var out string
	link := func() (string, error) {
		if out != "" {
			return out, nil
		}
		dir, err := os.MkdirTemp("", "particle-link-*")
		if err != nil {
			return "", err
		}
		if err := p.link(ctx, pb, particleFS, manifest != nil, dir); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
		out = dir
		return out, nil
	}
	defer func() {
		if out != "" {
			os.RemoveAll(out)
		}
	}()

	dir := p.cacheDir
	wiring, ok := compcache.Get(dir, key, ".wiring.wasm")
	modules, ok2 := compcache.Get(dir, key, ".wiring.modules")
	if !ok || !ok2 {
		linked, err := link()
		if err != nil {
			return nil, err
		}
		if wiring, err = os.ReadFile(filepath.Join(linked, "wiring.wasm")); err != nil {
			return nil, err
		}
		files, err := filepath.Glob(filepath.Join(linked, "sha256-*.wasm"))
		if err != nil {
			return nil, err
		}
		var names []string
		for _, f := range files {
			names = append(names, moduleName(filepath.Base(f)))
		}
		modules = []byte(strings.Join(names, "\n"))
		compcache.Put(dir, key, ".wiring.wasm", wiring)
		compcache.Put(dir, key, ".wiring.modules", modules)
	}

	for _, name := range strings.Fields(string(modules)) {
		if p.defined[name] {
			continue
		}
		file, ok := moduleFile(name)
		if !ok {
			return nil, fmt.Errorf("link the Python engine: module %q is not named by its content", name)
		}
		m, err := compcache.CompileModule(p.engine, dir, []byte(name), func() ([]byte, error) {
			linked, err := link()
			if err != nil {
				return nil, err
			}
			return os.ReadFile(filepath.Join(linked, file))
		})
		if err != nil {
			return nil, fmt.Errorf("compile the Python engine's module %s: %w", name, err)
		}
		err = linker.DefineModule("", name, m)
		m.Close() // the linker keeps it
		if err != nil {
			return nil, err
		}
		p.defined[name] = true
	}

	comp, err := compcache.Compile(p.engine, dir, wiring)
	if err != nil {
		return nil, fmt.Errorf("compile the Python engine's wiring: %w", err)
	}
	pre, err := linker.InstantiatePre(comp)
	if err != nil {
		comp.Close()
		return nil, fmt.Errorf("resolve the Python engine: %w", err)
	}
	p.linked[string(key)] = &linkedWiring{comp: comp, pre: pre}
	return pre, nil
}

// wiringKey is the cache key of a link of the engine with the libraries
// manifest lists: everything particle-link reads to make it. That's the
// engine, the manifest, and each library file's every byte. (The
// manifest's own hashes leave out the custom sections that don't change a
// library's code, some of which the linker reads, so they aren't enough:
// a particle could otherwise get a link cached that another particle,
// with the same manifest, then reuses.)
func wiringKey(engineID []byte, particleFS fs.FS, manifest []byte) ([]byte, error) {
	key := slices.Concat([]byte("python-wiring\x00"), engineID, manifest)
	if manifest == nil {
		return key, nil
	}
	var m struct {
		Libraries []struct {
			File string `json:"file"`
		} `json:"libraries"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", librariesPath, err)
	}
	for _, l := range m.Libraries {
		name := path.Join(path.Dir(librariesPath), l.File)
		if path.IsAbs(l.File) || !fs.ValidPath(name) {
			return nil, fmt.Errorf("%s: library file %q is outside the particle", librariesPath, l.File)
		}
		data, err := fs.ReadFile(particleFS, name)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		key = append(key, sum[:]...)
	}
	return key, nil
}

// moduleName is the import name of the module particle-link wrote to
// file: sha256-<hex>.wasm is imported as sha256-x<hex>. (An import name
// must be a valid WIT identifier, whose words can't start with a digit.)
func moduleName(file string) string {
	return "sha256-x" + strings.TrimSuffix(strings.TrimPrefix(file, "sha256-"), ".wasm")
}

// moduleFile is the file particle-link writes the module named name to.
func moduleFile(name string) (string, bool) {
	hex, ok := strings.CutPrefix(name, "sha256-x")
	return "sha256-" + hex + ".wasm", ok && hex != "" && !strings.ContainsAny(hex, "/\\.")
}

// link runs particle-link link for particleFS, with pb's engine, into out.
func (p *pythonEngine) link(ctx context.Context, pb *pythonBuild, particleFS fs.FS, hasLibraries bool, out string) error {
	manifest := "/engine/" + noLibraries
	if hasLibraries {
		manifest = "/particle/" + librariesPath
	}
	root, err := os.OpenRoot(out)
	if err != nil {
		return err
	}
	defer root.Close()
	return p.run(ctx, []string{"link", "/engine/engine.json", manifest, "/out"}, []wasi.Preopen{
		{Path: "/engine", FS: wasi.ImmutableFS{FS: pb.fs}},
		{Path: "/particle", FS: wasi.ImmutableFS{FS: particleFS}},
		{Path: "/out", FS: wasi.RootFS(root)},
	})
}

// prepare runs particle-link prepare on dir, a particle's artifact on
// disk, for pb's engine: see [Runtime.PrepareNativeLibraries].
func (p *pythonEngine) prepare(ctx context.Context, pb *pythonBuild, dir string) error {
	if err := pb.load(); err != nil {
		return fmt.Errorf("load the Python engine: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return p.run(ctx, []string{
		"prepare", "/engine/engine.json",
		"/work/" + sitePackagesPath, "/particle/" + sitePackagesPath,
		"/work/" + librariesPath,
	}, []wasi.Preopen{
		{Path: "/engine", FS: wasi.ImmutableFS{FS: pb.fs}},
		{Path: "/work", FS: wasi.RootFS(root)},
	})
}

// run runs particle-link with args and preopens. Its error includes what
// the tool printed.
func (p *pythonEngine) run(ctx context.Context, args []string, preopens []wasi.Preopen) error {
	cmd, pre, err := p.toolCommand()
	if err != nil {
		return fmt.Errorf("load particle-link: %w", err)
	}
	var stderr bytes.Buffer
	wcfg := wasi.Config{
		Args:     append([]string{"particle-link"}, args...),
		Stdout:   &stderr,
		Stderr:   &stderr,
		Preopens: preopens,
	}
	s := watigo.NewStore(p.engine, wasi.WithConfig(wcfg))
	defer s.Close()
	inst, err := pre.Instantiate(ctx, s)
	if err != nil {
		return fmt.Errorf("particle-link: %w", err)
	}
	code, err := cmd.Run(ctx, inst)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit status %d", code)
	}
	if err != nil {
		return fmt.Errorf("particle-link %s: %w\n%s", args[0], err, strings.TrimRight(stderr.String(), "\n"))
	}
	return nil
}

// toolCommand returns particle-link, compiled and resolved, on first use.
func (p *pythonEngine) toolCommand() (*wasi.Command, *component.InstancePre, error) {
	p.toolOnce.Do(func() {
		comp, err := p.tool.Get(embeddedRuntime, p.engine, p.cacheDir)
		if err != nil {
			p.toolErr = err
			return
		}
		l := component.NewLinker(p.engine)
		if err := wasi.Define(l); err != nil {
			l.Close()
			p.toolErr = err
			return
		}
		pre, err := l.InstantiatePre(comp)
		if err != nil {
			l.Close()
			p.toolErr = err
			return
		}
		cmd, err := wasi.NewCommand(pre)
		if err != nil {
			pre.Close()
			l.Close()
			p.toolErr = err
			return
		}
		p.toolLink, p.toolPre, p.toolCmd = l, pre, cmd
	})
	return p.toolCmd, p.toolPre, p.toolErr
}

// close releases everything the engine linked or compiled.
func (p *pythonEngine) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	var errs []error
	for _, w := range p.linked {
		errs = append(errs, w.pre.Close(), w.comp.Close())
	}
	p.linked = nil
	p.toolOnce.Do(func() { p.toolErr = errors.New("runtime: closed") })
	if p.toolPre != nil {
		errs = append(errs, p.toolPre.Close(), p.toolLink.Close())
	}
	errs = append(errs, p.tool.Close())
	return errors.Join(errs...)
}

// PrepareNativeLibraries readies a Python particle's native libraries
// for linking with the Python engine. dir is the particle's artifact,
// or the part of it holding _deps/site-packages, on disk. Each library
// (.so file) there is fixed up in place, and the libraries are listed
// in _deps/libraries.json, which the runtime links the particle by.
// It fails if they don't link with the engine of build b, a Python
// runtime build (see [Runtime.ResolveRuntime]). A particle without
// native libraries needs no preparing.
func (r *Runtime) PrepareNativeLibraries(ctx context.Context, b RuntimeBuild, dir string) error {
	if b.Kind != RuntimePython {
		return fmt.Errorf("runtime: PrepareNativeLibraries: %s is not a Python runtime", b)
	}
	lb, err := r.loadBuild(b)
	if err != nil {
		return fmt.Errorf("runtime: PrepareNativeLibraries: %w", err)
	}
	if err := r.python.prepare(ctx, r.python.build(lb), dir); err != nil {
		return fmt.Errorf("runtime: PrepareNativeLibraries: %w", err)
	}
	return nil
}
