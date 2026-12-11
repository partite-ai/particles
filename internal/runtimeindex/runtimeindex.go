// Package runtimeindex is the signed index of downloadable language
// runtimes: its format, and the hybrid signatures that vouch for it.
//
// The index lists runtime builds (python/3.14 build 2, …), each an
// archive at a URL with its sha256. The index is signed; the archives
// are trusted through their hashes in it.
//
// Signatures are hybrid: each signing key is a pair of an ML-DSA-65
// (FIPS 204) key and an Ed25519 key, and an index is accepted only when
// both of a trusted pair's signatures verify. Forging one means
// breaking both schemes, so a cryptanalytic break of either one — or a
// bug in either implementation — doesn't let anyone else publish a
// runtime.
package runtimeindex

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Index is the list of published runtime builds.
type Index struct {
	// Serial increases with every published index. A client refuses an
	// index with a lower serial than one it has accepted, so an old
	// (validly signed) index can't be replayed to hide a newer build.
	Serial   uint64    `json:"serial"`
	Issued   time.Time `json:"issued"`
	Runtimes []Entry   `json:"runtimes"`
}

// Entry is one runtime build.
type Entry struct {
	Kind    string `json:"kind"`    // "python", "js"
	Version string `json:"version"` // "3.14"
	Build   int    `json:"build"`   // increases with every rebuild of Kind/Version
	// HostAPI is the host contract the build was made for: the
	// particle:runtime interface, the WASI version, the engine layout.
	// A host only uses builds made for its own HostAPI.
	HostAPI int    `json:"hostApi"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"` // hex
	Size    int64  `json:"size"`
}

// Context separates these signatures from any other use of the keys.
const Context = "particle-runtime-index-v1"

const (
	keyPrefix  = "particle-runtime-key-v1:"
	seedPrefix = "particle-runtime-signing-key-v1:"
)

var mldsaParams = mldsa.MLDSA65()

// PublicKey is a hybrid verification key.
type PublicKey struct {
	mldsa   *mldsa.PublicKey
	ed25519 ed25519.PublicKey
}

// PrivateKey is a hybrid signing key.
type PrivateKey struct {
	mldsa   *mldsa.PrivateKey
	ed25519 ed25519.PrivateKey
}

// GenerateKey makes a new signing key.
func GenerateKey() (*PrivateKey, error) {
	m, err := mldsa.GenerateKey(mldsaParams)
	if err != nil {
		return nil, err
	}
	_, e, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &PrivateKey{mldsa: m, ed25519: e}, nil
}

// Public returns the verification key.
func (k *PrivateKey) Public() *PublicKey {
	return &PublicKey{mldsa: k.mldsa.PublicKey(), ed25519: k.ed25519.Public().(ed25519.PublicKey)}
}

// String encodes the private key: both seeds. Keep it secret.
func (k *PrivateKey) String() string {
	return seedPrefix + base64.StdEncoding.EncodeToString(append(k.mldsa.Bytes(), k.ed25519.Seed()...))
}

// ParsePrivateKey decodes [PrivateKey.String].
func ParsePrivateKey(s string) (*PrivateKey, error) {
	b, err := decode(s, seedPrefix)
	if err != nil {
		return nil, err
	}
	if len(b) != mldsa.PrivateKeySize+ed25519.SeedSize {
		return nil, fmt.Errorf("runtimeindex: private key is %d bytes, want %d", len(b), mldsa.PrivateKeySize+ed25519.SeedSize)
	}
	m, err := mldsa.NewPrivateKey(mldsaParams, b[:mldsa.PrivateKeySize])
	if err != nil {
		return nil, err
	}
	return &PrivateKey{mldsa: m, ed25519: ed25519.NewKeyFromSeed(b[mldsa.PrivateKeySize:])}, nil
}

// String encodes the public key: the ML-DSA-65 key, then the Ed25519 key.
func (k *PublicKey) String() string {
	return keyPrefix + base64.StdEncoding.EncodeToString(append(k.mldsa.Bytes(), k.ed25519...))
}

// ID is a short fingerprint of the key, naming it in signatures.
func (k *PublicKey) ID() string {
	sum := sha256.Sum256([]byte(k.String()))
	return hex.EncodeToString(sum[:8])
}

// ParsePublicKey decodes [PublicKey.String].
func ParsePublicKey(s string) (*PublicKey, error) {
	b, err := decode(s, keyPrefix)
	if err != nil {
		return nil, err
	}
	n := len(b) - ed25519.PublicKeySize
	if n <= 0 {
		return nil, errors.New("runtimeindex: public key too short")
	}
	m, err := mldsa.NewPublicKey(mldsaParams, b[:n])
	if err != nil {
		return nil, fmt.Errorf("runtimeindex: ML-DSA key: %w", err)
	}
	return &PublicKey{mldsa: m, ed25519: ed25519.PublicKey(b[n:])}, nil
}

func decode(s, prefix string) ([]byte, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), prefix)
	if !ok {
		return nil, fmt.Errorf("runtimeindex: key does not start with %q", prefix)
	}
	return base64.StdEncoding.DecodeString(rest)
}

// Signatures is the detached signature file published next to the
// index: one hybrid signature per signing key, so keys can be rotated
// by signing with the old and the new one for a while.
type Signatures struct {
	Signatures []Signature `json:"signatures"`
}

// Signature is one key's hybrid signature over the index bytes.
type Signature struct {
	KeyID   string `json:"keyId"`
	MLDSA65 []byte `json:"mldsa65"`
	Ed25519 []byte `json:"ed25519"`
}

// Sign signs index (the exact bytes to be published) with k.
func Sign(index []byte, k *PrivateKey) (Signature, error) {
	m, err := k.mldsa.Sign(rand.Reader, index, &mldsa.Options{Context: Context})
	if err != nil {
		return Signature{}, err
	}
	e, err := k.ed25519.Sign(nil, index, &ed25519.Options{Context: Context})
	if err != nil {
		return Signature{}, err
	}
	return Signature{KeyID: k.Public().ID(), MLDSA65: m, Ed25519: e}, nil
}

// Verify checks that sigs (a [Signatures] file) holds a valid hybrid
// signature over index by one of trusted: both its ML-DSA-65 and its
// Ed25519 signature must verify.
func Verify(index, sigs []byte, trusted []*PublicKey) error {
	if len(trusted) == 0 {
		return errors.New("runtimeindex: no trusted keys")
	}
	var s Signatures
	if err := json.Unmarshal(sigs, &s); err != nil {
		return fmt.Errorf("runtimeindex: signatures: %w", err)
	}
	for _, sig := range s.Signatures {
		for _, k := range trusted {
			if k.ID() != sig.KeyID {
				continue
			}
			if err := mldsa.Verify(k.mldsa, index, sig.MLDSA65, &mldsa.Options{Context: Context}); err != nil {
				return fmt.Errorf("runtimeindex: key %s: ML-DSA-65 signature: %w", sig.KeyID, err)
			}
			if err := ed25519.VerifyWithOptions(k.ed25519, index, sig.Ed25519, &ed25519.Options{Context: Context}); err != nil {
				return fmt.Errorf("runtimeindex: key %s: Ed25519 signature: %w", sig.KeyID, err)
			}
			return nil
		}
	}
	return errors.New("runtimeindex: not signed by a trusted key")
}

// Parse decodes index bytes. Verify them first.
func Parse(b []byte) (*Index, error) {
	var ix Index
	if err := json.Unmarshal(b, &ix); err != nil {
		return nil, fmt.Errorf("runtimeindex: %w", err)
	}
	for _, e := range ix.Runtimes {
		if e.Kind == "" || e.Version == "" || e.Build <= 0 || e.URL == "" || len(e.SHA256) != 64 {
			return nil, fmt.Errorf("runtimeindex: incomplete entry %s/%s build %d", e.Kind, e.Version, e.Build)
		}
	}
	return &ix, nil
}
