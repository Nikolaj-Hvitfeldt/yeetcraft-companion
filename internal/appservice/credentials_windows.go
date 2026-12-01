//go:build windows

package appservice

import (
	"errors"
	"fmt"

	"github.com/danieljoos/wincred"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
)

// WindowsCredentials stores the key as a generic credential in Windows
// Credential Manager, persisted for this user on this computer (not roamed).
// Windows protects the blob with the user's logon credentials (DPAPI).
type WindowsCredentials struct {
	Target string
}

// SystemCredentials returns the platform credential store.
func SystemCredentials() CredentialStore {
	return WindowsCredentials{Target: CredentialTarget}
}

// Load implements CredentialStore.
func (w WindowsCredentials) Load() (config.Secret, bool, error) {
	cred, err := wincred.GetGenericCredential(w.Target)
	if errors.Is(err, wincred.ErrElementNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read credential: %w", err)
	}
	return config.Secret(string(cred.CredentialBlob)), true, nil
}

// Save implements CredentialStore.
func (w WindowsCredentials) Save(key config.Secret) error {
	cred := wincred.NewGenericCredential(w.Target)
	cred.UserName = "companion"
	cred.Comment = "Yeetcraft Companion ingest key"
	cred.Persist = wincred.PersistLocalMachine
	cred.CredentialBlob = []byte(key.Reveal())
	if err := cred.Write(); err != nil {
		return fmt.Errorf("write credential: %w", err)
	}
	return nil
}

// Delete implements CredentialStore.
func (w WindowsCredentials) Delete() error {
	cred, err := wincred.GetGenericCredential(w.Target)
	if errors.Is(err, wincred.ErrElementNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read credential: %w", err)
	}
	if err := cred.Delete(); err != nil && !errors.Is(err, wincred.ErrElementNotFound) {
		return fmt.Errorf("delete credential: %w", err)
	}
	return nil
}
