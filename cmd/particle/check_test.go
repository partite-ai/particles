package main_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This particle declares a host and a required credential, so
// `particle build` would ask for approval and then for the key.
const sourceNeedsApproval = `export default {
  name: "needs-approval",
  description: "Declares a host and a credential.",
  version: "0.1.0",
  capabilities: { http: { allowedHosts: ["example.com"] } },
  credentials: {
    api: {
      hosts: ["example.com"],
      required: true,
      methods: {
        key: { type: "apikey", description: "API key", location: { kind: "header", name: "X-API-Key" } },
      },
    },
  },
  tools: {
    noop: {
      description: "Do nothing",
      inputSchema: { type: "object", properties: {} },
      handler: async () => ({}),
    },
  },
};
`

// `particle check` passes without a terminal on a particle `build`
// would prompt for, and leaves neither an archive nor a state DB.
// HOME and XDG_CONFIG_HOME point at an empty directory so a state DB
// opened at its default path would show up there.
func TestParticleCheck_NeverPromptsOrWrites(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	writeSource(t, dir, sourceNeedsApproval)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AppData", filepath.Join(home, "AppData"))

	stdout, stderr, code := runIn(t, bin, dir, "check")
	if code != 0 {
		t.Fatalf("exit code = %d, stderr:\n%s", code, stderr)
	}
	if got, want := stdout, "ok needs-approval@0.1.0\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if strings.Contains(stderr, "Allow these permissions?") {
		t.Errorf("check should not ask for approval:\n%s", stderr)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "Particlefile.ts" {
		t.Errorf("check should leave the source directory alone, got %v", entries)
	}
	_ = filepath.WalkDir(home, func(path string, _ os.DirEntry, _ error) error {
		if strings.HasPrefix(filepath.Base(path), "state.db") {
			t.Errorf("check should not create a state DB: %s", path)
		}
		return nil
	})
}

func TestParticleCheck_FailsOnTypeError(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	writeSource(t, dir, strings.Replace(sourceNoCredentials, "input.toUpperCase()", "input.notAMethod()", 1))

	stdout, stderr, code := runIn(t, bin, dir, "check")
	if code == 0 {
		t.Fatal("expected non-zero exit on a type error")
	}
	if stdout != "" {
		t.Errorf("stdout should be empty on failure, got: %q", stdout)
	}
	if !strings.Contains(stderr, "typecheck") || !strings.Contains(stderr, "notAMethod") {
		t.Errorf("stderr should name the phase and the offending code: %s", stderr)
	}
}
