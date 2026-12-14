// Package particletest runs a particle's test files, for `particle test`.
//
// A test file is JS or TS, or Python. It imports a library, library.ts
// ([Library]) as `@partite-ai/particle-test` or particle_test.py as
// `particle_test`. It runs on its language's runtime in a sandbox of its
// own, whatever language the particle it tests is in, and reaches the
// particle only by asking the host (see session).
//
// Every test gets new instances of both, and its own KV store,
// credentials and mounts, all empty: nothing comes from the state DB,
// and nothing is left behind.
package particletest

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/partite-ai/watigo/wasi"

	credmem "github.com/partite-ai/particles/credentials/memory"
	"github.com/partite-ai/particles/internal/memfs"
	kvmem "github.com/partite-ai/particles/kv/memory"
	"github.com/partite-ai/particles/runtime"
)

// Library is the source of the library test files import. The build
// bundles it into each of them.
//
//go:embed library.ts
var Library []byte

//go:embed particle_test.py
var pythonLibrary []byte

// Suite is one built test file: a JS one (see [JSSuite]) or a Python one
// (see [PythonSuite]).
type Suite struct {
	File string // its path in the particle's source

	runtime runtime.RuntimeSpec
	files   memfs.FS // what it runs from: an artifact, but for the manifest

	sourcemap []byte // JS only
	source    fs.FS  // Python only: the particle's source
}

// JSSuite is the suite for a JS or TS test file. bundle is the file and
// [Library], as a bundle for the JS runtime.
func JSSuite(file string, bundle, sourcemap []byte) Suite {
	return Suite{
		File:      file,
		runtime:   runtime.RuntimeSpec(runtime.RuntimeJS),
		files:     memfs.FS{"bundle.mjs": &memfs.File{Data: bundle, Mode: 0o444}},
		sourcemap: sourcemap,
	}
}

// sourceMount is where a Python test file finds source, which it runs
// from: unlike a JS one, it isn't bundled with the files it uses.
const sourceMount = "/source"

// PythonSuite is the suite for a Python test file in source. deps are the
// files of the packages it declares, as in a Python particle's artifact,
// and rt is the Python runtime they were resolved for.
func PythonSuite(file string, source fs.FS, rt runtime.RuntimeSpec, deps map[string][]byte) Suite {
	path, _ := json.Marshal(sourceMount + "/" + file)
	files := memfs.FS{
		"bundle.py":        &memfs.File{Data: fmt.Appendf(nil, "import particle_test\nparticle = particle_test._Suite(%s)\n", path), Mode: 0o444},
		"particle_test.py": &memfs.File{Data: pythonLibrary, Mode: 0o444},
	}
	for name, data := range deps {
		files[name] = &memfs.File{Data: data, Mode: 0o444}
	}
	return Suite{File: file, runtime: rt, files: files, source: source}
}

// stack returns the source positions in a stack trace from the test file,
// innermost first, without the test library's own.
func (s Suite) stack(m *sourceMap, trace string) []string {
	if s.source != nil {
		return pythonStack(trace)
	}
	return m.stack(trace)
}

// Options configure [Run].
type Options struct {
	// Runtime runs the particle and the test files. Required.
	Runtime *runtime.Runtime

	// Particle is the built particle to test. Required.
	Particle fs.FS

	// Filter, when set, runs only the tests whose names contain it.
	Filter string

	// Network sends the requests a test doesn't mock. nil is
	// http.DefaultTransport.
	Network http.RoundTripper

	// Report, when set, is called with each test's result as it ends.
	Report func(Result)
}

// Status is how a test ended.
type Status int

const (
	Passed Status = iota + 1
	Failed
	Skipped
)

// Result is the outcome of one test.
type Result struct {
	File     string
	Name     string // "" when the file itself failed to load
	Status   Status
	Duration time.Duration

	// Requests counts the HTTP requests the particle sent, and Live
	// those of them that went to the network.
	Requests, Live int

	// Message and Stack say why a failed test failed. Stack is the
	// source positions ("Particlefile.test.ts:12:3") leading to the
	// failure, innermost first.
	Message string
	Stack   []string

	// Output is what the particle and the test logged.
	Output string
}

// Run runs the suites' tests one after another and returns their
// results. The error is for a run that couldn't go on; a failed test is
// only a [Result].
func Run(ctx context.Context, opts Options, suites []Suite) ([]Result, error) {
	manifest, err := runtime.LoadManifest(opts.Particle)
	if err != nil {
		return nil, err
	}
	r := &runner{opts: opts, manifest: manifest, particleMap: particleSourceMap(opts.Particle)}
	if r.opts.Network == nil {
		r.opts.Network = http.DefaultTransport
	}
	for _, s := range suites {
		if err := r.runSuite(ctx, s); err != nil {
			return r.results, err
		}
	}
	return r.results, nil
}

type runner struct {
	opts        Options
	manifest    runtime.Manifest
	particleMap *sourceMap
	results     []Result
}

func (r *runner) report(res Result) {
	r.results = append(r.results, res)
	if r.opts.Report != nil {
		r.opts.Report(res)
	}
}

// testCase is a test as library.ts's list tool describes it.
type testCase struct {
	Name    string `json:"name"`
	Skip    bool   `json:"skip"`
	Timeout int64  `json:"timeout"` // milliseconds
}

// loadTimeout is how long a test file may take to load and list its
// tests.
const loadTimeout = 30 * time.Second

func (r *runner) runSuite(ctx context.Context, s Suite) error {
	guest := &guest{suite: s}
	var err error
	if guest.fs, err = guestParticle(s, r.manifest); err != nil {
		return err
	}
	if s.sourcemap != nil {
		if guest.sourcemap, err = parseSourceMap(s.sourcemap); err != nil {
			return fmt.Errorf("%s: source map: %w", s.File, err)
		}
	}

	start := time.Now()
	var out output
	cases, err := r.list(ctx, guest, &out)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		res := Result{File: s.File, Status: Failed, Duration: time.Since(start), Output: guest.sourcemap.rewrite(out.String())}
		res.Message, res.Stack = "the test file didn't load: "+err.Error(), nil
		var te *runtime.ToolError
		if errors.As(err, &te) {
			res.Message = "the test file didn't load: " + te.Message
			res.Stack = s.stack(guest.sourcemap, te.Stack)
		}
		r.report(res)
		return nil
	}
	for i, c := range cases {
		if !strings.Contains(c.Name, r.opts.Filter) {
			continue
		}
		if c.Skip {
			r.report(Result{File: s.File, Name: c.Name, Status: Skipped})
			continue
		}
		res, err := r.runCase(ctx, guest, i, c)
		if err != nil {
			return err
		}
		res.File, res.Name = s.File, c.Name
		r.report(res)
	}
	return nil
}

// guest is a test file ready to run.
type guest struct {
	suite     Suite
	fs        fs.FS
	sourcemap *sourceMap // nil for a Python one
}

// list loads a test file and returns its tests.
func (r *runner) list(ctx context.Context, g *guest, out *output) ([]testCase, error) {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	p, closeGuest, err := r.newGuest(ctx, g, out, nil)
	if err != nil {
		return nil, err
	}
	defer closeGuest()
	data, err := p.CallTool(ctx, "list", []byte("{}"))
	if err != nil {
		return nil, err
	}
	var cases []testCase
	if err := json.Unmarshal(data, &cases); err != nil {
		return nil, err
	}
	return cases, nil
}

// runCase runs a file's i'th test.
func (r *runner) runCase(ctx context.Context, g *guest, i int, c testCase) (Result, error) {
	start := time.Now()
	timeout := time.Duration(c.Timeout) * time.Millisecond
	testCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	s := &session{
		runner:  r,
		ctx:     testCtx,
		events:  make(chan event),
		waiting: map[int]chan answer{},
	}
	defer func() {
		cancel() // ends a call the test left running, which close waits for
		s.close()
	}()
	p, closeGuest, err := r.newGuest(testCtx, g, &s.out, s)
	if err != nil {
		return Result{}, err
	}
	defer closeGuest()

	data, err := p.CallTool(testCtx, "run", fmt.Appendf(nil, `{"index":%d}`, i))
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	res := Result{Status: Passed, Duration: time.Since(start)}
	var ended struct {
		Error *struct {
			Message string `json:"message"`
			Stack   string `json:"stack"`
		} `json:"error"`
		Requests int `json:"requests"`
		Live     int `json:"live"`
	}
	if err == nil {
		err = json.Unmarshal(data, &ended)
	}
	res.Requests, res.Live = ended.Requests, ended.Live
	switch {
	case testCtx.Err() != nil:
		res.Status, res.Message = Failed, fmt.Sprintf("timed out after %v", timeout)
	case err != nil:
		res.Status, res.Message = Failed, err.Error()
	case ended.Error != nil:
		res.Status, res.Message = Failed, ended.Error.Message
		res.Stack = g.suite.stack(g.sourcemap, ended.Error.Stack)
	}
	res.Output = s.out.String()
	return res, nil
}

// newGuest instantiates a test file. It reaches the network as the
// particle can, for mocks that call the real API; s, when not nil,
// answers its requests to harnessHost. The function returned closes it.
func (r *runner) newGuest(ctx context.Context, g *guest, out *output, s *session) (*runtime.Particle, func(), error) {
	var mounts map[string]fs.FS
	release := func() {}
	if g.suite.source != nil {
		tmp, releaseTmp, err := tempMount(guestTmpSize)
		if err != nil {
			return nil, nil, err
		}
		mounts, release = map[string]fs.FS{"source": wasi.ImmutableFS{FS: g.suite.source}, "tmp": tmp}, releaseTmp
	}
	p, err := r.opts.Runtime.NewParticle(ctx, g.fs,
		credmem.New().Scoped("particle-test"), kvmem.New().Scoped("particle-test"), mounts,
		runtime.WithLog(out.logger("test")),
		runtime.WithStdout(out.stdout("test")),
		runtime.WithHTTPClient(func(policy *runtime.HTTPPolicy) runtime.HTTPDoer {
			return guestHTTP{s: s, network: &http.Client{Transport: r.opts.Network, CheckRedirect: policy.CheckRedirect}}
		}))
	if err != nil {
		release()
		return nil, nil, err
	}
	return p, func() {
		_ = p.Close(context.Background())
		release()
	}, nil
}

// guestTmpSize is the size of a Python test file's /tmp.
const guestTmpSize = 256 << 20

// guestParticle is the artifact that runs a test file.
func guestParticle(s Suite, m runtime.Manifest) (fs.FS, error) {
	hosts := append([]string{harnessHost}, m.Capabilities.HTTP.AllowedHosts...)
	capabilities := map[string]any{"http": map[string]any{"allowedHosts": hosts}}
	if s.source != nil {
		capabilities["filesystem"] = map[string]any{
			"mounts": map[string]any{"source": map[string]any{
				"description": "The particle's source.", "path": sourceMount, "access": "readonly", "required": true,
			}},
			"temp": map[string]any{"tmp": map[string]any{
				"description": "Temporary files.", "path": "/tmp", "maxSize": strconv.Itoa(guestTmpSize),
			}},
		}
	}
	manifest, err := json.Marshal(map[string]any{
		"name":         "particle-test",
		"description":  "A particle's test file.",
		"version":      "0.0.0",
		"runtime":      string(s.runtime),
		"capabilities": capabilities,
		"tools":        []any{},
	})
	if err != nil {
		return nil, err
	}
	files := maps.Clone(s.files)
	files["manifest.json"] = &memfs.File{Data: manifest, Mode: 0o444}
	return files, nil
}

// output collects what a test and its particle log. Instances write to
// it from their own goroutines.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) logger(who string) runtime.LogCallback {
	return func(_ context.Context, level runtime.LogLevel, _, message string) {
		o.add(fmt.Sprintf("%s [%s] %s", who, level, message))
	}
}

// stdout collects an instance's standard output.
func (o *output) stdout(who string) io.Writer { return &stdout{o: o, who: who} }

// stdout adds what's written to it to an output, a line at a time.
type stdout struct {
	o    *output
	who  string
	line []byte // what has been written of the next line; guarded by o.mu
}

func (w *stdout) Write(p []byte) (int, error) {
	w.o.mu.Lock()
	defer w.o.mu.Unlock()
	w.line = append(w.line, p...)
	for {
		line, rest, ok := bytes.Cut(w.line, []byte("\n"))
		if !ok {
			return len(p), nil
		}
		fmt.Fprintf(&w.o.buf, "%s: %s\n", w.who, line)
		w.line = rest
	}
}

func (o *output) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.buf.WriteString(strings.TrimRight(s, "\n") + "\n")
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}
