//go:build windows

package appservice

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// registryLogsDirs reads the retail install path the Blizzard installer
// records. Missing keys are normal (portable installs, other launchers).
func registryLogsDirs() []string {
	var out []string
	for _, path := range []string{
		`SOFTWARE\WOW6432Node\Blizzard Entertainment\World of Warcraft`,
		`SOFTWARE\Blizzard Entertainment\World of Warcraft`,
	} {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		install, _, err := k.GetStringValue("InstallPath")
		k.Close()
		if err != nil || strings.TrimSpace(install) == "" {
			continue
		}
		install = filepath.Clean(install)
		if strings.EqualFold(filepath.Base(install), "_retail_") {
			out = append(out, filepath.Join(install, "Logs"))
		} else {
			out = append(out, filepath.Join(install, "_retail_", "Logs"))
		}
	}
	return out
}
