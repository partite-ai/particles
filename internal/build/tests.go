package build

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/partite-ai/particles/internal/build/components"
	"github.com/partite-ai/particles/internal/bundle"
	"github.com/partite-ai/particles/internal/importscan"
	"github.com/partite-ai/particles/internal/memfs"
	"github.com/partite-ai/particles/internal/particletest"
	"github.com/partite-ai/particles/internal/pyscan"
	"github.com/partite-ai/particles/runtime"
)

// Test files are in JS or TS, or Python, whatever the particle's own
// language is: they reach the particle only through its tools.
var (
	jsTestFile     = regexp.MustCompile(`\.test\.(ts|tsx|mts|js|jsx|mjs)$`)
	pythonTestFile = regexp.MustCompile(`\.test\.py$`)
)

// IsTestFile reports whether the file name names a test file, one
// `particle test` runs, like Particlefile.test.ts or Particlefile.test.py.
func IsTestFile(name string) bool {
	return jsTestFile.MatchString(name) || pythonTestFile.MatchString(name)
}

// testLibDir is where the bundler finds the test library and each test
// file's generated entry point, beside the source.
const testLibDir = "__particle_test__"

// addTests adds the test files to the result of building a particle,
// when opts asks for them. rt is the runtime the particle was built
// with, nil for a wasm one. (buildJS has bundled a JS particle's JS test
// files itself, as they share its source tree and npm packages.)
func addTests(ctx context.Context, opts Options, comps *components.Components, rt *buildRuntime, res *Result, err error) (*Result, error) {
	if err != nil || !opts.Tests {
		return res, err
	}
	if rt == nil || rt.build.Kind != runtime.RuntimeJS {
		if err := addJSTests(ctx, opts, comps, res); err != nil {
			return nil, err
		}
	}
	if err := addPythonTests(ctx, opts, comps, rt, res); err != nil {
		return nil, err
	}
	slices.SortFunc(res.Tests, func(a, b particletest.Suite) int { return strings.Compare(a.File, b.File) })
	return res, nil
}

// addJSTests adds the JS test files beside a particle that isn't JS.
func addJSTests(ctx context.Context, opts Options, comps *components.Components, res *Result) error {
	files, err := findTests(opts.Source, jsTestFile)
	if err != nil {
		return &Error{Phase: PhaseImportScan, Logs: res.Logs, Cause: err}
	}
	if len(files) == 0 {
		return nil
	}
	opts.Source, err = testTree(opts.Source, files)
	if err != nil {
		return &Error{Phase: PhaseImportScan, Logs: res.Logs, Cause: err}
	}
	src, err := prepareJS(ctx, opts, comps)
	if err != nil {
		return err
	}
	if res.Tests, err = bundleTests(opts, src); err != nil {
		return err
	}
	res.Warnings = append(res.Warnings, src.warnings...)
	res.Logs = append(res.Logs, src.logs...)
	return nil
}

// addPythonTests adds the Python test files. They run from the source as
// it is, each with the packages its own PEP 723 block declares.
func addPythonTests(ctx context.Context, opts Options, comps *components.Components, rt *buildRuntime, res *Result) error {
	files, err := findTests(opts.Source, pythonTestFile)
	if err != nil {
		return &Error{Phase: PhaseImportScan, Logs: res.Logs, Cause: err}
	}
	if len(files) == 0 {
		return nil
	}
	if rt == nil || rt.build.Kind != runtime.RuntimePython {
		build, err := comps.ResolveRuntime(runtime.RuntimeSpec(runtime.RuntimePython))
		if err != nil {
			return &Error{Cause: fmt.Errorf("%s: %w", files[0], err)}
		}
		rt = &buildRuntime{build: build}
	}
	fetched := map[string]*pythonDeps{} // by what was asked for
	for _, file := range files {
		py, err := pyscan.Scan(opts.Source, file)
		if err != nil {
			return &Error{Phase: PhaseImportScan, Logs: res.Logs, Cause: err}
		}
		deps := &pythonDeps{}
		if len(py.Dependencies) > 0 {
			key := strings.Join(py.Dependencies, "\n")
			if deps = fetched[key]; deps == nil {
				if deps, err = fetchPythonDeps(ctx, opts, comps, *rt, py.Dependencies, &res.Logs); err != nil {
					return err
				}
				fetched[key] = deps
			}
		}
		res.Tests = append(res.Tests, particletest.PythonSuite(file, opts.Source, rt.build.Spec(), deps.files))
	}
	return nil
}

// bundleTests bundles each JS test file in opts.Source with the test
// library, in path order.
func bundleTests(opts Options, src *jsSource) ([]particletest.Suite, error) {
	files, err := findTests(opts.Source, jsTestFile)
	if err != nil {
		return nil, &Error{Phase: PhaseBundle, Logs: src.logs, Cause: err}
	}
	var out []particletest.Suite
	for _, file := range files {
		// Importing the file registers its tests with the library,
		// whose default export is what the JS runtime runs.
		spec, err := json.Marshal("../" + file)
		if err != nil {
			return nil, err
		}
		entry := fmt.Sprintf("import %s;\nexport { default } from \"./lib.ts\";\n", spec)
		res, err := bundle.Bundle(bundle.Options{
			FS: mountedSourceFS{
				base:        src.bundleFS(opts.Source),
				overlayName: testLibDir,
				overlay: memfs.FS{
					"entry.ts": &memfs.File{Data: []byte(entry)},
					"lib.ts":   &memfs.File{Data: particletest.Library},
				},
			},
			EntryPoint: testLibDir + "/entry.ts",
			Alias:      map[string]string{importscan.TestModule: testLibDir + "/lib.ts"},
			Sourcemap:  true,
		})
		if err != nil {
			return nil, wrapBundleError(err, src.logs)
		}
		phaseDetail(opts, PhaseBundle, "test file %s (%s)", file, humanBytes(len(res.JS)))
		out = append(out, particletest.JSSuite(file, res.JS, res.Sourcemap))
	}
	return out, nil
}

// findTests returns the paths of the files in fsys whose names match, in
// order.
func findTests(fsys fs.FS, names *regexp.Regexp) ([]string, error) {
	var out []string
	err := walkSource(fsys, ".", func(file string) {
		if names.MatchString(path.Base(file)) {
			out = append(out, file)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("find test files: %w", err)
	}
	return out, nil
}

// testTree returns the part of fsys the JS test files in it need: files,
// and those they import, directly or not. The JS phases look at every
// file in the tree they're given, and beside a Python or wasm particle's
// test files may be anything (a Rust target directory, say).
func testTree(fsys fs.FS, files []string) (fs.FS, error) {
	used, err := reachable(fsys, files)
	if err != nil {
		return nil, err
	}
	tree := memfs.FS{}
	for p := range used {
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, err
		}
		tree[p] = &memfs.File{Data: data, Mode: 0o444}
	}
	return tree, nil
}

// withoutTests is source with its test files hidden.
func withoutTests(source fs.FS) fs.FS {
	return filteredFS{FS: source, hidden: func(name string) bool { return IsTestFile(path.Base(name)) }}
}
