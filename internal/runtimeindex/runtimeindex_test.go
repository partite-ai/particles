package runtimeindex

import (
	"encoding/json"
	"strings"
	"testing"
)

func sign(t *testing.T, index []byte, keys ...*PrivateKey) []byte {
	t.Helper()
	var s Signatures
	for _, k := range keys {
		sig, err := Sign(index, k)
		if err != nil {
			t.Fatal(err)
		}
		s.Signatures = append(s.Signatures, sig)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSignVerify(t *testing.T) {
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := GenerateKey()
	index := []byte(`{"serial":1,"runtimes":[]}`)
	sigs := sign(t, index, k)

	if err := Verify(index, sigs, []*PublicKey{k.Public()}); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := Verify(index, sigs, []*PublicKey{other.Public()}); err == nil {
		t.Error("verified with an untrusted key")
	}
	if err := Verify([]byte(`{"serial":2,"runtimes":[]}`), sigs, []*PublicKey{k.Public()}); err == nil {
		t.Error("verified a modified index")
	}
	if err := Verify(index, sigs, nil); err == nil {
		t.Error("verified with no trusted keys")
	}
	// Signed by two keys (rotation): either one is enough.
	both := sign(t, index, other, k)
	if err := Verify(index, both, []*PublicKey{k.Public()}); err != nil {
		t.Errorf("Verify with a second signature: %v", err)
	}
}

// Both halves of the hybrid signature must verify.
func TestVerifyNeedsBothSignatures(t *testing.T) {
	k, _ := GenerateKey()
	other, _ := GenerateKey()
	index := []byte(`{"serial":1,"runtimes":[]}`)
	good, _ := Sign(index, k)
	forged, _ := Sign(index, other)
	trusted := []*PublicKey{k.Public()}

	for name, sig := range map[string]Signature{
		"ML-DSA half from another key":  {KeyID: good.KeyID, MLDSA65: forged.MLDSA65, Ed25519: good.Ed25519},
		"Ed25519 half from another key": {KeyID: good.KeyID, MLDSA65: good.MLDSA65, Ed25519: forged.Ed25519},
		"no ML-DSA signature":           {KeyID: good.KeyID, Ed25519: good.Ed25519},
		"no Ed25519 signature":          {KeyID: good.KeyID, MLDSA65: good.MLDSA65},
	} {
		b, _ := json.Marshal(Signatures{Signatures: []Signature{sig}})
		if err := Verify(index, b, trusted); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
}

func TestKeyEncoding(t *testing.T) {
	k, _ := GenerateKey()
	k2, err := ParsePrivateKey(k.String())
	if err != nil {
		t.Fatal(err)
	}
	if k2.Public().String() != k.Public().String() {
		t.Error("private key did not round-trip")
	}
	pub, err := ParsePublicKey(k.Public().String())
	if err != nil {
		t.Fatal(err)
	}
	if pub.ID() != k.Public().ID() {
		t.Error("public key did not round-trip")
	}
	if !strings.HasPrefix(k.Public().String(), keyPrefix) {
		t.Errorf("public key %q lacks its prefix", k.Public().String()[:30])
	}
	if _, err := ParsePublicKey(k.String()); err == nil {
		t.Error("parsed a private key as a public key")
	}
}
