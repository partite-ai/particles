package components_test

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/partite-ai/particles/internal/build/components"
	"github.com/partite-ai/particles/internal/testcache"
)

// TestTypeCheck runs tsc.wasm over a particle that uses everything the
// checked tree provides: an npm: import of a typed package (in
// node_modules), an untyped one, a Node builtin, a particle module and
// a web API. It has two errors: one past a rewritten specifier, whose
// column must be the one as written, and a Node module the runtime
// doesn't provide.
func TestTypeCheck(t *testing.T) {
	ctx := context.Background()
	c, err := components.NewWithOptions(ctx, components.Options{CacheDir: testcache.Dir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	source := fstest.MapFS{
		"Particlefile.ts": {Data: []byte(`import { double } from "npm:typed-pkg@^1.0.0/math"; const bad: string = double(2);
import untyped from "npm:untyped-pkg@2";
import { createHash } from "node:crypto";
import { EventEmitter } from "events";
import type { Particle } from "@partite-ai/particle";
import { DatabaseSync } from "node:sqlite";

const h: string = createHash("sha256").update("x").digest("hex");
const e = new EventEmitter();
const u: unknown = untyped;
const r: Promise<Response> = fetch(new URL("https://example.com"));
const p: Particle | undefined = undefined;
export { h, e, u, r, p, DatabaseSync };
`)},
	}
	nodeModules := fstest.MapFS{
		"typed-pkg/package.json":   {Data: []byte(`{"name":"typed-pkg","version":"1.0.0","exports":{"./math":{"types":"./math.d.ts","default":"./math.js"}}}`)},
		"typed-pkg/math.d.ts":      {Data: []byte("export declare function double(n: number): number;\n")},
		"typed-pkg/math.js":        {Data: []byte("export const double = (n) => n * 2;\n")},
		"untyped-pkg/package.json": {Data: []byte(`{"name":"untyped-pkg","version":"2.0.0","main":"index.js"}`)},
		"untyped-pkg/index.js":     {Data: []byte("module.exports = 1;\n")},
	}

	res, err := c.TypeCheck(ctx, source, nodeModules)
	if err != nil {
		t.Fatalf("TypeCheck: %v", err)
	}
	var lines []string
	for _, d := range res.Diagnostics {
		lines = append(lines, d.File+": "+strings.SplitN(d.Message, "\n", 2)[0])
	}
	t.Logf("diagnostics:\n%s", strings.Join(lines, "\n"))

	if len(res.Diagnostics) != 2 {
		t.Fatalf("got %d diagnostics, want 2", len(res.Diagnostics))
	}
	d := res.Diagnostics[0]
	if d.File != "src/Particlefile.ts" || d.Line != 1 || d.Column != 59 || d.Code != 2322 || d.Severity != components.SeverityError {
		t.Errorf("first diagnostic = %+v, want src/Particlefile.ts:1:59 TS2322", d)
	}
	d = res.Diagnostics[1]
	// TS2591 ("Cannot find name 'node:sqlite'"): node: modules come only
	// from the filtered @types/node.
	if d.Line != 6 || d.Severity != components.SeverityError || !strings.Contains(d.Message, "'node:sqlite'") {
		t.Errorf("second diagnostic = %+v, want an error at line 6 for node:sqlite", d)
	}
}
