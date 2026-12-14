package main_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParticleTest(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	writeSource(t, dir, sourceNoCredentials)

	if _, stderr, code := runIn(t, bin, dir, "test"); code == 0 || !strings.Contains(stderr, "no test files") {
		t.Errorf("without test files: exit %d, stderr:\n%s", code, stderr)
	}

	source := `import { test, expect } from "@partite-ai/particle-test";
test("good", async (t) => {
  expect(await t.call("echo", { input: "a" })).toEqual({ result: "A" });
});
test("bad", async (t) => {
  expect(await t.call("echo", { input: "a" })).toEqual({ result: "B" });
});
`
	if err := os.WriteFile(filepath.Join(dir, "Particlefile.test.ts"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runIn(t, bin, dir, "test")
	if code != 1 {
		t.Errorf("exit = %d, want 1; stderr:\n%s", code, stderr)
	}
	for _, want := range []string{"✓ good", "✗ bad", `received: {"result":"A"}`, "at Particlefile.test.ts:6:", "1 passed, 1 failed"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout doesn't contain %q:\n%s", want, stdout)
		}
	}

	if stdout, stderr, code := runIn(t, bin, dir, "test", "good"); code != 0 || !strings.Contains(stdout, "\n1 passed\n") {
		t.Errorf("filtered: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if _, stderr, code := runIn(t, bin, dir, "test", "nothing"); code == 0 || !strings.Contains(stderr, "no tests match") {
		t.Errorf("filter that matches nothing: exit %d\n%s", code, stderr)
	}
}
