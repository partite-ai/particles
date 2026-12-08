package credentials

import (
	"context"
	"errors"

	"github.com/mpoindexter/gotime"
	"github.com/mpoindexter/gotime/component"

	gen_creds "github.com/partite-ai/particles/internal/bindings/particle/host/credentials"
	gen_oauth "github.com/partite-ai/particles/internal/bindings/particle/host/oauth"
	gen_sign "github.com/partite-ai/particles/internal/bindings/particle/host/signing"
)

// Manager holds what the credential capabilities share across
// particles: the OAuth refresher. Per-particle [Store] views are
// passed to [Manager.NewHost], so one Manager serves every particle
// the host runs.
type Manager struct {
	refresher OAuthRefresher
}

// ManagerConfig is the input to [NewManager].
type ManagerConfig struct {
	// Refresher performs the upstream OAuth 2.0 token refresh
	// exchange. nil → [HTTPRefresher] with the default
	// http.DefaultClient. Only consulted by the oauth capability and
	// [Manager.RotateAccessToken].
	Refresher OAuthRefresher
}

// NewManager creates a Manager.
func NewManager(cfg ManagerConfig) *Manager {
	refresher := cfg.Refresher
	if refresher == nil {
		refresher = &HTTPRefresher{}
	}
	return &Manager{refresher: refresher}
}

// RotateAccessToken performs an OAuth 2.0 token refresh for the
// credential `id` in the (particle-scoped) store and writes the rotated
// secrets back. Returns the new access-token bundle (Token + Type +
// ExpiresAt) so the caller doesn't need a follow-up ReadSecret.
//
// Exposed so the wasi:http policy can proactively refresh tokens
// approaching their ExpiresAt before substituting them into
// outbound requests — saving each particle's tool code from
// having to implement a refresh-on-401 retry. Errors come from
// missing/wrong-type metadata, an empty refresh token, refresher
// failure, or store write failure; callers decide whether to fail
// the operation, fall through to the stale token, or surface
// somewhere else.
func (m *Manager) RotateAccessToken(ctx context.Context, store Store, policy EgressPolicy, id string) (AccessToken, error) {
	return rotateAccessToken(ctx, store, m.refresher, policy, id)
}

// Host is one particle's credential capabilities: what its imports of
// `particle:host/credentials`, `particle:host/oauth` and
// `particle:host/signing` reach. Make one per particle with
// [Manager.NewHost], and serve it to the particle's store through
// [Define]. Scoping it to one particle's Store keeps credentials from
// leaking across particles.
type Host struct {
	creds   *adapter
	oauth   *oauthAdapter
	signing *signingAdapter
}

// NewHost returns the credential capabilities backed by store, a
// particle-scoped view. policy governs the egress of the OAuth
// refreshes the particle triggers.
func (m *Manager) NewHost(store Store, policy EgressPolicy) (*Host, error) {
	if store == nil {
		return nil, errors.New("credentials: NewHost: store is required")
	}
	return &Host{
		creds:   &adapter{store: store},
		oauth:   &oauthAdapter{store: store, refresher: m.refresher, policy: policy},
		signing: &signingAdapter{store: store},
	}, nil
}

// Define defines `particle:host/credentials@0.1.0`,
// `particle:host/oauth@0.1.0` and `particle:host/signing@0.1.0` in l.
// get returns the Host of the store a call comes from.
func Define(l *component.Linker, get func(*gotime.Store) *Host) error {
	if err := gen_creds.Define(l, func(s *gotime.Store) gen_creds.Impl { return get(s).creds }); err != nil {
		return err
	}
	if err := gen_oauth.Define(l, func(s *gotime.Store) gen_oauth.Impl { return get(s).oauth }); err != nil {
		return err
	}
	return gen_sign.Define(l, func(s *gotime.Store) gen_sign.Impl { return get(s).signing })
}
