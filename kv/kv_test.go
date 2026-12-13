package kv

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"

	gen "github.com/partite-ai/particles/internal/bindings/particle/host/kv"
)

// fakeStore is the in-test kv.Store. Behavior is pluggable via
// closures so each test specifies exactly what the store does.
type fakeStore struct {
	getFn    func(ctx context.Context, key string) (string, bool, error)
	setFn    func(ctx context.Context, key, value string) error
	deleteFn func(ctx context.Context, key string) error
	listFn   func(ctx context.Context, prefix string) ([]string, error)
}

func (s *fakeStore) Get(ctx context.Context, key string) (string, bool, error) {
	if s.getFn != nil {
		return s.getFn(ctx, key)
	}
	return "", false, nil
}

func (s *fakeStore) Set(ctx context.Context, key, value string) error {
	if s.setFn != nil {
		return s.setFn(ctx, key, value)
	}
	return nil
}

func (s *fakeStore) Delete(ctx context.Context, key string) error {
	if s.deleteFn != nil {
		return s.deleteFn(ctx, key)
	}
	return nil
}

func (s *fakeStore) List(ctx context.Context, prefix string) ([]string, error) {
	if s.listFn != nil {
		return s.listFn(ctx, prefix)
	}
	return nil, nil
}

// -----------------------------------------------------------------------------
// Host
// -----------------------------------------------------------------------------

func TestNewHost_RejectsNilStore(t *testing.T) {
	if _, err := NewHost(nil); err == nil {
		t.Error("expected error for nil store")
	}
}

// Define must accept the generated bindings against a fresh linker.
func TestDefine(t *testing.T) {
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	l := component.NewLinker(e)
	defer l.Close()
	h, err := NewHost(&fakeStore{})
	if err != nil {
		t.Fatal(err)
	}
	if err := Define(l, func(*watigo.Store) *Host { return h }); err != nil {
		t.Fatalf("Define: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Adapter behavior (driven directly to keep tests fast)
// -----------------------------------------------------------------------------

func TestAdapter_Get_Found(t *testing.T) {
	store := &fakeStore{
		getFn: func(_ context.Context, key string) (string, bool, error) {
			if key != "k1" {
				t.Errorf("unexpected key=%q", key)
			}
			return "v1", true, nil
		},
	}
	a := &adapter{store: store}
	got, err := res1(a.Get(context.Background(), "k1"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != component.Some("v1") {
		t.Errorf("got %+v, want Some(v1)", got)
	}
}

// Missing key → none, NOT an error. The runtime surfaces
// option<string>::none to the particle as undefined.
func TestAdapter_Get_NotFound(t *testing.T) {
	a := &adapter{store: &fakeStore{}}
	got, err := res1(a.Get(context.Background(), "missing"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Some {
		t.Errorf("expected None, got Some(%q)", got.Val)
	}
}

func TestAdapter_Get_StorageError(t *testing.T) {
	store := &fakeStore{
		getFn: func(_ context.Context, _ string) (string, bool, error) {
			return "", false, errors.New("disk full")
		},
	}
	a := &adapter{store: store}
	_, err := res1(a.Get(context.Background(), "k"))
	se, ok := err.(gen.KvErrorStorageError)
	if !ok {
		t.Fatalf("got %T, want StorageError", err)
	}
	if se.Value != "disk full" {
		t.Errorf("message = %q", se.Value)
	}
}

func TestAdapter_Set_OkAndQuota(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		store := &fakeStore{
			setFn: func(_ context.Context, key, value string) error {
				if key != "k" || value != "v" {
					t.Errorf("unexpected (key=%q, value=%q)", key, value)
				}
				return nil
			},
		}
		a := &adapter{store: store}
		if err := res0(a.Set(context.Background(), "k", "v")); err != nil {
			t.Errorf("Set: %v", err)
		}
	})

	t.Run("quota", func(t *testing.T) {
		store := &fakeStore{
			setFn: func(_ context.Context, _, _ string) error { return ErrQuotaExceeded },
		}
		a := &adapter{store: store}
		err := res0(a.Set(context.Background(), "k", "v"))
		if _, ok := err.(gen.KvErrorQuotaExceeded); !ok {
			t.Errorf("got %T, want QuotaExceeded", err)
		}
	})

	t.Run("wrapped quota error", func(t *testing.T) {
		// errors.Is should walk wrappers — if the host adds
		// context, the variant still maps correctly.
		store := &fakeStore{
			setFn: func(_ context.Context, _, _ string) error {
				return errors.Join(ErrQuotaExceeded, errors.New("with context"))
			},
		}
		a := &adapter{store: store}
		err := res0(a.Set(context.Background(), "k", "v"))
		if _, ok := err.(gen.KvErrorQuotaExceeded); !ok {
			t.Errorf("got %T, want QuotaExceeded for wrapped sentinel", err)
		}
	})

	t.Run("storage error", func(t *testing.T) {
		store := &fakeStore{
			setFn: func(_ context.Context, _, _ string) error { return errors.New("boom") },
		}
		a := &adapter{store: store}
		err := res0(a.Set(context.Background(), "k", "v"))
		se, ok := err.(gen.KvErrorStorageError)
		if !ok {
			t.Fatalf("got %T, want StorageError", err)
		}
		if se.Value != "boom" {
			t.Errorf("message = %q", se.Value)
		}
	})

	t.Run("not declared", func(t *testing.T) {
		// The runtime swaps in NewDeniedTrapStore when the
		// manifest doesn't declare kv; every operation through
		// that Store should surface as kv-error::not-declared.
		a := &adapter{store: NewDeniedTrapStore()}
		err := res0(a.Set(context.Background(), "k", "v"))
		if _, ok := err.(gen.KvErrorNotDeclared); !ok {
			t.Errorf("got %T, want NotDeclared", err)
		}
	})

	t.Run("wrapped not-declared", func(t *testing.T) {
		// errors.Is walks wrappers — a Store that adds context to
		// ErrNotDeclared still maps to the right variant.
		store := &fakeStore{
			setFn: func(_ context.Context, _, _ string) error {
				return errors.Join(ErrNotDeclared, errors.New("with context"))
			},
		}
		a := &adapter{store: store}
		err := res0(a.Set(context.Background(), "k", "v"))
		if _, ok := err.(gen.KvErrorNotDeclared); !ok {
			t.Errorf("got %T, want NotDeclared for wrapped sentinel", err)
		}
	})
}

func TestAdapter_Delete(t *testing.T) {
	store := &fakeStore{
		deleteFn: func(_ context.Context, key string) error {
			if key != "k" {
				t.Errorf("unexpected key=%q", key)
			}
			return nil
		},
	}
	a := &adapter{store: store}
	if err := res0(a.Delete(context.Background(), "k")); err != nil {
		t.Errorf("Delete: %v", err)
	}
}

func TestAdapter_List_Ok(t *testing.T) {
	want := []string{"a", "b", "c"}
	store := &fakeStore{
		listFn: func(_ context.Context, prefix string) ([]string, error) {
			if prefix != "pre" {
				t.Errorf("unexpected prefix=%q", prefix)
			}
			return want, nil
		},
	}
	a := &adapter{store: store}
	got, err := res1(a.List(context.Background(), "pre"))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}
}

// nil result from the Store gets normalized to an empty slice —
// particles always see [], never the JS quirk of seeing
// `undefined` when WIT-marshaling a nil through.
func TestAdapter_List_NilNormalizedToEmpty(t *testing.T) {
	store := &fakeStore{
		listFn: func(_ context.Context, _ string) ([]string, error) { return nil, nil },
	}
	a := &adapter{store: store}
	got, _ := res1(a.List(context.Background(), ""))
	if got == nil {
		t.Error("expected non-nil empty slice")
	}
	if len(got) != 0 {
		t.Errorf("length = %d, want 0", len(got))
	}
}

func TestAdapter_List_StorageError(t *testing.T) {
	store := &fakeStore{
		listFn: func(_ context.Context, _ string) ([]string, error) { return nil, errors.New("boom") },
	}
	a := &adapter{store: store}
	_, err := res1(a.List(context.Background(), ""))
	if _, ok := err.(gen.KvErrorStorageError); !ok {
		t.Errorf("got %T, want StorageError", err)
	}
}

// Each adapter is bound to its own Store; reads on one adapter
// see only that Store's contents.
func TestAdapter_ScopedByStore(t *testing.T) {
	storeA := &fakeStore{
		getFn: func(_ context.Context, _ string) (string, bool, error) { return "from-a", true, nil },
	}
	storeB := &fakeStore{}

	a := &adapter{store: storeA}
	b := &adapter{store: storeB}

	if got, _ := res1(a.Get(context.Background(), "k")); got != component.Some("from-a") {
		t.Errorf("a got %+v, want Some(from-a)", got)
	}
	if got, _ := res1(b.Get(context.Background(), "k")); got.Some {
		t.Errorf("b got %+v, want None", got)
	}
}
