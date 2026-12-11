package runtime

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
)

// A Python runtime build carries two zips besides its engine:
const (
	// pythonStdlibFile is CPython's `install/lib/python<version>/`
	// directory, built by the `python-stdlib-zip` Makefile target. The
	// host mounts its contents at /usr/local/lib/python<version> (see
	// [pythonStdlibMountPath]).
	pythonStdlibFile = "stdlib.zip"

	// pythonBootstrapFile is the runtime-side Python sources
	// (bootstrap.py + the particle/ helper package). The host mounts it
	// at /runtime; the runtime's ensure_python_initialized inserts
	// /runtime on sys.path before `import bootstrap`.
	pythonBootstrapFile = "bootstrap.zip"
)

// pythonStdlibMountPath is the wasi-side directory the host mounts a
// Python build's stdlib at, for PYTHONHOME=/usr/local.
func pythonStdlibMountPath(version string) string {
	return "usr/local/lib/python" + version
}

// openZip opens the zip name in fsys as an fs.FS, read into memory.
func openZip(fsys fs.FS, name string) (fs.FS, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	return zr, nil
}
