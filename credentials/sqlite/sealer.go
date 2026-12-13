package sqlite

import "errors"

// Sealer is the encryption layer the [Store] applies to secret
// blobs before writing them to disk and inverts on read.
//
// Implementations must be safe for concurrent use — the Store may
// call Seal / Open from any goroutine.
type Sealer interface {
	// Seal returns the encrypted form of plaintext. The result
	// embeds whatever framing (nonce, version byte, …) the
	// implementation needs to invert with Open.
	Seal(plaintext []byte) ([]byte, error)

	// Open returns the plaintext for ciphertext, or an error if
	// the ciphertext is malformed, truncated, or fails
	// authentication.
	Open(ciphertext []byte) ([]byte, error)
}

// maxSecretSize is the largest secret the sealers here store: far more
// than any credential needs, and small enough that adding a sealer's
// overhead to it can't overflow an allocation's size.
const maxSecretSize = 16 << 20

// errSecretTooLarge is returned by Seal for a secret over maxSecretSize.
var errSecretTooLarge = errors.New("credentials/sqlite: secret is larger than 16 MiB")

func checkSecretSize(plaintext []byte) error {
	if len(plaintext) > maxSecretSize {
		return errSecretTooLarge
	}
	return nil
}
