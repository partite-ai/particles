package credentials

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"hash"

	"github.com/partite-ai/watigo/component"
	gen "github.com/partite-ai/particles/internal/bindings/particle/host/signing"
)

// Algorithms supported by the signing adapter. The set matches the
// design doc §7's v1 list — RSA/ECDSA are deferred to phase 2.
const (
	AlgorithmHMACSHA256 = "hmac-sha256"
	AlgorithmHMACSHA512 = "hmac-sha512"
)

// hashFor returns a hash.Hash constructor for the given WIT
// algorithm string. The boolean is false for unsupported algorithms;
// the adapter surfaces those as `invalid-input` rather than panicking.
func hashFor(algorithm string) (func() hash.Hash, bool) {
	switch algorithm {
	case AlgorithmHMACSHA256:
		return sha256.New, true
	case AlgorithmHMACSHA512:
		return sha512.New, true
	}
	return nil, false
}

// -----------------------------------------------------------------------------
// adapter
// -----------------------------------------------------------------------------

type signingAdapter struct {
	store Store
}

var _ gen.Impl = (*signingAdapter)(nil)

// Sign computes a MAC over data using the named credential's key.
//
// Maps to the WIT `result<list<u8>, signing-error>`:
//
//	credential not found              → not-configured
//	credential exists but not signing → not-signing-key
//	algorithm unrecognized            → invalid-input(message)
//	key slot empty                    → not-configured
//	(other Store errors)              → invalid-input(err.Error())
func (a *signingAdapter) Sign(ctx context.Context, name string, data []uint8) component.Result[[]uint8, gen.SigningError] {
	m := a.macFor(ctx, name)
	if m.IsErr {
		return component.ResultError[[]uint8](m.Err)
	}
	m.Ok.Write(data)
	return component.ResultOK[gen.SigningError](m.Ok.Sum(nil))
}

// Verify recomputes the MAC over data and constant-time compares it
// against signature. Returns ok(true) on match, ok(false) on
// mismatch (including length mismatch — hmac.Equal handles that
// safely). Error variants mirror Sign.
func (a *signingAdapter) Verify(ctx context.Context, name string, data []uint8, signature []uint8) component.Result[bool, gen.SigningError] {
	m := a.macFor(ctx, name)
	if m.IsErr {
		return component.ResultError[bool](m.Err)
	}
	m.Ok.Write(data)
	expected := m.Ok.Sum(nil)
	return component.ResultOK[gen.SigningError](hmac.Equal(expected, signature))
}

// macFor resolves `name` (in the adapter's pre-bound particle
// scope) to a fresh hash.Hash keyed with the credential's key
// material, ready to .Write() data into. On failure it returns
// the SigningError variant the caller should surface. Splitting
// it out keeps Sign and Verify near-identical at the top level.
func (a *signingAdapter) macFor(ctx context.Context, name string) component.Result[hash.Hash, gen.SigningError] {
	desc, err := a.store.GetByName(ctx, name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return component.ResultError[hash.Hash, gen.SigningError](gen.SigningErrorNotConfigured{})
		}
		return component.ResultError[hash.Hash, gen.SigningError](gen.SigningErrorInvalidInput{Value: err.Error()})
	}
	meta, ok := desc.Meta.(SigningKeyMeta)
	if !ok {
		return component.ResultError[hash.Hash, gen.SigningError](gen.SigningErrorNotSigningKey{})
	}
	newHash, ok := hashFor(meta.Algorithm)
	if !ok {
		return component.ResultError[hash.Hash, gen.SigningError](gen.SigningErrorInvalidInput{
			Value: fmt.Sprintf("unsupported signing algorithm %q (supported: %s, %s)",
				meta.Algorithm, AlgorithmHMACSHA256, AlgorithmHMACSHA512),
		})
	}
	key, err := a.store.ReadSecret(ctx, desc.ID, SecretRoleKey)
	if err != nil {
		// Both ErrNotFound and ErrSecretNotSet collapse to
		// not-configured — without key material there's
		// nothing to sign with.
		if errors.Is(err, ErrNotFound) {
			return component.ResultError[hash.Hash, gen.SigningError](gen.SigningErrorNotConfigured{})
		}
		return component.ResultError[hash.Hash, gen.SigningError](gen.SigningErrorInvalidInput{Value: err.Error()})
	}
	return component.ResultOK[gen.SigningError](hmac.New(newHash, key))
}
