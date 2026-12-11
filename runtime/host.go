package runtime

import (
	"errors"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi"

	"github.com/partite-ai/particles/credentials"
	gen_logging "github.com/partite-ai/particles/internal/bindings/wasi/logging/logging"
	"github.com/partite-ai/particles/kv"
)

// particleHost is what a particle's imports reach, in its store.
// The runtime's linker defines every import once, for every particle,
// and each definition finds the calling particle's state here.
type particleHost struct {
	logging     *loggingImpl
	credentials *credentials.Host
	kv          *kv.Host
}

// particleHosts is each store's particleHost, given by WithLocal.
var particleHosts = watigo.NewLocal[particleHost](nil)

func hostOf(s *watigo.Store) *particleHost { return particleHosts.Get(s) }

// newLinker defines everything a particle may import: WASI, the
// particle:host capabilities, and wasi:logging (which the JS runtime's
// console.* uses). The Python runtime's modules are defined on it too,
// as they're linked (see pythonEngine).
func newLinker(e *watigo.Engine) (*component.Linker, error) {
	l := component.NewLinker(e)
	err := errors.Join(
		wasi.Define(l),
		gen_logging.Define(l, func(s *watigo.Store) gen_logging.Impl { return hostOf(s).logging }),
		credentials.Define(l, func(s *watigo.Store) *credentials.Host { return hostOf(s).credentials }),
		kv.Define(l, func(s *watigo.Store) *kv.Host { return hostOf(s).kv }),
	)
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}
