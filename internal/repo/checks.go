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
	s, fromFile, err := r.settingsAt(ctx, commit, branch)
	if err != nil {
		return nil, "", err
	}
	if fromFile && s.DefaultBranch != branch {
		return nil, "", fmt.Errorf("%s says the default branch is %q, but the base is %q", SettingsFile, s.DefaultBranch, branch)
	}
	for _, c := range s.Checks {
		argv, err := splitCheck(c)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", SettingsFile, err)
		}
		checks = append(checks, argv)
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

func splitCheck(c string) ([]string, error) {
	argv := strings.Fields(c)
	switch {
	case len(argv) == 0:
		return nil, errors.New("a check is empty")
	case strings.ContainsAny(c, shellSyntax) || strings.Contains(argv[0], "="):
		return nil, fmt.Errorf("check %q needs a shell, and checks run without one: put it in a script or a make target and name that", c)
	}
	return argv, nil
}
