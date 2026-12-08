package runtime

import (
	"testing"

	"github.com/mpoindexter/gotime"
	"github.com/mpoindexter/gotime/component"

	"github.com/partite-ai/particles/internal/testcache"
)

// OwnComponentOf is the component p loaded for itself, for tests.
func OwnComponentOf(p *Particle) *component.Component { return p.ownComp }

// testEngine returns a new engine for a test.
func testEngine(t *testing.T) *gotime.Engine {
	t.Helper()
	e, err := gotime.NewEngine()
	if err != nil {
		t.Fatalf("gotime.NewEngine: %v", err)
	}
	return e
}

// testCacheDir is the tests' compiled-wasm cache (see testcache).
func testCacheDir(t *testing.T) string { return testcache.Dir(t) }
