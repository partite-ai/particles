package components

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/partite-ai/particles/internal/embedzstd"
	"github.com/partite-ai/particles/internal/memfs"
	"github.com/partite-ai/particles/internal/wasip1"
)

// Severity of a type-check diagnostic.
type Severity int

const (
	SeverityError Severity = iota + 1
	SeverityWarning
	SeverityInfo
)

// Diagnostic is one TypeScript diagnostic. File is relative to the
// checked tree ("src/Particlefile.ts" for a particle's own file, "" for
// one about the program as a whole); Line and Column are 1-based.
type Diagnostic struct {
	File     string
	Line     int
	Column   int
	Severity Severity
	Code     uint32
	Message  string
}

// CheckResult is TypeCheck's: the diagnostics, and what tsc wrote that
// wasn't one (normally nothing).
type CheckResult struct {
	Diagnostics []Diagnostic
	Stderr      []byte
}

// particleDir is where the checked tree holds particle's own files:
// tsconfig.json and the declarations from typecheck-types.json.
const particleDir = "__particle__"

// TypeCheck type-checks the particle source in source, with its npm
// packages in nodeModules (nil for none), and returns TypeScript's
// diagnostics.
//
// The compiler is tsc.wasm, TypeScript 7's command-line compiler built
// for WASI preview 1 (the Makefile's typecheck target), run as a
// command (package wasip1) over a read-only tree:
//
//	/src/            the source, with npm: specifiers rewritten (below)
//	/node_modules/   nodeModules
//	/__particle__/   tsconfig.json, and the declarations for the
//	                 @partite-ai/particle* modules and the Node builtins
//	                 the runtime provides
//
// tsc resolves imports itself, so it never sees an `npm:` specifier:
// "npm:lodash@^4.17.0/get" in the source it reads is "lodash/get", as
// the bundle phase rewrites it. Diagnostics are mapped back: columns
// past a rewritten specifier move by the difference, and a message
// naming the rewritten module names the specifier as written. An npm
// package without types (TS7016 at an npm: import) isn't reported: its
// imports are `any`, as most npm packages ship no declarations.
func (c *Components) TypeCheck(ctx context.Context, source, nodeModules fs.FS) (*CheckResult, error) {
	if source == nil {
		return nil, fmt.Errorf("typecheck: source FS is required")
	}
	rootFiles, err := findTSRoots(source)
	if err != nil {
		return nil, fmt.Errorf("walk source for type-check roots: %w", err)
	}
	src, edits, err := rewriteNpmSpecifiers(source)
	if err != nil {
		return nil, fmt.Errorf("typecheck: read source: %w", err)
	}
	particle, err := c.typecheckTypes()
	if err != nil {
		return nil, err
	}
	tsconfig, err := typecheckConfig(rootFiles)
	if err != nil {
		return nil, err
	}
	particle["tsconfig.json"] = &memfs.File{Data: tsconfig}

	tsc, err := c.tsc.Get(embeddedWasm, c.engine, c.cacheDir)
	if err != nil {
		return nil, fmt.Errorf("components: embedded tsc.wasm missing — run `go generate ./internal/build/components/` (or `make embed`) to build it: %w", err)
	}
	var stdout, stderr bytes.Buffer
	code, err := wasip1.Run(ctx, c.engine, c.wasip1, tsc, wasip1.Config{
		Args:   []string{"tsc", "-p", "/" + particleDir + "/tsconfig.json", "--pretty", "false"},
		Env:    []string{"PWD=/"},
		FS:     mountFS{source: src, nodeModules: nodeModules, particle: particle},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return &CheckResult{Stderr: stderr.Bytes()}, withStderr(err, &stderr, "run tsc.wasm")
	}
	diags := parseTSCOutput(stdout.Bytes())
	if code != 0 && len(diags) == 0 {
		// tsc failed without saying why in a diagnostic.
		out := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		return &CheckResult{Stderr: stderr.Bytes()}, fmt.Errorf("typecheck: tsc exited %d: %s", code, out)
	}
	out := make([]Diagnostic, 0, len(diags))
	for _, d := range diags {
		if d, keep := edits.mapBack(d); keep {
			out = append(out, d)
		}
	}
	return &CheckResult{Diagnostics: out, Stderr: stderr.Bytes()}, nil
}

// typecheckTypes returns a fresh copy of the declarations from
// typecheck-types.json, decompressed once per Components.
func (c *Components) typecheckTypes() (memfs.FS, error) {
	c.typesOnce.Do(func() {
		b, err := embedzstd.Read(embeddedWasm, embeddedTypecheckTypes)
		if err != nil {
			c.typesErr = fmt.Errorf("components: embedded type declarations missing — run `make embed`: %w", err)
			return
		}
		if err := json.Unmarshal(b, &c.types); err != nil {
			c.typesErr = fmt.Errorf("components: %s: %w", embeddedTypecheckTypes, err)
		}
	})
	if c.typesErr != nil {
		return nil, c.typesErr
	}
	out := make(memfs.FS, len(c.types)+1)
	for name, data := range c.types {
		out[name] = &memfs.File{Data: []byte(data)}
	}
	return out, nil
}

// typecheckConfig is the tsconfig.json for checking rootFiles (paths
// under src/). The options are the ones particles are built for:
//
//   - lib: ES2022 plus lib.webworker. The JS runtime provides the web
//     platform a worker has (fetch, Request/Response, URL, Blob,
//     TextEncoder, AbortController, ReadableStream, crypto.subtle), and
//     no DOM. Node's modules come from the filtered @types/node in
//     types-node/, which is a root file; `types: []` keeps tsc from
//     adding any @types package an npm dependency brought along.
//   - moduleResolution bundler, as esbuild bundles the particle.
//   - skipLibCheck: an npm package's own declarations aren't the
//     particle author's to fix.
func typecheckConfig(rootFiles []string) ([]byte, error) {
	files := make([]string, 0, len(rootFiles)+2)
	for _, f := range rootFiles {
		files = append(files, "../"+f)
	}
	files = append(files, "globals.d.ts", "types-node/index.d.ts")
	cfg := map[string]any{
		"compilerOptions": map[string]any{
			"strict":           true,
			"target":           "es2022",
			"lib":              []string{"es2022", "webworker", "webworker.iterable", "webworker.asynciterable"},
			"module":           "esnext",
			"moduleResolution": "bundler",
			"noEmit":           true,
			"skipLibCheck":     true,
			"allowJs":          true,
			"esModuleInterop":  true,
			"isolatedModules":  true,
			"types":            []string{},
		},
		"files": files,
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("typecheck: tsconfig: %w", err)
	}
	return b, nil
}

// ---- tsc's output --------------------------------------------------------

// tsc --pretty false writes a diagnostic as
//
//	src/a.ts(1,7): error TS2322: Type 'string' is not assignable to type 'number'.
//
// or, for one about the program as a whole, "error TS5023: ...". Lines
// indented under it continue its message (the elaboration chain).
var (
	tscFileDiag   = regexp.MustCompile(`^(.+)\((\d+),(\d+)\): (error|warning|message|suggestion) TS(\d+): (.*)$`)
	tscGlobalDiag = regexp.MustCompile(`^(error|warning|message|suggestion) TS(\d+): (.*)$`)
)

func parseTSCOutput(out []byte) []Diagnostic {
	var diags []Diagnostic
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if m := tscFileDiag.FindStringSubmatch(line); m != nil {
			ln, _ := strconv.Atoi(m[2])
			col, _ := strconv.Atoi(m[3])
			code, _ := strconv.ParseUint(m[5], 10, 32)
			diags = append(diags, Diagnostic{
				File: m[1], Line: ln, Column: col,
				Severity: severityOf(m[4]), Code: uint32(code), Message: m[6],
			})
			continue
		}
		if m := tscGlobalDiag.FindStringSubmatch(line); m != nil {
			code, _ := strconv.ParseUint(m[2], 10, 32)
			diags = append(diags, Diagnostic{Severity: severityOf(m[1]), Code: uint32(code), Message: m[3]})
			continue
		}
		if len(diags) > 0 && line != "" && (line[0] == ' ' || line[0] == '\t') {
			diags[len(diags)-1].Message += "\n" + line
		}
	}
	return diags
}

func severityOf(category string) Severity {
	switch category {
	case "error":
		return SeverityError
	case "warning":
		return SeverityWarning
	}
	return SeverityInfo
}

// ---- npm: specifiers -----------------------------------------------------

// npmSpecifier matches a string literal holding an npm: specifier.
// Particle only allows those in imports (importscan rejects any other
// use of the scheme), so every match is one.
var npmSpecifier = regexp.MustCompile(`(["'])npm:([^"'\r\n]+)(["'])`)

// npmEdit is one specifier rewritten in a source file: on line Line,
// the literal's contents started at column Col (1-based, in UTF-16
// units, as tsc counts) and Old characters became New.
type npmEdit struct {
	Line, Col int
	Old, New  string
}

// npmEdits holds each rewritten file's edits, by tsc's name for the
// file ("src/<path>"), in order.
type npmEdits map[string][]npmEdit

// rewriteNpmSpecifiers copies source's files, minus node_modules and
// dot-directories, rewriting npm: specifiers in JS and TS files.
func rewriteNpmSpecifiers(source fs.FS) (memfs.FS, npmEdits, error) {
	out := memfs.FS{}
	edits := npmEdits{}
	err := fs.WalkDir(source, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "node_modules" || (strings.HasPrefix(name, ".") && p != ".") {
				return fs.SkipDir
			}
			return nil
		}
		data, err := fs.ReadFile(source, p)
		if err != nil {
			return err
		}
		switch strings.ToLower(extOf(p)) {
		case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
			var fileEdits []npmEdit
			data, fileEdits = rewriteFile(data)
			if len(fileEdits) > 0 {
				edits["src/"+p] = fileEdits
			}
		}
		out[p] = &memfs.File{Data: data, Mode: 0o444}
		return nil
	})
	return out, edits, err
}

func rewriteFile(data []byte) ([]byte, []npmEdit) {
	var out bytes.Buffer
	var edits []npmEdit
	for i, line := range bytes.SplitAfter(data, []byte("\n")) {
		matches := npmSpecifier.FindAllSubmatchIndex(line, -1)
		last := 0
		shift := 0 // how far this line's earlier edits moved later text
		for _, m := range matches {
			if line[m[2]] != line[m[6]] { // mismatched quotes: not one literal
				continue
			}
			old := string(line[m[2]+1 : m[6]])
			bare := stripNpmPrefix(old)
			col := utf16Len(line[:m[2]+1]) + 1
			out.Write(line[last : m[2]+1])
			out.WriteString(bare)
			last = m[6]
			edits = append(edits, npmEdit{Line: i + 1, Col: col + shift, Old: old, New: bare})
			shift += utf16Len([]byte(bare)) - utf16Len([]byte(old))
		}
		out.Write(line[last:])
	}
	return out.Bytes(), edits
}

func utf16Len(b []byte) int {
	return len(utf16.Encode([]rune(string(b))))
}

// stripNpmPrefix maps "npm:foo@range[/sub]" to "foo[/sub]", as the
// bundle phase does:
//
//	"npm:lodash@^4.17.0"      → "lodash"
//	"npm:lodash@^4.17.0/get"  → "lodash/get"
//	"npm:@scope/pkg@1"        → "@scope/pkg"
//	"npm:@scope/pkg@1/sub"    → "@scope/pkg/sub"
func stripNpmPrefix(spec string) string {
	s := strings.TrimPrefix(spec, "npm:")
	nameStart := 0
	if strings.HasPrefix(s, "@") {
		slash := strings.IndexByte(s, '/')
		if slash < 0 {
			return s
		}
		nameStart = slash + 1
	}
	end := strings.IndexAny(s[nameStart:], "@/")
	if end < 0 {
		return s
	}
	end += nameStart
	name, rest := s[:end], s[end:]
	if strings.HasPrefix(rest, "@") {
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return name + rest[slash:]
		}
		return name
	}
	return name + rest
}

// mapBack moves d's column back to the source as written, and reports
// whether to keep d (false for TS7016 at an npm: import).
func (e npmEdits) mapBack(d Diagnostic) (Diagnostic, bool) {
	col := d.Column // in the rewritten line, which every edit's Col is
	for _, ed := range e[d.File] {
		if ed.Line != d.Line {
			continue
		}
		newEnd := ed.Col + utf16Len([]byte(ed.New))
		switch {
		case col >= ed.Col-1 && col <= newEnd: // at the literal, quotes included
			if d.Code == 7016 {
				return d, false
			}
			d.Message = strings.ReplaceAll(d.Message, "'"+ed.New+"'", "'"+ed.Old+"'")
		case col > newEnd:
			d.Column += utf16Len([]byte(ed.Old)) - utf16Len([]byte(ed.New))
		}
	}
	return d, true
}

// findTSRoots returns the .ts/.tsx files at the source FS root suitable
// as TypeScript program rootNames. They appear under "src/" because we
// mount the source FS at that prefix.
func findTSRoots(fsys fs.FS) ([]string, error) {
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == "node_modules" || (strings.HasPrefix(name, ".") && p != ".") {
				return fs.SkipDir
			}
			return nil
		}
		switch ext := strings.ToLower(extOf(p)); ext {
		case ".ts", ".tsx", ".mts", ".cts":
			out = append(out, "src/"+p)
		}
		return nil
	})
	return out, err
}

func extOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '.' {
			return p[i:]
		}
		if p[i] == '/' {
			return ""
		}
	}
	return ""
}

// mountFS exposes the source tree at "src/", the resolved
// node_modules at "node_modules/" and particle's own files at
// "__particle__/".
type mountFS struct {
	source      fs.FS
	nodeModules fs.FS
	particle    fs.FS
}

var (
	_ fs.FS         = mountFS{}
	_ fs.StatFS     = mountFS{}
	_ fs.ReadDirFS  = mountFS{}
	_ fs.ReadFileFS = mountFS{}
)

func (m mountFS) split(name string) (fs.FS, string, bool) {
	switch {
	case name == "src":
		return m.source, ".", true
	case strings.HasPrefix(name, "src/"):
		return m.source, strings.TrimPrefix(name, "src/"), true
	case name == "node_modules":
		if m.nodeModules == nil {
			return emptyFS{}, ".", true
		}
		return m.nodeModules, ".", true
	case strings.HasPrefix(name, "node_modules/"):
		if m.nodeModules == nil {
			return emptyFS{}, ".", true
		}
		return m.nodeModules, strings.TrimPrefix(name, "node_modules/"), true
	case name == particleDir && m.particle != nil:
		return m.particle, ".", true
	case strings.HasPrefix(name, particleDir+"/") && m.particle != nil:
		return m.particle, strings.TrimPrefix(name, particleDir+"/"), true
	}
	return nil, "", false
}

func (m mountFS) Open(name string) (fs.File, error) {
	if name == "." {
		return openRoot(m), nil
	}
	if sub, p, ok := m.split(name); ok {
		return sub.Open(p)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (m mountFS) Stat(name string) (fs.FileInfo, error) {
	if name == "." {
		return rootDirInfo{}, nil
	}
	if sub, p, ok := m.split(name); ok {
		return fs.Stat(sub, p)
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

func (m mountFS) ReadFile(name string) ([]byte, error) {
	if sub, p, ok := m.split(name); ok {
		return fs.ReadFile(sub, p)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (m mountFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "." {
		entries := []fs.DirEntry{dirEntry("src")}
		if m.nodeModules != nil {
			entries = append(entries, dirEntry("node_modules"))
		}
		if m.particle != nil {
			entries = append(entries, dirEntry(particleDir))
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		return entries, nil
	}
	if sub, p, ok := m.split(name); ok {
		return fs.ReadDir(sub, p)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

type emptyFS struct{}

func (emptyFS) Open(name string) (fs.File, error) {
	if name == "." {
		return openRoot(memfs.FS{}), nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func openRoot(fsys fs.FS) fs.File {
	if rd, ok := fsys.(fs.ReadDirFS); ok {
		entries, _ := rd.ReadDir(".")
		return &rootFile{entries: entries}
	}
	return &rootFile{}
}

type rootFile struct {
	entries []fs.DirEntry
	pos     int
	mu      sync.Mutex
}

func (r *rootFile) Stat() (fs.FileInfo, error) { return rootDirInfo{}, nil }
func (r *rootFile) Read([]byte) (int, error)   { return 0, io.EOF }
func (r *rootFile) Close() error               { return nil }

func (r *rootFile) ReadDir(n int) ([]fs.DirEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 {
		out := r.entries[r.pos:]
		r.pos = len(r.entries)
		return out, nil
	}
	end := r.pos + n
	if end > len(r.entries) {
		end = len(r.entries)
	}
	out := r.entries[r.pos:end]
	r.pos = end
	if len(out) == 0 {
		return nil, io.EOF
	}
	return out, nil
}

type rootDirInfo struct{}

func (rootDirInfo) Name() string       { return "." }
func (rootDirInfo) Size() int64        { return 0 }
func (rootDirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o555 }
func (rootDirInfo) ModTime() time.Time { return time.Time{} }
func (rootDirInfo) IsDir() bool        { return true }
func (rootDirInfo) Sys() any           { return nil }

func dirEntry(name string) fs.DirEntry {
	return staticDirEntry{name: name}
}

type staticDirEntry struct{ name string }

func (e staticDirEntry) Name() string               { return e.name }
func (e staticDirEntry) IsDir() bool                { return true }
func (e staticDirEntry) Type() fs.FileMode          { return fs.ModeDir | 0o555 }
func (e staticDirEntry) Info() (fs.FileInfo, error) { return rootDirInfo{}, nil }
