package components

import (
	"bytes"
	"context"
	"fmt"
	"os"

	"github.com/partite-ai/watigo/wasi"

	gen_pip "github.com/partite-ai/particles/internal/bindings/particle/build/pip-installer"
)

// pipInstallerInterface is the canonical id of the exported instance
// the pip-resolve component publishes — see
// components/pip-resolve/wit/world.wit.
const pipInstallerInterface = "particle:build/pip-installer@0.1.0"

const (
	// localWheelDirEnv names a host directory of local .whl files. When
	// set, the resolver looks there first — ahead of PyPI and the
	// particle wheels index — which is useful for private/locally-built
	// wheels and offline builds.
	localWheelDirEnv = "PARTICLES_PY_WHEEL_DIR"
	// localWheelGuestDir is where that directory is preopened (read-only)
	// inside the pip-resolve component. The component probes this exact
	// path; mirrored in components/pip-resolve/src/local_index.rs.
	localWheelGuestDir = "/wheels"
)

// PipResolvedWheel is one entry in a PipResolveResult.
type PipResolvedWheel struct {
	// Name is the PEP 503-normalized distribution name (lowercased,
	// `_`/`.`/`-` collapsed). Suitable for filename / lockfile keys.
	Name string
	// Version is the PEP 440 version string the resolver picked.
	Version string
	// Sha256 is "sha256:<hex>" — matches the published digest
	// (PyPI's JSON for PyPI-sourced wheels, or the PEP 503 fragment
	// for particle-wheels-index entries).
	Sha256 string
	// Filename is the original wheel filename
	// (`<dist>-<ver>-<pytag>-<abi>-<platform>.whl`). PyPI-sourced
	// wheels are always `*-none-any.whl` (the resolver rejects
	// platform-tagged PyPI wheels). Particle-wheels-index entries
	// can carry any tag triple — the index publishes wasm-cross-
	// compiled builds that the host vouches will load.
	Filename string
	// WheelBytes is the verified wheel as raw bytes. Caller is
	// expected to either unzip into the artifact's
	// `_deps/site-packages` or store the bytes verbatim.
	WheelBytes []byte
}

// PipResolveResult is what Components.PipResolveAndFetch returns on
// success. Stderr captures whatever the component wrote to
// wasi:cli/stderr — typically empty on a clean run.
type PipResolveResult struct {
	Wheels []PipResolvedWheel
	Stderr []byte
}

// PipResolveAndFetch resolves the PEP 508 `reqs` and fetches the
// transitive closure of wheels for the resolved set. Wheel selection
// for each picked version, in priority order:
//
//  1. The particle wheels index at
//     https://partite-ai.github.io/particle-python-wheels/ — a PEP
//     503 simple repo that ships wasm-cross-compiled builds of
//     packages whose PyPI wheels are all platform-tagged
//     (cryptography, cffi, …). A wheel published there is accepted
//     host-vouched, bypassing the pure-Python wheel filter, as long
//     as its ABI tag fits the engine's Python.
//  2. PyPI's pure-Python (`*-none-any.whl`) wheel.
//
// `pythonVersion` is the engine's CPython, as "3.15": it picks which
// particle-index builds can load (cp315 or abi3 up to cp315). The
// component doesn't evaluate environment markers against it yet.
//
// Failure modes are surfaced as typed errors via decodePipError:
// network failures talking to PyPI / the particle index, malformed
// PyPI responses, missing versions / conflicting constraints,
// packages with no usable wheel in either source, and sha256
// mismatches.
func (c *Components) PipResolveAndFetch(ctx context.Context, reqs []string, pythonVersion string) (*PipResolveResult, error) {
	stderrBuf := &bytes.Buffer{}
	cfg := wasi.Config{
		Args: []string{"pip-resolve"},
		// Preopens defaults empty: the component talks to PyPI over
		// wasi:http (like deno-npm) and reads no host filesystem —
		// unless PARTICLES_PY_WHEEL_DIR is set below.
	}
	// When PARTICLES_PY_WHEEL_DIR is set, preopen it read-only at
	// /wheels. Its presence is the whole signal: the component probes
	// /wheels and, when mounted, resolves from those wheels first. Unset
	// → no preopen, and the component behaves exactly as before.
	if dir := os.Getenv(localWheelDirEnv); dir != "" {
		// os.OpenRoot (not os.DirFS): resolution is openat-rooted at the
		// dir's fd, so a symlink inside the dir can't escape it — the
		// right confinement when handing a host dir to the sandboxed
		// component. Kept open for the duration of the resolve.
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, fmt.Errorf("open %s=%q: %w", localWheelDirEnv, dir, err)
		}
		defer root.Close()
		cfg.Preopens = []wasi.Preopen{
			{Path: localWheelGuestDir, FS: wasi.ReadOnlyFS(wasi.RootFS(root))},
		}
	}

	store, inst, err := c.instantiate(ctx, &c.pipResolve, cfg, stderrBuf, "pip-resolve")
	if err != nil {
		return nil, err
	}
	defer store.Close()

	installer, err := gen_pip.Bind(inst)
	if err != nil {
		return nil, fmt.Errorf("pip-resolve component: %s: %w", pipInstallerInterface, err)
	}

	// Build the list<pip-request>. Dedup first — the same req
	// appearing twice would just waste a PyPI fetch and let the
	// resolver re-process; cheaper to collapse here.
	deduped := dedupReqs(reqs)
	args := make([]gen_pip.PipRequest, len(deduped))
	for i, r := range deduped {
		args[i] = gen_pip.PipRequest{Requirement: r}
	}

	resolved, err := installer.ResolveAndFetch(ctx, args, pythonVersion)
	if err != nil {
		if wErr, ok := err.(gen_pip.PipError); ok {
			return &PipResolveResult{Stderr: stderrBuf.Bytes()}, pipError(wErr)
		}
		return &PipResolveResult{Stderr: stderrBuf.Bytes()},
			withStderr(err, stderrBuf, "call pip-installer.resolve-and-fetch")
	}

	wheels := make([]PipResolvedWheel, 0, len(resolved))
	for _, w := range resolved {
		wheels = append(wheels, PipResolvedWheel{
			Name:       w.Name,
			Version:    w.Version,
			Sha256:     w.Sha256,
			Filename:   w.Filename,
			WheelBytes: w.WheelBytes,
		})
	}
	return &PipResolveResult{Wheels: wheels, Stderr: stderrBuf.Bytes()}, nil
}

// pipError formats a pip-error case as "pip-resolve: <case>: <message>".
func pipError(w gen_pip.PipError) error {
	switch v := w.(type) {
	case gen_pip.PipErrorNetworkError:
		return fmt.Errorf("pip-resolve: network-error: %s", v.Value)
	case gen_pip.PipErrorInvalidPypiResponse:
		return fmt.Errorf("pip-resolve: invalid-pypi-response: %s", v.Value)
	case gen_pip.PipErrorResolutionError:
		return fmt.Errorf("pip-resolve: resolution-error: %s", v.Value)
	case gen_pip.PipErrorNoPurePythonWheel:
		return fmt.Errorf("pip-resolve: no-pure-python-wheel: %s", v.Value)
	case gen_pip.PipErrorIntegrityMismatch:
		return fmt.Errorf("pip-resolve: integrity-mismatch: %s", v.Value)
	}
	return fmt.Errorf("pip-resolve: %v", w)
}

func dedupReqs(reqs []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, r := range reqs {
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out
}
