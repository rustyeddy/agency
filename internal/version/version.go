// Package version is the build a command reports: one version for the whole
// repository, since its commands are built from one commit.
package version

import (
	"fmt"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// gitDescribe is the release this binary was built from, set with
// -ldflags "-X github.com/rustyeddy/agency/internal/version.gitDescribe=..."
// by `make build` from
// `git describe --tags --match 'v[0-9]*.[0-9]*.[0-9]*' --always --dirty`: "v0.1.0"
// at the tag, "v0.1.0-12-gabc1234" past it, "-dirty" with uncommitted changes.
var gitDescribe string

// String is what this binary reports: the tag it was built from, or when it was
// not built through make, the module version Go recorded (a `go install
// github.com/rustyeddy/agency/cmd/agency@vX.Y.Z` reports vX.Y.Z).
func String() string {
	module := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		module = info.Main.Version
	}
	return resolve(gitDescribe, module)
}

// resolve prefers the git-describe string, then the module version, and
// otherwise says it is a development build: "(devel)" is Go's own placeholder
// for a binary with no version.
func resolve(describe, module string) string {
	switch {
	case describe != "":
		return describe
	case module != "" && module != "(devel)":
		return module
	}
	return "devel"
}

// Add gives root a --version flag and a version command, both printing
// "<name> <version>".
func Add(root *cobra.Command) {
	root.Version = String()
	root.SetVersionTemplate(root.Name() + " {{.Version}}\n")
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the version of " + root.Name(),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), root.Name(), String())
			return err
		},
	})
}
