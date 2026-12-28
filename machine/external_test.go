package machine_test

import (
	"bytes"
	"os"
	"os/exec"
	"testing"
)

// TestExampleModule builds and runs the example, a separate module that imports
// the public packages. The root ./... patterns skip nested modules.
func TestExampleModule(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = "../examples/state-machine"
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go run: %v\n%s", err, stderr.String())
	}
	const want = "draft -> review: notify\nreview -> approved: archive\napproved at revision 2\n"
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q\nstderr:\n%s", got, want, stderr.String())
	}
}
