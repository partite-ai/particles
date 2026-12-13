package runtime

import (
	"bytes"
	"context"
	"testing"
	"testing/fstest"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi"

	"github.com/partite-ai/particles/credentials"
	gen_health "github.com/partite-ai/particles/internal/bindings/particle/runtime/health"
	gen_manifest "github.com/partite-ai/particles/internal/bindings/particle/runtime/manifest"
	gen_tools "github.com/partite-ai/particles/internal/bindings/particle/runtime/tools"
	"github.com/partite-ai/particles/internal/compcache"
	"github.com/partite-ai/particles/kv"
)

// TestPythonRuntime_SmokeBoot validates the end-to-end wire-up of
// the embedded Python engine: it links the engine for a particle
// without native libraries, against the runtime's host imports, mounts
// the embedded CPython stdlib, the runtime bootstrap and a tiny
// bundle.py as wasi preopens, and instantiates it. If instantiation
// succeeds, the engine's modules linked, wit-component's libdl got its library table,
// and the runtime's bootstrap had a Python interpreter to set up. The
// subtests then drive each particle:runtime export at the WIT level.
func TestPythonRuntime_SmokeBoot(t *testing.T) {
	ctx := context.Background()
	engine := testEngine(t)
	linker, err := newLinker(engine)
	if err != nil {
		t.Fatalf("newLinker: %v", err)
	}
	defer linker.Close()
	python := newPythonEngine(engine, testCacheDir(t))
	defer python.close()

	// Build the wasi preopen FS: stdlib + runtime bootstrap + bundle.
	pb := embeddedPythonBuild(t)
	stdlibFS, bootstrapFS, err := pb.files()
	if err != nil {
		t.Fatalf("load python stdlib and bootstrap: %v", err)
	}
	// A minimal real particle: declares one tool that echoes its
	// input. Exercises the Particle DSL the bootstrap expects.
	const bundleSource = `
from particle.manifest import Particle, Tool

def _echo(message: str) -> dict:
    return {"echoed": message}

particle = Particle(
    name="smoke-test",
    description="v2 runtime smoke test particle",
    version="0.0.1",
    tools={
        "echo": Tool(
            description="Echoes the input message back.",
            input_schema={
                "type": "object",
                "properties": {"message": {"type": "string"}},
                "required": ["message"],
            },
            handler=_echo,
        ),
    },
)
`
	bundleFS := fstest.MapFS{
		"bundle.py": &fstest.MapFile{Data: []byte(bundleSource)},
	}
	stderr := &bytes.Buffer{}
	wcfg := wasi.Config{
		Args: []string{"particle-python-runtime"},
		Env: []string{
			// Tell CPython where to find encodings/* etc.
			"PYTHONHOME=/usr/local",
			// Mute Python's "no site-packages" warning at startup;
			// the bootstrap controls sys.path explicitly.
			"PYTHONNOUSERSITE=1",
		},
		Stderr: stderr,
		Preopens: []wasi.Preopen{
			{Path: "/" + pb.stdlibMountPath(), FS: wasi.ImmutableFS{FS: stdlibFS}},
			{Path: "/runtime", FS: wasi.ImmutableFS{FS: bootstrapFS}},
			{Path: "/particle", FS: wasi.ImmutableFS{FS: bundleFS}},
		},
	}

	pre, err := python.instancePre(ctx, linker, pb, bundleFS)
	if err != nil {
		t.Fatalf("link the Python engine: %v", err)
	}

	// The credentials and kv imports are live (host_module.rs
	// references the wit-bindgen-generated functions) but the smoke
	// test doesn't exercise them: trap stores satisfy instantiation.
	credHost, err := credentials.NewManager(credentials.ManagerConfig{}).NewHost(credentials.NewIntrospectTrapStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	kvHost, err := kv.NewHost(kv.NewIntrospectTrapStore())
	if err != nil {
		t.Fatal(err)
	}
	store := watigo.NewStore(engine,
		watigo.WithLocal(particleHosts, &particleHost{
			logging:     &loggingImpl{},
			credentials: credHost,
			kv:          kvHost,
		}),
		wasi.WithConfig(wcfg))
	defer store.Close()

	inst, err := pre.Instantiate(ctx, store)
	if err != nil {
		t.Fatalf("Instantiate: %v\nstderr:\n%s", err, stderr.String())
	}

	t.Logf("v2 runtime instantiated successfully (%d bytes captured stderr)", stderr.Len())

	tools, err := gen_tools.Bind(inst)
	if err != nil {
		t.Fatalf("bind particle:runtime/tools: %v", err)
	}

	// Now exercise list_tools to see how far the Python init path
	// goes. Empty list / typed error both count as "Python booted";
	// a wasm trap or missing-export error means a wire-up gap.
	t.Run("list-tools", func(t *testing.T) {
		list, err := tools.ListTools(ctx)
		if err != nil {
			t.Logf("list-tools call err: %v", err)
			t.Logf("stderr:\n%s", stderr.String())
			t.Fatalf("list-tools failed (next step: more Python init work)")
		}
		t.Logf("list-tools returned %d tools", len(list))
		for i, tool := range list {
			t.Logf("  tool[%d]: name=%q description=%q", i, tool.Name, tool.Description)
		}
		if stderr.Len() > 0 {
			t.Logf("stderr:\n%s", stderr.String())
		}
	})

	// call-tool: invoke `echo` with the canonical message and verify
	// the JSON-encoded handler result round-trips back. Exercises the
	// PyTuple_New + PyObject_CallObject + str-unwrap path on the Rust
	// side, and the json.loads/dumps + handler dispatch path in
	// bootstrap.py.
	t.Run("call-tool/echo", func(t *testing.T) {
		got, err := tools.CallTool(ctx, "echo", `{"message":"hello"}`)
		if err != nil {
			t.Fatalf("call-tool: %v\nstderr:\n%s", err, stderr.String())
		}
		const want = `{"echoed": {"message": "hello"}}`
		if got != want {
			t.Fatalf("echo handler returned %q, want %q", got, want)
		}
	})

	// call-tool/not-found: dispatch to a tool name the bundle didn't
	// register and verify we get the `not-found` case. Exercises the
	// bootstrap's NotFound exception → Rust ToolError routing.
	t.Run("call-tool/not-found", func(t *testing.T) {
		_, err := tools.CallTool(ctx, "nope", `{}`)
		if _, ok := err.(gen_tools.ToolErrorNotFound); !ok {
			t.Fatalf("call-tool(nope) = %v (%T), want not-found\nstderr:\n%s", err, err, stderr.String())
		}
	})

	// call-tool/invalid-arguments: send malformed JSON to exercise the
	// `invalid-arguments` path through json.loads inside bootstrap.
	t.Run("call-tool/invalid-arguments", func(t *testing.T) {
		_, err := tools.CallTool(ctx, "echo", "not-json")
		e, ok := err.(gen_tools.ToolErrorInvalidArguments)
		if !ok {
			t.Fatalf("call-tool(bad json) = %v (%T), want invalid-arguments\nstderr:\n%s", err, err, stderr.String())
		}
		if e.Value.Message == "" {
			t.Errorf("invalid-arguments.message is empty")
		}
	})

	// ping: the smoke bundle does NOT declare a `ping` handler on its
	// Particle. The bootstrap should detect that and raise the
	// NotImplementedHealth marker class, which the Rust shim maps to
	// HealthError::NotImplemented (no payload).
	t.Run("ping/not-implemented", func(t *testing.T) {
		health, err := gen_health.Bind(inst)
		if err != nil {
			t.Fatalf("bind particle:runtime/health: %v", err)
		}
		_, err = health.Ping(ctx)
		if _, ok := err.(gen_health.HealthErrorNotImplemented); !ok {
			t.Fatalf("ping = %v (%T), want not-implemented\nstderr:\n%s", err, err, stderr.String())
		}
	})

	// get-manifest: round-trip the bundle's Particle declaration
	// through the manifest export. Exercises the deepest record path
	// — capabilities (no http), credentials (empty list), tools
	// (one entry).
	t.Run("get-manifest", func(t *testing.T) {
		exports, err := gen_manifest.Bind(inst)
		if err != nil {
			t.Fatalf("bind particle:runtime/manifest: %v", err)
		}
		m, err := exports.GetManifest(ctx)
		if err != nil {
			t.Fatalf("get-manifest: %v\nstderr:\n%s", err, stderr.String())
		}
		if m.Name != "smoke-test" {
			t.Errorf(".name = %q, want %q", m.Name, "smoke-test")
		}
		if m.Description != "v2 runtime smoke test particle" {
			t.Errorf(".description = %q, want %q", m.Description, "v2 runtime smoke test particle")
		}
		if m.Version != "0.0.1" {
			t.Errorf(".version = %q, want %q", m.Version, "0.0.1")
		}
		if len(m.Tools) != 1 {
			t.Fatalf(".tools has %d entries, want 1", len(m.Tools))
		}
		if m.Tools[0].Name != "echo" {
			t.Errorf(".tools[0].name = %q, want %q", m.Tools[0].Name, "echo")
		}
		if len(m.Credentials) != 0 {
			t.Errorf(".credentials has %d entries, want 0", len(m.Credentials))
		}
		// capabilities.http: None (smoke bundle didn't declare http=Http(...)).
		if m.Capabilities.Http.Some {
			t.Errorf(".capabilities.http = Some(%v), want None", m.Capabilities.Http.Val)
		}
	})
}

// compileForTest compiles wasm through the test cache (see testEngine).
func compileForTest(t *testing.T, e *watigo.Engine, wasm []byte) (*component.Component, error) {
	t.Helper()
	return compcache.Compile(e, testCacheDir(t), wasm)
}

// embeddedPythonBuild returns the embedded Python runtime build.
func embeddedPythonBuild(t *testing.T) *pythonBuild {
	t.Helper()
	builds, err := EmbeddedRuntimes()
	if err != nil {
		t.Fatal(err)
	}
	b, err := SelectRuntime(builds, RuntimeSpec(RuntimePython))
	if err != nil {
		t.Fatal(err)
	}
	fsys, _, err := openRuntimeBuild(b)
	if err != nil {
		t.Fatal(err)
	}
	return &pythonBuild{build: b, src: fsys}
}
