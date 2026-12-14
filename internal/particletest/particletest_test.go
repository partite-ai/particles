package particletest_test

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/partite-ai/watigo"

	"github.com/partite-ai/particles/credentials"
	"github.com/partite-ai/particles/internal/build"
	"github.com/partite-ai/particles/internal/build/components"
	"github.com/partite-ai/particles/internal/particletest"
	"github.com/partite-ai/particles/internal/testcache"
	"github.com/partite-ai/particles/runtime"
)

// network stands in for the internet: every host answers with its name.
type network struct{}

func (network) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("live " + req.URL.Hostname())),
		Request:    req,
	}, nil
}

// run builds files, a particle and its tests, and runs the tests.
func run(t *testing.T, files map[string]string, filter string) []particletest.Result {
	t.Helper()
	// Anything a test leaves in the host's temp directory is a leak.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)

	src := fstest.MapFS{}
	for name, data := range files {
		src[name] = &fstest.MapFile{Data: []byte(data)}
	}
	ctx := context.Background()
	res, err := build.Build(ctx, build.Options{Source: src, Tests: true, CacheDir: testcache.Dir(t)})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      engine,
		CacheDir:    testcache.Dir(t),
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	results, err := particletest.Run(ctx, particletest.Options{
		Runtime: rt, Particle: res.Particle, Filter: filter, Network: network{},
	}, res.Tests)
	if err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "particle-test-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	return results
}

func TestRun_Passing(t *testing.T) {
	testRunPassing(t, map[string]string{
		"Particlefile.ts":      particleSource,
		"Particlefile.test.ts": passingTests,
	}, strings.Count(passingTests, "\ntest(")+1)
}

// The Python library does what the TypeScript one does.
func TestRun_PassingPython(t *testing.T) {
	testRunPassing(t, map[string]string{
		"Particlefile.ts":            particleSource,
		"tests/Particlefile.test.py": passingPythonTests,
		"tests/fixtures/x.txt":       "hello",
		"helpers.py":                 "greeting = 'hello'\n",
	}, strings.Count(passingPythonTests, "\n@test")+2)
}

func testRunPassing(t *testing.T, files map[string]string, count int) {
	results := run(t, files, "")
	if len(results) != count {
		t.Errorf("got %d results, want %d", len(results), count)
	}
	for _, r := range results {
		want := particletest.Passed
		if r.Name == "skipped" {
			want = particletest.Skipped
		}
		if r.Status != want {
			t.Errorf("%s: status %v, want %v\n%s\n%v\n%s", r.Name, r.Status, want, r.Message, r.Stack, r.Output)
		}
		if strings.ReplaceAll(r.Name, "_", " ") == "a failing mock and a live host" && (r.Requests != 2 || r.Live != 1) {
			t.Errorf("%s: %d requests, %d live; want 2, 1", r.Name, r.Requests, r.Live)
		}
	}
}

// Each of these tests fails, for the reason and at the lines given.
func TestRun_Failing(t *testing.T) {
	testRunFailing(t, []failing{
		{
			name:    "expectation",
			body:    "console.log('before'); const out = await t.call('count');\nexpect(out.total).toBe(2);",
			message: "expect(...).toBe failed\n  expected: 2\n  received: 1",
			lines:   []string{"4"},
			output:  "test: before\nparticle: counting 1\n",
		},
		{
			name:    "tool error",
			body:    "\nawait t.call('boom');",
			message: "ToolError: kaboom",
			lines:   []string{"4"},
			output:  "at handler (Particlefile.ts:80:",
		},
		{
			name:    "no rejection",
			body:    "await expect(t.call('count', {})).rejects.toThrow();",
			message: "expected the promise to reject",
			lines:   []string{"3"},
		},
		{
			name: "blocked request the particle recovers from",
			body: "t.http.on('backup.example', () => new Response('ok'));\nt.http.block();\nawait t.call('search');",
			message: "the particle sent a request that isn't mocked, and t.http.block() is on: " +
				"GET https://search.example/q",
			lines:  []string{"5"},
			output: "particle [warn] falling back",
		},
		{
			name:    "mock that throws",
			body:    "t.http.on('search.example', () => {\nthrow new Error('bad mock');\n});\nawait t.call('search');",
			message: "bad mock",
			lines:   []string{"4", "6"},
		},
		{
			name:    "mock that returns nothing",
			body:    "t.http.on('search.example', (() => {}) as never);\nawait t.call('search');",
			message: "returned undefined, not a Response",
			lines:   []string{"4"},
		},
		{
			name:    "mocked host the particle can't reach",
			body:    "t.http.on('serach.example', () => new Response());",
			message: `can't reach "serach.example"`,
			lines:   []string{"3"},
		},
		{
			name:    "call not awaited",
			body:    "void t.call('count');",
			message: "await every t.call()",
		},
		{
			name:    "mock that never answers",
			body:    "t.http.on('search.example', () => new Promise<Response>(() => {}));\nawait t.call('search');",
			message: "timed out after 500ms",
		},
		{
			name:    "busy loop",
			body:    "for (;;) {}",
			message: "timed out after 500ms",
		},
	}, func(c failing) (file, source string) {
		return c.name + ".test.ts", "import { test, expect } from '@partite-ai/particle-test';\n" +
			"test(" + `"` + c.name + `"` + ", async (t) => {\n" + c.body + "\nvoid expect;\n}, { timeout: 500 });\n"
	})
}

func TestRun_FailingPython(t *testing.T) {
	testRunFailing(t, []failing{
		{
			name:    "comparison",
			body:    "print('before')\nout = t.call('count')\nassert out['total'] == 2",
			message: "assert out['total'] == 2\n  left:  1\n  right: 2",
			lines:   []string{"6"},
			output:  "test: before\nparticle: counting 1\n",
		},
		{
			name:    "truth",
			body:    "assert t.kv.list()",
			message: "assert t.kv.list()\n  value: []",
			lines:   []string{"4"},
		},
		{
			name:    "message",
			body:    "assert 1 == 2, 'sums'",
			message: "sums",
			lines:   []string{"4"},
		},
		{
			name:    "tool error",
			body:    "import sys\nprint('careful', file=sys.stderr)\nt.call('boom')",
			message: "ToolError: kaboom",
			lines:   []string{"6"},
			output:  "test: careful\nparticle [error] Error: kaboom\n    at handler (Particlefile.ts:80:",
		},
		{
			name:    "nothing raised",
			body:    "with raises(ToolError):\n    t.call('count')",
			message: "expected ToolError, but nothing was raised",
			lines:   []string{"4"},
		},
		{
			name: "blocked request the particle recovers from",
			body: "t.http.on('backup.example', lambda req: Response('ok'))\nt.http.block()\nt.call('search')",
			message: "the particle sent a request that isn't mocked, and t.http.block() is on: " +
				"GET https://search.example/q",
			lines:  []string{"6"},
			output: "particle [warn] falling back",
		},
		{
			name:    "mock that raises",
			body:    "def bad(req):\n    raise ValueError('bad mock')\nt.http.on('search.example', bad)\nt.call('search')",
			message: "ValueError: bad mock",
			lines:   []string{"5", "7"},
		},
		{
			name:    "mock that returns nothing",
			body:    "t.http.on('search.example', lambda req: None)\nt.call('search')",
			message: "returned None, not a Response",
			lines:   []string{"5"},
		},
		{
			name:    "mocked host the particle can't reach",
			body:    "t.http.on('serach.example', lambda req: Response())",
			message: "can't reach 'serach.example'",
			lines:   []string{"4"},
		},
		{
			name:    "exit",
			body:    "raise SystemExit(3)",
			message: "SystemExit: 3",
			lines:   []string{"4"},
		},
		{
			name:    "busy loop",
			body:    "while True: pass",
			message: "timed out after 2s",
		},
	}, func(c failing) (file, source string) {
		return c.name + ".test.py", "from particle_test import Response, ToolError, raises, test\n" +
			"@test(" + `"` + c.name + `"` + ", timeout=2)\ndef fails(t):\n    " + strings.ReplaceAll(c.body, "\n", "\n    ") + "\n"
	})
}

// failing is a test that fails, and how.
type failing struct {
	name, body string
	message    string
	lines      []string // of the stack, outermost last
	output     string
}

// testRunFailing runs each case in a test file of its own, which source
// writes.
func testRunFailing(t *testing.T, cases []failing, source func(failing) (file, source string)) {
	files := map[string]string{"Particlefile.ts": particleSource}
	for _, c := range cases {
		file, data := source(c)
		files[strings.ReplaceAll(file, " ", "-")] = data
	}
	byName := map[string]particletest.Result{}
	for _, r := range run(t, files, "") {
		byName[r.Name] = r
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := byName[c.name]
			if r.Status != particletest.Failed {
				t.Fatalf("status = %v, want Failed (%s)", r.Status, r.Message)
			}
			if !strings.Contains(r.Message, c.message) {
				t.Errorf("message = %q, want it to contain %q", r.Message, c.message)
			}
			var lines []string
			for _, pos := range r.Stack {
				file, rest, _ := strings.Cut(pos, ":")
				if file != r.File {
					t.Errorf("stack names %s, want only %s", file, r.File)
				}
				line, _, _ := strings.Cut(rest, ":")
				lines = append(lines, line)
			}
			if !slices.Equal(lines, c.lines) {
				t.Errorf("stack lines = %v, want %v", lines, c.lines)
			}
			if !strings.Contains(r.Output, c.output) {
				t.Errorf("output = %q, want it to contain %q", r.Output, c.output)
			}
		})
	}
}

// A test file that fails to load fails by itself; the others run.
func TestRun_LoadFailureAndFilter(t *testing.T) {
	files := map[string]string{
		"Particlefile.ts": particleSource,
		"a.test.ts":       "\nthrow new Error('at load');\n",
		"sub/b.test.ts": `import { test } from "@partite-ai/particle-test";
test("keep this", () => {});
test("not that", () => {});
`,
	}
	results := run(t, files, "keep")
	if len(results) != 2 {
		t.Fatalf("got %+v, want two results", results)
	}
	if r := results[0]; r.Status != particletest.Failed || !strings.Contains(r.Message, "at load") ||
		len(r.Stack) != 1 || !strings.HasPrefix(r.Stack[0], "a.test.ts:2:") {
		t.Errorf("a.test.ts = %+v", r)
	}
	if r := results[1]; r.Status != particletest.Passed || r.File != "sub/b.test.ts" || r.Name != "keep this" {
		t.Errorf("sub/b.test.ts = %+v", r)
	}
}

// A Python test file that fails to load fails by itself too.
func TestRun_LoadFailurePython(t *testing.T) {
	results := run(t, map[string]string{
		"Particlefile.ts": particleSource,
		"a.test.py":       "import os\nimport nonesuch\n",
		"b.test.py":       "from particle_test import test\n\ndef broken(:\n",
		"c.test.py":       "from particle_test import test\n@test\ndef fine(): pass\n",
	}, "")
	if len(results) != 3 {
		t.Fatalf("got %+v, want three results", results)
	}
	if r := results[0]; r.Status != particletest.Failed || !strings.Contains(r.Message, "No module named 'nonesuch'") ||
		!slices.Equal(r.Stack, []string{"a.test.py:2"}) {
		t.Errorf("a.test.py = %+v", r)
	}
	if r := results[1]; r.Status != particletest.Failed || !strings.Contains(r.Message, "SyntaxError") ||
		!slices.Equal(r.Stack, []string{"b.test.py:3"}) {
		t.Errorf("b.test.py = %+v", r)
	}
	if r := results[2]; r.Status != particletest.Passed {
		t.Errorf("c.test.py = %+v", r)
	}
}

// A TypeScript test file tests a Python particle just the same.
func TestRun_PythonParticle(t *testing.T) {
	results := run(t, map[string]string{
		"Particlefile.py": `import time
from particle import http
from particle.manifest import Particle, Tool, Http

def get(args):
    return {"got": http.fetch("https://api.example/x").json(), "now": time.time()}

def boom(args):
    print("printed")
    raise ValueError("py kaboom")

particle = Particle(
    name="sut", description="d", version="0.1.0", http=Http(allowed_hosts=["api.example"]),
    tools={
        "get": Tool(description="d", input_schema={"type": "object"}, handler=get),
        "boom": Tool(description="d", input_schema={"type": "object"}, handler=boom),
    },
)
`,
		"fixtures/x.json": `{"a": 1}`,
		"Particlefile.test.ts": `import { test, expect } from "@partite-ai/particle-test";
import x from "./fixtures/x.json";

test("mocks", async (t) => {
  t.clock.set(5000);
  t.http.on("api.example", () => Response.json(x));
  expect(await t.call("get")).toEqual({ got: { a: 1 }, now: 5 });
});
test("fails", (t) => t.call("boom"));
`,
	}, "")
	if len(results) != 2 || results[0].Status != particletest.Passed {
		t.Fatalf("results = %+v", results)
	}
	if r := results[1]; r.Status != particletest.Failed || !strings.Contains(r.Output, `raise ValueError("py kaboom")`) || !strings.Contains(r.Output, "particle: printed\n") {
		t.Errorf("a failure should show what the handler printed and its traceback: %+v", r)
	}
}

func TestRun_Cancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res, err := build.Build(context.Background(), build.Options{
		Source: fstest.MapFS{
			"Particlefile.ts": {Data: []byte(particleSource)},
			"a.test.ts":       {Data: []byte("import { test } from '@partite-ai/particle-test';\ntest('loop', () => { for (;;) {} });\ntest('next', () => {});")},
		},
		Tests: true, NoTypeCheck: true, CacheDir: testcache.Dir(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine: engine, CacheDir: testcache.Dir(t),
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	results, err := particletest.Run(ctx, particletest.Options{Runtime: rt, Particle: res.Particle}, res.Tests)
	if err == nil || len(results) != 0 {
		t.Errorf("Run = %+v, %v; want only an error", results, err)
	}
}

// The library matches the types published for it
// (js-types/particle-test), which are what test files are checked
// against.
func TestLibrary_MatchesPublishedTypes(t *testing.T) {
	ctx := context.Background()
	comps, err := components.NewWithOptions(ctx, components.Options{CacheDir: testcache.Dir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer comps.Close(ctx)
	res, err := comps.TypeCheck(ctx, fstest.MapFS{
		"library.ts": {Data: particletest.Library},
		"check.ts": {Data: []byte(`import * as library from "./library";
import type * as published from "@partite-ai/particle-test";
export const check: typeof published = library;
`)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Diagnostics {
		t.Errorf("%s:%d:%d: %s", d.File, d.Line, d.Column, d.Message)
	}
}

// A test file can bring pytest, and run it over ordinary pytest files.
// This is what the README says to do.
func TestRun_Pytest(t *testing.T) {
	if testing.Short() {
		t.Skip("fetches pytest from PyPI")
	}
	results := run(t, map[string]string{
		"Particlefile.ts": particleSource,
		"pytest.test.py": `# /// script
# dependencies = ["pytest>=8"]
# ///
import pytest
from particle_test import particle, test

class Fixtures:
    @pytest.fixture
    def t(self):
        with particle() as t:
            yield t

@test
def run_pytest():
    args = ["/source/tests", "--capture=sys", "-p", "no:logging", "-p", "no:cacheprovider"]
    assert pytest.main(args, plugins=[Fixtures()]) == 0
`,
		"tests/test_count.py": `import pytest

@pytest.mark.parametrize("by", [1, 2])
def test_starts_empty(t, by):
    assert t.call("count", {"by": by})["total"] == by
`,
	}, "")
	if len(results) != 1 || results[0].Status != particletest.Passed || !strings.Contains(results[0].Output, "2 passed") {
		t.Errorf("results = %+v", results)
	}
}
