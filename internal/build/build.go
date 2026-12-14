// Package build is the particle build orchestrator.
//
// Build turns a particle source tree into a particle artifact: an
// in-memory fs.FS holding `manifest.json`, `bundle.mjs`, `bundle.mjs.map`,
// and `build-info.json`. Callers can pack the FS into a tarball, upload
// it as files, or feed it directly into the runtime.
//
// The pipeline runs the six phases described in docs/initial-design.md
// §5 sequentially:
//
//	Phase 1: import-scan       (Go)
//	Phase 2: resolve-and-fetch (deno-npm.wasm,  via watigo)
//	Phase 3: typecheck         (TypeScript's tsc.wasm, via watigo) — skippable
//	Phase 4: bundle            (esbuild Go lib)
//	Phase 5: manifest-extract  (runtime.IntrospectParticle, via watigo)
//	Phase 6: assemble          (Go)
//
// The wasm-backed phases are embedded into the binary at compile time
// — see internal/build/components/embed and the `go generate` /
// `make embed` flow.
package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/partite-ai/particles/internal/build/components"
	"github.com/partite-ai/particles/internal/bundle"
	"github.com/partite-ai/particles/internal/importscan"
	"github.com/partite-ai/particles/internal/memfs"
	"github.com/partite-ai/particles/internal/nodebuiltins"
	"github.com/partite-ai/particles/internal/particletest"
	"github.com/partite-ai/particles/internal/semver"
	"github.com/partite-ai/particles/runtime"
)

// Options configure a single build invocation.
type Options struct {
	// Source is the particle source tree (typically `os.DirFS(srcDir)`).
	Source fs.FS

	// EntryPoint is the FS-relative path to the particle's entry source.
	// Defaults to "Particlefile.ts" then "Particlefile.js" then
	// "Particlefile.py". Ignored when Component is set.
	EntryPoint string

	// NoTypeCheck skips Phase 3 (default: type-check on). Ignored
	// when Component is set (the wasm build has no typecheck phase).
	NoTypeCheck bool

	// Component, when non-empty, names an FS-relative path to a
	// prebuilt wasi:p2 component the user wants to package as a
	// particle. The component must implement `particle:runtime`
	// (tools + health + manifest). Setting this triggers the wasm
	// build path: the orchestrator instantiates the component, calls
	// get-manifest, and writes manifest.json + particle.wasm into
	// the artifact — no source compilation involved. Native
	// toolchains (cargo, TinyGo, ...) name their outputs how they
	// want; the build doesn't enforce a convention.
	Component string

	// Tests also builds the source's test files (see [IsTestFile]),
	// into Result.Tests, and leaves a JS particle unminified so its
	// stack traces can be mapped. Otherwise a build ignores test files: they aren't
	// scanned or type-checked, and nothing they import is fetched.
	Tests bool

	// Reporter receives structured phase events (start, progress,
	// detail, done) in real time as the build runs. Build is
	// otherwise silent. The CLI wires a TTY-aware pretty reporter or
	// a verbose log-line reporter here; library callers leave it
	// nil to keep builds silent. See [Reporter] for the protocol.
	Reporter Reporter

	// CacheDir is the directory compiled wasm is kept in across
	// Build invocations and processes: the CLI uses one in the user
	// cache dir. Empty compiles the build components and language
	// runtime in every Build, which takes seconds. The directory is
	// trusted: what's in it runs as native code.
	CacheDir string

	// Runtime picks the language runtime to build with, as a runtime
	// spec: "python/3.14", or just "python". Empty builds with the
	// newest runtime of the source's language available locally —
	// embedded in the binary or installed in RuntimesDir. A version
	// given here is recorded in the manifest, so the particle keeps
	// running on that version. Ignored when Component is set.
	Runtime string

	// RuntimesDir is where language runtime builds are installed (see
	// runtime.Config.RuntimesDir). Empty uses only the embedded ones.
	RuntimesDir string
}

// Result is what Build returns on success.
type Result struct {
	// Particle is the in-memory artifact: a virtual fs.FS containing
	//
	//   manifest.json       — output of Phase 5
	//   bundle.mjs          — output of Phase 4
	//   bundle.mjs.map      — sourcemap (always emitted)
	//   build-info.json     — runtime version, capabilities, npm deps
	//
	// Callers can range it directly (e.g., write to disk, stream to
	// a registry, pack into a tarball — `archive/tar` works fine
	// against `fs.WalkDir`).
	Particle fs.FS

	// Tests holds the built test files, when Options.Tests is set.
	Tests []particletest.Suite

	// Warnings collects non-fatal Diagnostics from any phase. Errors
	// surface via the returned `error`.
	Warnings []Diagnostic

	// Logs is everything the wasm components wrote to wasi:cli/stderr
	// during the build, keyed by phase. Useful for debugging when a
	// phase trapped or printed diagnostics — typically empty on a
	// clean build.
	Logs []Log
}

// Phase identifies which phase produced an error, log entry, or
// diagnostic.
type Phase int

const (
	PhaseImportScan Phase = iota + 1
	PhaseResolveAndFetch
	PhaseTypecheck
	PhaseBundle
	PhaseManifestExtract
	PhaseAssemble
)

func (p Phase) String() string {
	switch p {
	case PhaseImportScan:
		return "import-scan"
	case PhaseResolveAndFetch:
		return "resolve-and-fetch"
	case PhaseTypecheck:
		return "typecheck"
	case PhaseBundle:
		return "bundle"
	case PhaseManifestExtract:
		return "manifest-extract"
	case PhaseAssemble:
		return "assemble"
	default:
		return fmt.Sprintf("phase(%d)", int(p))
	}
}

// Diagnostic is a structured location-aware message produced by a phase.
type Diagnostic struct {
	Phase   Phase
	File    string
	Line    int
	Column  int
	Code    uint32 // optional; populated for typecheck diagnostics
	Message string
}

func (d Diagnostic) Error() string {
	loc := d.File
	if d.Line > 0 {
		loc = fmt.Sprintf("%s:%d:%d", d.File, d.Line, d.Column)
	}
	if loc != "" {
		return fmt.Sprintf("%s: %s: %s", d.Phase, loc, d.Message)
	}
	return fmt.Sprintf("%s: %s", d.Phase, d.Message)
}

// Log is one chunk of wasm-component output captured during a build.
type Log struct {
	Phase Phase
	Bytes []byte
}

// Error is the failure shape returned by Build. It groups one or more
// diagnostics under a single phase, plus any wasm-component output
// captured up to the failure point.
type Error struct {
	Phase       Phase
	Diagnostics []Diagnostic
	Logs        []Log
	Cause       error
}

func (e *Error) Error() string {
	if len(e.Diagnostics) == 0 && e.Cause != nil {
		return fmt.Sprintf("particle build failed: %s: %v", e.Phase, e.Cause)
	}
	if len(e.Diagnostics) == 1 {
		return fmt.Sprintf("particle build failed: %s\n  %s", e.Phase, e.Diagnostics[0].Error())
	}
	out := fmt.Sprintf("particle build failed: %s", e.Phase)
	for _, d := range e.Diagnostics {
		out += "\n  " + d.Error()
	}
	return out
}

func (e *Error) Unwrap() error { return e.Cause }

// Build runs the full pipeline. Returns *Result and nil on success;
// *Error and nil-Result on failure.
//
// Dispatches to a language-specific inner builder. When
// Options.Component is set the wasm path runs (no source
// compilation; the component IS the runtime). Otherwise the
// orchestrator picks JS or Python based on the entry-point file
// extension at the source root.
func Build(ctx context.Context, opts Options) (*Result, error) {
	if opts.Source == nil {
		return nil, &Error{Cause: errors.New("Options.Source is required")}
	}

	if !opts.Tests {
		opts.Source = withoutTests(opts.Source)
	}

	var spec runtime.RuntimeSpec
	if opts.Runtime != "" && opts.Component == "" {
		var err error
		if spec, err = runtime.ParseRuntimeSpec(opts.Runtime); err != nil {
			return nil, &Error{Cause: err}
		}
	}

	comps, err := components.NewWithOptions(ctx, components.Options{
		CacheDir:    opts.CacheDir,
		RuntimesDir: opts.RuntimesDir,
	})
	if err != nil {
		return nil, &Error{Cause: err}
	}
	defer comps.Close(ctx)

	if opts.Component != "" {
		res, err := buildWasm(ctx, opts, comps)
		return addTests(ctx, opts, comps, nil, res, err)
	}

	entry, kind, err := resolveEntryPoint(opts.Source, opts.EntryPoint)
	if err != nil {
		return nil, &Error{Phase: PhaseImportScan, Cause: err}
	}

	var lang runtime.RuntimeKind
	switch kind {
	case entryKindJS:
		lang = runtime.RuntimeJS
	case entryKindPython:
		lang = runtime.RuntimePython
	default:
		return nil, &Error{Cause: fmt.Errorf("unsupported entry kind for %q", entry)}
	}
	if spec == "" {
		spec = runtime.RuntimeSpec(lang)
	} else if spec.Kind() != lang {
		return nil, &Error{Cause: fmt.Errorf("runtime %s was asked for, but %s is a %s particle", spec, entry, lang)}
	}
	build, err := comps.ResolveRuntime(spec)
	if err != nil {
		return nil, &Error{Cause: err}
	}
	rt := buildRuntime{build: build, pinned: spec.Version() != ""}
	if lang == runtime.RuntimeJS {
		res, err := buildJS(ctx, opts, comps, entry, rt)
		return addTests(ctx, opts, comps, &rt, res, err)
	}
	res, err := buildPython(ctx, opts, comps, entry, rt)
	return addTests(ctx, opts, comps, &rt, res, err)
}

// buildRuntime is the language runtime a particle is built with.
type buildRuntime struct {
	build runtime.RuntimeBuild
	// pinned is set when the build was asked for a version: the
	// manifest then names it, as it does for a particle that needs it.
	pinned bool
}

// spec is the runtime the built particle's manifest names: the
// language alone, so the particle runs on the newest runtime the host
// has, unless it must run on this version.
func (rt buildRuntime) spec(mustPin bool) runtime.RuntimeSpec {
	if rt.pinned || mustPin {
		return rt.build.Spec()
	}
	return runtime.RuntimeSpec(rt.build.Kind)
}

// jsSource is a JS/TS source tree that passed the phases before
// bundling: scanned, with its npm packages fetched, and type-checked.
type jsSource struct {
	scan        *importscan.Result
	nodeModules fs.FS // nil when the source declares no npm deps
	packages    []components.ResolvedPackage
	warnings    []Diagnostic
	logs        []Log
}

// bundleFS is the tree the bundler reads: source, with the fetched
// packages at node_modules.
func (j *jsSource) bundleFS(source fs.FS) fs.FS {
	if j.nodeModules == nil {
		return source
	}
	return mountedSourceFS{base: source, overlayName: "node_modules", overlay: j.nodeModules}
}

// prepareJS runs phases 1–3 (import-scan, resolve-and-fetch,
// typecheck) over every JS/TS file in opts.Source.
func prepareJS(ctx context.Context, opts Options, comps *components.Components) (*jsSource, error) {
	var (
		logs     []Log
		warnings []Diagnostic
	)

	// ---- Phase 1: import-scan -----------------------------------------
	phaseStart(opts, PhaseImportScan)
	scan, err := importscan.Scan(opts.Source)
	if err != nil {
		return nil, &Error{Phase: PhaseImportScan, Logs: logs, Cause: err}
	}
	if len(scan.Errors) > 0 {
		return nil, scanErrorsAsBuildError(scan.Errors, logs)
	}
	for _, d := range scan.NpmDeps {
		phaseDetail(opts, PhaseImportScan, "declared %s@%s (from %s)", d.Name, d.VersionRange, d.Importer)
	}
	for _, c := range scan.Capabilities {
		phaseDetail(opts, PhaseImportScan, "capability %s", c)
	}
	phaseDone(opts, PhaseImportScan, "%d npm dep%s declared, %d capabilit%s",
		len(scan.NpmDeps), plural(len(scan.NpmDeps), "", "s"),
		len(scan.Capabilities), plural(len(scan.Capabilities), "y", "ies"))

	// ---- Phase 2: resolve-and-fetch (only when the source declares
	// npm deps) --------------------------------------------------------
	//
	// A source with no `npm:` imports skips this phase entirely, so a
	// dependency-free particle builds fully offline. Node-shaped bare
	// imports (`punycode`, `buffer`, …) are satisfied by the runtime
	// builtins — see internal/nodebuiltins — not fetched here.
	npmDeps := scan.NpmDeps
	var nodeModules fs.FS
	var resolvedPkgs []components.ResolvedPackage
	if len(npmDeps) > 0 {
		phaseStart(opts, PhaseResolveAndFetch)
		// onPackage fires per package as the deno-npm component's
		// post-resolve unpack loop runs. The wasm call itself is
		// opaque (a single host->guest call), so this is the only
		// in-phase progress signal we have — drives the spinner's
		// progress bar in pretty mode and a stream of detail lines
		// in verbose mode.
		onPackage := func(current, total int, name, version string) {
			phaseDetail(opts, PhaseResolveAndFetch, "unpacked %s@%s", name, version)
			phaseProgress(opts, PhaseResolveAndFetch, current, total, "unpacking packages")
		}
		rr, err := comps.ResolveAndFetch(ctx, npmDeps, onPackage)
		logs = appendLog(logs, PhaseResolveAndFetch, rr)
		if err != nil {
			return nil, &Error{Phase: PhaseResolveAndFetch, Logs: logs, Cause: err}
		}
		nodeModules = rr.NodeModules
		resolvedPkgs = rr.Packages
		// Overlay vendored compatibility packages (e.g. punycode)
		// into the fetched tree so transitive CJS `require(...)` calls
		// the runtime can't satisfy resolve at bundle time, offline.
		overlayVendoredPackages(nodeModules)
		phaseDone(opts, PhaseResolveAndFetch, "%d package%s resolved",
			len(resolvedPkgs), plural(len(resolvedPkgs), "", "s"))
	}

	// ---- Phase 3: typecheck (optional) --------------------------------
	if !opts.NoTypeCheck {
		phaseStart(opts, PhaseTypecheck)
		cr, err := comps.TypeCheck(ctx, opts.Source, nodeModules)
		logs = appendLog(logs, PhaseTypecheck, cr)
		if err != nil {
			return nil, &Error{Phase: PhaseTypecheck, Logs: logs, Cause: err}
		}
		var fatal []Diagnostic
		for _, d := range cr.Diagnostics {
			liftedAsError := d.Severity == components.SeverityError
			lifted := liftDiagnostic(PhaseTypecheck, d)
			if liftedAsError {
				fatal = append(fatal, lifted)
			} else {
				warnings = append(warnings, lifted)
				phaseDetail(opts, PhaseTypecheck, "%s", lifted.Error())
			}
		}
		if len(fatal) > 0 {
			return nil, &Error{Phase: PhaseTypecheck, Diagnostics: fatal, Logs: logs}
		}
		phaseDone(opts, PhaseTypecheck, "%d diagnostic%s",
			len(cr.Diagnostics), plural(len(cr.Diagnostics), "", "s"))
	}

	return &jsSource{
		scan:        scan,
		nodeModules: nodeModules,
		packages:    resolvedPkgs,
		warnings:    warnings,
		logs:        logs,
	}, nil
}

// buildJS runs the JS/TS pipeline — the original six phases. Split
// out from Build so the Python path can sit alongside without
// language-conditional plumbing in every phase.
func buildJS(ctx context.Context, opts Options, comps *components.Components, entry string, rt buildRuntime) (*Result, error) {
	// Scan and type-check only the particle's own files: a stray one, or a
	// helper its tests use, is no part of it. The bundler needs no
	// telling, as it starts from the entry point.
	roots := []string{entry}
	if opts.Tests {
		tests, err := findTests(opts.Source, jsTestFile)
		if err != nil {
			return nil, &Error{Phase: PhaseImportScan, Cause: err}
		}
		roots = append(roots, tests...)
	}
	own := opts
	var err error
	if own.Source, err = onlyReachable(opts.Source, roots); err != nil {
		return nil, &Error{Phase: PhaseImportScan, Cause: err}
	}
	src, err := prepareJS(ctx, own, comps)
	if err != nil {
		return nil, err
	}
	scan, resolvedPkgs, warnings, logs := src.scan, src.packages, src.warnings, src.logs

	// ---- Phase 4: bundle ----------------------------------------------
	phaseStart(opts, PhaseBundle)
	bundleResult, err := bundle.Bundle(bundle.Options{
		FS:         src.bundleFS(opts.Source),
		EntryPoint: entry,
		Sourcemap:  true,
		// The JS runtime may shift columns in a line (it rewrites
		// dynamic imports before running a module), so on a minified
		// bundle's one long line a stack trace maps to the wrong
		// source. Tests show those traces; leave them their lines.
		Minify: !opts.Tests,
	})
	if err != nil {
		return nil, wrapBundleError(err, logs)
	}
	for _, w := range bundleResult.Warnings {
		d := Diagnostic{
			Phase: PhaseBundle, File: w.File, Line: w.Line, Column: w.Column, Message: w.Message,
		}
		warnings = append(warnings, d)
		phaseDetail(opts, PhaseBundle, "%s", d.Error())
	}
	var tests []particletest.Suite
	if opts.Tests {
		if tests, err = bundleTests(opts, src); err != nil {
			return nil, err
		}
	}
	phaseDone(opts, PhaseBundle, "%s", humanBytes(len(bundleResult.JS)))

	// ---- Phase 5: manifest-extract ------------------------------------
	// The runtime's particle:runtime/manifest export is the uniform
	// way every particle answers "describe yourself" — current
	// bundle-loading runtimes and future fully-WASM particles alike.
	phaseStart(opts, PhaseManifestExtract)
	sourceFS := memfs.FS{"bundle.mjs": &memfs.File{Data: bundleResult.JS}}
	extracted, err := comps.ExtractManifest(ctx, rt.build.Spec(), sourceFS)
	if err != nil {
		return nil, &Error{Phase: PhaseManifestExtract, Logs: logs, Cause: err}
	}
	// Builder is the source of truth for `runtime` — the WIT record
	// returned by get-manifest doesn't carry it. Entry-point extension
	// drove the dispatch into buildJS, so the language is fixed here.
	extracted.Runtime = rt.spec(false)
	if err := validateExtractedManifest(extracted, scan); err != nil {
		return nil, &Error{Phase: PhaseManifestExtract, Logs: logs, Cause: err}
	}
	// Compact JSON: keeps manifest.json byte-diff-stable across runs
	// and easy to substring-match in tests.
	manifestJSON, err := json.Marshal(extracted)
	if err != nil {
		return nil, &Error{Phase: PhaseManifestExtract, Logs: logs, Cause: fmt.Errorf("marshal manifest: %w", err)}
	}
	emitManifestDetails(opts, extracted)
	phaseDone(opts, PhaseManifestExtract, "%s %s — %d tool%s, %d credential%s",
		extracted.Name, extracted.Version,
		len(extracted.Tools), plural(len(extracted.Tools), "", "s"),
		len(extracted.Credentials), plural(len(extracted.Credentials), "", "s"))

	// ---- Phase 6: assemble --------------------------------------------
	phaseStart(opts, PhaseAssemble)
	buildInfo, err := encodeBuildInfo(scan, resolvedPkgs, rt.build)
	if err != nil {
		return nil, &Error{Phase: PhaseAssemble, Logs: logs, Cause: fmt.Errorf("encode build-info: %w", err)}
	}

	particle := assembleParticleFS(particleFiles{
		Manifest:  manifestJSON,
		Bundle:    bundleResult.JS,
		Sourcemap: bundleResult.Sourcemap,
		BuildInfo: buildInfo,
	})
	emitArtifactDetails(opts, PhaseAssemble, particle)
	phaseDone(opts, PhaseAssemble, "%s", artifactSummary(particle))

	return &Result{
		Particle: particle,
		Tests:    tests,
		Warnings: warnings,
		Logs:     logs,
	}, nil
}

// overlayVendoredPackages merges nodebuiltins.VendoredPackages() into
// the resolved node_modules tree in place. A package the resolver
// already fetched wins — so an explicitly declared `npm:<pkg>` is
// never shadowed by the vendored copy. Mutates the memfs map directly
// (it's a reference type); no-op for any other fs.FS shape.
//
// This is the offline replacement for the old shadow-fetch: instead
// of adding punycode to every JS build's resolver input (a network
// round-trip), we carry it in the binary and drop it into node_modules
// only when a build already has a node_modules tree. esbuild tree-
// shakes it out if nothing imports it.
func overlayVendoredPackages(nodeModules fs.FS) {
	nm, ok := nodeModules.(memfs.FS)
	if !ok {
		return
	}
	fetched := make(map[string]bool)
	for key := range nm {
		if i := strings.IndexByte(key, '/'); i >= 0 {
			fetched[key[:i]] = true
		}
	}
	vendored := nodebuiltins.VendoredPackages()
	_ = fs.WalkDir(vendored, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == "." {
			return nil
		}
		pkg := p
		if i := strings.IndexByte(p, '/'); i >= 0 {
			pkg = p[:i]
		}
		if fetched[pkg] {
			return nil
		}
		data, rerr := fs.ReadFile(vendored, p)
		if rerr != nil {
			return nil
		}
		nm[p] = &memfs.File{Data: data, Mode: 0o644}
		return nil
	})
}

// validateExtractedManifest runs the Go-side cross-field gates on
// the typed manifest returned by the runtime. Four checks:
//
//  1. SemVer 2.0.0 on `version` — shared with the registry via
//     `internal/semver`, so a tarball that bypasses the build can't
//     slip a bad version past `registry.Put` either.
//  2. Every host listed under `credentials.<name>.hosts` must also
//     appear in `capabilities.http.allowedHosts` — a credential
//     bound to a host the particle can't reach is a layering bug.
//  3. If the source imports `@partite-ai/particle-kv` (scan.Capabilities
//     contains "kv"), the manifest must declare it. The runtime would
//     surface kv-error::not-declared at first use; raising it here
//     turns that into a build-time failure with a fixable message.
//  4. An apikey method that pins a `location` must carry the field
//     its kind uses. The WIT record has both fields optional, so a
//     Python particle could omit it and fail only at credential setup.
//
// Enumeration shape (recognized runtimes / capability categories /
// credential-method types) is enforced by the WIT contract itself:
// the runtime's get-manifest can only return records that match the
// typed shape, so anything out of band fails inside the runtime with
// `invalid-manifest` before reaching this layer.
func validateExtractedManifest(m *runtime.Manifest, scan *importscan.Result) error {
	if !semver.IsValid(m.Version) {
		return fmt.Errorf("particle.version %q is not a valid semver string (e.g. \"1.2.3\", \"0.1.0-rc.1\", \"1.0.0+build.7\")", m.Version)
	}
	allowed := make(map[string]struct{}, len(m.Capabilities.HTTP.AllowedHosts))
	for _, h := range m.Capabilities.HTTP.AllowedHosts {
		allowed[strings.ToLower(h)] = struct{}{}
	}
	for credName, cred := range m.Credentials {
		for _, h := range cred.Hosts {
			if _, ok := allowed[strings.ToLower(h)]; !ok {
				return fmt.Errorf("credentials.%s.hosts: %q is not in capabilities.http.allowedHosts — add it there or remove it from this credential", credName, h)
			}
		}
		for methodName, method := range cred.Methods {
			if method.APIKey == nil || method.APIKey.Location == nil {
				continue
			}
			if err := validateAPIKeyLocation(method.APIKey.Location); err != nil {
				return fmt.Errorf("credentials.%s.methods.%s.location: %w", credName, methodName, err)
			}
		}
	}
	if scan != nil {
		for _, c := range scan.Capabilities {
			if c == "kv" && !m.Capabilities.KVGranted() {
				return errors.New(`source imports "@partite-ai/particle-kv" but the manifest does not declare it — add capabilities.kv = { enabled: true } to your Particlefile`)
			}
		}
	}
	return nil
}

// validateAPIKeyLocation checks that loc carries the field its kind
// needs: `name` for header and query-param, `scheme` for auth-scheme.
func validateAPIKeyLocation(loc *runtime.APIKeyLocation) error {
	switch loc.Kind {
	case runtime.APIKeyLocationHeader, runtime.APIKeyLocationQueryParam:
		if loc.Name == "" {
			return fmt.Errorf("kind %q requires `name`", loc.Kind)
		}
	case runtime.APIKeyLocationAuthScheme:
		if loc.Scheme == "" {
			return fmt.Errorf("kind %q requires `scheme`", loc.Kind)
		}
	}
	return nil
}

// entryKind names the source language of a particle's entry point.
// Determines which set of pipeline phases the build runs (JS vs
// Python). RuntimeKind on the emitted manifest is the same value
// rendered as a string.
type entryKind int

const (
	entryKindJS entryKind = iota + 1
	entryKindPython
)

func (k entryKind) String() string {
	switch k {
	case entryKindJS:
		return "js"
	case entryKindPython:
		return "python"
	default:
		return "unknown"
	}
}

// resolveEntryPoint picks the conventional entry point and classifies
// the source language. Spec §4: conventional entry is
// `Particlefile.{js,ts}`; the Python addition extends that with
// `Particlefile.py`. The user can override via opts.EntryPoint.
func resolveEntryPoint(fsys fs.FS, override string) (string, entryKind, error) {
	if override != "" {
		if _, err := fs.Stat(fsys, override); err != nil {
			return "", 0, fmt.Errorf("entry point %q: %w", override, err)
		}
		return override, kindFromExt(override), nil
	}
	// Try in priority order. TS first (richer DX), then JS, then PY.
	// Listing JS before PY keeps existing JS particles unchanged.
	for _, candidate := range []string{"Particlefile.ts", "Particlefile.js", "Particlefile.py"} {
		if _, err := fs.Stat(fsys, candidate); err == nil {
			return candidate, kindFromExt(candidate), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", 0, err
		}
	}
	return "", 0, errors.New("no Particlefile.{ts,js,py} found at the source root")
}

// kindFromExt classifies an entry path by extension. The default
// (.ts/.js/anything else) is JS so existing particles with unusual
// extensions don't fail unexpectedly.
func kindFromExt(path string) entryKind {
	if strings.HasSuffix(path, ".py") {
		return entryKindPython
	}
	return entryKindJS
}

// scanErrorsAsBuildError wraps importscan errors as a Phase 1 *Error.
func scanErrorsAsBuildError(errs []importscan.Error, logs []Log) *Error {
	diags := make([]Diagnostic, len(errs))
	for i, e := range errs {
		diags[i] = Diagnostic{
			Phase: PhaseImportScan, File: e.File, Line: e.Line, Column: e.Column, Message: e.Message,
		}
	}
	return &Error{Phase: PhaseImportScan, Diagnostics: diags, Logs: logs}
}

func wrapBundleError(err error, logs []Log) *Error {
	var be *bundle.Error
	if errors.As(err, &be) {
		diags := make([]Diagnostic, len(be.Diagnostics))
		for i, d := range be.Diagnostics {
			diags[i] = Diagnostic{
				Phase: PhaseBundle, File: d.File, Line: d.Line, Column: d.Column, Message: d.Message,
			}
		}
		return &Error{Phase: PhaseBundle, Diagnostics: diags, Logs: logs, Cause: err}
	}
	return &Error{Phase: PhaseBundle, Logs: logs, Cause: err}
}

func liftDiagnostic(phase Phase, d components.Diagnostic) Diagnostic {
	return Diagnostic{
		Phase:   phase,
		File:    d.File,
		Line:    d.Line,
		Column:  d.Column,
		Code:    d.Code,
		Message: d.Message,
	}
}

// stderrCarrier is the small interface satisfied by every wasm phase
// result that captures stderr. Lets appendLog stay phase-agnostic.
type stderrCarrier interface {
	stderrBytes() []byte
}

// appendLog records a phase's stderr (if any) into logs. Tolerates a
// nil result so it can sit in the failure path.
func appendLog(logs []Log, phase Phase, carrier any) []Log {
	if carrier == nil {
		return logs
	}
	var b []byte
	switch v := carrier.(type) {
	case *components.CheckResult:
		if v != nil {
			b = v.Stderr
		}
	case *components.ResolveResult:
		if v != nil {
			b = v.Stderr
		}
	case stderrCarrier:
		if v != nil {
			b = v.stderrBytes()
		}
	}
	if len(b) == 0 {
		return logs
	}
	return append(logs, Log{Phase: phase, Bytes: b})
}

// -----------------------------------------------------------------------------
// Progress / formatting helpers
// -----------------------------------------------------------------------------

// plural picks the right English suffix for `n` — `singular` when
// n==1, otherwise `plural`. Used inline in Sprintf with the count.
// We pass both forms because some words pluralize as `s` (`wheel`/
// `wheels`) and others as `ies` (`dependency`/`dependencies`).
func plural(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// humanBytes formats a byte count as a short human-readable string.
// Two significant digits, KB / MB cutoffs at 1024. Used by progress
// summaries — we deliberately avoid an external dep for ~10 lines
// of formatting.
func humanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// artifactSummary returns a one-line description of the artifact FS
// — file count + total uncompressed size. Used in the Phase-6
// progress line so the user sees what was built.
func artifactSummary(particle fs.FS) string {
	var files, bytes int
	_ = fs.WalkDir(particle, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		files++
		info, err := d.Info()
		if err == nil {
			bytes += int(info.Size())
		}
		return nil
	})
	return fmt.Sprintf("%d file%s, %s",
		files, plural(files, "", "s"), humanBytes(bytes))
}

// emitManifestDetails fans out per-tool / per-credential detail events
// for verbose reporters. No-op when the reporter discards detail
// events (pretty mode).
func emitManifestDetails(opts Options, m *runtime.Manifest) {
	for _, t := range m.Tools {
		phaseDetail(opts, PhaseManifestExtract, "tool %s", t.Name)
	}
	for name := range m.Credentials {
		phaseDetail(opts, PhaseManifestExtract, "credential %s", name)
	}
}

// emitArtifactDetails fans out one detail event per top-level path in
// the artifact, du -sh-style. Top-level files report their own size;
// top-level directories report aggregate (file count, total size) so
// the wheel-of-the-month Python artifact with 1500 nested files
// doesn't drown out the actually-interesting top-level entries.
func emitArtifactDetails(opts Options, phase Phase, particle fs.FS) {
	r := reporterFor(opts)
	if _, ok := r.(nopReporter); ok {
		return
	}
	type group struct {
		files int
		size  int64
		isDir bool
	}
	groups := map[string]*group{}
	_ = fs.WalkDir(particle, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == "." || d.IsDir() {
			return nil
		}
		var size int64
		if info, ierr := d.Info(); ierr == nil {
			size = info.Size()
		}
		// Bucket by first path segment. Single-segment paths are
		// files at the root (manifest.json, bundle.mjs, ...); paths
		// with a slash live under a top-level directory.
		head := path
		isDir := false
		if i := strings.IndexByte(path, '/'); i >= 0 {
			head = path[:i]
			isDir = true
		}
		g, ok := groups[head]
		if !ok {
			g = &group{isDir: isDir}
			groups[head] = g
		}
		g.files++
		g.size += size
		return nil
	})
	// Stable order so the log is reproducible across runs.
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		g := groups[name]
		if g.isDir {
			phaseDetail(opts, phase, "%s/ (%d files, %s)", name, g.files, humanBytes(int(g.size)))
		} else {
			phaseDetail(opts, phase, "%s (%s)", name, humanBytes(int(g.size)))
		}
		phaseProgress(opts, phase, i+1, len(names), "assembling")
	}
}

// -----------------------------------------------------------------------------
// Phase 6 helpers
// -----------------------------------------------------------------------------

type particleFiles struct {
	Manifest  []byte
	Bundle    []byte
	Sourcemap []byte
	BuildInfo []byte
}

// assembleParticleFS produces the in-memory fs.FS that callers receive
// in Result.Particle. Files at the root, no nested layout — matches
// the design doc tarball convention.
func assembleParticleFS(in particleFiles) fs.FS {
	mfs := memfs.FS{
		"manifest.json":   &memfs.File{Data: in.Manifest, Mode: 0o644},
		"bundle.mjs":      &memfs.File{Data: in.Bundle, Mode: 0o644},
		"build-info.json": &memfs.File{Data: in.BuildInfo, Mode: 0o644},
	}
	if len(in.Sourcemap) > 0 {
		mfs["bundle.mjs.map"] = &memfs.File{Data: in.Sourcemap, Mode: 0o644}
	}
	return mfs
}

type buildInfo struct {
	BuildTime    string             `json:"buildTime"`
	RuntimeAPI   string             `json:"runtimeApi"`
	RuntimeBuild string             `json:"runtimeBuild"`
	Capabilities []string           `json:"capabilities,omitempty"`
	NpmDeps      []buildInfoDep     `json:"npmDeps,omitempty"`
	Resolved     []buildInfoResolve `json:"resolved,omitempty"`
}

type buildInfoDep struct {
	Name         string `json:"name"`
	VersionRange string `json:"versionRange"`
	Importer     string `json:"importer,omitempty"`
}

type buildInfoResolve struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Integrity string `json:"integrity"`
}

// runtimeAPIVersion is the WIT-package version the build targets.
// Bumped when particle:host's WIT contract gets a major-version bump.
const runtimeAPIVersion = "0.1.0"

func encodeBuildInfo(scan *importscan.Result, resolved []components.ResolvedPackage, rb runtime.RuntimeBuild) ([]byte, error) {
	info := buildInfo{
		BuildTime:    time.Now().UTC().Format(time.RFC3339),
		RuntimeAPI:   runtimeAPIVersion,
		RuntimeBuild: rb.String(),
		Capabilities: scan.Capabilities,
	}
	for _, d := range scan.NpmDeps {
		info.NpmDeps = append(info.NpmDeps, buildInfoDep{
			Name: d.Name, VersionRange: d.VersionRange, Importer: d.Importer,
		})
	}
	for _, p := range resolved {
		info.Resolved = append(info.Resolved, buildInfoResolve{
			Name: p.Name, Version: p.Version, Integrity: p.Integrity,
		})
	}
	return json.MarshalIndent(info, "", "  ")
}

// -----------------------------------------------------------------------------
// Source / node_modules overlay for esbuild
// -----------------------------------------------------------------------------

// mountedSourceFS overlays the source tree with a single fs.FS at one
// directory name (e.g., "node_modules"). esbuild's resolver consults
// the bundler's FS via fs.ReadFile / fs.Stat / fs.ReadDir, all of
// which we forward.
type mountedSourceFS struct {
	base        fs.FS
	overlayName string
	overlay     fs.FS
}

var (
	_ fs.FS         = mountedSourceFS{}
	_ fs.StatFS     = mountedSourceFS{}
	_ fs.ReadFileFS = mountedSourceFS{}
	_ fs.ReadDirFS  = mountedSourceFS{}
)

func (m mountedSourceFS) pickOverlay(name string) (fs.FS, string, bool) {
	if name == m.overlayName {
		return m.overlay, ".", true
	}
	if strings.HasPrefix(name, m.overlayName+"/") {
		return m.overlay, strings.TrimPrefix(name, m.overlayName+"/"), true
	}
	return nil, "", false
}

func (m mountedSourceFS) Open(name string) (fs.File, error) {
	if sub, p, ok := m.pickOverlay(name); ok {
		return sub.Open(p)
	}
	return m.base.Open(name)
}

func (m mountedSourceFS) Stat(name string) (fs.FileInfo, error) {
	if sub, p, ok := m.pickOverlay(name); ok {
		return fs.Stat(sub, p)
	}
	return fs.Stat(m.base, name)
}

func (m mountedSourceFS) ReadFile(name string) ([]byte, error) {
	if sub, p, ok := m.pickOverlay(name); ok {
		return fs.ReadFile(sub, p)
	}
	return fs.ReadFile(m.base, name)
}

func (m mountedSourceFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if sub, p, ok := m.pickOverlay(name); ok {
		return fs.ReadDir(sub, p)
	}
	return fs.ReadDir(m.base, name)
}
