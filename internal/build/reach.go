package build

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// reachable returns the files in fsys that the JS or TS files roots use:
// themselves, and those they import, directly or not.
//
// It looks for strings that are paths of files, rather than for imports.
// That finds what importscan doesn't, as esbuild drops them: `import
// type`, import("./types").T, an import only used as a type. A string
// that's no import, or is in a comment, at worst counts a file that
// isn't used.
func reachable(fsys fs.FS, roots []string) (map[string]bool, error) {
	seen := map[string]bool{}
	todo := append([]string(nil), roots...)
	for len(todo) > 0 {
		file := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[file] {
			continue
		}
		seen[file] = true
		if !isJSFile(file) {
			continue // JSON, say
		}
		data, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, err
		}
		for _, m := range localPath.FindAllSubmatch(data, -1) {
			p := string(m[1])
			if rooted, ok := strings.CutPrefix(p, "/"); ok {
				p = path.Clean(rooted)
			} else {
				p = path.Join(path.Dir(file), p)
			}
			files, err := importable(fsys, p)
			if err != nil {
				return nil, err
			}
			todo = append(todo, files...)
		}
	}
	return seen, nil
}

// localPath matches a string that could be the path of a file in the
// source, relative to the one it's in ("./x", "..") or to the root ("/x").
var localPath = regexp.MustCompile("[\"'`]((?:\\.{1,2}/|/)[^\"'`\\r\\n]*|\\.{1,2})[\"'`]")

// jsExtensions are those of the files the JS phases read.
var jsExtensions = []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"}

func isJSFile(name string) bool {
	for _, ext := range jsExtensions {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			return true
		}
	}
	return false
}

// importable returns the files an import of the path p may mean to the
// bundler or the type checker, which don't always choose the same one:
// for "./x.js", TypeScript reads x.ts.
func importable(fsys fs.FS, p string) ([]string, error) {
	if !fs.ValidPath(p) {
		return nil, nil // outside the source: importscan reports it
	}
	isFile := func(name string) bool {
		info, err := fs.Stat(fsys, name)
		return err == nil && !info.IsDir()
	}
	bases := []string{p, path.Join(p, "index")}
	if ext := path.Ext(p); ext == ".js" || ext == ".jsx" || ext == ".mjs" || ext == ".cjs" {
		bases = append(bases, strings.TrimSuffix(p, ext))
	}
	var out []string
	for _, base := range bases {
		for _, ext := range append([]string{"", ".d.ts", ".d.mts", ".d.cts", ".json"}, jsExtensions...) {
			if isFile(base + ext) {
				out = append(out, base+ext)
			}
		}
	}
	if isFile(path.Join(p, "package.json")) {
		// A package in a directory, which says itself what importing it
		// means: count all of it.
		err := walkSource(fsys, p, func(file string) { out = append(out, file) })
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// walkSource calls f with each file under dir, in order, but for those in
// node_modules and dot-directories, which aren't the author's source.
func walkSource(fsys fs.FS, dir string, f func(file string)) error {
	return fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != dir && (name == "node_modules" || name == "__pycache__" || strings.HasPrefix(name, ".")) {
				return fs.SkipDir
			}
			return nil
		}
		f(p)
		return nil
	})
}

// onlyReachable is source without the JS and TS files that roots don't
// use. Declaration files (.d.ts) stay: one can declare globals without
// being imported.
func onlyReachable(source fs.FS, roots []string) (fs.FS, error) {
	used, err := reachable(source, roots)
	if err != nil {
		return nil, err
	}
	return filteredFS{FS: source, hidden: func(name string) bool {
		return isJSFile(name) && !isDeclaration(name) && !used[path.Clean(name)]
	}}, nil
}

func isDeclaration(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, ".d.ts") || strings.HasSuffix(name, ".d.mts") || strings.HasSuffix(name, ".d.cts")
}

// filteredFS is an fs.FS with some of its files hidden.
type filteredFS struct {
	fs.FS
	hidden func(name string) bool
}

var (
	_ fs.StatFS     = filteredFS{}
	_ fs.ReadFileFS = filteredFS{}
	_ fs.ReadDirFS  = filteredFS{}
)

// errHidden is why a hidden file can't be opened. It is fs.ErrNotExist,
// so a resolver moves on to the next candidate.
var errHidden = fmt.Errorf("%w (not part of the particle)", fs.ErrNotExist)

func (f filteredFS) check(op, name string) error {
	if !f.hidden(name) {
		return nil
	}
	// A directory may have a file's name ("chart.js").
	if info, err := fs.Stat(f.FS, name); err == nil && info.IsDir() {
		return nil
	}
	return &fs.PathError{Op: op, Path: name, Err: errHidden}
}

func (f filteredFS) Open(name string) (fs.File, error) {
	if err := f.check("open", name); err != nil {
		return nil, err
	}
	return f.FS.Open(name)
}

func (f filteredFS) Stat(name string) (fs.FileInfo, error) {
	if err := f.check("stat", name); err != nil {
		return nil, err
	}
	return fs.Stat(f.FS, name)
}

func (f filteredFS) ReadFile(name string) ([]byte, error) {
	if err := f.check("open", name); err != nil {
		return nil, err
	}
	return fs.ReadFile(f.FS, name)
}

func (f filteredFS) ReadDir(name string) ([]fs.DirEntry, error) {
	all, err := fs.ReadDir(f.FS, name)
	var out []fs.DirEntry
	for _, d := range all {
		if d.IsDir() || !f.hidden(path.Join(name, d.Name())) {
			out = append(out, d)
		}
	}
	return out, err
}
