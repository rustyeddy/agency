package repo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// checkTargetLine finds a "check" target in a Makefile, "check:" or "check::".
// "check :=", "::=" and ":::=" are assignments, not targets; has_make_check in
// launcher/sdlc_develop.py takes the last two for targets.
var checkTargetLine = regexp.MustCompile(`(?m)^check\s*::?($|[^:=])`)

// shellSyntax is what a shell would read as more than an ordinary character.
const shellSyntax = "\"'\\$`|&;<>()*?[]{}~#!"

// BranchTip returns the commit the checkout has for origin/<branch>.
func (r *Repo) BranchTip(ctx context.Context, branch string) (string, error) {
	return r.branchCommit(ctx, branch)
}

// ChecksAt returns the commands that check the repository, each split into its
// arguments, and the file that named them. Both are read from commit, never the
// working tree: the checks of the settings file, or, if it names none or is
// missing, "make check" when the Makefile has a check target. branch is the
// base branch, which a settings file must name as the default.
//
// Checks run without a shell, so one that needs a shell to mean what it says is
// refused rather than split.
func (r *Repo) ChecksAt(ctx context.Context, commit, branch string) (checks [][]string, source string, err error) {
	s, err := r.baseSettings(ctx, commit, branch)
	if err != nil {
		return nil, "", err
	}
	if checks, err = splitCommands(s.Checks, "check", "checks"); err != nil {
		return nil, "", err
	}
	if len(checks) > 0 {
		return checks, SettingsFile, nil
	}
	// GNU make's own lookup order; only the first Makefile found is used.
	for _, name := range []string{"GNUmakefile", "makefile", "Makefile"} {
		data, found, err := r.blob(ctx, commit, name, 4*maxFileBytes)
		if err != nil {
			return nil, "", err
		}
		if !found {
			continue
		}
		if checkTargetLine.Match(data) {
			return [][]string{{"make", "check"}}, name, nil
		}
		break
	}
	return nil, "", errors.New(`the repository names no checks at the base commit: add a "checks" list to ` + SettingsFile +
		` (for example {"version": 1, "default_branch": "` + branch + `", "checks": ["make test"]}) or a "check" target to the Makefile`)
}

// FormatAt returns the formatting commands of the settings file at commit, each
// split into its arguments as a check is. They are nil, with no error, if there
// is no settings file or it names none; nothing stands in for them. branch is as
// in ChecksAt, and a command that needs a shell is refused as a check is.
func (r *Repo) FormatAt(ctx context.Context, commit, branch string) ([][]string, error) {
	s, err := r.baseSettings(ctx, commit, branch)
	if err != nil {
		return nil, err
	}
	return splitCommands(s.Format, "format command", "format commands")
}

// baseSettings is settingsAt, refusing a settings file that names a default
// branch other than branch.
func (r *Repo) baseSettings(ctx context.Context, commit, branch string) (Settings, error) {
	s, fromFile, err := r.settingsAt(ctx, commit, branch)
	if err != nil {
		return Settings{}, err
	}
	if fromFile && s.DefaultBranch != branch {
		return Settings{}, fmt.Errorf("%s says the default branch is %q, but the base is %q", SettingsFile, s.DefaultBranch, branch)
	}
	return s, nil
}

// splitCommands splits each command of the settings file into its arguments.
// one and many are what an error calls them.
func splitCommands(commands []string, one, many string) ([][]string, error) {
	var out [][]string
	for _, c := range commands {
		argv := strings.Fields(c)
		switch {
		case len(argv) == 0:
			return nil, fmt.Errorf("%s: a %s is empty", SettingsFile, one)
		case strings.ContainsAny(c, shellSyntax) || strings.Contains(argv[0], "="):
			return nil, fmt.Errorf("%s: %s %q needs a shell, and %s run without one: put it in a script or a make target and name that",
				SettingsFile, one, c, many)
		}
		out = append(out, argv)
	}
	return out, nil
}
