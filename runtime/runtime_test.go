package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/particles/credentials"
	credmem "github.com/partite-ai/particles/credentials/memory"
	"github.com/partite-ai/particles/internal/build"
	"github.com/partite-ai/particles/internal/testcache"
	"github.com/partite-ai/particles/kv"
	kvmem "github.com/partite-ai/particles/kv/memory"
	"github.com/partite-ai/particles/runtime"
)

// buildParticle compiles a tiny TypeScript source into a particle
// artifact via the real build pipeline. Returns the result; the
// runtime consumes res.Particle directly as an fs.FS.
func buildParticle(t *testing.T, source string) *build.Result {
	t.Helper()
	src := fstest.MapFS{"Particlefile.ts": &fstest.MapFile{Data: []byte(source)}}
	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err != nil {
		t.Fatalf("build.Build: %v", err)
	}
	return res
}

// newRuntime stands up a runtime backed by in-memory credential
// and kv stores. The returned stores are particle-scoped views
// callers pass straight into Runtime.NewParticle.
func newRuntime(t *testing.T, ctx context.Context) (*runtime.Runtime, credentials.Store, kv.Store, func()) {
	t.Helper()
	rt := newTestRuntimeCore(t)
	cleanup := func() { _ = rt.Close() }
	return rt, credmem.New().Scoped("test"), kvmem.New().Scoped("test"), cleanup
}

// -----------------------------------------------------------------------------
// Happy path: particle with no capabilities, simple echo tool.
// -----------------------------------------------------------------------------

func TestRuntime_EchoTool_EndToEnd(t *testing.T) {
	ctx := context.Background()

	src := `export default {
  name: "echo-tools",
  description: "Echo back the input.",
  version: "0.1.0",
  capabilities: {},
  tools: {
    echo: {
      description: "Echo the input upper-cased",
      inputSchema: { type: "object", properties: { input: { type: "string" } }, required: ["input"] },
      handler: async ({ input }: { input: string }) => ({ result: input.toUpperCase() }),
    },
    add: {
      description: "Add two numbers",
      inputSchema: { type: "object", properties: { a: { type: "number" }, b: { type: "number" } }, required: ["a", "b"] },
      handler: async ({ a, b }: { a: number; b: number }) => ({ sum: a + b }),
    },
  },
};`
	res := buildParticle(t, src)

	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()

	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)

	t.Run("manifest", func(t *testing.T) {
		m := p.Manifest()
		if m.Name != "echo-tools" {
			t.Errorf("name = %q, want echo-tools", m.Name)
		}
		if m.Version != "0.1.0" {
			t.Errorf("version = %q", m.Version)
		}
	})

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
			if !strings.Contains(string(td.InputSchemaJSON), "object") {
				t.Errorf("tool %q schema missing 'object': %s", td.Name, td.InputSchemaJSON)
			}
		}
		if !seen["echo"] || !seen["add"] {
			t.Errorf("tools = %v, want {echo, add}", seen)
		}
	})

	t.Run("CallTool echo", func(t *testing.T) {
		got, err := p.CallTool(ctx, "echo", []byte(`{"input":"hello"}`))
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if !strings.Contains(string(got), `"result":"HELLO"`) {
			t.Errorf("result = %s", got)
		}
	})

	t.Run("CallTool add", func(t *testing.T) {
		got, err := p.CallTool(ctx, "add", []byte(`{"a":2,"b":3}`))
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if !strings.Contains(string(got), `"sum":5`) {
			t.Errorf("result = %s", got)
		}
	})
}

// -----------------------------------------------------------------------------
// Error variants
// -----------------------------------------------------------------------------

func TestRuntime_CallTool_NotFound(t *testing.T) {
	ctx := context.Background()
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: { echo: { description: "e", inputSchema: {type:"object"}, handler: async () => ({ok:true}) } },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close(ctx)

	_, err = p.CallTool(ctx, "nonexistent", []byte(`{}`))
	if err == nil {
		t.Fatal("expected error for missing tool")
	}
	var te *runtime.ToolError
	if !errors.As(err, &te) {
		t.Fatalf("error = %v (%T), want *runtime.ToolError", err, err)
	}
	if te.Kind != runtime.ToolErrorKindNotFound {
		t.Errorf("kind = %v, want NotFound", te.Kind)
	}
}

func TestRuntime_CallTool_HandlerError(t *testing.T) {
	ctx := context.Background()
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: {
    boom: {
      description: "throw",
      inputSchema: { type: "object" },
      handler: async () => { throw new Error("kaboom"); },
    },
  },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, _ := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	defer p.Close(ctx)

	_, err := p.CallTool(ctx, "boom", []byte(`{}`))
	var te *runtime.ToolError
	if !errors.As(err, &te) {
		t.Fatalf("error = %v, want *runtime.ToolError", err)
	}
	if te.Kind != runtime.ToolErrorKindHandlerError {
		t.Errorf("kind = %v, want HandlerError", te.Kind)
	}
	if !strings.Contains(te.Message, "kaboom") {
		t.Errorf("message = %q, should contain handler's error text", te.Message)
	}
}

// Args that don't match the tool's input schema must be rejected
// host-side, before the JS handler runs. Per design doc §6, this
// is what makes "argument validation: host-side only" possible.
func TestRuntime_CallTool_ValidatesAgainstSchema(t *testing.T) {
	ctx := context.Background()
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: {
    add: {
      description: "Add two numbers",
      inputSchema: {
        type: "object",
        properties: { a: { type: "number" }, b: { type: "number" } },
        required: ["a", "b"],
      },
      handler: async ({ a, b }: { a: number; b: number }) => ({ sum: a + b }),
    },
  },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, _ := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	defer p.Close(ctx)

	t.Run("missing required", func(t *testing.T) {
		_, err := p.CallTool(ctx, "add", []byte(`{"a":1}`))
		var te *runtime.ToolError
		if !errors.As(err, &te) || te.Kind != runtime.ToolErrorKindInvalidArguments {
			t.Fatalf("err = %v (%T), want InvalidArguments ToolError", err, err)
		}
	})

	t.Run("wrong type", func(t *testing.T) {
		_, err := p.CallTool(ctx, "add", []byte(`{"a":1,"b":"two"}`))
		var te *runtime.ToolError
		if !errors.As(err, &te) || te.Kind != runtime.ToolErrorKindInvalidArguments {
			t.Fatalf("err = %v (%T), want InvalidArguments ToolError", err, err)
		}
	})

	t.Run("valid payload still works", func(t *testing.T) {
		got, err := p.CallTool(ctx, "add", []byte(`{"a":2,"b":3}`))
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(string(got), `"sum":5`) {
			t.Errorf("result = %s", got)
		}
	})
}

// Validation must precede the JS handler — i.e., a particle whose
// handler would throw when called with bogus args should never
// run, because we should reject the args first.
func TestRuntime_CallTool_ValidationPrecedesHandler(t *testing.T) {
	ctx := context.Background()
	// The handler fingerprints the call by writing to a global.
	// If the handler runs, the print shows up; we then verify it
	// did NOT run on an invalid call.
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: {
    setX: {
      description: "set",
      inputSchema: {
        type: "object",
        properties: { x: { type: "string" } },
        required: ["x"],
      },
      handler: async ({ x }: { x: string }) => {
        console.error("HANDLER_RAN:" + x);
        return { ok: true };
      },
    },
  },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, _ := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	defer p.Close(ctx)

	_, err := p.CallTool(ctx, "setX", []byte(`{}`))
	if err == nil {
		t.Fatal("expected InvalidArguments")
	}
	// We can't easily inspect particle stderr from the test, but
	// the contract is: validation rejects before wasm sees the
	// call. Any future regression here would surface as a
	// HandlerError instead of InvalidArguments.
	var te *runtime.ToolError
	if !errors.As(err, &te) || te.Kind != runtime.ToolErrorKindInvalidArguments {
		t.Errorf("err = %v, want InvalidArguments (validation must precede handler)", err)
	}
}

// A particle that imports `@partite-ai/particle-credentials` must resolve the
// module at bundle-load time. Without the host-shim that registers
// `@partite-ai/particle-credentials` on top of the WIT-imported
// `particle:host/credentials@0.1.0`, ListTools panics with
// "Cannot find module '@partite-ai/particle-credentials'". This test pins the
// shim wiring.
//
// `getConfiguredMethod()` is invoked from a handler to verify the
// sync return shape (string | null) round-trips through the
// runtime — no credentials configured, so it should be null.
func TestRuntime_ParticleCredentialsModule_LoadsAndReturnsNull(t *testing.T) {
	ctx := context.Background()
	src := `import { credentials } from "@partite-ai/particle-credentials";
export default {
  name: "shim-test",
  description: "exercises the @partite-ai/particle-credentials shim",
  version: "0.1.0",
  capabilities: {},
  credentials: {
    svc: {
      required: false,
      methods: { tok: { type: "apikey", location: { kind: "header", name: "X-K" } } },
    },
  },
  tools: {
    method: {
      description: "Return the configured method name (or null).",
      inputSchema: { type: "object" },
      handler: async () => ({ method: credentials.getConfiguredMethod("svc") }),
    },
  },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)

	// ListTools triggers bundle evaluation, which would fail with
	// "Cannot find module '@partite-ai/particle-credentials'" if the shim
	// weren't registered.
	tools, err := p.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "method" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	// CallTool the handler. With no credential configured for
	// the runtime's empty memory store, getConfiguredMethod()
	// must return null — that's the JSON we expect on the wire.
	out, err := p.CallTool(ctx, "method", []byte(`{}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !strings.Contains(string(out), `"method":null`) {
		t.Errorf("result = %s, want method=null", out)
	}
}

// -----------------------------------------------------------------------------
// KV capability gating
// -----------------------------------------------------------------------------

// A particle that declares capabilities.kv reaches the real
// per-particle store: a set in one tool call is visible to a get in
// the next. Exercises the full chain — manifest declaration → WIT
// record → Go Manifest → real store wired in NewParticle.
func TestRuntime_KV_Declared_RoundTrips(t *testing.T) {
	ctx := context.Background()
	src := `import { kv } from "@partite-ai/particle-kv";
export default {
  name: "kv-tools",
  description: "Persist a cursor.",
  version: "0.1.0",
  capabilities: { kv: { enabled: true } },
  tools: {
    put: {
      description: "Store a value",
      inputSchema: { type: "object", properties: { k: { type: "string" }, v: { type: "string" } }, required: ["k", "v"] },
      handler: async ({ k, v }: { k: string; v: string }) => { await kv.set(k, v); return { ok: true }; },
    },
    get: {
      description: "Read a value",
      inputSchema: { type: "object", properties: { k: { type: "string" } }, required: ["k"] },
      handler: async ({ k }: { k: string }) => ({ v: await kv.get(k) }),
    },
  },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)

	if _, err := p.CallTool(ctx, "put", []byte(`{"k":"cursor","v":"abc123"}`)); err != nil {
		t.Fatalf("CallTool put: %v", err)
	}
	out, err := p.CallTool(ctx, "get", []byte(`{"k":"cursor"}`))
	if err != nil {
		t.Fatalf("CallTool get: %v", err)
	}
	if !strings.Contains(string(out), `"v":"abc123"`) {
		t.Errorf("result = %s, want the stored value round-tripped", out)
	}
}

// A particle whose manifest does NOT declare kv gets the
// denied-trap store wired in its place, so a kv call surfaces an
// error rather than silently using a store the manifest never asked
// for. The build pipeline normally blocks an undeclared kv import,
// so we strip the declaration from a built artifact to drive the
// runtime gate directly (defense-in-depth below the build check).
func TestRuntime_KV_Undeclared_Denied(t *testing.T) {
	ctx := context.Background()
	src := `import { kv } from "@partite-ai/particle-kv";
export default {
  name: "kv-tools",
  description: "Persist a cursor.",
  version: "0.1.0",
  capabilities: { kv: { enabled: true } },
  tools: {
    get: {
      description: "Read a value",
      inputSchema: { type: "object", properties: { k: { type: "string" } }, required: ["k"] },
      handler: async ({ k }: { k: string }) => ({ v: await kv.get(k) }),
    },
  },
};`
	res := buildParticle(t, src)
	particleFS := stripKVDeclaration(t, res.Particle)

	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, err := rt.NewParticle(ctx, particleFS, credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)

	// The manifest the runtime decoded should reflect the stripped
	// declaration — kv is not granted.
	if p.Manifest().Capabilities.KVGranted() {
		t.Fatal("expected KV not granted after stripping the declaration")
	}

	_, err = p.CallTool(ctx, "get", []byte(`{"k":"cursor"}`))
	if err == nil {
		t.Fatal("expected the kv call to fail for an undeclared particle")
	}
	var te *runtime.ToolError
	if !errors.As(err, &te) {
		t.Fatalf("error = %v (%T), want *runtime.ToolError", err, err)
	}
}

// stripKVDeclaration returns a copy of the built particle FS with
// `capabilities.kv` removed from manifest.json — everything else
// (bundle, source map, build-info) passes through unchanged. Models
// a manifest that doesn't grant kv while the bundle still calls it.
func stripKVDeclaration(t *testing.T, particleFS fs.FS) fs.FS {
	t.Helper()
	out := fstest.MapFS{}
	err := fs.WalkDir(particleFS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(particleFS, p)
		if err != nil {
			return err
		}
		if p == "manifest.json" {
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				return err
			}
			if caps, ok := m["capabilities"].(map[string]any); ok {
				delete(caps, "kv")
			}
			data, err = json.Marshal(m)
			if err != nil {
				return err
			}
		}
		out[p] = &fstest.MapFile{Data: data}
		return nil
	})
	if err != nil {
		t.Fatalf("stripKVDeclaration: %v", err)
	}
	return out
}

// -----------------------------------------------------------------------------
// Ping
// -----------------------------------------------------------------------------

func TestRuntime_Ping_NotImplemented(t *testing.T) {
	ctx := context.Background()
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: {},
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, _ := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	defer p.Close(ctx)

	_, err := p.Ping(ctx)
	var he *runtime.HealthError
	if !errors.As(err, &he) {
		t.Fatalf("error = %v, want *runtime.HealthError", err)
	}
	if !he.NotImplemented {
		t.Errorf("expected NotImplemented; got %+v", he)
	}
}

func TestRuntime_Ping_Implemented(t *testing.T) {
	ctx := context.Background()
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: {},
  ping: async () => ({ status: "ok", message: "all good" }),
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, _ := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	defer p.Close(ctx)

	pr, err := p.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if pr.Status != runtime.PingStatusOK {
		t.Errorf("status = %v, want OK", pr.Status)
	}
	if pr.Message != "all good" {
		t.Errorf("message = %q", pr.Message)
	}
	// `details` was omitted; expect the option<string>::None
	// path (empty Go zero-value).
	if pr.Details != "" {
		t.Errorf("details = %q, want empty (None)", pr.Details)
	}
}

// -----------------------------------------------------------------------------
// Manifest / config validation
// -----------------------------------------------------------------------------

func TestRuntime_New_RejectsMissingDeps(t *testing.T) {
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := runtime.New(runtime.Config{}); err == nil {
		t.Error("expected error for empty Config")
	}
	if _, err := runtime.New(runtime.Config{Engine: e}); err == nil {
		t.Error("expected error for missing managers")
	}
}

// newTestRuntimeCore makes a runtime on a fresh engine, compiling
// through the tests' wasm cache.
func newTestRuntimeCore(t *testing.T) *runtime.Runtime {
	t.Helper()
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatalf("watigo.NewEngine: %v", err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      e,
		CacheDir:    testcache.Dir(t),
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	return rt
}

func TestRuntime_NewParticle_RejectsBadFS(t *testing.T) {
	ctx := context.Background()
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()

	if _, err := rt.NewParticle(ctx, nil, credStore, kvStore, nil); err == nil {
		t.Error("expected error for nil FS")
	}
	// FS without manifest.json
	if _, err := rt.NewParticle(ctx, fstest.MapFS{"bundle.mjs": &fstest.MapFile{Data: []byte("export default {};")}}, credStore, kvStore, nil); err == nil {
		t.Error("expected error for FS without manifest.json")
	}
}

// A tool that declares outputSchema has its handler result
// validated host-side. A mismatch surfaces as a HandlerError (the
// fault is the handler's); a conforming result passes through.
func TestRuntime_CallTool_ValidatesOutputSchema(t *testing.T) {
	ctx := context.Background()
	src := `export default {
  name: "p", description: "p", version: "0.1.0", capabilities: {},
  tools: {
    typed: {
      description: "Returns a sum, or lies about it",
      inputSchema: {
        type: "object",
        properties: { lie: { type: "boolean" } },
      },
      outputSchema: {
        type: "object",
        properties: { sum: { type: "number" } },
        required: ["sum"],
      },
      handler: async ({ lie }: { lie?: boolean }) => (lie ? { sum: "five" } : { sum: 5 }),
    },
  },
};`
	res := buildParticle(t, src)
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, _ := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	defer p.Close(ctx)

	t.Run("manifest carries outputSchema", func(t *testing.T) {
		defs := p.Manifest().ToolDefs()
		if len(defs) != 1 || !strings.Contains(string(defs[0].OutputSchemaJSON), `"sum"`) {
			t.Fatalf("ToolDefs = %+v, want typed tool with outputSchema", defs)
		}
	})

	t.Run("conforming result passes", func(t *testing.T) {
		got, err := p.CallTool(ctx, "typed", []byte(`{}`))
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(string(got), `"sum":5`) {
			t.Errorf("result = %s", got)
		}
	})

	t.Run("non-conforming result is a HandlerError", func(t *testing.T) {
		_, err := p.CallTool(ctx, "typed", []byte(`{"lie":true}`))
		var te *runtime.ToolError
		if !errors.As(err, &te) || te.Kind != runtime.ToolErrorKindHandlerError {
			t.Fatalf("err = %v (%T), want HandlerError ToolError", err, err)
		}
		if !strings.Contains(te.Message, "output") {
			t.Errorf("message = %q, want it to name the output schema", te.Message)
		}
	})
}

// CJS code in a bundle that require()s a Node builtin at load time
// (google-auth-library's `require("child_process")`, say) needs the
// bundle to declare its own `require`: the JS runtime gives an ES
// module none, so esbuild's shim threw "Dynamic require of ... is not
// supported" before the particle could load.
func TestRuntime_BundledCJS_RequiresBuiltin(t *testing.T) {
	ctx := context.Background()
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{Data: []byte(`import dep from "./dep.cjs";
export default {
  name: "cjs-require",
  description: "CJS dependency that requires a builtin.",
  version: "0.1.0",
  capabilities: {},
  tools: {
    probe: {
      description: "Report what the CJS dependency loaded",
      inputSchema: { type: "object", properties: {} },
      handler: async () => dep,
    },
  },
};`)},
		"dep.cjs": &fstest.MapFile{Data: []byte(`const childProcess = require("child_process");
const os = require("os");
module.exports = { spawn: typeof childProcess.spawn, eol: JSON.stringify(os.EOL) };
`)},
	}
	res, err := build.Build(ctx, build.Options{CacheDir: testcache.Dir(t), Source: src, NoTypeCheck: true})
	if err != nil {
		t.Fatalf("build.Build: %v", err)
	}
	rt, credStore, kvStore, cleanup := newRuntime(t, ctx)
	defer cleanup()
	p, err := rt.NewParticle(ctx, res.Particle, credStore, kvStore, nil)
	if err != nil {
		t.Fatalf("NewParticle: %v", err)
	}
	defer p.Close(ctx)
	got, err := p.CallTool(ctx, "probe", []byte(`{}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !strings.Contains(string(got), `"spawn":"function"`) {
		t.Errorf("result = %s, want child_process.spawn to be a function", got)
	}
}
