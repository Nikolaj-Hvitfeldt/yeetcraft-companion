//go:build windows

package appservice

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// The real Windows Credential Manager store, under a throwaway target so the
// user's own key is never touched.
func TestWindowsCredentialsRoundTrip(t *testing.T) {
	store := WindowsCredentials{Target: fmt.Sprintf("YeetcraftCompanion/test-%d-%d", os.Getpid(), time.Now().UnixNano())}
	t.Cleanup(func() { store.Delete() })
	if err := store.Save(testKey); err != nil {
		t.Skipf("Credential Manager unavailable here: %v", err)
	}
	if err := store.Delete(); err != nil {
		t.Fatal(err)
	}
	testCredentialStore(t, store)
}
