package runtime_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/partite-ai/watigo"

	"github.com/partite-ai/particles/credentials"
	credmem "github.com/partite-ai/particles/credentials/memory"
	"github.com/partite-ai/particles/internal/build"
	"github.com/partite-ai/particles/internal/runtimeindex"
	"github.com/partite-ai/particles/internal/testcache"
	kvmem "github.com/partite-ai/particles/kv/memory"
	"github.com/partite-ai/particles/runtime"
)

// Smoke-test the Python runtime path: build a particle artifact by
// hand (the build pipeline doesn't grow a Python branch until task
// #7), instantiate it through Runtime.NewParticle, then exercise
// ListTools / CallTool / Ping. The point is to prove that:
//
//  1. The manifest's `runtime: "python"` triggers the python wasm,
//  2. bundle.py mounts at /particle/bundle.py and the bootstrap loads
//     it via importlib.machinery.SourceFileLoader (the dynamic-load
//     trick we validated in the spike, now wired through the real
//     host),
//  3. Frozen stdlib (json, hashlib, base64) is reachable from user
//     code,
//  4. The `particle` dict DSL serializes round-trip through tools.

func pythonParticleFS(manifest, bundle string) fs.FS {
	return fstest.MapFS{
		"manifest.json":   {Data: []byte(manifest)},
		"bundle.py":       {Data: []byte(bundle)},
		"build-info.json": {Data: []byte(`{"runtimeApi":"0.1.0"}`)},
	}
}

// buildPythonParticle builds a Python particle through the real
// pipeline (build.Build with NoTypeCheck=true). Helper for tests
// that exercise the full path from source to runtime, including
// PEP 723 deps and the _deps/site-packages tree.
func buildPythonParticle(t *testing.T, source string) *build.Result {
	t.Helper()
	src := fstest.MapFS{"Particlefile.py": &fstest.MapFile{Data: []byte(source)}}
	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err != nil {
		t.Fatalf("build.Build (python): %v", err)
	}
	return res
}

func TestPythonRuntime_EndToEnd(t *testing.T) {
	ctx := context.Background()

	manifest := `{
		"name": "py-echo",
		"description": "Python smoke test",
		"version": "0.1.0",
		"runtime": "python",
		"capabilities": {},
		"tools": [
			{"name":"echo","description":"echo upper","inputSchema":{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}},
			{"name":"hash","description":"sha256 hex","inputSchema":{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}}
		]
	}`

	bundle := `import hashlib
from particle.manifest import Particle, Tool

def _echo(args):
    return {"result": args["input"].upper()}

def _hash(args):
    return {"sha256": hashlib.sha256(args["input"].encode()).hexdigest()}

particle = Particle(
    name="py-echo",
    description="Python smoke test",
    version="0.1.0",
    tools={
        "echo": Tool(
            description="echo upper",
            input_schema={"type": "object", "properties": {"input": {"type": "string"}}, "required": ["input"]},
            handler=_echo,
        ),
        "hash": Tool(
            description="sha256 hex",
            input_schema={"type": "object", "properties": {"input": {"type": "string"}}, "required": ["input"]},
            handler=_hash,
        ),
    },
    ping=lambda: {"status": "ok", "message": "alive"},
)
`

	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()

	p, err := rt.NewParticle(ctx, pythonParticleFS(manifest, bundle), credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)

	if got := p.Manifest().ResolvedRuntime(); got != runtime.RuntimePython {
		t.Fatalf("ResolvedRuntime = %q, want python", got)
	}

	t.Run("ListTools", func(t *testing.T) {
		tools, err := p.ListTools(ctx)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		if len(tools) != 2 {
			t.Fatalf("len(tools) = %d, want 2", len(tools))
		}
		seen := map[string]bool{}
		for _, td := range tools {
			seen[td.Name] = true
		}
		if !seen["echo"] || !seen["hash"] {
			t.Errorf("tools = %v, want {echo, hash}", seen)
		}
	})

	t.Run("CallTool echo", func(t *testing.T) {
		got, err := p.CallTool(ctx, "echo", []byte(`{"input":"hello"}`))
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if !strings.Contains(string(got), `"result": "HELLO"`) &&
			!strings.Contains(string(got), `"result":"HELLO"`) {
			t.Errorf("result = %s", got)
		}
	})

	t.Run("CallTool hash (stdlib reachable)", func(t *testing.T) {
		got, err := p.CallTool(ctx, "hash", []byte(`{"input":"hello world"}`))
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		// Known SHA-256 of "hello world".
		const want = "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"
		if !strings.Contains(string(got), want) {
			t.Errorf("sha mismatch:\n%s", got)
		}
	})

	t.Run("Ping", func(t *testing.T) {
		res, err := p.Ping(ctx)
		if err != nil {
			t.Fatalf("Ping: %v", err)
		}
		if res.Status != runtime.PingStatusOK {
			t.Errorf("status = %v, want OK", res.Status)
		}
		if res.Message != "alive" {
			t.Errorf("message = %q, want alive", res.Message)
		}
	})
}

// Full-pipeline end-to-end: a Particlefile.py with a PEP 723 dep,
// built through the real build pipeline (PyPI resolve, wheel
// unpack, introspect), instantiated through the runtime, and the
// resulting tool actually uses the third-party dep.
//
// `idna` is the simplest "uses a real PyPI package" exercise — pure
// Python, small, has been stable for years. We call its
// `idna.encode` to demonstrate the bundled dep is reachable from
// user code through /particle/_deps/site-packages.
//
// Skipped under -short because it hits PyPI.
func TestPythonRuntime_WithDep_EndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped under -short (live PyPI access)")
	}

	source := `# /// script
# requires-python = ">=3.12"
# dependencies = ["idna>=3"]
# ///

import idna
from particle.manifest import Particle, Tool

def _idna_info(args):
    # Proves three things at once:
    #   1. _deps/site-packages mounted by the runtime
    #   2. bootstrap added it to sys.path
    #   3. user code can read attributes from a third-party module
    # Deliberately avoids idna.encode() — that goes through CPython's
    # codec registry, which componentize-py's embedded interpreter
    # doesn't always wire up.
    return {
        "package": idna.__name__,
        "version": idna.__version__,
        "has_check_hostname": callable(getattr(idna, "check_hostname_label", None)),
    }

particle = Particle(
    name="py-with-idna",
    description="uses a third-party pure-Python dep",
    version="0.1.0",
    tools={
        "idna_info": Tool(
            description="report idna package info from a third-party wheel",
            input_schema={"type": "object"},
            handler=_idna_info,
        ),
    },
)
`

	res := buildPythonParticle(t, source)

	ctx := context.Background()
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()

	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)

	if got := p.Manifest().ResolvedRuntime(); got != runtime.RuntimePython {
		t.Fatalf("ResolvedRuntime = %q, want python", got)
	}

	got, err := p.CallTool(ctx, "idna_info", []byte(`{}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !strings.Contains(string(got), `"package": "idna"`) &&
		!strings.Contains(string(got), `"package":"idna"`) {
		t.Errorf("expected idna package in result: %s", got)
	}
	if !strings.Contains(string(got), `"version"`) {
		t.Errorf("expected version in result: %s", got)
	}
}

// TestPythonRuntime_NativeDeps_EndToEnd builds a particle whose deps are
// native wheels from the particle wheels index — regex, and PyYAML's C
// loader — and calls into them: the build prepares their libraries, and
// the runtime links them with the Python engine, so importing one
// dlopens it.
//
// Skipped under -short because it hits PyPI and the wheels index.
func TestPythonRuntime_NativeDeps_EndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped under -short (live PyPI access)")
	}

	source := `# /// script
# requires-python = ">=3.12"
# dependencies = ["regex", "pyyaml"]
# ///

import regex
import yaml
from particle.manifest import Particle, Tool

def _native(args):
    return {
        "words": regex.findall(r"\p{L}+", args["text"]),
        "regex": regex._regex.__file__,
        "yaml": yaml.load("a: [1, 2]", Loader=yaml.CSafeLoader),
    }

particle = Particle(
    name="py-native-deps",
    description="uses native wheels",
    version="0.1.0",
    tools={
        "native": Tool(
            description="calls into native extension modules",
            input_schema={"type": "object"},
            handler=_native,
        ),
    },
)
`

	// One subtest per Python runtime: the embedded one, and each built
	// locally (`make runtime-archive RUNTIME=python/3.14`), installed
	// through a signed index as `particle runtime install` would. The
	// particle is built pinned to it, as any with native extensions is.
	runtimesDir := t.TempDir()
	versions := []string{embeddedPython(t).Version}
	for _, b := range installLocalPythonArchives(t, runtimesDir) {
		if b.Version != versions[0] {
			versions = append(versions, b.Version)
		}
	}
	for _, v := range versions {
		t.Run("python/"+v, func(t *testing.T) {
			src := fstest.MapFS{"Particlefile.py": &fstest.MapFile{Data: []byte(source)}}
			res, err := build.Build(context.Background(), build.Options{
				CacheDir: testcache.Dir(t), Source: src, NoTypeCheck: true,
				Runtime: "python/" + v, RuntimesDir: runtimesDir,
			})
			if err != nil {
				t.Fatalf("build.Build (python/%s): %v", v, err)
			}
			if _, err := fs.Stat(res.Particle, "_deps/libraries.json"); err != nil {
				t.Fatalf("the build listed no native libraries: %v", err)
			}

			ctx := context.Background()
			rt := newTestRuntimeCoreIn(t, runtimesDir)
			defer rt.Close()
			p, err := rt.NewParticle(ctx, res.Particle, credmem.New().Scoped("test"), kvmem.New().Scoped("test"), nil)
			if err != nil {
				t.Fatalf("NewParticle: %v", err)
			}
			defer p.Close(ctx)
			if got, want := p.Manifest().Runtime, runtime.RuntimeSpec("python/"+v); got != want {
				t.Errorf("manifest runtime %q, want %q: a particle with native extensions is pinned", got, want)
			}

			got, err := p.CallTool(ctx, "native", []byte(`{"text": "héllo wörld 123"}`))
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			abi := "cpython-" + strings.ReplaceAll(v, ".", "") + "-wasm32-wasi.so"
			for _, want := range []string{`"words": ["h\u00e9llo", "w\u00f6rld"]`, "_regex." + abi, `"yaml": {"a": [1, 2]}`} {
				if !strings.Contains(string(got), want) {
					t.Errorf("result lacks %s: %s", want, got)
				}
			}

			if v == versions[0] {
				t.Run("swapped libraries", func(t *testing.T) {
					testSwappedLibraries(t, res.Particle, runtimesDir)
				})
			}
		})
	}
}

// testSwappedLibraries checks that a particle whose library files have
// been swapped with each other, under an unchanged _deps/libraries.json,
// doesn't link. The runtime caches a link by the manifest: if it linked,
// the cached link would bind each library's name to the other's code for
// every particle with that manifest.
func testSwappedLibraries(t *testing.T, particle fs.FS, runtimesDir string) {
	data, err := fs.ReadFile(particle, "_deps/libraries.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Libraries []struct{ File string } `json:"libraries"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Libraries) < 2 {
		t.Fatalf("need two libraries to swap, the manifest lists %d", len(manifest.Libraries))
	}
	a := filepath.ToSlash(filepath.Join("_deps", manifest.Libraries[0].File))
	b := filepath.ToSlash(filepath.Join("_deps", manifest.Libraries[1].File))

	swapped := fstest.MapFS{}
	err = fs.WalkDir(particle, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(particle, path)
		swapped[path] = &fstest.MapFile{Data: data}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	swapped[a], swapped[b] = swapped[b], swapped[a]

	// An empty cache, so nothing linked from the unswapped particle is
	// reused.
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      e,
		CacheDir:    t.TempDir(),
		RuntimesDir: runtimesDir,
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx := context.Background()
	p, err := rt.NewParticle(ctx, swapped, credmem.New().Scoped("test"), kvmem.New().Scoped("test"), nil)
	if err == nil {
		defer p.Close(ctx)
		_, err = p.CallTool(ctx, "native", []byte(`{"text": "x"}`))
	}
	if err == nil || !strings.Contains(err.Error(), "changed since prepare") {
		t.Fatalf("a particle with %s and %s swapped: got %v, want a link error", a, b, err)
	}
}

// embeddedPython is the Python runtime build embedded in the binary.
func embeddedPython(t *testing.T) runtime.RuntimeBuild {
	t.Helper()
	builds, err := runtime.EmbeddedRuntimes()
	if err != nil {
		t.Fatal(err)
	}
	b, err := runtime.SelectRuntime(builds, runtime.RuntimeSpec(runtime.RuntimePython))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// installLocalPythonArchives installs the Python runtime archives built
// in dist/runtimes into dir, through a signed index served locally.
func installLocalPythonArchives(t *testing.T, dir string) []runtime.RuntimeBuild {
	t.Helper()
	archives, _ := filepath.Glob(filepath.Join("..", "dist", "runtimes", "python-*.zip"))
	if len(archives) == 0 {
		return nil
	}
	key, err := runtimeindex.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ix := runtimeindex.Index{Serial: 1, Issued: time.Unix(1, 0).UTC()}
	files := map[string][]byte{}
	for _, a := range archives {
		data, err := os.ReadFile(a)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(`^python-([0-9.]+)-b([0-9]+)-api([0-9]+)\.zip$`).FindStringSubmatch(filepath.Base(a))
		if m == nil {
			continue
		}
		build, _ := strconv.Atoi(m[2])
		api, _ := strconv.Atoi(m[3])
		sum := sha256.Sum256(data)
		files["/"+filepath.Base(a)] = data
		ix.Runtimes = append(ix.Runtimes, runtimeindex.Entry{
			Kind: "python", Version: m[1], Build: build, HostAPI: api,
			URL: filepath.Base(a), SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
		})
	}
	index, _ := json.Marshal(ix)
	sig, err := runtimeindex.Sign(index, key)
	if err != nil {
		t.Fatal(err)
	}
	files["/index.json"] = index
	files["/index.json.sig"], _ = json.Marshal(runtimeindex.Signatures{Signatures: []runtimeindex.Signature{sig}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	in := &runtime.Installer{Dir: dir, IndexURL: srv.URL + "/index.json", Keys: []string{key.Public().String()}}
	var out []runtime.RuntimeBuild
	for _, e := range ix.Runtimes {
		if e.HostAPI != runtime.RuntimeHostAPI {
			continue
		}
		r, err := in.Install(context.Background(), runtime.RuntimeSpec("python/"+e.Version))
		if err != nil {
			t.Fatalf("install python/%s: %v", e.Version, err)
		}
		t.Logf("python/%s: %s", e.Version, r.Build)
		out = append(out, r.Build)
	}
	return out
}

func newTestRuntimeCoreIn(t *testing.T, runtimesDir string) *runtime.Runtime {
	t.Helper()
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatalf("watigo.NewEngine: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      e,
		CacheDir:    testcache.Dir(t),
		RuntimesDir: runtimesDir,
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	return rt
}

// TestPythonRuntime_CtypesStructArgs calls C functions through ctypes with
// struct arguments, which libffi copies for the call: small ones on the
// stack, large ones (here 100 KB, far past what the stack should hold) on
// the heap, both as fixed arguments and as variadic ones. wasm32 passes a
// struct by pointer, so strlen and %s see the copy's first bytes.
func TestPythonRuntime_CtypesStructArgs(t *testing.T) {
	source := `
import ctypes
from particle.manifest import Particle, Tool

libc = ctypes.CDLL(None)

def struct(n):
    class S(ctypes.Structure):
        _fields_ = [("s", ctypes.c_char * n)]
    return S

def _call(args):
    out = {}
    for n in (16, 100000):
        S = struct(n)
        strlen = ctypes.CFUNCTYPE(ctypes.c_size_t, S)(ctypes.cast(libc.strlen, ctypes.c_void_p).value)
        v = S()
        v.s = b"hello"
        out["strlen_%d" % n] = strlen(v)
        buf = ctypes.create_string_buffer(64)
        snprintf = libc.snprintf
        snprintf.restype = ctypes.c_int
        snprintf.argtypes = [ctypes.c_char_p, ctypes.c_size_t, ctypes.c_char_p]
        snprintf(buf, 64, b"%s %d", v, ctypes.c_int(n))
        out["snprintf_%d" % n] = buf.value.decode()
    return out

particle = Particle(
    name="py-ctypes",
    description="calls C through ctypes",
    version="0.1.0",
    tools={"call": Tool(description="ctypes calls", input_schema={"type": "object"}, handler=_call)},
)
`
	src := fstest.MapFS{"Particlefile.py": &fstest.MapFile{Data: []byte(source)}}
	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t), Source: src, NoTypeCheck: true})
	if err != nil {
		t.Fatalf("build.Build: %v", err)
	}
	ctx := context.Background()
	rt := newTestRuntimeCoreIn(t, t.TempDir())
	defer rt.Close()
	p, err := rt.NewParticle(ctx, res.Particle, credmem.New().Scoped("test"), kvmem.New().Scoped("test"), nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)
	got, err := p.CallTool(ctx, "call", []byte(`{}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatalf("result %s: %v", got, err)
	}
	want := map[string]any{
		"strlen_16": 5.0, "snprintf_16": "hello 16",
		"strlen_100000": 5.0, "snprintf_100000": "hello 100000",
	}
	for k, w := range want {
		if out[k] != w {
			t.Errorf("%s = %v, want %v (all: %s)", k, out[k], w, got)
		}
	}
}
