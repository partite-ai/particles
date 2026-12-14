package build_test

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/partite-ai/particles/internal/build"
	"github.com/partite-ai/particles/internal/testcache"
)

const plainParticle = `export default { name: "x", description: "x", version: "0.1.0", capabilities: {}, tools: {} };`

// A normal build doesn't look at test files, so nothing in them can
// break it or reach the particle.
func TestBuild_IgnoresTestFiles(t *testing.T) {
	res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t),
		Source: fstest.MapFS{
			"Particlefile.ts": {Data: []byte(plainParticle)},
			"other.test.ts":   {Data: []byte(`import { test } from "bun:test"; const n: number = "no";`)},
			"sub/a.test.js":   {Data: []byte(`import "lodash";`)},
			"b.test.py":       {Data: []byte("# /// script\n# not toml\n# ///\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tests) != 0 {
		t.Errorf("Tests = %v, want none", res.Tests)
	}
}

func TestBuild_Tests(t *testing.T) {
	const testFile = `import { test } from "@partite-ai/particle-test"; import { n } from "./helper"; import type { T } from "./types"; const t: T = "t"; test(t + n, () => {});`
	python := []byte("from particle.manifest import Particle\nparticle = Particle(name='x', description='x', version='0.1.0', tools={})\n")
	cases := map[string]fstest.MapFS{
		"js": {"Particlefile.ts": {Data: []byte(plainParticle)}},
		// Beside a particle in another language, only what the tests
		// import is looked at.
		"python": {
			"Particlefile.py": {Data: python},
			"target/doc.js":   {Data: []byte(`import "not-ours";`)},
		},
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			src["b.test.ts"] = &fstest.MapFile{Data: []byte(testFile)}
			src["a.test.ts"] = &fstest.MapFile{Data: []byte(testFile)}
			src["sub/c.test.py"] = &fstest.MapFile{Data: []byte("from particle_test import test\n")}
			src["types.ts"] = &fstest.MapFile{Data: []byte(`export type T = string;`)} // only imported as a type
			src["helper.ts"] = &fstest.MapFile{Data: []byte(`export const n = 1;`)}
			res, err := build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t), Source: src, Tests: true})
			if err != nil {
				t.Fatal(err)
			}
			var files []string
			for _, s := range res.Tests {
				files = append(files, s.File)
			}
			if want := []string{"a.test.ts", "b.test.ts", "sub/c.test.py"}; !slices.Equal(files, want) {
				t.Fatalf("test files = %v, want %v", files, want)
			}
			_ = fs.WalkDir(res.Particle, ".", func(p string, _ fs.DirEntry, err error) error {
				if build.IsTestFile(p) {
					t.Errorf("the artifact has a test file: %s", p)
				}
				return err
			})

			src["a.test.ts"] = &fstest.MapFile{Data: []byte(testFile + "\nconst s: string = 1;")}
			_, err = build.Build(context.Background(), build.Options{CacheDir: testcache.Dir(t), Source: src, Tests: true})
			if err == nil || !strings.Contains(err.Error(), "a.test.ts:2:7") {
				t.Errorf("a type error in a test file: err = %v", err)
			}
		})
	}
}

// A build looks only at the files the particle uses. What it doesn't, such
// as a helper of its tests, can't break it or add to its dependencies.
func TestBuild_OnlyReachableFiles(t *testing.T) {
	src := fstest.MapFS{
		"Particlefile.ts": {Data: []byte(`import { name } from "./lib/name";
import type { Version } from "./types.js";
/** @type {import("./more").More} */
const version: Version = "0.1.0";
const more: import("./more").More = AMBIENT;
export default { name, description: "x" + more, version, capabilities: {}, tools: {} };`)},
		"lib/name.ts":   {Data: []byte(`import type { Name } from "../lib"; export const name: Name = "x";`)},
		"lib/index.ts":  {Data: []byte(`export type Name = string;`)},
		"types.ts":      {Data: []byte(`export type Version = string;`)},
		"more.ts":       {Data: []byte(`export type More = string;`)},
		"ambient.d.ts":  {Data: []byte(`declare const AMBIENT: string;`)},
		"a.test.ts":     {Data: []byte(`import { test } from "@partite-ai/particle-test"; import { n } from "./helper"; test("t", () => { void n; });`)},
		"helper.ts":     {Data: []byte(`import "lodash"; import "npm:chai@5.1.2"; export const n: number = "no";`)},
		"stray/file.js": {Data: []byte(`import "bun:test";`)},
	}
	ctx := context.Background()
	// AMBIENT isn't defined at run time.
	src["Particlefile.ts"].Data = append([]byte("(globalThis as { AMBIENT?: string }).AMBIENT = \"\";\n"), src["Particlefile.ts"].Data...)
	res, err := build.Build(ctx, build.Options{CacheDir: testcache.Dir(t), Source: src})
	if err != nil {
		t.Fatal(err)
	}
	info, err := fs.ReadFile(res.Particle, "build-info.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(info), "chai") {
		t.Errorf("build-info.json has a package only the tests use: %s", info)
	}

	// The particle's own files are still checked, and so are a test's.
	src["lib/name.ts"] = &fstest.MapFile{Data: []byte(`export const name: string = 1;`)}
	if _, err := build.Build(ctx, build.Options{CacheDir: testcache.Dir(t), Source: src}); err == nil || !strings.Contains(err.Error(), "lib/name.ts:1:14") {
		t.Errorf("a type error in a file the particle imports: err = %v", err)
	}
	src["lib/name.ts"] = &fstest.MapFile{Data: []byte(`export const name = "x";`)}
	if _, err := build.Build(ctx, build.Options{CacheDir: testcache.Dir(t), Source: src, Tests: true}); err == nil || !strings.Contains(err.Error(), "helper.ts") || strings.Contains(err.Error(), "stray") {
		t.Errorf("errors in a test's helper: err = %v", err)
	}
}
