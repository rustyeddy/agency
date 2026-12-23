package develop

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var scpLike = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):(.+)$`)

// checkOrigin fails unless the checkout at root has exactly one origin URL and
// it names github.com/repo. Its errors never carry the URL, which may hold
// credentials.
func checkOrigin(ctx context.Context, root, repo string) error {
	out, err := git(ctx, root, "remote", "get-url", "--all", "origin")
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err != nil:
		err = errors.New("it has no readable origin remote")
	case strings.Contains(out, "\n"):
		err = errors.New("its origin has more than one URL")
	case !isGitHubRepo(out, repo):
		err = errors.New("its origin is a different repository or not a GitHub URL")
	}
	if err != nil {
		return fmt.Errorf("checkout is not a clone of github.com/%s: %w", repo, err)
	}
	return nil
}

// isGitHubRepo reports whether the remote URL raw, in URL or scp-like SSH form,
// names repo (OWNER/NAME) on github.com, ignoring case. It reads URLs as
// internal/repo's NormalizeRemote does; that package is not imported because it
// brings an external module with it.
func isGitHubRepo(raw, repo string) bool {
	var host, path string
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		host, path = u.Hostname(), u.Path
	} else if m := scpLike.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		host, path = m[1], m[2]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	return strings.EqualFold(host, "github.com") && strings.EqualFold(path, repo)
}
