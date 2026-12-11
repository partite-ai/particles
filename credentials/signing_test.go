package credentials

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"strings"
	"testing"

	gen "github.com/partite-ai/particles/internal/bindings/particle/host/signing"
)

// -----------------------------------------------------------------------------
// Sign — happy paths
// -----------------------------------------------------------------------------

func TestSigningAdapter_Sign_HMACSHA256(t *testing.T) {
	store := &fakeStore{}
	key := []byte("super-secret-key-1234")
	store.putWithSecrets("id-1", "webhook",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: key},
	)
	a := &signingAdapter{store: store}

	data := []byte("hello world")
	sig, err := res1(a.Sign(context.Background(), "webhook", data))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	// Independently compute the expected MAC and assert byte
	// equality — locks in the algorithm choice.
	expected := hmac.New(sha256.New, key)
	expected.Write(data)
	if !hmac.Equal(sig, expected.Sum(nil)) {
		t.Errorf("signature does not match independent HMAC-SHA256 computation")
	}
}

func TestSigningAdapter_Sign_HMACSHA512(t *testing.T) {
	store := &fakeStore{}
	key := []byte("a-different-key")
	store.putWithSecrets("id-2", "longer",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA512},
		map[SecretRole][]byte{SecretRoleKey: key},
	)
	a := &signingAdapter{store: store}

	data := []byte("payload")
	sig, err := res1(a.Sign(context.Background(), "longer", data))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	expected := hmac.New(sha512.New, key)
	expected.Write(data)
	if !hmac.Equal(sig, expected.Sum(nil)) {
		t.Errorf("signature does not match independent HMAC-SHA512 computation")
	}
	// SHA-512 outputs are 64 bytes; sanity check.
	if len(sig) != 64 {
		t.Errorf("signature length = %d, want 64", len(sig))
	}
}

// -----------------------------------------------------------------------------
// Verify — happy paths
// -----------------------------------------------------------------------------

func TestSigningAdapter_Verify_RoundTrip(t *testing.T) {
	store := &fakeStore{}
	key := []byte("k")
	store.putWithSecrets("i", "x",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: key},
	)
	a := &signingAdapter{store: store}

	data := []byte("contents")
	signature, err := res1(a.Sign(context.Background(), "x", data))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	valid, err := res1(a.Verify(context.Background(), "x", data, signature))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !valid {
		t.Error("Verify returned false on a freshly-signed message")
	}
}

func TestSigningAdapter_Verify_MismatchReturnsFalse(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i", "x",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: []byte("k")},
	)
	a := &signingAdapter{store: store}

	valid, err := res1(a.Verify(context.Background(), "x", []byte("contents"), []byte("not the right signature")))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if valid {
		t.Error("Verify returned true for a wrong signature")
	}
}

// hmac.Equal is constant-time and tolerates length mismatches
// safely — we shouldn't surface them as invalid-input.
func TestSigningAdapter_Verify_LengthMismatchReturnsFalse(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i", "x",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: []byte("k")},
	)
	a := &signingAdapter{store: store}

	valid, err := res1(a.Verify(context.Background(), "x", []byte("data"), []byte{0x00, 0x01}))
	if err != nil {
		t.Fatalf("Verify: got error %v, want Ok(false)", err)
	}
	if valid {
		t.Error("Verify with too-short signature returned true")
	}
}

// -----------------------------------------------------------------------------
// Error variants
// -----------------------------------------------------------------------------

func TestSigningAdapter_NotConfigured_NoEntry(t *testing.T) {
	a := &signingAdapter{store: &fakeStore{}}
	_, err := res1(a.Sign(context.Background(), "missing", []byte("d")))
	if _, ok := err.(gen.SigningErrorNotConfigured); !ok {
		t.Errorf("got %T, want NotConfigured", err)
	}
}

func TestSigningAdapter_NotSigningKey(t *testing.T) {
	// Entry exists, but it's a different credential kind.
	store := &fakeStore{}
	store.putWithSecrets("i", "x",
		BasicMeta{Username: "u"},
		map[SecretRole][]byte{SecretRolePassword: []byte("hunter2")},
	)
	a := &signingAdapter{store: store}

	_, err := res1(a.Sign(context.Background(), "x", []byte("d")))
	if _, ok := err.(gen.SigningErrorNotSigningKey); !ok {
		t.Errorf("got %T, want NotSigningKey", err)
	}

	// Verify path same.
	_, err = res1(a.Verify(context.Background(), "x", []byte("d"), []byte("s")))
	if _, ok := err.(gen.SigningErrorNotSigningKey); !ok {
		t.Errorf("Verify: got %T, want NotSigningKey", err)
	}
}

func TestSigningAdapter_InvalidInput_UnsupportedAlgorithm(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i", "x",
		SigningKeyMeta{Algorithm: "rsa-sha256"}, // not in v1
		map[SecretRole][]byte{SecretRoleKey: []byte("k")},
	)
	a := &signingAdapter{store: store}

	_, err := res1(a.Sign(context.Background(), "x", []byte("d")))
	tm, ok := err.(gen.SigningErrorInvalidInput)
	if !ok {
		t.Fatalf("got %T, want InvalidInput", err)
	}
	if !strings.Contains(tm.Value, "rsa-sha256") {
		t.Errorf("error message = %q, should mention the offending algorithm", tm.Value)
	}
}

func TestSigningAdapter_NotConfigured_KeyMissing(t *testing.T) {
	// Metadata exists, but the key bytes were never written.
	store := &fakeStore{}
	store.putWithSecrets("i", "x",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		nil, // no SecretRoleKey
	)
	a := &signingAdapter{store: store}

	_, err := res1(a.Sign(context.Background(), "x", []byte("d")))
	if _, ok := err.(gen.SigningErrorNotConfigured); !ok {
		t.Errorf("got %T, want NotConfigured", err)
	}
}

// -----------------------------------------------------------------------------
// Determinism + scoping
// -----------------------------------------------------------------------------

// HMAC is deterministic — signing the same message twice with the
// same key returns the same MAC. Locks in that we don't accidentally
// inject any salt or nonce.
func TestSigningAdapter_Sign_Deterministic(t *testing.T) {
	store := &fakeStore{}
	store.putWithSecrets("i", "x",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: []byte("k")},
	)
	a := &signingAdapter{store: store}

	data := []byte("identical bytes")
	a1, err := res1(a.Sign(context.Background(), "x", data))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	a2, err := res1(a.Sign(context.Background(), "x", data))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !hmac.Equal(a1, a2) {
		t.Error("two signs of identical input produced different MACs")
	}
}

func TestSigningAdapter_ScopedByStore(t *testing.T) {
	// Each adapter is bound to its own Store; same name in
	// different stores must produce different signatures.
	storeY := &fakeStore{}
	storeY.putWithSecrets("y", "k",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: []byte("yaml-key")},
	)
	storeJ := &fakeStore{}
	storeJ.putWithSecrets("j", "k",
		SigningKeyMeta{Algorithm: AlgorithmHMACSHA256},
		map[SecretRole][]byte{SecretRoleKey: []byte("json-key")},
	)

	yaml := &signingAdapter{store: storeY}
	json := &signingAdapter{store: storeJ}

	data := []byte("hello")
	sigY, err := res1(yaml.Sign(context.Background(), "k", data))
	if err != nil {
		t.Fatalf("Sign (yaml): %v", err)
	}
	sigJ, err := res1(json.Sign(context.Background(), "k", data))
	if err != nil {
		t.Fatalf("Sign (json): %v", err)
	}
	if hmac.Equal(sigY, sigJ) {
		t.Error("signatures collided across stores — keys leaked")
	}
}
