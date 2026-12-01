package appservice

import (
	"errors"
	"sync"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"
)

// CredentialTarget names the companion key in Windows Credential Manager
// (Control Panel → Credential Manager → Windows Credentials → Generic).
const CredentialTarget = "YeetcraftCompanion/companion-api-key"

// ErrCredentialStoreUnavailable is returned where no OS credential store is
// implemented (non-Windows builds).
var ErrCredentialStoreUnavailable = errors.New("no credential store on this platform")

// CredentialStore keeps the companion key outside config files and logs.
type CredentialStore interface {
	// Load returns the stored key; ok is false when none is stored.
	Load() (key config.Secret, ok bool, err error)
	Save(key config.Secret) error
	// Delete removes the key; deleting a missing key is not an error.
	Delete() error
}

// MemoryCredentials is an in-memory CredentialStore for tests.
type MemoryCredentials struct {
	mu  sync.Mutex
	key config.Secret
	set bool
	// Err, when set, is returned by every call.
	Err error
}

// Load implements CredentialStore.
func (m *MemoryCredentials) Load() (config.Secret, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return "", false, m.Err
	}
	return m.key, m.set, nil
}

// Save implements CredentialStore.
func (m *MemoryCredentials) Save(key config.Secret) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.key, m.set = key, true
	return nil
}

// Delete implements CredentialStore.
func (m *MemoryCredentials) Delete() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.key, m.set = "", false
	return nil
}
