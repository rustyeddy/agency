package develop

import (
	"os"
	"testing"
)

var realMountsConfFiles = mountsConfFiles

// No test uses the operator's cache directory, and unless real Podman is asked
// for, none depends on the machine's mounts.conf files.
func TestMain(m *testing.M) {
	cache, err := os.MkdirTemp("", "agency-test-cache-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CACHE_HOME", cache); err != nil {
		panic(err)
	}
	if os.Getenv("AGENCY_PODMAN_TESTS") != "1" && os.Getenv("AGENCY_LIVE_CLAUDE") != "1" {
		mountsConfFiles = func([]string) ([]string, error) { return nil, nil }
	}
	code := m.Run()
	_ = os.RemoveAll(cache)
	os.Exit(code)
}
