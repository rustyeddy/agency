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
// it names github.com/repo, both as stored in the configuration and after git's
// url.<base>.insteadOf rewrites. pushurl and pushInsteadOf are not checked. Its
// errors never carry a URL, which may hold credentials.
func checkOrigin(ctx context.Context, root, repo string) error {
	stored, err := configOutput(ctx, root, "--null", "--get-all", "remote.origin.url")
	values := strings.Split(strings.TrimSuffix(stored, "\x00"), "\x00")
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err != nil || stored == "":
		err = errors.New("it has no readable origin remote")
	case len(values) != 1:
		err = errors.New("its origin has more than one URL")
	case !isGitHubRepo(values[0], repo):
		err = errors.New("its origin is a different repository or not a GitHub URL")
	default:
		// The stored URL may be rewritten to somewhere else when used.
		res, uerr := runGit(ctx, root, nil, "remote", "get-url", "--all", "origin")
		used, ok := oneLine(string(res.Stdout))
		switch {
		case ctx.Err() != nil:
			err = ctx.Err()
		case uerr != nil || res.StdoutTruncated || !ok:
			err = errors.New("it has no readable origin remote")
		case !isGitHubRepo(used, repo):
			err = errors.New("its origin is rewritten to a different repository or not a GitHub URL")
		}
	}
	if err != nil {
		return fmt.Errorf("checkout is not a clone of github.com/%s: %w", repo, err)
	}
	return nil
}

// oneLine returns out without its single trailing newline. It fails if nothing
// is left or another newline is: nothing else is trimmed, as any other
// character is part of the URL.
func oneLine(out string) (string, bool) {
	line := strings.TrimSuffix(out, "\n")
	return line, line != "" && !strings.Contains(line, "\n")
}

// isGitHubRepo reports whether the remote URL raw names repo (OWNER/NAME) on
// github.com, ignoring case. Only three forms are accepted: an https URL, an
// ssh URL, and the scp-like [user@]github.com:OWNER/NAME, whose path has no
// leading slash. Every other scheme,
// an explicit port (the default one included), a query and a fragment are
// refused, as are extra slashes and percent-encoding in the path.
func isGitHubRepo(raw, repo string) bool {
	if strings.ContainsAny(raw, "?#") {
		return false
	}
	var host, path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "ssh") {
			return false
		}
		// Host keeps any port, so one never matches; the path stays encoded.
		host, path = u.Host, u.EscapedPath()
	} else if m := scpLike.FindStringSubmatch(raw); m != nil && !strings.HasPrefix(m[2], "/") {
		host, path = m[1], m[2]
	}
	// One slash at each end at most; any other leaves a mismatch with repo.
	path = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), ".git")
	return strings.EqualFold(host, "github.com") && strings.EqualFold(path, repo)
}
