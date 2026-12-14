package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi"

	"github.com/partite-ai/particles/credentials"
	gen_health "github.com/partite-ai/particles/internal/bindings/particle/runtime/health"
	gen_manifest "github.com/partite-ai/particles/internal/bindings/particle/runtime/manifest"
	gen_tools "github.com/partite-ai/particles/internal/bindings/particle/runtime/tools"
	"github.com/partite-ai/particles/internal/hostmeter"
	"github.com/partite-ai/particles/internal/trace"
	"github.com/partite-ai/particles/kv"
)

// Canonical WIT export names the runtime publishes — see
// components/js-runtime/wit/runtime.wit (and the matching
// components/python-runtime/wit/runtime.wit for the Python engine).
const (
	toolsInterface    = "particle:runtime/tools@0.1.0"
	healthInterface   = "particle:runtime/health@0.1.0"
	manifestInterface = "particle:runtime/manifest@0.1.0"
)

// runtimeBundleLayout returns (artifact-filename, mount-path) for
// the bundle file the JS / Python runtimes load at startup. Two
// pieces because the same bytes are read from the particle FS at
// the artifact name and mounted at the wasi:filesystem path the in-
// runtime loader looks under.
//
// For RuntimeWasm there is no bundle file — the component IS the
// runtime — so both return values are empty and the caller skips
// the bundle-required check.
func runtimeBundleLayout(rt RuntimeKind) (artifact, mountPath string, err error) {
	switch rt {
	case RuntimeJS:
		return "bundle.mjs", "particle/bundle.mjs", nil
	case RuntimePython:
		return "bundle.py", "particle/bundle.py", nil
	case RuntimeWasm:
		return "", "", nil
	default:
		return "", "", fmt.Errorf("unknown runtime %q", rt)
	}
}

// ToolDef is the metadata for one tool the particle exposes.
// Mirrors the WIT `tool-def` record.
type ToolDef struct {
	Name        string
	Description string
	// InputSchemaJSON is the JSON-Schema bytes the tool's
	// `inputSchema` was serialized to at build time. Object-
	// rooted Draft 2020-12.
	InputSchemaJSON []byte
	// OutputSchemaJSON is the JSON-Schema bytes the tool's
	// optional `outputSchema` was serialized to. Empty when the
	// tool declares no output schema. Object-rooted Draft
	// 2020-12; CallTool validates the handler's result against it.
	OutputSchemaJSON []byte
}

// ToolError is a typed error returned by [Particle.CallTool]. The
// concrete underlying value is one of [ToolErrorNotFound],
// [ToolErrorInvalidArguments], [ToolErrorHandlerError],
// [ToolErrorCapabilityDenied]. Use a type switch to dispatch.
type ToolError struct {
	// Kind classifies the error. Mirrors the WIT variant.
	Kind ToolErrorKind
	// Message is the one-line summary the guest constructed.
	// Empty for kinds that don't carry a payload (NotFound).
	Message string
	// Stack is the guest's stack trace at the throw site, when
	// available. Empty when the guest had no stack to share
	// (string throws, WIT-variant throws, primitive throws).
	Stack string
	// Stderr is whatever the guest wrote to wasi:cli/stderr
	// between particle instantiation and the error return —
	// captured host-side, filled in by the runtime when
	// decoding the error.
	Stderr string
}

// ToolErrorKind is the variant case discriminator.
type ToolErrorKind int

const (
	ToolErrorKindNotFound ToolErrorKind = iota + 1
	ToolErrorKindInvalidArguments
	ToolErrorKindHandlerError
	ToolErrorKindCapabilityDenied
)

func (e *ToolError) Error() string {
	var head string
	switch e.Kind {
	case ToolErrorKindNotFound:
		return "tool not found"
	case ToolErrorKindInvalidArguments:
		head = "invalid arguments: " + e.Message
	case ToolErrorKindHandlerError:
		head = "handler error: " + e.Message
	case ToolErrorKindCapabilityDenied:
		head = "capability denied: " + e.Message
	default:
		head = fmt.Sprintf("tool error (kind=%d): %s", e.Kind, e.Message)
	}
	return appendDiagnostics(head, e.Stack, e.Stderr)
}

// PingStatus mirrors the WIT enum.
type PingStatus int

const (
	PingStatusOK PingStatus = iota + 1
	PingStatusDegraded
	PingStatusUnhealthy
)

// PingResult mirrors the WIT record.
type PingResult struct {
	Status  PingStatus
	Message string
	Details string
}

// HealthError is returned when a particle's ping handler errors or
// the particle didn't declare one.
type HealthError struct {
	NotImplemented bool
	Message        string
	Stack          string // guest stack at the throw site, when available
	Stderr         string // captured wasi:cli/stderr, filled by the runtime
}

func (e *HealthError) Error() string {
	if e.NotImplemented {
		return "ping: not implemented"
	}
	return appendDiagnostics("ping: handler error: "+e.Message, e.Stack, e.Stderr)
}

// Particle is one running instance of a particle, scoped to a
// single archive / build output. Hosts construct it via
// [Runtime.NewParticle], call ListTools / CallTool / Ping against
// it, and Close when done.
//
// A Particle is not safe for concurrent use: it is one wasm
// instance, which runs one call at a time. Hosts must not call
// ListTools, CallTool or Ping on it from several goroutines at once;
// to serve calls concurrently, serialize them or create one
// Particle per concurrent caller from the same artifact.
type Particle struct {
	manifest Manifest

	// store holds the particle's instance and everything it made;
	// its data is the particle's [particleHost].
	store *watigo.Store
	inst  *component.Instance

	// ownComp and ownPre are the component a wasm particle compiled
	// for itself, which Close releases, or nil for a particle on a
	// shared language runtime.
	ownComp *component.Component
	ownPre  *component.InstancePre

	// Captured wasi:cli/stderr — surfaced when a wasm trap
	// hides the actual diagnostic. Reset by readStderr.
	stderr *stderrTail

	// schemas holds one compiled validator per tool, compiled
	// lazily from the manifest on first CallTool. Per design
	// doc §6, all input validation runs in Go before entering
	// wasm; this map is what enforces it.
	schemasOnce   sync.Once
	schemas       map[string]*jsonschema.Resolved
	outputSchemas map[string]*jsonschema.Resolved
	schemasErr    error
}

// NewParticle loads a particle's artifact (the fs.FS produced by
// [build.Build] — typically an archive unpacked into memory or
// os.DirFS over a directory) and brings up an instance.
//
// credStore and kvStore are the per-particle Store views the
// host capabilities read and write through; obtain them from a
// backend's Scoped helper (e.g. credsqlite.Backend.Scoped). Both
// are required — every particle imports the credentials and kv
// host shims unconditionally.
//
// mounts maps each declared filesystem mount's NAME (the key in
// `capabilities.filesystem.mounts` / `.temp`) to the backing
// fs.FS the host supplies for it. Pass an empty or nil map when
// the particle declares no mounts. The runtime validates the map
// against the manifest: a supplied name the manifest didn't
// declare is rejected, a required mount or any temp mount that's
// absent is an error, and a mount declared `readonly` has its FS
// wrapped so writes are refused regardless of what the host
// handed in. A writable mount's FS reaches wasi:filesystem as-is,
// so write capability flows from the fs.File implementations.
//
// Failure modes:
//
//   - missing or invalid manifest.json
//   - missing bundle.mjs
//   - particle declares a capability the [Runtime] wasn't
//     configured with (the runtime requires every declared
//     capability to be backed by a real Manager, never a stub)
//   - a required mount is missing, or a supplied mount isn't declared
//   - wasm instantiation failure
func (r *Runtime) NewParticle(ctx context.Context, particleFS fs.FS, credStore credentials.Store, kvStore kv.Store, mounts map[string]fs.FS, opts ...ParticleOption) (*Particle, error) {
	if particleFS == nil {
		return nil, errors.New("runtime: NewParticle: particleFS is required")
	}
	if credStore == nil {
		return nil, errors.New("runtime: NewParticle: credStore is required")
	}
	if kvStore == nil {
		return nil, errors.New("runtime: NewParticle: kvStore is required")
	}
	return r.newParticleInternal(ctx, particleFS, credStore, kvStore, mounts, applyParticleOptions(opts))
}

// newParticleInternal is the un-validated, no-options-parsing core
// that NewParticle and IntrospectParticle both call into. Callers
// pass a fully-resolved [particleConfig] — the public NewParticle
// builds one from variadic options, IntrospectParticle constructs
// one directly with `introspectMode: true` so the trap-mode wiring
// is a private concern, not a public option that callers could
// pass alongside the wrong stores.
func (r *Runtime) newParticleInternal(ctx context.Context, particleFS fs.FS, credStore credentials.Store, kvStore kv.Store, mounts map[string]fs.FS, cfg particleConfig) (*Particle, error) {
	manifest, err := LoadManifest(particleFS)
	if err != nil {
		return nil, fmt.Errorf("runtime: NewParticle: %w", err)
	}

	// Pick the wasm component to instantiate. JS / Python use the
	// shared preloaded images; Wasm particles ARE their component,
	// loaded fresh from particle.wasm in the artifact. All three
	// kinds export the same particle:runtime contract.
	selectedRuntime := manifest.ResolvedRuntime()
	pre, build, err := r.preloadedInstancePre(ctx, manifest.ResolvedRuntimeSpec(), particleFS)
	if err != nil {
		return nil, fmt.Errorf("runtime: NewParticle: %w", err)
	}
	// ownComp is the component a wasm particle loads for itself. The
	// particle owns it, and Close releases its compiled code; until
	// NewParticle hands the particle back, a failure releases it here.
	var ownComp *component.Component
	var ownPre *component.InstancePre
	if selectedRuntime == RuntimeWasm {
		ownComp, ownPre, err = r.loadWasmComponent(particleFS)
		if err != nil {
			return nil, fmt.Errorf("runtime: NewParticle: %w", err)
		}
		pre = ownPre
		defer func() {
			if ownComp != nil {
				ownPre.Close()
				ownComp.Close()
			}
		}()
	}
	bundleFilename, _, err := runtimeBundleLayout(selectedRuntime)
	if err != nil {
		return nil, fmt.Errorf("runtime: NewParticle: %w", err)
	}

	// Built-in runtime files live under a single read-only "/" preopen
	// — the merged view the JS / Python / wasm runtimes have always
	// seen. JS / Python read their bundle from `/particle/bundle.{mjs,py}`
	// (the JS module loader resolves `import("/particle/bundle.mjs")`
	// against this "/" root, so the artifact must stay reachable there);
	// the rest of the artifact rides along (Python's `_deps/site-packages`
	// wheels, author data files). Python additionally needs its runtime
	// build's CPython stdlib at /usr/local/lib/python<version> and the
	// runtime bootstrap at /runtime.
	if err := validateParticleBundle(particleFS, bundleFilename); err != nil {
		return nil, fmt.Errorf("runtime: NewParticle: %w", err)
	}
	builtins := map[string]fs.FS{"particle": particleFS}
	var wasiEnv []string
	var reserved []string // guest paths the runtime's files take
	if selectedRuntime == RuntimePython {
		pb := r.python.build(build)
		stdlibFS, bootstrapFS, err := pb.files()
		if err != nil {
			return nil, fmt.Errorf("runtime: load the Python runtime (%s): %w", build.build, err)
		}
		builtins[pb.stdlibMountPath()] = stdlibFS
		builtins["runtime"] = bootstrapFS
		wasiEnv = []string{"PYTHONHOME=/usr/local", "PYTHONNOUSERSITE=1"}
		if cfg.stdout != nil {
			// Python buffers print's output when it isn't a terminal's,
			// and would hold it until the buffer filled.
			wasiEnv = append(wasiEnv, "PYTHONUNBUFFERED=1")
		}
		reserved = []string{"/" + pb.stdlibMountPath(), "/runtime"}
	}
	builtinFS := newMountedFS(builtins)

	// User-declared mounts each get their own preopen at their guest
	// path; the guest's libc resolves an absolute open against the
	// longest-matching preopen, so "/data" wins over the catch-all "/".
	// buildMountPreopens validates against the manifest (required
	// present, undeclared rejected, read-only enforced).
	entries := []wasi.Preopen{
		{Path: "/", FS: wasi.ImmutableFS{FS: builtinFS}},
	}
	userEntries, err := buildMountPreopens(manifest, mounts)
	if err != nil {
		return nil, fmt.Errorf("runtime: NewParticle: %w", err)
	}
	reserved = append(reserved, "/particle")
	for _, e := range userEntries {
		for _, r := range reserved {
			if pathsOverlap(e.Path, r) {
				return nil, fmt.Errorf("runtime: NewParticle: mount path %q overlaps the runtime-reserved path %q", e.Path, r)
			}
		}
	}
	entries = append(entries, userEntries...)

	policy := newHTTPPolicyDescriptor(manifest.Capabilities.HTTP.AllowedHosts)

	// HTTP wiring branches on introspect mode:
	//   - Normal: per-particle httpPolicy that gates against
	//     allowedHosts and substitutes credential placeholders.
	//     The inner doer comes from cfg.httpClientFactory, which
	//     receives `policy` so its http.Client (or equivalent) can
	//     install HTTPPolicy.CheckRedirect and re-validate redirect
	//     hops against the same allowed-hosts set.
	//   - Introspect: trap doer that returns
	//     ErrIntrospectMode for every outbound — the synthesized
	//     get-manifest particle has no real HTTP policy to enforce,
	//     and we want module-scope fetch() to surface the explicit
	//     introspect error.
	var httpClient HTTPDoer
	if cfg.introspectMode {
		httpClient = introspectTrapHTTPDoer{}
	} else {
		inner := cfg.httpClientFactory(policy)
		// Tracing wraps the factory output so traces capture the
		// bytes as they leave the policy, not as a custom factory
		// might internally reshape them.
		if cfg.traceLevel > TraceOff && cfg.traceWriter != nil {
			inner = &TracingHTTPDoer{
				Inner: inner,
				W:     cfg.traceWriter,
				Level: cfg.traceLevel,
			}
		}
		httpClient = newHTTPPolicy(
			policy,
			inner,
			credStore,
			manifest.declaredCredentialNames(),
			credentialHostBindings(manifest),
			func(ctx context.Context, id string) (credentials.AccessToken, error) {
				return r.cfg.Credentials.RotateAccessToken(ctx, credStore, policy, id)
			},
		)
	}

	stderr := &stderrTail{}
	wcfg := wasi.Config{
		Args:       []string{"particle-runtime"},
		Env:        wasiEnv,
		Preopens:   entries,
		Stdout:     cfg.stdout,
		Stderr:     stderr,
		HTTPClient: httpClient,
		Now:        cfg.clock,
	}

	// wasi:logging is a JS-runtime-only import: the QuickJS engine
	// routes console.* through it. The Python runtime writes
	// directly to wasi:cli/stderr (captured by the per-instance
	// stderr buffer above), so it doesn't import wasi:logging.
	//
	// We wrap the user-supplied log callback so every log line ALSO
	// lands in the per-particle stderr buffer. That keeps
	// `ToolError.Stderr` (and the other error-type Stderr fields)
	// honest across JS and Python: both engines' diagnostics end up
	// in the same buffer regardless of which sink they targeted on
	// the guest side.
	userLog := cfg.log
	mirrorLog := func(c context.Context, level LogLevel, scope, message string) {
		if userLog != nil {
			userLog(c, level, scope, message)
		}
		fmt.Fprintf(stderr, "[%s] %s\n", level, message)
	}

	// The particle:host capabilities. Every runtime imports them
	// unconditionally, so they must be satisfied at instantiation.
	credHost, err := r.cfg.Credentials.NewHost(credStore, policy)
	if err != nil {
		return nil, fmt.Errorf("runtime: build credentials host: %w", err)
	}

	// KV is gated by the manifest: undeclared particles get a
	// denied-trap Store so every kv call surfaces
	// kv-error::not-declared. The capability is served either way
	// because the guest's WIT-level import of particle:host/kv@0.1.0
	// is unconditional — skipping it would fail instantiation rather
	// than failing the kv call at use time.
	//
	// Introspect mode is exempt: the caller passes the introspect
	// trap (which reports "not allowed during get-manifest") and the
	// manifest doesn't exist yet — it's the very thing get-manifest
	// computes — so there's nothing to gate against. Leave its trap
	// in place so a stray module-scope kv call surfaces the
	// introspect message, not a misleading not-declared.
	kvActive := kvStore
	if !cfg.introspectMode && !manifest.Capabilities.KVGranted() {
		kvActive = kv.NewDeniedTrapStore()
	}
	kvHost, err := kv.NewHost(kvActive)
	if err != nil {
		return nil, fmt.Errorf("runtime: build kv host: %w", err)
	}

	// MemoryLimit 0 leaves watigo's default.
	limits := watigo.Limits{MemoryBytes: int(min(r.cfg.MemoryLimit, math.MaxInt))}
	store := watigo.NewStore(r.cfg.Engine,
		watigo.WithLocal(particleHosts, &particleHost{
			logging:     &loggingImpl{cb: mirrorLog},
			credentials: credHost,
			kv:          kvHost,
		}),
		wasi.WithConfig(wcfg),
		watigo.WithLimits(limits),
		// Host calls don't count against a call's CPU budget.
		watigo.WithHostCallObserver(hostmeter.Observer{}))

	inst, err := pre.Instantiate(ctx, store)
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("runtime: instantiate: %w\nstderr:\n%s", err, stderrSinkBytes(stderr))
	}

	// Note: we deliberately do NOT call `wizer-initialize` here.
	// The component is pre-initialized by `wasm-rquickjs optimize`
	// at build time (Wizer baked the QuickJS startup state into
	// the artifact), and the wrapper crate's get_js_state
	// transitions WizerPreInitialized → Initialized lazily on the
	// first export call. Calling wizer-initialize again post-snapshot
	// is unsafe.

	p := &Particle{
		manifest: manifest,
		store:    store,
		inst:     inst,
		stderr:   stderr,
		ownComp:  ownComp,
		ownPre:   ownPre,
	}
	ownComp = nil
	return p, nil
}

// Manifest returns the particle's parsed manifest (read-only).
func (p *Particle) Manifest() Manifest { return p.manifest }

// Close releases the particle: its instance, everything the instance
// made (open files, pending HTTP bodies), and a wasm particle's own
// compiled component. Safe to call more than once.
func (p *Particle) Close(ctx context.Context) error {
	var errs []error
	if p.store != nil {
		errs = append(errs, p.store.Close())
		p.store, p.inst = nil, nil
	}
	if p.ownComp != nil {
		errs = append(errs, p.ownPre.Close(), p.ownComp.Close())
		p.ownComp, p.ownPre = nil, nil
	}
	return errors.Join(errs...)
}

// call runs f, a call into the particle named op, under the CPU budget
// in opts, as a trace task named traceName. A call the budget cut
// short is a *BudgetExceededError.
func (p *Particle) call(ctx context.Context, op, traceName string, opts []CallOption, f func(ctx context.Context) error) error {
	if p.store == nil {
		return fmt.Errorf("runtime: %s: particle is closed", op)
	}
	ctx, lim, stop := armLimit(ctx, opts)
	defer stop()
	err := trace.Call(ctx, traceName, f)
	if lim != nil && lim.Tripped() {
		return &BudgetExceededError{Op: op, Budget: lim.budget, Used: lim.Used()}
	}
	return err
}

// -----------------------------------------------------------------------------
// ListTools / CallTool / Ping
// -----------------------------------------------------------------------------

// ensureSchemas lazily compiles each tool's input and output
// schemas on first CallTool from the manifest — no round-trip into
// wasm, since the manifest already carries every tool's schemas.
// Compiled once per Particle; subsequent calls reuse the cached
// maps. Tools without an outputSchema have no entry in the output
// map.
//
// A failure here is sticky (cached in schemasErr) — if a manifest
// schema can't be compiled, every CallTool will surface the same
// error rather than retrying.
func (p *Particle) ensureSchemas() (inputs, outputs map[string]*jsonschema.Resolved, err error) {
	p.schemasOnce.Do(func() {
		tools := p.manifest.ToolDefs()
		in := make(map[string]*jsonschema.Resolved, len(tools))
		out := make(map[string]*jsonschema.Resolved)
		for _, td := range tools {
			s, err := compileToolSchema(td.InputSchemaJSON)
			if err != nil {
				p.schemasErr = fmt.Errorf("tool %q: %w", td.Name, err)
				return
			}
			if s != nil {
				in[td.Name] = s
			}
			o, err := compileToolSchema(td.OutputSchemaJSON)
			if err != nil {
				p.schemasErr = fmt.Errorf("tool %q: output schema: %w", td.Name, err)
				return
			}
			if o != nil {
				out[td.Name] = o
			}
		}
		p.schemas = in
		p.outputSchemas = out
	})
	return p.schemas, p.outputSchemas, p.schemasErr
}

// ListTools returns the metadata for every tool the particle's
// default export declares. Enters wasm to call the runtime's
// list-tools export — the live bundle is the source of truth.
// This feeds manifest generation at build time; at run time,
// callers (CallTool, `particle run`, MCP serving) read the
// declared tools from the manifest instead — see [Manifest.ToolDefs].
func (p *Particle) ListTools(ctx context.Context, opts ...CallOption) ([]ToolDef, error) {
	tools, err := gen_tools.Bind(p.inst)
	if err != nil {
		return nil, fmt.Errorf("runtime: %s: %w", toolsInterface, err)
	}
	var defs []gen_tools.ToolDef
	err = p.call(ctx, "list-tools", "list-tools", opts, func(ctx context.Context) error {
		var err error
		defs, err = tools.ListTools(ctx)
		return err
	})
	var budget *BudgetExceededError
	if errors.As(err, &budget) {
		return nil, err
	}
	if err != nil {
		return nil, p.wrapTrap(err, "list-tools")
	}
	out := make([]ToolDef, 0, len(defs))
	for _, d := range defs {
		td := ToolDef{Name: d.Name, Description: d.Description}
		if d.InputSchemaJson != "" {
			td.InputSchemaJSON = []byte(d.InputSchemaJson)
		}
		if d.OutputSchemaJson.Some && d.OutputSchemaJson.Val != "" {
			td.OutputSchemaJSON = []byte(d.OutputSchemaJson.Val)
		}
		out = append(out, td)
	}
	return out, nil
}

// CallTool invokes the named tool with `argumentsJSON`. The
// arguments are validated host-side against the tool's input
// schema (design doc §6 "Argument validation: host-side only")
// before the call enters wasm; if validation fails, the returned
// error is *ToolError with Kind == ToolErrorKindInvalidArguments.
// Returns the tool's JSON-encoded result on success. If the tool
// declares an output schema, the result is validated against it
// and a mismatch is returned as *ToolError with Kind ==
// ToolErrorKindHandlerError.
func (p *Particle) CallTool(ctx context.Context, name string, argumentsJSON []byte, opts ...CallOption) ([]byte, error) {
	schemas, outputSchemas, err := p.ensureSchemas()
	if err != nil {
		return nil, fmt.Errorf("runtime: prepare tool schemas: %w", err)
	}
	if s, ok := schemas[name]; ok {
		if vErr := validateToolInput(s, argumentsJSON); vErr != nil {
			return nil, &ToolError{
				Kind:    ToolErrorKindInvalidArguments,
				Message: vErr.Error(),
			}
		}
	}
	// Tools not in the schemas map (e.g., a name the JS bundle
	// doesn't recognize) fall through to wasm so the runtime's
	// own NotFound error path produces the canonical message.

	tools, err := gen_tools.Bind(p.inst)
	if err != nil {
		return nil, fmt.Errorf("runtime: %s: %w", toolsInterface, err)
	}
	var result string
	err = p.call(ctx, "call-tool", "call-tool-"+name, opts, func(ctx context.Context) error {
		var err error
		result, err = tools.CallTool(ctx, name, string(argumentsJSON))
		return err
	})
	if err != nil {
		var budget *BudgetExceededError
		if errors.As(err, &budget) {
			return nil, err
		}
		if wErr, ok := err.(gen_tools.ToolError); ok {
			te := toolErrorFromWIT(wErr)
			te.Stderr = stderrSinkBytes(p.stderr)
			return nil, te
		}
		return nil, p.wrapTrap(err, "call-tool")
	}
	if vErr := validateToolOutput(outputSchemas[name], []byte(result)); vErr != nil {
		return nil, &ToolError{
			Kind:    ToolErrorKindHandlerError,
			Message: fmt.Sprintf("result does not match output schema: %v", vErr),
			Stderr:  stderrSinkBytes(p.stderr),
		}
	}
	return []byte(result), nil
}

// ManifestError is the typed error variant returned by
// [Particle.GetManifest]. Kind discriminates between
// `bundle-load-error` (the runtime couldn't load the user's
// handler module) and `invalid-manifest` (the bundle loaded but
// its declared shape didn't match the contract).
type ManifestError struct {
	Kind    ManifestErrorKind
	Message string
	Stack   string // guest stack at the throw site, when available
	Stderr  string // captured wasi:cli/stderr, filled by the runtime
}

// ManifestErrorKind names the variant case.
type ManifestErrorKind int

const (
	ManifestErrorKindBundleLoadError ManifestErrorKind = iota + 1
	ManifestErrorKindInvalidManifest
)

func (e *ManifestError) Error() string {
	// Hyphenated to match the WIT variant case names — keeps the
	// error substring stable for callers grep-ing for
	// "bundle-load-error" / "invalid-manifest".
	var head string
	switch e.Kind {
	case ManifestErrorKindBundleLoadError:
		head = "bundle-load-error: " + e.Message
	case ManifestErrorKindInvalidManifest:
		head = "invalid-manifest: " + e.Message
	default:
		head = fmt.Sprintf("manifest error (kind=%d): %s", e.Kind, e.Message)
	}
	return appendDiagnostics(head, e.Stack, e.Stderr)
}

// appendDiagnostics joins the user-visible summary with the
// operator-visible stack and stderr, when present. Format is
// stable: stack and stderr are each prefixed with a header line
// so callers can grep / split deterministically. Empty values
// are omitted.
func appendDiagnostics(head, stack, stderr string) string {
	if stack == "" && stderr == "" {
		return head
	}
	var b strings.Builder
	b.WriteString(head)
	if stack != "" {
		b.WriteString("\nstack:\n")
		b.WriteString(stack)
	}
	if stderr != "" {
		b.WriteString("\nstderr:\n")
		b.WriteString(stderr)
	}
	return b.String()
}

// GetManifest invokes the particle's `manifest.get-manifest` export
// and returns the typed manifest record. Every particle (current or
// future fully-WASM) describes itself through this export — a
// uniform contract the host queries at build time and at setup time.
//
// For build-time use, prefer [Runtime.IntrospectParticle] (which
// owns the trap-store + introspect-mode wiring). GetManifest on its
// own is the lower-level call that assumes the particle was already
// instantiated under the right configuration.
func (p *Particle) GetManifest(ctx context.Context, opts ...CallOption) (*Manifest, error) {
	exports, err := gen_manifest.Bind(p.inst)
	if err != nil {
		return nil, fmt.Errorf("runtime: %s: %w", manifestInterface, err)
	}
	var m gen_manifest.ParticleManifest
	err = p.call(ctx, "get-manifest", "get-manifest", opts, func(ctx context.Context) error {
		var err error
		m, err = exports.GetManifest(ctx)
		return err
	})
	if err != nil {
		var budget *BudgetExceededError
		if errors.As(err, &budget) {
			return nil, err
		}
		if wErr, ok := err.(gen_manifest.ManifestError); ok {
			me := manifestErrorFromWIT(wErr)
			me.Stderr = stderrSinkBytes(p.stderr)
			return nil, me
		}
		return nil, p.wrapTrap(err, "get-manifest")
	}
	return manifestFromWIT(m), nil
}

// Ping invokes the particle's optional `ping` health-check. Returns
// *HealthError when the particle didn't declare ping or when the
// handler errored.
func (p *Particle) Ping(ctx context.Context, opts ...CallOption) (*PingResult, error) {
	health, err := gen_health.Bind(p.inst)
	if err != nil {
		return nil, fmt.Errorf("runtime: %s: %w", healthInterface, err)
	}
	var res gen_health.PingResult
	err = p.call(ctx, "ping", "ping", opts, func(ctx context.Context) error {
		var err error
		res, err = health.Ping(ctx)
		return err
	})
	if err != nil {
		var budget *BudgetExceededError
		if errors.As(err, &budget) {
			return nil, err
		}
		if wErr, ok := err.(gen_health.HealthError); ok {
			he := healthErrorFromWIT(wErr)
			he.Stderr = stderrSinkBytes(p.stderr)
			return nil, he
		}
		return nil, p.wrapTrap(err, "ping")
	}
	pr := &PingResult{Message: res.Message.Val, Details: res.Details.Val}
	switch res.Status {
	case gen_health.StatusOk:
		pr.Status = PingStatusOK
	case gen_health.StatusDegraded:
		pr.Status = PingStatusDegraded
	case gen_health.StatusUnhealthy:
		pr.Status = PingStatusUnhealthy
	}
	return pr, nil
}

// -----------------------------------------------------------------------------
// WIT error variants → Go-idiomatic errors
// -----------------------------------------------------------------------------

// toolErrorFromWIT converts the WIT `variant tool-error` into
// *ToolError. Payload-carrying cases carry an `error-detail
// { message, stack }`.
func toolErrorFromWIT(w gen_tools.ToolError) *ToolError {
	switch v := w.(type) {
	case gen_tools.ToolErrorNotFound:
		return &ToolError{Kind: ToolErrorKindNotFound}
	case gen_tools.ToolErrorInvalidArguments:
		return &ToolError{Kind: ToolErrorKindInvalidArguments, Message: v.Value.Message, Stack: v.Value.Stack.Val}
	case gen_tools.ToolErrorHandlerError:
		return &ToolError{Kind: ToolErrorKindHandlerError, Message: v.Value.Message, Stack: v.Value.Stack.Val}
	case gen_tools.ToolErrorCapabilityDenied:
		return &ToolError{Kind: ToolErrorKindCapabilityDenied, Message: v.Value.Message, Stack: v.Value.Stack.Val}
	}
	return &ToolError{Kind: ToolErrorKindHandlerError, Message: fmt.Sprintf("unknown tool-error %T", w)}
}

// manifestErrorFromWIT converts the WIT `variant manifest-error` into
// *ManifestError. Every case carries an `error-detail` record.
func manifestErrorFromWIT(w gen_manifest.ManifestError) *ManifestError {
	switch v := w.(type) {
	case gen_manifest.ManifestErrorBundleLoadError:
		return &ManifestError{Kind: ManifestErrorKindBundleLoadError, Message: v.Value.Message, Stack: v.Value.Stack.Val}
	case gen_manifest.ManifestErrorInvalidManifest:
		return &ManifestError{Kind: ManifestErrorKindInvalidManifest, Message: v.Value.Message, Stack: v.Value.Stack.Val}
	}
	return &ManifestError{Kind: ManifestErrorKindInvalidManifest, Message: fmt.Sprintf("unknown manifest-error %T", w)}
}

func healthErrorFromWIT(w gen_health.HealthError) *HealthError {
	switch v := w.(type) {
	case gen_health.HealthErrorNotImplemented:
		return &HealthError{NotImplemented: true}
	case gen_health.HealthErrorHandlerError:
		return &HealthError{Message: v.Value.Message, Stack: v.Value.Stack.Val}
	}
	return &HealthError{Message: fmt.Sprintf("unknown health-error %T", w)}
}

// wrapTrap surfaces the captured stderr alongside a wasm trap so
// the caller sees the actual JS-level diagnostic instead of just
// "wasm error: unreachable".
func (p *Particle) wrapTrap(err error, op string) error {
	msg := stderrSinkBytes(p.stderr)
	if msg == "" {
		return fmt.Errorf("runtime: %s: %w", op, err)
	}
	return fmt.Errorf("runtime: %s: %w\nstderr:\n%s", op, err, msg)
}

// validateParticleBundle confirms `requiredBundle` exists at the
// root of `particleFS` — the entry point the language runtime's
// bootstrap will try to load. Wasm particles pass an empty
// requiredBundle (the component IS the runtime — no host-visible
// bundle file to check) and this is a no-op for them.
//
// The artifact FS itself is later mounted under "particle/" by the
// caller via mountedFS — a zero-copy view, not a memfs duplicate.
// Build-pipeline bookkeeping files (manifest.json / build-info.json
// / Particle.lock / for-wasm-particles particle.wasm) end up visible
// at /particle/<file> inside the wasi sandbox but are never read by
// any language runtime — harmless presence, worth zero special-case
// filter code.
func validateParticleBundle(particleFS fs.FS, requiredBundle string) error {
	if requiredBundle == "" {
		return nil
	}
	if _, err := fs.Stat(particleFS, requiredBundle); err != nil {
		return fmt.Errorf("read %s: %w", requiredBundle, err)
	}
	return nil
}
