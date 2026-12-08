package components

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/mpoindexter/gotime/wasi"

	gen_installer "github.com/partite-ai/particles/internal/bindings/particle/build/installer"
	"github.com/partite-ai/particles/internal/importscan"
	"github.com/partite-ai/particles/internal/memfs"
)

// installerInterface is the canonical id of the exported instance the
// deno-npm component publishes — see components/deno-npm/wit/world.wit.
const installerInterface = "particle:build/installer@0.1.0"

// ResolvedPackage is one entry in a ResolveResult.
type ResolvedPackage struct {
	Name       string
	Version    string
	Integrity  string
	Transitive []int
}

// ResolveResult is what Components.ResolveAndFetch returns on success.
type ResolveResult struct {
	Packages []ResolvedPackage
	// NodeModules is a virtual node_modules tree the bundle phase
	// resolves `npm:foo` against. Each top-level entry is a package
	// directory (`<pkgName>/...`), populated from the unpacked
	// registry tarballs.
	NodeModules fs.FS
	Stderr      []byte
}

// ResolveProgressFn fires once per resolved package as ResolveAndFetch
// unpacks the tarball into the virtual node_modules tree. `current`
// ranges from 1 to `total`. The wasm component itself is opaque (a
// single host->guest call), so this callback is the only progress
// signal callers get during a resolve — and it only fires after the
// wasm phase has returned, while the Go-side unpack runs.
type ResolveProgressFn func(current, total int, name, version string)

// ResolveAndFetch resolves the transitive dep tree for `deps`, fetches
// each tarball over wasi:http, and returns the resolved tree plus a
// virtual node_modules fs.FS. `onProgress` is optional; pass nil for
// no progress events.
//
// The deno-npm component is a Rust component with no QuickJS engine —
// no wasm-rquickjs convention quirks — and imports wasi:http directly.
func (c *Components) ResolveAndFetch(ctx context.Context, deps []importscan.NpmSpec, onProgress ResolveProgressFn) (*ResolveResult, error) {
	stderrBuf := &bytes.Buffer{}
	// No Preopens: the component reads no host filesystem; it talks
	// to the npm registry over wasi:http.
	store, inst, err := c.instantiate(ctx, &c.denoNpm, wasi.Config{Args: []string{"deno-npm"}}, stderrBuf, "deno-npm")
	if err != nil {
		return nil, err
	}
	defer store.Close()

	installer, err := gen_installer.Bind(inst)
	if err != nil {
		return nil, fmt.Errorf("deno-npm component: %s: %w", installerInterface, err)
	}

	depRequests := dedupSpecs(deps)
	args := make([]gen_installer.DepRequest, len(depRequests))
	for i, d := range depRequests {
		args[i] = gen_installer.DepRequest{Name: d.name, VersionRange: d.versionRange}
	}

	resolved, err := installer.ResolveAndFetch(ctx, args)
	if err != nil {
		if wErr, ok := err.(gen_installer.InstallerError); ok {
			return &ResolveResult{Stderr: stderrBuf.Bytes()}, installerError(wErr)
		}
		return &ResolveResult{Stderr: stderrBuf.Bytes()},
			withStderr(err, stderrBuf, "call installer.resolve-and-fetch")
	}

	pkgs, nm, err := assembleResolved(resolved, onProgress)
	if err != nil {
		return nil, err
	}
	return &ResolveResult{
		Packages:    pkgs,
		NodeModules: nm,
		Stderr:      stderrBuf.Bytes(),
	}, nil
}

// installerError formats an installer-error case as
// "deno-npm: <case>: <message>".
func installerError(w gen_installer.InstallerError) error {
	switch v := w.(type) {
	case gen_installer.InstallerErrorNetworkError:
		return fmt.Errorf("deno-npm: network-error: %s", v.Value)
	case gen_installer.InstallerErrorResolutionError:
		return fmt.Errorf("deno-npm: resolution-error: %s", v.Value)
	case gen_installer.InstallerErrorIntegrityMismatch:
		return fmt.Errorf("deno-npm: integrity-mismatch: %s", v.Value)
	}
	return fmt.Errorf("deno-npm: %v", w)
}

func assembleResolved(list []gen_installer.ResolvedDep, onProgress ResolveProgressFn) ([]ResolvedPackage, fs.FS, error) {
	pkgs := make([]ResolvedPackage, 0, len(list))
	mfs := memfs.FS{}
	total := len(list)

	for i, d := range list {
		mountPrefix := d.Name + "/"
		if err := unpackNpmTarball(mountPrefix, d.TarballBytes, mfs); err != nil {
			return nil, nil, fmt.Errorf("unpack %s@%s: %w", d.Name, d.Version, err)
		}

		transitive := make([]int, len(d.Transitive))
		for k, t := range d.Transitive {
			transitive[k] = int(t)
		}
		pkgs = append(pkgs, ResolvedPackage{
			Name:       d.Name,
			Version:    d.Version,
			Integrity:  d.Integrity,
			Transitive: transitive,
		})

		if onProgress != nil {
			onProgress(i+1, total, d.Name, d.Version)
		}
	}
	return pkgs, mfs, nil
}

// unpackNpmTarball decompresses the gzipped tarball bytes and writes
// regular files under mountPrefix in mfs. npm tarballs always wrap
// their contents in a "package/" top-level dir which we strip.
func unpackNpmTarball(mountPrefix string, gzbytes []byte, mfs memfs.FS) error {
	gz, err := gzip.NewReader(bytes.NewReader(gzbytes))
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		name := strings.TrimPrefix(hdr.Name, "package/")
		if name == hdr.Name {
			name = hdr.Name
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return fmt.Errorf("read %q: %w", hdr.Name, err)
		}
		mfs[mountPrefix+name] = &memfs.File{
			Data:    data,
			Mode:    0o644,
			ModTime: time.Time{},
		}
	}
	return nil
}

// dedupSpecs collapses NpmSpecs that point at the same (name, range).
type depKey struct {
	name         string
	versionRange string
}

func dedupSpecs(specs []importscan.NpmSpec) []depKey {
	seen := map[depKey]struct{}{}
	var out []depKey
	for _, s := range specs {
		k := depKey{name: s.Name, versionRange: s.VersionRange}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}
