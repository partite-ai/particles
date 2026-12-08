package runtime

import (
	"errors"

	"github.com/mpoindexter/gotime"
	"github.com/mpoindexter/gotime/component"
	"github.com/mpoindexter/gotime/wasi"

	"github.com/partite-ai/particles/credentials"
	gen_logging "github.com/partite-ai/particles/internal/bindings/wasi/logging/logging"
	"github.com/partite-ai/particles/kv"
)

// particleHost is a particle's store data: what its imports reach.
// The runtime's linker defines every import once, for every particle,
// and each definition finds the calling particle's state here.
type particleHost struct {
	wasi        *wasi.WASI
	logging     *loggingImpl
	credentials *credentials.Host
	kv          *kv.Host
}

func hostOf(s *gotime.Store) *particleHost { return s.Data().(*particleHost) }

// newLinker defines everything a particle may import: WASI, the
// particle:host capabilities, and wasi:logging (which the JS runtime's
// console.* uses). The Python runtime's modules are defined on it too,
// as they're linked (see pythonEngine).
func newLinker(e *gotime.Engine) (*component.Linker, error) {
	l := component.NewLinker(e)
	err := errors.Join(
		wasi.Define(l, func(s *gotime.Store) *wasi.WASI { return hostOf(s).wasi }),
		gen_logging.Define(l, func(s *gotime.Store) gen_logging.Impl { return hostOf(s).logging }),
		credentials.Define(l, func(s *gotime.Store) *credentials.Host { return hostOf(s).credentials }),
		kv.Define(l, func(s *gotime.Store) *kv.Host { return hostOf(s).kv }),
	)
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}
