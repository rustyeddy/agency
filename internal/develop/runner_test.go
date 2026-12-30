package develop

import "testing"

// NewTestRounds makes the durable round runner that keeps its rounds in dir. It
// is set by package develop_test, as the workflow imports this package.
var NewTestRounds func(dir string) RoundRunner

// testRunner is a durable round runner with a store of its own.
func testRunner(t *testing.T) RoundRunner {
	t.Helper()
	return NewTestRounds(t.TempDir())
}
