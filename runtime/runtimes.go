package runtime

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A language runtime comes in builds: python/3.14 build 2 is the
// second build of the CPython 3.14 runtime, made perhaps to apply a
// patch. The binary embeds one build of each language's newest runtime;
// more are installed from the signed runtime index (see [Installer])
// into [Config.RuntimesDir]. A particle runs on the newest build
// available of the runtime its manifest names.
//
// Every build has the same layout, whether embedded under
// embed/runtimes/<kind>/ or installed as a zip archive:
//
//	runtime.json          {"kind", "version", "build", "hostApi"}
//	python: engine/       the engine's modules (*.zst) and engine.json
//	        stdlib.zip    the CPython standard library
//	        bootstrap.zip the runtime's own Python sources
//	js:     runtime.wasm.zst

// RuntimeHostAPI is the host contract this binary implements for
// language runtimes: the particle:runtime interface, the WASI version,
// the runtime build layout. A build made for another HostAPI is
// ignored. Bump it when a runtime built for the old contract would no
// longer work in this host.
const RuntimeHostAPI = 1

// embeddedRuntimesPath is where the embedded builds are, one per kind.
const embeddedRuntimesPath = "embed/runtimes"

// RuntimeBuild is one build of a language runtime.
type RuntimeBuild struct {
	Kind    RuntimeKind `json:"kind"`
	Version string      `json:"version"`
	Build   int         `json:"build"`
	HostAPI int         `json:"hostApi"`
	// Embedded is set for the build compiled into the binary.
	Embedded bool `json:"-"`
	// Path is an installed build's archive; empty when Embedded.
	Path string `json:"-"`
}

// Spec is the build's runtime, pinned to its version: "python/3.14".
func (b RuntimeBuild) Spec() RuntimeSpec {
	return RuntimeSpec(string(b.Kind) + "/" + b.Version)
}

func (b RuntimeBuild) String() string {
	return fmt.Sprintf("%s build %d", b.Spec(), b.Build)
}

// key identifies a build among those a Runtime has loaded.
func (b RuntimeBuild) key() string {
	if b.Embedded {
		return b.String() + " (embedded)"
	}
	return b.String() + " " + b.Path
}

// newer reports whether b is a newer runtime than c: a higher version,
// or the same version and a higher build.
func (b RuntimeBuild) newer(c RuntimeBuild) bool {
	if n := compareVersions(b.Version, c.Version); n != 0 {
		return n > 0
	}
	return b.Build > c.Build
}

// compareVersions compares dot-separated numeric versions.
func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(as), len(bs)); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// EmbeddedRuntimes returns the runtime builds compiled into the binary.
func EmbeddedRuntimes() ([]RuntimeBuild, error) {
	entries, err := fs.ReadDir(embeddedRuntime, embeddedRuntimesPath)
	if err != nil {
		return nil, fmt.Errorf("runtime: embedded runtimes: %w", err)
	}
	var out []RuntimeBuild
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := readRuntimeJSON(embeddedRuntime, path.Join(embeddedRuntimesPath, e.Name(), "runtime.json"))
		if err != nil {
			return nil, err
		}
		b.Embedded = true
		out = append(out, b)
	}
	return out, nil
}

func readRuntimeJSON(fsys fs.FS, name string) (RuntimeBuild, error) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return RuntimeBuild{}, fmt.Errorf("runtime: read %s: %w", name, err)
	}
	var b RuntimeBuild
	if err := json.Unmarshal(data, &b); err != nil {
		return RuntimeBuild{}, fmt.Errorf("runtime: %s: %w", name, err)
	}
	if err := b.Spec().validate(); err != nil || b.Build <= 0 || b.Kind == RuntimeWasm {
		return RuntimeBuild{}, fmt.Errorf("runtime: %s: not a runtime build: %s", name, b)
	}
	return b, nil
}

// RuntimeArchiveName is the file name of b's archive, as published and
// as installed. It says what's in it, so listing the installed builds
// reads no archive.
func RuntimeArchiveName(b RuntimeBuild) string {
	return fmt.Sprintf("%s-%s-b%d-api%d.zip", b.Kind, b.Version, b.Build, b.HostAPI)
}

var installedNameRE = regexp.MustCompile(`^([a-z]+)-([0-9.]+)-b([0-9]+)-api([0-9]+)\.zip$`)

// InstalledRuntimes returns the runtime builds installed in dir, for
// any host API. A missing dir has none.
func InstalledRuntimes(dir string) ([]RuntimeBuild, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("runtime: installed runtimes: %w", err)
	}
	var out []RuntimeBuild
	for _, e := range entries {
		m := installedNameRE.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		build, _ := strconv.Atoi(m[3])
		api, _ := strconv.Atoi(m[4])
		b := RuntimeBuild{Kind: RuntimeKind(m[1]), Version: m[2], Build: build, HostAPI: api, Path: filepath.Join(dir, e.Name())}
		if b.Spec().validate() != nil || b.Kind == RuntimeWasm {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

// LocalRuntimes returns the runtime builds this binary can use: the
// embedded ones and those installed in dir for its host API, newest
// first.
func LocalRuntimes(dir string) ([]RuntimeBuild, error) {
	out, err := EmbeddedRuntimes()
	if err != nil {
		return nil, err
	}
	installed, err := InstalledRuntimes(dir)
	if err != nil {
		return nil, err
	}
	for _, b := range installed {
		if b.HostAPI == RuntimeHostAPI {
			out = append(out, b)
		}
	}
	slices.SortStableFunc(out, func(a, b RuntimeBuild) int {
		switch {
		case a.Kind != b.Kind:
			return strings.Compare(string(a.Kind), string(b.Kind))
		case a.newer(b):
			return -1
		case b.newer(a):
			return 1
		case a.Embedded != b.Embedded: // the same build: prefer the embedded copy
			if a.Embedded {
				return -1
			}
			return 1
		}
		return 0
	})
	return out, nil
}

// RuntimeUnavailableError reports that no build matches a spec: none
// available locally, or (Index set) none in the runtime index.
type RuntimeUnavailableError struct {
	Spec  RuntimeSpec
	Index bool
}

func (e *RuntimeUnavailableError) Error() string {
	if e.Index {
		return fmt.Sprintf("the runtime index has no %s runtime for this version of particle", e.Spec)
	}
	return fmt.Sprintf("runtime %s is not installed: install it with `particle runtime install %s`", e.Spec, e.Spec)
}

// SelectRuntime returns the newest build in builds that spec names:
// for "python", the newest Python runtime; for "python/3.14", the
// newest build of 3.14. A downloaded build newer than the embedded one
// wins; for the same build, the embedded copy does.
func SelectRuntime(builds []RuntimeBuild, spec RuntimeSpec) (RuntimeBuild, error) {
	var best *RuntimeBuild
	for i, b := range builds {
		if b.Kind != spec.Kind() || b.HostAPI != RuntimeHostAPI {
			continue
		}
		if v := spec.Version(); v != "" && compareVersions(b.Version, v) != 0 {
			continue
		}
		if best == nil || b.newer(*best) || (!best.newer(b) && b.Embedded && !best.Embedded) {
			best = &builds[i]
		}
	}
	if best == nil {
		return RuntimeBuild{}, &RuntimeUnavailableError{Spec: spec}
	}
	return *best, nil
}

// ResolveRuntime returns the build a particle naming spec runs on: the
// newest available, embedded or installed in [Config.RuntimesDir].
func (r *Runtime) ResolveRuntime(spec RuntimeSpec) (RuntimeBuild, error) {
	builds, err := LocalRuntimes(r.cfg.RuntimesDir)
	if err != nil {
		return RuntimeBuild{}, err
	}
	return SelectRuntime(builds, spec)
}

// openRuntimeBuild returns the files of b, laid out as described above.
// The closer releases an installed build's archive.
func openRuntimeBuild(b RuntimeBuild) (fs.FS, func() error, error) {
	if b.Embedded {
		sub, err := fs.Sub(embeddedRuntime, path.Join(embeddedRuntimesPath, string(b.Kind)))
		return sub, func() error { return nil }, err
	}
	z, err := zip.OpenReader(b.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("runtime: open %s: %w", b, err)
	}
	got, err := readRuntimeJSON(z, "runtime.json")
	if err == nil && (got.Kind != b.Kind || got.Version != b.Version || got.Build != b.Build || got.HostAPI != b.HostAPI) {
		err = fmt.Errorf("runtime: %s holds %s", b.Path, got)
	}
	if err != nil {
		z.Close()
		return nil, nil, err
	}
	return z, z.Close, nil
}
