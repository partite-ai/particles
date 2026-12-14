package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/partite-ai/particles/credentials"
	credsqlite "github.com/partite-ai/particles/credentials/sqlite"
	"github.com/partite-ai/particles/importer"
	"github.com/partite-ai/particles/internal/build"
	mountsqlite "github.com/partite-ai/particles/mounts/sqlite"
	regsqlite "github.com/partite-ai/particles/registry/sqlite"
)

func newBuildCmd() *cobra.Command {
	var (
		pack         bool
		dbPath       string
		acceptPerms  bool
		confirmPerms bool
		component    string
		runtimeSpec  string
		verbose      bool
	)
	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build a particle and register it in the local state DB",
		Long: `Build the particle in the current directory.

By default the source is JS/TS (Particlefile.ts/.js) or Python
(Particlefile.py). Pass --component <path> to package a prebuilt
wasi:p2 component instead — the file is read as-is, instantiated to
extract its manifest, and bundled into the particle artifact. Native
build toolchains pick how they name their output; particle build
doesn't enforce a convention.

By default the result is registered in the local state DB. Pass
--pack to write a <name>-<version>.particle archive to CWD instead.

The particle is built with the newest runtime of its language
available locally: the one built into particle, or a newer one
installed with ` + "`particle runtime install`" + `. Pass --runtime to pick
one, as python/3.14. A Python particle with native extensions (built
for one CPython version) keeps running on the version it was built
with; any other particle runs on the newest runtime of its language
the host has.

Pass -v / --verbose to swap the spinner UI for a timestamped log
line per phase event — useful in CI or when piping output.

Registration prompts to confirm the particle's declared capabilities
when they differ from the previously-registered version (or on a
fresh install) and walks credential setup for any unconfigured
authentication method.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runBuild(cmd, pack, dbPath, component, runtimeSpec, verbose, permissionModeFromFlags(acceptPerms, confirmPerms))
		},
	}
	cmd.Flags().BoolVar(&pack, "pack", false, "Write <name>-<version>.particle to CWD instead of registering")
	cmd.Flags().StringVar(&dbPath, "db", "", dbFlagUsage())
	cmd.Flags().StringVar(&component, "component", "", "Package an already-built wasi:p2 component (.wasm) as a particle")
	cmd.Flags().StringVar(&runtimeSpec, "runtime", "", "Build with this language runtime, as python/3.14 (default: the newest available)")
	cmd.Flags().BoolVarP(&acceptPerms, "yes", "y", false, "Auto-accept the permission summary (does not skip credential prompts)")
	cmd.Flags().BoolVar(&confirmPerms, "confirm-permissions", false, "Force the permission prompt even when capabilities match the prior version")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Emit a timestamped log line per phase event instead of the spinner UI")
	cmd.MarkFlagsMutuallyExclusive("yes", "confirm-permissions")
	return cmd
}

func runBuild(cmd *cobra.Command, pack bool, dbPath, component, runtimeSpec string, verbose bool, permMode importer.PermissionMode) error {
	res, err := buildCWD(cmd, build.Options{Component: component, Runtime: runtimeSpec}, verbose)
	if err != nil {
		return err
	}
	if pack {
		return runPack(cmd, res)
	}
	return runRegister(cmd, res, dbPath, permMode)
}

// buildCWD runs the build pipeline on the particle in the current
// directory, reporting progress, warnings, and failure logs to
// stderr. opts says what to build; buildCWD fills in where from and
// how. It only produces the in-memory result: nothing is registered or
// written next to the source, so `build`, `check` and `test` share it
// and can't disagree about what builds.
func buildCWD(cmd *cobra.Command, opts build.Options, verbose bool) (*build.Result, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("getwd: %w", err)
	}

	cacheDir, cacheErr := wasmCacheDir()
	if cacheErr != nil {
		// Non-fatal: builds still work without a cache.
		fmt.Fprintln(cmd.ErrOrStderr(), "warning:", cacheErr)
	}

	opts.Source = os.DirFS(cwd)
	opts.Reporter = newBuildReporter(cmd.ErrOrStderr(), verbose)
	opts.CacheDir = cacheDir
	opts.RuntimesDir = runtimesDir()
	res, err := build.Build(cmd.Context(), opts)
	if err != nil {
		printLogs(cmd.ErrOrStderr(), errLogs(err))
		return nil, err
	}

	for _, w := range res.Warnings {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning:", w.Error())
	}
	return res, nil
}

// runPack writes the particle FS as <name>-<version>.particle to CWD.
func runPack(cmd *cobra.Command, res *build.Result) error {
	name, version, err := manifestNameVersion(res.Particle)
	if err != nil {
		return err
	}
	outPath := fmt.Sprintf("%s-%s.particle", name, version)
	if err := writeParticleZip(res.Particle, outPath); err != nil {
		return fmt.Errorf("write %s: %w", outPath, err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), outPath)
	return nil
}

// runRegister opens the state DB, walks the importer to set up
// any unconfigured credentials, then stores the particle in the
// registry.
func runRegister(cmd *cobra.Command, res *build.Result, dbPath string, permMode importer.PermissionMode) error {
	dbPath, err := resolveDBPath(dbPath)
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	declared, err := declaredCredentialNames(res.Particle)
	if err != nil {
		return err
	}

	db, err := openStateDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	// The prompter is built unconditionally: permission
	// confirmation needs it even for particles without
	// credentials. We don't gate on IsTerminal up front — a
	// no-caps particle never prompts, so requiring a TTY would
	// pessimistically reject valid pipelines. If we DO end up
	// needing to prompt on a non-TTY, the StdioPrompter's
	// Read surfaces a clear EOF error.
	var prompter importer.Prompter = importer.NewStdioPrompter()

	// Scope the credential backend to this particle's name so
	// the importer sees a particle-bound Store. The build path
	// pulls the name straight off the manifest the bundler just
	// produced.
	name, _, err := manifestNameVersion(res.Particle)
	if err != nil {
		return err
	}
	var credStore credentials.Store
	if len(declared) > 0 {
		backend, bErr := credsqlite.New(ctx, db, openCredentialSealer(cmd.ErrOrStderr()))
		if bErr != nil {
			return fmt.Errorf("credentials store: %w", bErr)
		}
		credStore = backend.Scoped(name)
	}

	reg, err := regsqlite.New(ctx, db)
	if err != nil {
		return fmt.Errorf("registry: %w", err)
	}

	mountBackend, err := mountsqlite.New(ctx, db)
	if err != nil {
		return fmt.Errorf("mounts store: %w", err)
	}

	entry, err := importer.Import(ctx, res.Particle, importer.Options{
		Registry:       reg,
		Credentials:    credStore,
		Mounts:         mountBackend.Scoped(name),
		Prompter:       prompter,
		PermissionMode: permMode,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "registered %s@%s\n", entry.Name, entry.Version)
	return nil
}

// declaredCredentialNames parses manifest.json and returns the
// names of every credential declared at the top-level
// `credentials` map, sorted. Empty slice when none are declared.
//
// The CLI uses this only as a "do we need to build the
// credentials store at all" gate; the per-credential / per-method
// semantics live in the importer.
func declaredCredentialNames(fsys fs.FS) ([]string, error) {
	data, err := fs.ReadFile(fsys, "manifest.json")
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var m struct {
		Credentials map[string]json.RawMessage `json:"credentials"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	out := make([]string, 0, len(m.Credentials))
	for n := range m.Credentials {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// manifestNameVersion reads the manifest.json from the result FS and
// extracts the kebab-case name + semver version that determine the
// output filename.
func manifestNameVersion(fsys fs.FS) (string, string, error) {
	data, err := fs.ReadFile(fsys, "manifest.json")
	if err != nil {
		return "", "", fmt.Errorf("read manifest.json: %w", err)
	}
	var m struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return "", "", fmt.Errorf("parse manifest.json: %w", err)
	}
	if m.Name == "" || m.Version == "" {
		return "", "", fmt.Errorf("manifest.json missing name or version")
	}
	return m.Name, m.Version, nil
}

// writeParticleZip packs every file in fsys into a deterministic
// zip archive at outPath. "Deterministic" matters for content-
// addressing: two builds of the same source should produce
// byte-identical output. We rely on fs.WalkDir's lexical traversal
// order, a fixed ModTime (the Unix epoch — the zip format can't
// represent a zero time), the default Deflate compression method
// (Go's archive/zip uses compress/flate at a fixed level), and
// store-only Method=Store for tiny entries where compression would
// inflate them.
func writeParticleZip(fsys fs.FS, outPath string) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()

	zw := zip.NewWriter(f)

	// zip's local-file-header time field is a DOS timestamp,
	// which only resolves to 1980-01-01 and later. Using the
	// earliest representable time keeps output bit-for-bit stable
	// across runs without leaking real wall-clock data.
	epoch := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

	walkErr := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		hdr := &zip.FileHeader{
			Name:     path,
			Method:   zip.Deflate,
			Modified: epoch,
		}
		hdr.SetMode(0o644)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return fmt.Errorf("write header for %s: %w", path, err)
		}
		if _, err := w.Write(data); err != nil {
			return fmt.Errorf("write body for %s: %w", path, err)
		}
		return nil
	})
	if walkErr != nil {
		_ = zw.Close()
		return walkErr
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("close zip: %w", err)
	}
	return nil
}

// errLogs extracts captured wasm logs from a *build.Error, if the
// error is one. Returns nil for any other error type.
func errLogs(err error) []build.Log {
	type unwrappable interface {
		Unwrap() error
	}
	for cur := err; cur != nil; {
		if be, ok := cur.(*build.Error); ok {
			return be.Logs
		}
		if u, ok := cur.(unwrappable); ok {
			cur = u.Unwrap()
		} else {
			break
		}
	}
	return nil
}

// printLogs writes captured per-phase wasm output to w, separated by a
// header so a reader can tell which phase produced which bytes. Empty
// logs are suppressed (no header printed) to keep clean failures
// terse.
func printLogs(w interface{ Write(p []byte) (int, error) }, logs []build.Log) {
	for _, l := range logs {
		if len(l.Bytes) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n--- %s ---\n", l.Phase)
		_, _ = w.Write(l.Bytes)
		if len(l.Bytes) > 0 && l.Bytes[len(l.Bytes)-1] != '\n' {
			fmt.Fprintln(w)
		}
	}
}
