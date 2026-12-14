package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/spf13/cobra"

	"github.com/partite-ai/particles/credentials"
	"github.com/partite-ai/particles/internal/build"
	"github.com/partite-ai/particles/internal/particletest"
	"github.com/partite-ai/particles/runtime"
)

func newTestCmd() *cobra.Command {
	var (
		component   string
		runtimeSpec string
		verbose     bool
	)
	cmd := &cobra.Command{
		Use:   "test [filter]",
		Short: "Run the particle's tests",
		Long: `Build the particle in the current directory and run its test files:
every *.test.ts, *.test.js or *.test.py, such as Particlefile.test.ts.
With a filter, only tests whose names contain it run.

	import { test, expect } from "@partite-ai/particle-test";

	test("skips stories already seen", async (t) => {
	  await t.kv.set("seen:101", "1");
	  t.http.on("api.example.com", () => Response.json([{ id: 101 }, { id: 102 }]));
	  const out = await t.call("top_stories", { limit: 5 });
	  expect(out.stories).toEqual([{ id: 102 }]);
	});

or, in Python:

	from particle_test import Response, test

	@test
	def skips_stories_already_seen(t):
	    t.kv.set("seen:101", "1")
	    t.http.on("api.example.com", lambda req: Response.json([{"id": 101}, {"id": 102}]))
	    out = t.call("top_stories", {"limit": 5})
	    assert out["stories"] == [{"id": 102}]

Each test calls the particle's tools in a space of its own: a new
particle instance, an empty KV store, no credentials and empty mounts,
which the test fills in itself. Nothing is registered, the state DB is
never opened, and it never prompts.

Requests to hosts a test hasn't mocked go to the network, and only to the
particle's allowedHosts. t.http.block() makes them fail the test instead.

Tests in either language can test a particle in any language. Exits non-zero if a test fails or there are none to run.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			filter := ""
			if len(args) > 0 {
				filter = args[0]
			}
			return runTest(cmd, filter, component, runtimeSpec, verbose)
		},
	}
	cmd.Flags().StringVar(&component, "component", "", "Test an already-built wasi:p2 component (.wasm) instead of source")
	cmd.Flags().StringVar(&runtimeSpec, "runtime", "", "Test on this language runtime, as python/3.14 (default: the newest available)")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show what passing tests log too, and a log line per build phase event")
	return cmd
}

func runTest(cmd *cobra.Command, filter, component, runtimeSpec string, verbose bool) error {
	res, err := buildCWD(cmd, build.Options{Component: component, Runtime: runtimeSpec, Tests: true}, verbose)
	if err != nil {
		return err
	}
	if len(res.Tests) == 0 {
		return errors.New("no test files: write one named like Particlefile.test.ts or Particlefile.test.py (see `particle test --help`)")
	}

	cacheDir, _ := wasmCacheDir() // buildCWD has warned if there's none
	engine, err := watigo.NewEngine()
	if err != nil {
		return fmt.Errorf("wasm engine: %w", err)
	}
	rt, err := runtime.New(runtime.Config{
		Engine:      engine,
		CacheDir:    cacheDir,
		RuntimesDir: runtimesDir(),
		Credentials: credentials.NewManager(credentials.ManagerConfig{}),
	})
	if err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	defer rt.Close()

	out := cmd.OutOrStdout()
	file := ""
	results, err := particletest.Run(cmd.Context(), particletest.Options{
		Runtime:  rt,
		Particle: res.Particle,
		Filter:   filter,
		Report: func(r particletest.Result) {
			if r.File != file {
				file = r.File
				fmt.Fprintf(out, "\n%s\n", file)
			}
			printTestResult(out, r, verbose)
		},
	}, res.Tests)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		if filter != "" {
			return fmt.Errorf("no tests match %q", filter)
		}
		return errors.New("the test files have no tests")
	}

	count := map[particletest.Status]int{}
	for _, r := range results {
		count[r.Status]++
	}
	summary := fmt.Sprintf("%d passed", count[particletest.Passed])
	if n := count[particletest.Failed]; n > 0 {
		summary += fmt.Sprintf(", %d failed", n)
	}
	if n := count[particletest.Skipped]; n > 0 {
		summary += fmt.Sprintf(", %d skipped", n)
	}
	fmt.Fprintf(out, "\n%s\n", summary)
	if n := count[particletest.Failed]; n == 1 {
		return errors.New("1 test failed")
	} else if n > 1 {
		return fmt.Errorf("%d tests failed", n)
	}
	return nil
}

// printTestResult writes a test's line and, if it failed, why.
func printTestResult(w io.Writer, r particletest.Result, verbose bool) {
	mark := map[particletest.Status]string{
		particletest.Passed:  "✓",
		particletest.Failed:  "✗",
		particletest.Skipped: "-",
	}[r.Status]
	name := r.Name
	if name == "" {
		name = "(load)"
	}
	if r.Status == particletest.Skipped {
		fmt.Fprintf(w, "  %s %s (skipped)\n", mark, name)
		return
	}
	notes := []string{r.Duration.Round(time.Millisecond).String()}
	if r.Requests == 1 {
		notes = append(notes, "1 request")
	} else if r.Requests > 1 {
		notes = append(notes, fmt.Sprintf("%d requests", r.Requests))
	}
	if r.Live > 0 {
		notes = append(notes, fmt.Sprintf("%d live", r.Live))
	}
	fmt.Fprintf(w, "  %s %s (%s)\n", mark, name, strings.Join(notes, ", "))

	failed := r.Status == particletest.Failed
	if failed {
		printIndented(w, "      ", r.Message)
		for _, pos := range r.Stack {
			fmt.Fprintf(w, "        at %s\n", pos)
		}
	}
	if r.Output != "" && (failed || verbose) {
		fmt.Fprintln(w, "      output:")
		printIndented(w, "        ", r.Output)
	}
}

func printIndented(w io.Writer, indent, text string) {
	for line := range strings.Lines(text) {
		fmt.Fprintf(w, "%s%s\n", indent, strings.TrimRight(line, "\r\n"))
	}
}
