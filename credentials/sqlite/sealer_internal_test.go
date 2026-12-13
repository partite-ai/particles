package sqlite

import (
	"errors"
	"testing"
)

func TestSealersRejectOversizedSecrets(t *testing.T) {
	big := make([]byte, maxSecretSize+1)
	if _, err := (PlaintextSealer{}).Seal(big); !errors.Is(err, errSecretTooLarge) {
		t.Errorf("PlaintextSealer.Seal: %v, want errSecretTooLarge", err)
	}
	if _, err := (&KeyringSealer{}).Seal(big); !errors.Is(err, errSecretTooLarge) {
		t.Errorf("KeyringSealer.Seal: %v, want errSecretTooLarge", err)
	}
	if _, err := (PlaintextSealer{}).Seal(big[:maxSecretSize]); err != nil {
		t.Errorf("PlaintextSealer.Seal at the limit: %v", err)
	}
}
