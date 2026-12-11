package components

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/partite-ai/particles/runtime"
)

// sitePackages is where a Python particle's packages are in its artifact.
const sitePackages = "_deps/site-packages/"

// PrepareNativeLibraries readies the native libraries (.so files) in a
// Python particle's site-packages for linking with the Python engine
// (see [runtime.Runtime.PrepareNativeLibraries]). files is the
// particle's artifact, by path; the libraries in it are replaced by
// their fixed-up versions and _deps/libraries.json is added. Returns
// how many libraries there are: with none, files is left alone.
func (c *Components) PrepareNativeLibraries(ctx context.Context, b runtime.RuntimeBuild, files map[string][]byte) (int, error) {
	var libraries []string
	for p := range files {
		if strings.HasPrefix(p, sitePackages) && strings.HasSuffix(p, ".so") {
			libraries = append(libraries, p)
		}
	}
	if len(libraries) == 0 {
		return 0, nil
	}

	dir, err := os.MkdirTemp("", "particle-libraries-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	for _, p := range libraries {
		if err := root.MkdirAll(path.Dir(p), 0o755); err != nil {
			return 0, err
		}
		if err := root.WriteFile(p, files[p], 0o644); err != nil {
			return 0, err
		}
	}

	if err := c.runtime.PrepareNativeLibraries(ctx, b, dir); err != nil {
		return 0, err
	}

	for _, p := range append(libraries, "_deps/libraries.json") {
		b, err := root.ReadFile(p)
		if err != nil {
			return 0, fmt.Errorf("components: PrepareNativeLibraries: %w", err)
		}
		files[p] = b
	}
	return len(libraries), nil
}
