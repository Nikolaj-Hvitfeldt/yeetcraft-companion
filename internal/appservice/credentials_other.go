//go:build !windows

package appservice

import "github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/config"

type unavailableCredentials struct{}

// SystemCredentials returns the platform credential store. The desktop app
// targets Windows only; elsewhere every call fails closed.
func SystemCredentials() CredentialStore { return unavailableCredentials{} }

func (unavailableCredentials) Load() (config.Secret, bool, error) {
	return "", false, ErrCredentialStoreUnavailable
}
func (unavailableCredentials) Save(config.Secret) error { return ErrCredentialStoreUnavailable }
func (unavailableCredentials) Delete() error            { return ErrCredentialStoreUnavailable }
