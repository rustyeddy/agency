package engine_test

import (
	"bytes"
	"os"
	"os/exec"
	"testing"
)

// The root ./... patterns skip nested modules, so this test is what builds the
// example and checks that another module can use the package.
func TestExternalModule(t *testing.T) {
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = "../examples/state-machine"
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go run: %v\n%s", err, stderr.String())
	}
	want := "draft -> review: notify\nreview -> approved: archive\napproved at revision 2\n"
	if got := stdout.String(); got != want {
		t.Fatalf("output = %q, want %q\n%s", got, want, stderr.String())
	}
}

// TestGardenerExample runs the tests and the program of the Gardener example,
// another nested module.
func TestGardenerExample(t *testing.T) {
	run := func(args ...string) (string, string) {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = "../examples/gardener"
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v\nstdout:\n%s\nstderr:\n%s", cmd, err, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}

	run("test", "-race", "-count=1", "./...")

	want := "normal cycle alerts: 0\nineffective cycle alerts: 1\n"
	if got, stderr := run("run", "."); got != want {
		t.Fatalf("go run . output = %q, want %q\nstderr:\n%s", got, want, stderr)
	}
}
