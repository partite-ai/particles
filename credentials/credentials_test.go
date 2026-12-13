package credentials

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"

	gen "github.com/partite-ai/particles/internal/bindings/particle/host/credentials"
)

// fakeStore is a minimal in-test [Store] used to drive the
// adapter. It models the (metadata, secrets) split the real
// interface exposes.
type fakeStore struct {
	byName map[string]*fakeRecord
	byID   map[string]*fakeRecord

	// optional override returned from any Get/ReadSecret/Write
	// call, regardless of arguments.
	getErr error
}

type fakeRecord struct {
	id      string
	name    string
	method  string
	meta    Metadata
	secrets map[SecretRole][]byte
}

var _ Store = (*fakeStore)(nil)

func (s *fakeStore) GetByID(_ context.Context, id string) (Descriptor, error) {
	if s.getErr != nil {
		return Descriptor{}, s.getErr
	}
	rec, ok := s.byID[id]
	if !ok {
		return Descriptor{}, ErrNotFound
	}
	return Descriptor{ID: rec.id, Name: rec.name, Method: rec.method, Meta: rec.meta}, nil
}

func (s *fakeStore) GetByName(_ context.Context, name string) (Descriptor, error) {
	if s.getErr != nil {
		return Descriptor{}, s.getErr
	}
	rec, ok := s.byName[name]
	if !ok {
		return Descriptor{}, ErrNotFound
	}
	return Descriptor{ID: rec.id, Name: rec.name, Method: rec.method, Meta: rec.meta}, nil
}

func (s *fakeStore) List(_ context.Context) ([]ListEntry, error) {
	var out []ListEntry
	for _, rec := range s.byName {
		out = append(out, ListEntry{ID: rec.id, Name: rec.name, Method: rec.method, Kind: rec.meta.Kind()})
	}
	return out, nil
}

func (s *fakeStore) Put(_ context.Context, name, method string, meta Metadata, secrets ...Secret) (Descriptor, error) {
	if s.byName == nil {
		s.byName = map[string]*fakeRecord{}
		s.byID = map[string]*fakeRecord{}
	}
	rec, ok := s.byName[name]
	if !ok {
		rec = &fakeRecord{id: "id-" + name, name: name, method: method, meta: meta, secrets: map[SecretRole][]byte{}}
		s.byName[name] = rec
		s.byID[rec.id] = rec
	} else {
		if rec.method != method {
			// Mirror the production "method switch wipes
			// secrets" behavior so adapter tests see the
			// real failure mode.
			rec.secrets = map[SecretRole][]byte{}
		}
		rec.method = method
		rec.meta = meta
	}
	for _, sec := range secrets {
		rec.secrets[sec.Role] = append([]byte(nil), sec.Value...)
	}
	return Descriptor{ID: rec.id, Name: rec.name, Method: rec.method, Meta: rec.meta}, nil
}

func (s *fakeStore) ConfiguredMethod(_ context.Context, name string) (string, error) {
	rec, ok := s.byName[name]
	if !ok {
		return "", nil
	}
	return rec.method, nil
}

func (s *fakeStore) Delete(_ context.Context, id string) error {
	rec, ok := s.byID[id]
	if !ok {
		return nil
	}
	delete(s.byID, id)
	delete(s.byName, rec.name)
	return nil
}

func (s *fakeStore) ReadSecret(_ context.Context, id string, role SecretRole) ([]byte, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	rec, ok := s.byID[id]
	if !ok {
		return nil, ErrNotFound
	}
	v, ok := rec.secrets[role]
	if !ok {
		return nil, ErrSecretNotSet
	}
	return append([]byte(nil), v...), nil
}

func (s *fakeStore) WriteSecrets(_ context.Context, id string, secrets ...Secret) error {
	rec, ok := s.byID[id]
	if !ok {
		return ErrNotFound
	}
	for _, sec := range secrets {
		rec.secrets[sec.Role] = append([]byte(nil), sec.Value...)
	}
	return nil
}

func (s *fakeStore) DeleteSecret(_ context.Context, id string, role SecretRole) error {
	rec, ok := s.byID[id]
	if !ok {
		return nil
	}
	delete(rec.secrets, role)
	return nil
}

// putWithSecrets pre-populates an entry with its metadata and
// (optionally) some secret values for adapter tests. The
// credential's method is set to its name; adapter tests don't
// exercise the method dimension.
func (s *fakeStore) putWithSecrets(id, name string, meta Metadata, secrets map[SecretRole][]byte) {
	if s.byName == nil {
		s.byName = map[string]*fakeRecord{}
		s.byID = map[string]*fakeRecord{}
	}
	rec := &fakeRecord{id: id, name: name, method: name, meta: meta, secrets: map[SecretRole][]byte{}}
	for k, v := range secrets {
		rec.secrets[k] = append([]byte(nil), v...)
	}
	s.byName[name] = rec
	s.byID[id] = rec
}

// -----------------------------------------------------------------------------
// Manager lifecycle
// -----------------------------------------------------------------------------

func TestManager_NewHost(t *testing.T) {
	mgr := NewManager(ManagerConfig{})
	h, err := mgr.NewHost(&fakeStore{}, nil)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if h == nil {
		t.Fatal("NewHost returned nil Host")
	}
}

// One Host carries all three capabilities for a particle, each
// backed by the same particle-scoped Store — this is the wiring
// shape a real runtime composition uses.
func TestManager_NewHost_WiresAllCapabilitiesToOneStore(t *testing.T) {
	rf := &fakeRefresher{}
	mgr := NewManager(ManagerConfig{Refresher: rf})
	store := &fakeStore{}
	policy := allowHostsPolicy{"good.example": {}}

	h, err := mgr.NewHost(store, policy)
	if err != nil {
		t.Fatal(err)
	}
	if h.creds == nil || h.oauth == nil || h.signing == nil {
		t.Fatalf("Host has a nil capability: creds=%v oauth=%v signing=%v", h.creds, h.oauth, h.signing)
	}
	if h.creds.store != store || h.oauth.store != store || h.signing.store != store {
		t.Error("all capabilities should be backed by the store passed to NewHost")
	}
	if h.oauth.refresher != rf {
		t.Errorf("oauth refresher = %T, want the Manager's refresher", h.oauth.refresher)
	}
	if !reflect.DeepEqual(h.oauth.policy, policy) {
		t.Errorf("oauth policy = %v, want %v", h.oauth.policy, policy)
	}
}

func TestManager_NewHost_RejectsNilStore(t *testing.T) {
	mgr := NewManager(ManagerConfig{})
	if _, err := mgr.NewHost(nil, nil); err == nil {
		t.Error("expected error for nil store")
	}
}

// Define must accept the generated bindings against a fresh linker.
func TestDefine(t *testing.T) {
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	l := component.NewLinker(e)
	defer l.Close()

	h, err := NewManager(ManagerConfig{}).NewHost(&fakeStore{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Define(l, func(*watigo.Store) *Host { return h }); err != nil {
		t.Fatalf("Define: %v", err)
	}
}

// nil Refresher → HTTPRefresher default. Only relevant when the
// oauth capability is actually used.
func TestNewManager_NilRefresher_DefaultsToHTTPRefresher(t *testing.T) {
	mgr := NewManager(ManagerConfig{})
	if _, ok := mgr.refresher.(*HTTPRefresher); !ok {
		t.Errorf("default refresher = %T, want *HTTPRefresher", mgr.refresher)
	}
}

// -----------------------------------------------------------------------------
// Adapter — GetPlaceholder
// -----------------------------------------------------------------------------

func TestAdapter_GetPlaceholder_Basic(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("id-1", "db_creds", BasicMeta{Username: "alice"}, nil)

	a := &adapter{store: store}
	info, err := res1(a.GetPlaceholder(context.Background(), "db_creds"))
	if err != nil {
		t.Fatalf("GetPlaceholder: %v", err)
	}
	if info.Placeholder != PlaceholderPrefix+"id-1" {
		t.Errorf("placeholder = %q, want %q", info.Placeholder, PlaceholderPrefix+"id-1")
	}
	if info.Apply.Kind != gen.ApplyKindBasic {
		t.Errorf("Apply.Kind = %v, want basic", info.Apply.Kind)
	}
}

func TestAdapter_GetPlaceholder_OAuth2(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("id-2", "gh", OAuth2Meta{ClientID: "client"}, nil)

	a := &adapter{store: store}
	info, err := res1(a.GetPlaceholder(context.Background(), "gh"))
	if err != nil {
		t.Fatalf("GetPlaceholder: %v", err)
	}
	if info.Apply.Kind != gen.ApplyKindBearer {
		t.Errorf("Kind = %v, want bearer", info.Apply.Kind)
	}
}

func TestAdapter_GetPlaceholder_APIKey_PopulatesLocation(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i1", "k_header",
		APIKeyMeta{Location: ApplySpec{Kind: ApplyHeader, Name: "X-API-Key"}}, nil)
	store.putWithSecrets("i2", "k_query",
		APIKeyMeta{Location: ApplySpec{Kind: ApplyQueryParam, Name: "api_key"}}, nil)
	store.putWithSecrets("i3", "k_scheme",
		APIKeyMeta{Location: ApplySpec{Kind: ApplyAuthScheme, Scheme: "Token"}}, nil)
	a := &adapter{store: store}

	t.Run("header", func(t *testing.T) {
		info, err := res1(a.GetPlaceholder(context.Background(), "k_header"))
		if err != nil {
			t.Fatalf("GetPlaceholder: %v", err)
		}
		if info.Apply.Kind != gen.ApplyKindHeader {
			t.Fatalf("Kind = %v", info.Apply.Kind)
		}
		if !info.Apply.Name.Some || info.Apply.Name.Val != "X-API-Key" {
			t.Errorf("Name = %+v", info.Apply.Name)
		}
	})
	t.Run("query", func(t *testing.T) {
		info, err := res1(a.GetPlaceholder(context.Background(), "k_query"))
		if err != nil {
			t.Fatalf("GetPlaceholder: %v", err)
		}
		if !info.Apply.Name.Some || info.Apply.Name.Val != "api_key" {
			t.Errorf("Name = %+v", info.Apply.Name)
		}
	})
	t.Run("auth-scheme", func(t *testing.T) {
		info, err := res1(a.GetPlaceholder(context.Background(), "k_scheme"))
		if err != nil {
			t.Fatalf("GetPlaceholder: %v", err)
		}
		if !info.Apply.Scheme.Some || info.Apply.Scheme.Val != "Token" {
			t.Errorf("Scheme = %+v", info.Apply.Scheme)
		}
	})
}

func TestAdapter_GetPlaceholder_NotConfigured(t *testing.T) {
	a := &adapter{store: &fakeStore{}}
	_, err := res1(a.GetPlaceholder(context.Background(), "missing"))
	if _, ok := err.(gen.CredentialErrorNotConfigured); !ok {
		t.Errorf("got %T, want NotConfigured", err)
	}
}

func TestAdapter_GetPlaceholder_StorageError(t *testing.T) {
	store := &fakeStore{getErr: errors.New("disk full")}
	a := &adapter{store: store}
	_, err := res1(a.GetPlaceholder(context.Background(), "x"))
	storage, ok := err.(gen.CredentialErrorStorageError)
	if !ok {
		t.Fatalf("got %T, want StorageError", err)
	}
	if storage.Value != "disk full" {
		t.Errorf("message = %q", storage.Value)
	}
}

func TestAdapter_GetPlaceholder_TypeMismatch(t *testing.T) {
	cases := []struct {
		label   string
		meta    Metadata
		wantSub string
	}{
		{"signing-key", SigningKeyMeta{Algorithm: "hmac-sha256"}, "signing API"},
		{"raw", RawMeta{}, "getRaw"},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			store := &fakeStore{}
			store.putWithSecrets("i", "x", c.meta, nil)
			a := &adapter{store: store}
			_, err := res1(a.GetPlaceholder(context.Background(), "x"))
			tm, ok := err.(gen.CredentialErrorTypeMismatch)
			if !ok {
				t.Fatalf("got %T, want TypeMismatch", err)
			}
			if !strings.Contains(tm.Value, c.wantSub) {
				t.Errorf("message = %q, want substring %q", tm.Value, c.wantSub)
			}
		})
	}
}

// Placeholder embeds the credential's stable ID — the wasi:http
// policy can recover it deterministically by stripping the prefix.
func TestAdapter_GetPlaceholder_EmbedsID(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("stable-id-7", "db", BasicMeta{}, nil)
	a := &adapter{store: store}
	info, err := res1(a.GetPlaceholder(context.Background(), "db"))
	if err != nil {
		t.Fatalf("GetPlaceholder: %v", err)
	}
	if want := PlaceholderPrefix + "stable-id-7"; info.Placeholder != want {
		t.Errorf("placeholder = %q, want %q", info.Placeholder, want)
	}
}

func TestAdapter_GetPlaceholder_StablePerCall(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i", "db", BasicMeta{}, nil)
	a := &adapter{store: store}
	info1, err := res1(a.GetPlaceholder(context.Background(), "db"))
	if err != nil {
		t.Fatalf("GetPlaceholder: %v", err)
	}
	info2, err := res1(a.GetPlaceholder(context.Background(), "db"))
	if err != nil {
		t.Fatalf("GetPlaceholder: %v", err)
	}
	if p1, p2 := info1.Placeholder, info2.Placeholder; p1 != p2 {
		t.Errorf("placeholders should be stable for repeated calls; got %q vs %q", p1, p2)
	}
}

func TestIDFromPlaceholder(t *testing.T) {
	cases := []struct {
		in     string
		wantID string
		wantOk bool
	}{
		{PlaceholderPrefix + "abc123", "abc123", true},
		{PlaceholderPrefix + "stable-id-7", "stable-id-7", true},
		{"some-random-token", "", false},
		{"", "", false},
		{PlaceholderPrefix, "", false},
	}
	for _, c := range cases {
		gotID, gotOk := IDFromPlaceholder(c.in)
		if gotOk != c.wantOk {
			t.Errorf("IDFromPlaceholder(%q) ok = %v, want %v", c.in, gotOk, c.wantOk)
		}
		if gotID != c.wantID {
			t.Errorf("IDFromPlaceholder(%q) id = %q, want %q", c.in, gotID, c.wantID)
		}
	}
}

// -----------------------------------------------------------------------------
// Adapter — GetRaw (two-step: meta lookup + secret read)
// -----------------------------------------------------------------------------

func TestAdapter_GetRaw_Ok(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i", "sec", RawMeta{},
		map[SecretRole][]byte{SecretRoleValue: []byte("the-actual-value")})
	a := &adapter{store: store}

	value, err := res1(a.GetRaw(context.Background(), "sec"))
	if err != nil {
		t.Fatalf("GetRaw: %v", err)
	}
	if value != "the-actual-value" {
		t.Errorf("value = %q", value)
	}
}

func TestAdapter_GetRaw_TypeMismatch(t *testing.T) {
	// Meta exists but isn't RawMeta — adapter rejects before
	// reading any slot.
	store := &fakeStore{}
	store.putWithSecrets("i", "oauth", OAuth2Meta{}, nil)
	a := &adapter{store: store}

	_, err := res1(a.GetRaw(context.Background(), "oauth"))
	tm, ok := err.(gen.CredentialErrorTypeMismatch)
	if !ok {
		t.Fatalf("got %T, want TypeMismatch", err)
	}
	if !strings.Contains(tm.Value, "oauth2") {
		t.Errorf("message %q should mention the actual kind", tm.Value)
	}
}

func TestAdapter_GetRaw_NotConfigured_NoEntry(t *testing.T) {
	a := &adapter{store: &fakeStore{}}
	_, err := res1(a.GetRaw(context.Background(), "missing"))
	if _, ok := err.(gen.CredentialErrorNotConfigured); !ok {
		t.Errorf("got %T, want NotConfigured", err)
	}
}

func TestAdapter_GetRaw_NotConfigured_EntryButSecretEmpty(t *testing.T) {
	// Entry exists, but the SecretRoleValue hasn't been written
	// — the half-configured state. The adapter folds both
	// ErrNotFound (entry missing) and ErrSecretNotSet (secret
	// empty) into not-configured because the particle's view is
	// the same: no usable secret.
	store := &fakeStore{}
	store.putWithSecrets("i", "sec", RawMeta{}, nil) // no secrets
	a := &adapter{store: store}

	_, err := res1(a.GetRaw(context.Background(), "sec"))
	if _, ok := err.(gen.CredentialErrorNotConfigured); !ok {
		t.Errorf("got %T, want NotConfigured", err)
	}
}

// -----------------------------------------------------------------------------
// Store scoping
// -----------------------------------------------------------------------------

// Two adapters built against two independent Stores see disjoint
// state.
func TestAdapter_ScopedByStore(t *testing.T) {
	yamlStore := &fakeStore{}
	yamlStore.putWithSecrets("y", "k", BasicMeta{Username: "yaml-user"}, nil)
	jsonStore := &fakeStore{}
	jsonStore.putWithSecrets("j", "k", BasicMeta{Username: "json-user"}, nil)

	yaml := &adapter{store: yamlStore}
	json := &adapter{store: jsonStore}

	info1, err := res1(yaml.GetPlaceholder(context.Background(), "k"))
	if err != nil {
		t.Fatalf("GetPlaceholder (yaml): %v", err)
	}
	info2, err := res1(json.GetPlaceholder(context.Background(), "k"))
	if err != nil {
		t.Fatalf("GetPlaceholder (json): %v", err)
	}
	if info1.Placeholder == info2.Placeholder {
		t.Errorf("placeholders shouldn't match across stores: %q", info1.Placeholder)
	}
}

// -----------------------------------------------------------------------------
// Metadata kinds + ApplyKind
// -----------------------------------------------------------------------------

func TestMetadataKind(t *testing.T) {
	cases := []struct {
		meta Metadata
		want Kind
	}{
		{BasicMeta{}, KindBasic},
		{OAuth2Meta{}, KindOAuth2},
		{APIKeyMeta{}, KindAPIKey},
		{SigningKeyMeta{}, KindSigningKey},
		{RawMeta{}, KindRaw},
	}
	for _, c := range cases {
		if got := c.meta.Kind(); got != c.want {
			t.Errorf("(%T).Kind() = %q, want %q", c.meta, got, c.want)
		}
	}
}

// Put with varargs is exercised against the fake store here as a
// sanity check of the test fake's behavior; the memory-store
// tests are the authoritative coverage of Put semantics.
func TestFakeStore_PutWithSecretsAtomic(t *testing.T) {
	s := &fakeStore{}
	desc, err := s.Put(context.Background(), "gh", "gh", OAuth2Meta{ClientID: "c"},
		Secret{Role: SecretRoleAccessToken, Value: []byte("at")},
		Secret{Role: SecretRoleRefreshToken, Value: []byte("rt")},
	)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	at, err := s.ReadSecret(context.Background(), desc.ID, SecretRoleAccessToken)
	if err != nil || string(at) != "at" {
		t.Errorf("access secret = %q (err=%v)", at, err)
	}
	rt, err := s.ReadSecret(context.Background(), desc.ID, SecretRoleRefreshToken)
	if err != nil || string(rt) != "rt" {
		t.Errorf("refresh secret = %q (err=%v)", rt, err)
	}
}

func TestErrSecretNotSet_WrapsErrNotFound(t *testing.T) {
	if !errors.Is(ErrSecretNotSet, ErrNotFound) {
		t.Error("ErrSecretNotSet should wrap ErrNotFound so callers using errors.Is(err, ErrNotFound) catch both cases")
	}
	// And the more specific check should still work:
	if !errors.Is(ErrSecretNotSet, ErrSecretNotSet) {
		t.Error("ErrSecretNotSet should be detectable via errors.Is")
	}
}

func TestApplyKind_String(t *testing.T) {
	cases := []struct {
		kind ApplyKind
		want string
	}{
		{ApplyBasic, "basic"},
		{ApplyBearer, "bearer"},
		{ApplyHeader, "header"},
		{ApplyAuthScheme, "auth-scheme"},
		{ApplyQueryParam, "query-param"},
		{ApplyKind(0), "ApplyKind(invalid)"},
		{ApplyKind(99), "ApplyKind(invalid)"},
	}
	for _, c := range cases {
		if got := c.kind.String(); got != c.want {
			t.Errorf("ApplyKind(%d) = %q, want %q", c.kind, got, c.want)
		}
	}
}

func TestLiftApplyKind_PanicsOnUnknown(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic for unknown ApplyKind")
		}
	}()
	liftApplyKind(ApplyKind(99))
}
