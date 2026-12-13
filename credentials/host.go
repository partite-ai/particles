package credentials

import (
	"context"
	"errors"
	"fmt"

	"github.com/partite-ai/watigo/component"

	gen "github.com/partite-ai/particles/internal/bindings/particle/host/credentials"
)

// PlaceholderPrefix is the fixed prefix the runtime/host stamps onto
// every placeholder. The wasi:http policy recognizes outgoing
// requests carrying a `<PlaceholderPrefix><id>` token by stripping
// the prefix and resolving against the Store.
//
// The prefix is unlikely to collide with anything in real HTTP
// traffic. Within a particle's scope an ID alone uniquely
// identifies a credential, so we don't need additional entropy in
// the placeholder.
const PlaceholderPrefix = "__particle_cred_"

// -----------------------------------------------------------------------------
// adapter: implements the credentials interface on top of a particle-scoped
// Store. One adapter per particle instance — the store is already
// pre-bound to a particle, so the adapter is purely the WIT/Go
// translation layer.
// -----------------------------------------------------------------------------

type adapter struct {
	store Store
}

var _ gen.Impl = (*adapter)(nil)

// IDFromPlaceholder reverses the placeholder format applied here:
// strips PlaceholderPrefix and returns (id, true) if the input was
// a particle-credential placeholder; (_, false) otherwise. Useful
// for the wasi:http policy to recognize outgoing requests carrying
// a placeholder.
func IDFromPlaceholder(s string) (string, bool) {
	if len(s) <= len(PlaceholderPrefix) || s[:len(PlaceholderPrefix)] != PlaceholderPrefix {
		return "", false
	}
	return s[len(PlaceholderPrefix):], true
}

func placeholderFor(id string) string { return PlaceholderPrefix + id }

// GetPlaceholder reads metadata only — no secrets cross the
// adapter at this stage. The wasi:http policy fetches secret slots
// at substitution time, so the placeholder path stays cheap.
func (a *adapter) GetPlaceholder(ctx context.Context, name string) component.Result[gen.PlaceholderInfo, gen.CredentialError] {
	desc, err := a.store.GetByName(ctx, name)
	if err != nil {
		return component.ResultError[gen.PlaceholderInfo, gen.CredentialError](errToCredentialError(err))
	}

	apply, ok := applySpecForMeta(desc.Meta)
	if !ok {
		return component.ResultError[gen.PlaceholderInfo, gen.CredentialError](gen.CredentialErrorTypeMismatch{Value: typeMismatchMessageForPlaceholder(name, desc.Meta)})
	}

	return component.ResultOK[gen.CredentialError](gen.PlaceholderInfo{
		Placeholder: placeholderFor(desc.ID),
		Apply:       apply,
	})
}

// GetConfiguredMethod returns the method name the user configured
// for the named credential at setup, or none when no method is
// set for (particle, name). Particles that declare multiple
// alternative methods (e.g. oauth2 + apikey) call this to find
// out which method backs the named credential.
func (a *adapter) GetConfiguredMethod(ctx context.Context, name string) component.Result[component.Option[string], gen.CredentialError] {
	method, err := a.store.ConfiguredMethod(ctx, name)
	if err != nil {
		return component.ResultError[component.Option[string], gen.CredentialError](errToCredentialError(err))
	}
	if method == "" {
		return component.ResultOK[gen.CredentialError](component.None[string]())
	}
	return component.ResultOK[gen.CredentialError](component.Some(method))
}

// GetRaw is the only adapter method that reads a secret — the
// `value` of a RawMeta entry is what the particle wants. Two-step:
// resolve the entry by name, then read SecretRoleValue.
func (a *adapter) GetRaw(ctx context.Context, name string) component.Result[string, gen.CredentialError] {
	desc, err := a.store.GetByName(ctx, name)
	if err != nil {
		return component.ResultError[string, gen.CredentialError](errToCredentialError(err))
	}
	if _, ok := desc.Meta.(RawMeta); !ok {
		return component.ResultError[string, gen.CredentialError](gen.CredentialErrorTypeMismatch{
			Value: fmt.Sprintf("getRaw is only valid for raw credentials; %q is %s", name, desc.Meta.Kind()),
		})
	}
	value, err := a.store.ReadSecret(ctx, desc.ID, SecretRoleValue)
	if err != nil {
		// Both ErrNotFound and ErrSecretNotSet surface as
		// not-configured here — the entry exists but no
		// usable value is available.
		return component.ResultError[string, gen.CredentialError](errToCredentialError(err))
	}
	return component.ResultOK[gen.CredentialError](string(value))
}

// applySpecForMeta returns the WIT apply-spec for metadata variants
// that participate in placeholder substitution. SigningKey and Raw
// don't — callers should surface a type-mismatch error.
func applySpecForMeta(m Metadata) (gen.ApplySpec, bool) {
	switch v := m.(type) {
	case BasicMeta:
		return gen.ApplySpec{Kind: gen.ApplyKindBasic}, true
	case OAuth2Meta:
		return gen.ApplySpec{Kind: gen.ApplyKindBearer}, true
	case APIKeyMeta:
		return liftApplySpec(v.Location), true
	}
	return gen.ApplySpec{}, false
}

func liftApplySpec(s ApplySpec) gen.ApplySpec {
	out := gen.ApplySpec{Kind: liftApplyKind(s.Kind)}
	if s.Name != "" {
		out.Name = component.Some(s.Name)
	}
	if s.Scheme != "" {
		out.Scheme = component.Some(s.Scheme)
	}
	return out
}

func liftApplyKind(k ApplyKind) gen.ApplyKind {
	switch k {
	case ApplyBasic:
		return gen.ApplyKindBasic
	case ApplyBearer:
		return gen.ApplyKindBearer
	case ApplyHeader:
		return gen.ApplyKindHeader
	case ApplyAuthScheme:
		return gen.ApplyKindAuthScheme
	case ApplyQueryParam:
		return gen.ApplyKindQueryParam
	}
	panic(fmt.Sprintf("credentials: unknown ApplyKind: %d", k))
}

func typeMismatchMessageForPlaceholder(name string, m Metadata) string {
	switch m.(type) {
	case SigningKeyMeta:
		return fmt.Sprintf("credential %q is a signing-key; use the signing API (sign / verify) instead of getPlaceholder", name)
	case RawMeta:
		return fmt.Sprintf("credential %q is raw; use getRaw to access its value", name)
	}
	return fmt.Sprintf("credential %q (%s) does not support placeholder substitution", name, m.Kind())
}

// errToCredentialError maps a Store error onto a credential-error
// variant case.
//
//	ErrNotFound (or any error wrapping it, including
//	  ErrSecretNotSet)                     → not-configured
//	any other error                        → storage-error(err.Error())
func errToCredentialError(err error) gen.CredentialError {
	if errors.Is(err, ErrNotFound) {
		return gen.CredentialErrorNotConfigured{}
	}
	return gen.CredentialErrorStorageError{Value: err.Error()}
}
