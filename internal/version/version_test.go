package version

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
)

func TestResolve(t *testing.T) {
	for _, tt := range []struct{ name, describe, module, want string }{
		{"the git describe of a make build wins", "v0.1.0", "v0.0.9", "v0.1.0"},
		{"past a tag and dirty, as describe says", "v0.1.0-12-gabc1234-dirty", "", "v0.1.0-12-gabc1234-dirty"},
		{"go install module@tag reports the tag", "", "v0.1.0", "v0.1.0"},
		{"go's devel placeholder is not a version", "", "(devel)", "devel"},
		{"nothing known", "", "", "devel"},
	} {
		if got := resolve(tt.describe, tt.module); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

// The version command and the --version flag print the same line.
func TestCommandAndFlag(t *testing.T) {
	prev := gitDescribe
	gitDescribe = "v9.9.9"
	t.Cleanup(func() { gitDescribe = prev })
	for _, args := range [][]string{{"version"}, {"--version"}} {
		root := &cobra.Command{Use: "agency", RunE: func(*cobra.Command, []string) error { return nil }}
		Add(root)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil || out.String() != "agency v9.9.9\n" {
			t.Fatalf("%v: out=%q err=%v", args, out.String(), err)
		}
	}
}
