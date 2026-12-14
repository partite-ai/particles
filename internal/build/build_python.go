package build

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/partite-ai/particles/internal/build/components"
	"github.com/partite-ai/particles/internal/memfs"
	"github.com/partite-ai/particles/internal/pyscan"
	"github.com/partite-ai/particles/runtime"
)

// buildPython runs the Python pipeline. Same six conceptual phases as
// buildJS, just with the Python-flavored components:
//
//	Phase 1: pyscan          (Go)                            — parse PEP 723 inline metadata
//	Phase 2: pip-resolve     (pip-resolve.wasm)              — resolve + fetch wheels; prepare native libraries (particle-link)
//	Phase 3: typecheck       (skipped)                       — Python typecheck is v2
//	Phase 4: bundle          (Go, no-op)                     — copy Particlefile.py as bundle.py
//	Phase 5: manifest-extract(runtime.IntrospectParticle)    — read `particle` dict from bundle.py
//	Phase 6: assemble        (Go)                            — manifest + bundle.py + _deps/site-packages
//
// Artifact layout differs from JS: there's no JS-style bundling step, so we
// keep the Particlefile.py as bundle.py and unpack the resolved wheels
// alongside under `_deps/site-packages/`. The runtime adds that path to
// sys.path at instantiation so user code can `import httpx` etc.
func buildPython(ctx context.Context, opts Options, comps *components.Components, entry string, rt buildRuntime) (*Result, error) {
	// No warnings surface from the Python pipeline today (PEP 723
	// parse, pip-resolve, introspect all binary pass/fail). When the
	// resolver gets a "yanked-version warning" or similar, plumb
	// here.
	var logs []Log

	// ---- Phase 1: import-scan (PEP 723) -------------------------------
	phaseStart(opts, PhaseImportScan)
	py, err := pyscan.Scan(opts.Source, entry)
	if err != nil {
		return nil, &Error{Phase: PhaseImportScan, Logs: logs, Cause: err}
	}
	for _, d := range py.Dependencies {
		phaseDetail(opts, PhaseImportScan, "declared %s", d)
	}
	phaseDetail(opts, PhaseImportScan, "runtime %s", rt.build)
	phaseDone(opts, PhaseImportScan, "%d dep%s declared",
		len(py.Dependencies), plural(len(py.Dependencies), "", "s"))

	// ---- Phase 2: resolve-and-fetch (only when deps declared) ---------
	//
	// pip-resolve checks PyPI for pure-Python wheels and the particle
	// wheels index at
	// https://partite-ai.github.io/particle-python-wheels/ for
	// wasm-cross-compiled native wheels — packages whose published
	// PyPI wheels are all platform-tagged (cryptography, cffi, …).
	// All the policy lives inside the wasm component; the host just
	// passes the declared dep list.
	var wheels []components.PipResolvedWheel
	var depsFiles map[string][]byte
	var nativeLibraries int
	if py.HasBlock && len(py.Dependencies) > 0 {
		deps, err := fetchPythonDeps(ctx, opts, comps, rt, py.Dependencies, &logs)
		if err != nil {
			return nil, err
		}
		wheels, depsFiles, nativeLibraries = deps.wheels, deps.files, deps.nativeLibraries
	}

	// ---- Phase 3: typecheck (skipped) ---------------------------------
	// Python typecheck (mypy/pyright) is Phase-2 work — out of scope for
	// v1. Note for callers: opts.NoTypeCheck has no effect here.

	// ---- Phase 4: bundle (read source as bytes; no JS-style bundling) -
	phaseStart(opts, PhaseBundle)
	bundlePy, err := fs.ReadFile(opts.Source, entry)
	if err != nil {
		return nil, &Error{Phase: PhaseBundle, Logs: logs, Cause: fmt.Errorf("read %s: %w", entry, err)}
	}
	phaseDetail(opts, PhaseBundle, "read %s (%s)", entry, humanBytes(len(bundlePy)))
	phaseDone(opts, PhaseBundle, "%s", humanBytes(len(bundlePy)))

	// Build the artifact-shaped FS once and share it: introspect
	// mounts it (under /particle/), the final Result returns it.
	// Avoids a double-pack and keeps "what we ship" and "what we
	// introspect" provably identical.
	stagingFS := memfs.FS{
		"bundle.py": &memfs.File{Data: bundlePy, Mode: 0o644},
	}
	for path, data := range depsFiles {
		stagingFS[path] = &memfs.File{Data: data, Mode: 0o644}
	}

	// ---- Phase 5: manifest-extract ------------------------------------
	// ExtractManifest invokes the runtime's
	// particle:runtime/manifest export — same call shape and typed
	// result as the JS path.
	phaseStart(opts, PhaseManifestExtract)
	extracted, err := comps.ExtractManifest(ctx, rt.build.Spec(), stagingFS)
	if err != nil {
		return nil, &Error{Phase: PhaseManifestExtract, Logs: logs, Cause: err}
	}
	// Builder is the source of truth for `runtime` — the WIT record
	// doesn't carry it. We dispatched into buildPython off the .py
	// extension, so the language is fixed here. Native extensions are
	// built for one CPython ABI, so a particle with any is pinned to
	// the version it was built with ("python/3.14"); a pure-Python
	// particle runs on the newest Python the host has ("python").
	extracted.Runtime = rt.spec(nativeLibraries > 0)
	// Python source isn't import-scanned for capability modules
	// (pyscan parses PEP 723 only), so the kv cross-check below
	// runs only for the JS path; nil means "skip scan-driven
	// cross-checks" inside validateExtractedManifest.
	if err := validateExtractedManifest(extracted, nil); err != nil {
		return nil, &Error{Phase: PhaseManifestExtract, Logs: logs, Cause: err}
	}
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
	buildInfo, err := encodePythonBuildInfo(py, wheels, rt.build)
	if err != nil {
		return nil, &Error{Phase: PhaseAssemble, Logs: logs, Cause: fmt.Errorf("encode build-info: %w", err)}
	}

	lock, err := encodePythonLockfile(wheels)
	if err != nil {
		return nil, &Error{Phase: PhaseAssemble, Logs: logs, Cause: fmt.Errorf("encode lockfile: %w", err)}
	}

	// Add the build-pipeline-derived files (manifest, build-info,
	// optional lock) onto the already-populated staging FS — the
	// staging FS is then the artifact FS, no separate assemble.
	stagingFS["manifest.json"] = &memfs.File{Data: manifestJSON, Mode: 0o644}
	stagingFS["build-info.json"] = &memfs.File{Data: buildInfo, Mode: 0o644}
	if len(lock) > 0 {
		stagingFS["Particle.lock"] = &memfs.File{Data: lock, Mode: 0o644}
	}

	result := &Result{
		Particle: stagingFS,
		Logs:     logs,
	}
	emitArtifactDetails(opts, PhaseAssemble, result.Particle)
	phaseDone(opts, PhaseAssemble, "%s", artifactSummary(result.Particle))
	return result, nil
}

// pythonDeps is a set of fetched Python packages.
type pythonDeps struct {
	wheels          []components.PipResolvedWheel
	files           map[string][]byte // in the artifact's layout, by path
	nativeLibraries int
}

// fetchPythonDeps runs the resolve-and-fetch phase for the packages reqs
// (PEP 508) ask for. It adds what the resolver printed to logs.
func fetchPythonDeps(ctx context.Context, opts Options, comps *components.Components, rt buildRuntime, reqs []string, logs *[]Log) (*pythonDeps, error) {
	phaseStart(opts, PhaseResolveAndFetch)
	pr, err := comps.PipResolveAndFetch(ctx, reqs, rt.build.Version)
	*logs = appendLog(*logs, PhaseResolveAndFetch, pr)
	if err != nil {
		return nil, &Error{Phase: PhaseResolveAndFetch, Logs: *logs, Cause: err}
	}
	deps := &pythonDeps{wheels: pr.Wheels}
	for _, w := range deps.wheels {
		phaseDetail(opts, PhaseResolveAndFetch, "resolved %s %s (%s)",
			w.Name, w.Version, humanBytes(len(w.WheelBytes)))
	}
	// Unpack into the artifact layout while we're still in the
	// resolve-and-fetch phase — the unpack is the dominant
	// wall-time component for large dep sets, so the per-wheel
	// progress and detail events naturally belong here.
	deps.files, err = unpackWheels(opts, deps.wheels)
	if err != nil {
		return nil, &Error{Phase: PhaseResolveAndFetch, Logs: *logs, Cause: fmt.Errorf("unpack wheels: %w", err)}
	}
	// Native libraries are linked with the Python engine when the
	// particle first runs; prepare them for it now, and fail the
	// build here if they can't link.
	n, err := comps.PrepareNativeLibraries(ctx, rt.build, deps.files)
	if err != nil {
		return nil, &Error{Phase: PhaseResolveAndFetch, Logs: *logs, Cause: fmt.Errorf("prepare native libraries: %w", err)}
	}
	deps.nativeLibraries = n
	if n > 0 {
		phaseDetail(opts, PhaseResolveAndFetch, "prepared %d native librar%s", n, plural(n, "y", "ies"))
	}
	// Headline pinned versions inline — useful for spotting an
	// unexpected resolution at a glance. Cap the list at a small
	// number; full set lands in build-info.json + Particle.lock.
	phaseDone(opts, PhaseResolveAndFetch, "%d wheel%s: %s",
		len(deps.wheels), plural(len(deps.wheels), "", "s"),
		summarizeWheels(deps.wheels, 6))
	return deps, nil
}

// summarizeWheels formats a short "<name> <ver>, <name> <ver>, …"
// preview of the resolved wheel set, capping at `limit` entries so a
// 30-wheel transitive closure doesn't blow out the line.
func summarizeWheels(wheels []components.PipResolvedWheel, limit int) string {
	if len(wheels) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(wheels))
	for i, w := range wheels {
		if i >= limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(wheels)-limit))
			break
		}
		parts = append(parts, fmt.Sprintf("%s %s", w.Name, w.Version))
	}
	return strings.Join(parts, ", ")
}

// -----------------------------------------------------------------------------
// Artifact assembly helpers
// -----------------------------------------------------------------------------

// unpackWheels extracts every resolved wheel into a flat
// `_deps/site-packages/...` tree. Each wheel is a standard zip; we
// unpack regular files only and skip directory entries (MapFS doesn't
// need explicit dir entries). All wheels share the same
// site-packages root — a wheel for `httpx` contributes both `httpx/`
// (the package) and `httpx-0.27.0.dist-info/` (the metadata) at the
// same level, matching what pip itself produces.
//
// Emits one PhaseProgress event per wheel and one PhaseDetail event
// per wheel so the CLI's pretty/verbose reporters can render a bar
// or a per-wheel log line during this loop (it dominates wall time
// for particles with many transitive deps).
func unpackWheels(opts Options, wheels []components.PipResolvedWheel) (map[string][]byte, error) {
	const prefix = "_deps/site-packages/"
	out := make(map[string][]byte)
	for i, w := range wheels {
		zr, err := zip.NewReader(bytes.NewReader(w.WheelBytes), int64(len(w.WheelBytes)))
		if err != nil {
			return nil, fmt.Errorf("%s: open zip: %w", w.Filename, err)
		}
		var fileCount int
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, fmt.Errorf("%s/%s: open: %w", w.Filename, f.Name, err)
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return nil, fmt.Errorf("%s/%s: read: %w", w.Filename, f.Name, err)
			}
			// PEP 427: wheel entries can be either at the root
			// (the common case for pure-Python wheels — package
			// folder + dist-info folder) or under `<name>.data/`
			// (data files installed to specific scheme paths).
			// For v1 we only support the root case; we skip
			// anything under `.data/` so a wheel that uses it
			// doesn't silently land in the wrong place.
			if strings.Contains(f.Name, ".data/") {
				continue
			}
			out[prefix+f.Name] = data
			fileCount++
		}
		phaseDetail(opts, PhaseResolveAndFetch, "unpacked %s (%d files)", w.Filename, fileCount)
		phaseProgress(opts, PhaseResolveAndFetch, i+1, len(wheels), "unpacking wheels")
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// build-info and Particle.lock for Python particles
// -----------------------------------------------------------------------------

// pythonBuildInfo is the Python-flavored buildInfo. Shares the
// `buildTime` + `runtimeApi` + `capabilities` lead with the JS
// version (so a consumer can read those without branching on
// runtime) and adds Python-specific blocks for declared and resolved
// deps.
type pythonBuildInfo struct {
	BuildTime    string                   `json:"buildTime"`
	RuntimeAPI   string                   `json:"runtimeApi"`
	Runtime      string                   `json:"runtime"`
	RuntimeBuild string                   `json:"runtimeBuild"`
	PyDeps       []string                 `json:"pyDeps,omitempty"`
	Resolved     []pythonBuildInfoResolve `json:"resolved,omitempty"`
}

type pythonBuildInfoResolve struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Sha256   string `json:"sha256"`
	Filename string `json:"filename"`
}

func encodePythonBuildInfo(py *pyscan.Result, wheels []components.PipResolvedWheel, rb runtime.RuntimeBuild) ([]byte, error) {
	info := pythonBuildInfo{
		BuildTime:    time.Now().UTC().Format(time.RFC3339),
		RuntimeAPI:   runtimeAPIVersion,
		Runtime:      "python",
		RuntimeBuild: rb.String(),
	}
	if py != nil {
		info.PyDeps = append(info.PyDeps, py.Dependencies...)
	}
	for _, w := range wheels {
		info.Resolved = append(info.Resolved, pythonBuildInfoResolve{
			Name:     w.Name,
			Version:  w.Version,
			Sha256:   w.Sha256,
			Filename: w.Filename,
		})
	}
	sort.Slice(info.Resolved, func(i, j int) bool {
		return info.Resolved[i].Name < info.Resolved[j].Name
	})
	return json.MarshalIndent(info, "", "  ")
}

// Particle.lock for Python: a flat list of pinned (name, version,
// sha256). One per line as JSON would be more typical, but a single
// JSON document keeps it diff-friendly and matches the JS
// Particle.lock plan in docs/initial-design.md.
type pythonLockfile struct {
	Wheels []pythonLockfileEntry `json:"wheels"`
}

type pythonLockfileEntry struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Sha256   string `json:"sha256"`
	Filename string `json:"filename"`
}

func encodePythonLockfile(wheels []components.PipResolvedWheel) ([]byte, error) {
	if len(wheels) == 0 {
		return nil, nil
	}
	lf := pythonLockfile{}
	for _, w := range wheels {
		lf.Wheels = append(lf.Wheels, pythonLockfileEntry{
			Name:     w.Name,
			Version:  w.Version,
			Sha256:   w.Sha256,
			Filename: w.Filename,
		})
	}
	sort.Slice(lf.Wheels, func(i, j int) bool { return lf.Wheels[i].Name < lf.Wheels[j].Name })
	return json.MarshalIndent(lf, "", "  ")
}
