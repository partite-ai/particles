package build_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/partite-ai/particles/internal/build"
	"github.com/partite-ai/particles/internal/testcache"
)

// All build tests run against the real watigo backend (the wasm
// artifacts are go:embed'd; `make embed` populates the dir). Tests
// that don't need npm fetch-resolution run offline; the resolver path
// is exercised through the dedicated resolver test below and is
// gated on -short / PARTICLE_OFFLINE_TESTS.

func TestBuild_HappyPath(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`export default {
  name: "echo-tools",
  description: "Echo a string back.",
  version: "0.1.0",
  capabilities: {},
  tools: {
    echo: {
      description: "Echo the input",
      inputSchema: { type: "object", properties: { input: { type: "string" } } },
      handler: async ({ input }: { input: string }) => ({ result: input }),
    },
  },
};
`),
		},
	}

	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	manifest := readFile(t, res.Particle, "manifest.json")
	for _, want := range []string{
		`"name":"echo-tools"`,
		`"version":"0.1.0"`,
		`"name":"echo"`,
	} {
		if !strings.Contains(string(manifest), want) {
			t.Errorf("manifest missing %q; full payload:\n%s", want, manifest)
		}
	}

	bundle := readFile(t, res.Particle, "bundle.mjs")
	if len(bundle) == 0 {
		t.Error("bundle.mjs is empty")
	}
	if _, err := fs.Stat(res.Particle, "bundle.mjs.map"); err != nil {
		t.Errorf("bundle.mjs.map missing: %v", err)
	}

	buildInfo := readFile(t, res.Particle, "build-info.json")
	if !strings.Contains(string(buildInfo), `"runtimeApi": "0.1.0"`) {
		t.Errorf("build-info.json missing runtimeApi: %s", buildInfo)
	}
}

func TestBuild_FilesystemCapability(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`export default {
  name: "fs-tools",
  description: "Filesystem mounts.",
  version: "0.1.0",
  capabilities: {
    filesystem: {
      mounts: {
        data: { description: "report output", path: "/data", access: "readwrite", required: true },
        config: { description: "config files", path: "/etc/app", access: "readonly" },
      },
      temp: {
        scratch: { description: "scratch space", path: "/tmp/work", maxSize: "1MB" },
      },
    },
  },
  tools: {
    noop: {
      description: "no-op",
      inputSchema: { type: "object", properties: {} },
      handler: async () => ({ ok: true }),
    },
  },
};
`),
		},
	}

	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t), Source: src, NoTypeCheck: true})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	manifest := string(readFile(t, res.Particle, "manifest.json"))
	for _, want := range []string{
		`"filesystem"`,
		`"path":"/data"`,
		`"access":"readwrite"`,
		`"required":true`,
		`"description":"report output"`,
		`"path":"/etc/app"`,
		`"access":"readonly"`,
		`"path":"/tmp/work"`,
		`"maxSize":"1MB"`,
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest missing %q; full payload:\n%s", want, manifest)
		}
	}
}

// A particle that imports @partite-ai/particle-kv must declare
// capabilities.kv in its manifest. The build pipeline catches the
// missing declaration via the importscan vs. manifest cross-check
// so authors hit it at build time instead of as a runtime
// kv-error::not-declared on first invocation.
func TestBuild_RejectsKVImportWithoutDeclaration(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`import { kv } from "@partite-ai/particle-kv";
export default {
  name: "kv-tool",
  description: "Uses kv without declaring it.",
  version: "0.1.0",
  capabilities: {},
  tools: {
    get: {
      description: "Read a value",
      inputSchema: { type: "object", properties: { k: { type: "string" } } },
      handler: async ({ k }: { k: string }) => ({ v: await kv.get(k) }),
    },
  },
};
`),
		},
	}
	_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t), Source: src, NoTypeCheck: true})
	if err == nil {
		t.Fatal("expected error for kv import without manifest declaration")
	}
	var be *build.Error
	if !errors.As(err, &be) {
		t.Fatalf("error type: got %T, want *build.Error", err)
	}
	if be.Phase != build.PhaseManifestExtract {
		t.Errorf("phase = %v, want PhaseManifestExtract", be.Phase)
	}
	if !strings.Contains(err.Error(), "capabilities.kv") {
		t.Errorf("error should mention capabilities.kv: %v", err)
	}
}

// Declaring capabilities.kv = { enabled: true } in the manifest
// lets the kv import resolve cleanly — same source as the
// rejection case above, plus the declaration. The emitted
// manifest.json carries the kv block.
func TestBuild_AcceptsKVImportWithDeclaration(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`import { kv } from "@partite-ai/particle-kv";
export default {
  name: "kv-tool",
  description: "Uses kv with declaration.",
  version: "0.1.0",
  capabilities: { kv: { enabled: true } },
  tools: {
    get: {
      description: "Read a value",
      inputSchema: { type: "object", properties: { k: { type: "string" } } },
      handler: async ({ k }: { k: string }) => ({ v: await kv.get(k) }),
    },
  },
};
`),
		},
	}
	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t), Source: src, NoTypeCheck: true})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	manifest := string(readFile(t, res.Particle, "manifest.json"))
	if !strings.Contains(manifest, `"kv":{"enabled":true}`) {
		t.Errorf("manifest should carry kv:{enabled:true}; got:\n%s", manifest)
	}
}

func TestBuild_RejectsBareSpecifier(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`import _ from "lodash";
export default { name: "x", description: "x", version: "0.1.0", capabilities: {}, tools: {} };
`),
		},
	}
	_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err == nil {
		t.Fatal("expected error for bare specifier import")
	}
	var be *build.Error
	if !errors.As(err, &be) {
		t.Fatalf("error type: got %T, want *build.Error", err)
	}
	if be.Phase != build.PhaseImportScan {
		t.Errorf("phase = %v, want PhaseImportScan", be.Phase)
	}
	if !strings.Contains(err.Error(), "lodash") {
		t.Errorf("error should mention the offending specifier: %v", err)
	}
}

func TestBuild_MissingEntryPoint(t *testing.T) {
	src := fstest.MapFS{
		"otherfile.ts": &fstest.MapFile{Data: []byte(`export const x = 1;`)},
	}
	_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err == nil {
		t.Fatal("expected error when no Particlefile is present")
	}
}

func TestBuild_RejectsMalformedManifest(t *testing.T) {
	src := fstest.MapFS{
		// Missing tools field — caught by introspect's validateAndSerialize.
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`export default { name: "x", description: "x", version: "0.1.0" };`),
		},
	}
	_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err == nil {
		t.Fatal("expected validation error for missing tools field")
	}
	var be *build.Error
	if !errors.As(err, &be) {
		t.Fatalf("error type: got %T, want *build.Error", err)
	}
	if be.Phase != build.PhaseManifestExtract {
		t.Errorf("phase = %v, want PhaseManifestExtract", be.Phase)
	}
	if !strings.Contains(err.Error(), "invalid-manifest") {
		t.Errorf("error should carry invalid-manifest variant case: %v", err)
	}
}

// A non-semver version string fails the manifest-extract phase
// at the build level — same plumbing as other invalid-manifest
// errors. Catches typos like `"latest"` or shortened forms like
// `"1.2"` before they reach the registry.
func TestBuild_RejectsNonSemverVersion(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`export default { name: "x", description: "x", version: "latest", capabilities: {}, tools: {} };`),
		},
	}
	_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err == nil {
		t.Fatal("expected validation error for non-semver version")
	}
	var be *build.Error
	if !errors.As(err, &be) {
		t.Fatalf("error type: got %T, want *build.Error", err)
	}
	if be.Phase != build.PhaseManifestExtract {
		t.Errorf("phase = %v, want PhaseManifestExtract", be.Phase)
	}
	if !strings.Contains(err.Error(), "semver") {
		t.Errorf("error should mention semver: %v", err)
	}
}

// An unknown credential method type fails build-time validation
// — same plumbing as the unknown-capability check. Without this,
// a manifest typo like `type: "apike"` would slip past introspect
// (which only enforces shape) and surface much later as a runtime
// substitution error far from the offending field.
func TestBuild_RejectsUnknownCredentialMethodType(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`export default {
				name: "x",
				description: "x",
				version: "0.1.0",
				capabilities: {},
				credentials: { svc: { methods: { x: { type: "telepathy" } } } },
				tools: {},
			};`),
		},
	}
	_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err == nil {
		t.Fatal("expected validation error for unknown method type")
	}
	if !strings.Contains(err.Error(), "telepathy") {
		t.Errorf("error should name the offending type: %v", err)
	}
	if !strings.Contains(err.Error(), "credentials.svc.methods.x") {
		t.Errorf("error should point at the offending path: %v", err)
	}
}

// A JS source always yields `runtime: "js"` in manifest.json — the
// builder writes that field based on the build path it dispatched
// into (here, .ts → buildJS), not anything the user's bundle
// declared via get-manifest.
func TestBuild_JS_EmitsJSRuntime(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": &fstest.MapFile{
			Data: []byte(`export default {
				name: "x",
				description: "x",
				version: "0.1.0",
				capabilities: {},
				tools: {},
			};`),
		},
	}
	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source:      src,
		NoTypeCheck: true,
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	mf, err := fs.ReadFile(res.Particle, "manifest.json")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if !strings.Contains(string(mf), `"runtime":"js"`) {
		t.Errorf("manifest missing js runtime field:\n%s", mf)
	}
}

// readFile reads `name` from the result FS, t.Fatal on failure.
func readFile(t *testing.T, fsys fs.FS, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("read %s from result FS: %v", name, err)
	}
	return data
}

// An apikey location missing the field its kind uses fails the
// build. The WIT record leaves both fields optional, so without this
// the mistake would surface only at credential setup.
func TestBuild_RejectsIncompleteAPIKeyLocation(t *testing.T) {
	cases := []struct {
		location string
		want     string // "" = builds
	}{
		{`{ kind: "header" }`, "name"},
		{`{ kind: "query-param" }`, "name"},
		{`{ kind: "auth-scheme" }`, "scheme"},
		{`{ kind: "header", name: "X-API-Key" }`, ""},
		{`{ kind: "auth-scheme", scheme: "Bearer" }`, ""},
	}
	for _, c := range cases {
		t.Run(c.location, func(t *testing.T) {
			src := fstest.MapFS{
				"Particlefile.ts": &fstest.MapFile{Data: []byte(`export default {
  name: "x", description: "x", version: "0.1.0",
  capabilities: { http: { allowedHosts: ["example.com"] } },
  credentials: { api: { hosts: ["example.com"], required: true, methods: {
    key: { type: "apikey", description: "key", location: ` + c.location + ` },
  } } },
  tools: {},
};`)},
			}
			_, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
				Source:      src,
				NoTypeCheck: true,
			})
			if c.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected validation error for incomplete location")
			}
			var be *build.Error
			if !errors.As(err, &be) || be.Phase != build.PhaseManifestExtract {
				t.Errorf("want a PhaseManifestExtract build error, got %v", err)
			}
			if !strings.Contains(err.Error(), "credentials.api.methods.key.location") || !strings.Contains(err.Error(), "`"+c.want+"`") {
				t.Errorf("error should name the method and the missing field %q: %v", c.want, err)
			}
		})
	}
}
