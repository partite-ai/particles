package kv

import (
	"context"
	"errors"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"

	gen "github.com/partite-ai/particles/internal/bindings/particle/host/kv"
)

// Host is one particle's kv capability: what its import of
// `particle:host/kv@0.1.0` reaches. Make one per particle with
// [NewHost], and serve it to the particle's store through [Define].
type Host struct {
	impl *adapter
}

// NewHost returns the kv capability backed by store, a particle-scoped
// view (see the backends' Scoped helpers).
func NewHost(store Store) (*Host, error) {
	if store == nil {
		return nil, errors.New("kv: NewHost: store is required")
	}
	return &Host{impl: &adapter{store: store}}, nil
}

// Define defines `particle:host/kv@0.1.0` in l. get returns the Host of
// the store a call comes from.
func Define(l *component.Linker, get func(*watigo.Store) *Host) error {
	return gen.Define(l, func(s *watigo.Store) gen.Impl { return get(s).impl })
}

// -----------------------------------------------------------------------------
// adapter
// -----------------------------------------------------------------------------

// adapter implements the generated kv interface over a Store. Store
// failures become kv-error cases, the call's err case.
type adapter struct {
	store Store
}

var _ gen.Impl = (*adapter)(nil)

func (a *adapter) Get(ctx context.Context, key string) component.Result[component.Option[string], gen.KvError] {
	value, found, err := a.store.Get(ctx, key)
	if err != nil {
		return component.ResultError[component.Option[string], gen.KvError](liftError(err))
	}
	if !found {
		return component.ResultOK[gen.KvError](component.None[string]())
	}
	return component.ResultOK[gen.KvError](component.Some(value))
}

func (a *adapter) Set(ctx context.Context, key, value string) component.Result[struct{}, gen.KvError] {
	if err := a.store.Set(ctx, key, value); err != nil {
		return component.ResultError[struct{}, gen.KvError](liftError(err))
	}
	return component.Result[struct{}, gen.KvError]{}
}

func (a *adapter) Delete(ctx context.Context, key string) component.Result[struct{}, gen.KvError] {
	if err := a.store.Delete(ctx, key); err != nil {
		return component.ResultError[struct{}, gen.KvError](liftError(err))
	}
	return component.Result[struct{}, gen.KvError]{}
}

func (a *adapter) List(ctx context.Context, prefix string) component.Result[[]string, gen.KvError] {
	keys, err := a.store.List(ctx, prefix)
	if err != nil {
		return component.ResultError[[]string, gen.KvError](liftError(err))
	}
	if keys == nil {
		// Emit an empty list rather than relying on nil's encoding,
		// so particles always see `[]`.
		keys = []string{}
	}
	return component.ResultOK[gen.KvError](keys)
}

// liftError maps a Store error to a kv-error variant case.
//
//	ErrNotDeclared (or wrappers)   → not-declared
//	ErrQuotaExceeded (or wrappers) → quota-exceeded
//	any other error                → storage-error(err.Error())
func liftError(err error) gen.KvError {
	if errors.Is(err, ErrNotDeclared) {
		return gen.KvErrorNotDeclared{}
	}
	if errors.Is(err, ErrQuotaExceeded) {
		return gen.KvErrorQuotaExceeded{}
	}
	return gen.KvErrorStorageError{Value: err.Error()}
}
