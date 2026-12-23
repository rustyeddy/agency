package develop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

const (
	// timeoutGrace is how much later than this package's own timeout podman's
	// --timeout fires. It is the backstop for a kill that never happened.
	timeoutGrace = 30 * time.Second
	killTimeout  = 30 * time.Second
	errExcerpt   = 400
)

// podmanEnvNames are the only variables the podman client receives, when set.
// None of them is passed on to the container.
var podmanEnvNames = []string{"PATH", "HOME", "USER", "LOGNAME", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME",
	"XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS"}

// lookPodman returns the podman executable: path, or "podman" on PATH.
func lookPodman(path, searchPath string) (string, error) {
	if path == "" {
		path = "podman"
	}
	return proc.LookPath(path, searchPath)
}

// containerName is a new random name, by which a container can be killed.
func containerName(prefix string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("container name: %w", err)
	}
	return prefix + hex.EncodeToString(b), nil
}

// podmanRun is the start of every "podman run" argument list: a throwaway
// container from a local image, with a read-only root, the operator's user ID,
// no capabilities, no proxy variables from the host, and resource limits.
func podmanRun(name string, timeout time.Duration) []string {
	seconds := int64((timeout + timeoutGrace + time.Second - 1) / time.Second)
	return []string{"run", "--rm", "--pull=never", "--name", name, "--read-only", "--userns=keep-id",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--http-proxy=false",
		"--pids-limit=512", "--memory=4g", "--cpus=2", "--timeout=" + strconv.FormatInt(seconds, 10)}
}

// volume is the -v argument mounting the host path src at dst. A colon would be
// read as the end of a path, so a path holding one is refused.
func volume(src, dst, mode string) (string, error) {
	for _, p := range []string{src, dst} {
		if !filepath.IsAbs(p) || strings.Contains(p, ":") {
			return "", fmt.Errorf("%q cannot be mounted: it must be an absolute path without a colon", p)
		}
	}
	return src + ":" + dst + ":" + mode, nil
}

// checkImage refuses an image name that podman would read as an option.
func checkImage(image string) error {
	if strings.HasPrefix(image, "-") {
		return fmt.Errorf("invalid image %q", image)
	}
	return nil
}

// worktreeMounts mounts the worktree at its host path, writable, with its .git
// file read-only on top: the host's git reads that file afterwards and would
// obey the git directory, configuration included, that it named.
func worktreeMounts(worktree string) ([]string, error) {
	tree, err := volume(worktree, worktree, "rw")
	if err != nil {
		return nil, err
	}
	dotGit := filepath.Join(worktree, ".git")
	gitFile, err := volume(dotGit, dotGit, "ro")
	if err != nil {
		return nil, err
	}
	return []string{"--workdir", worktree, "-v", tree, "-v", gitFile}, nil
}

// killContainer stops a container whose podman client was killed or gave up:
// the container does not die with its client.
func killContainer(ctx context.Context, podman, name string) error {
	res, err := proc.Run(context.WithoutCancel(ctx), proc.Spec{Path: podman, Args: []string{"kill", name},
		Env: proc.Env(os.Getenv, podmanEnvNames), Limit: 4 << 10, Timeout: killTimeout})
	if err != nil {
		return fmt.Errorf("podman kill %s: %w: %s", name, err, excerpt(string(res.Stderr)))
	}
	return nil
}

// excerpt is the first 400 bytes of s, trimmed.
func excerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > errExcerpt {
		s = strings.ToValidUTF8(s[:errExcerpt], "")
	}
	return s
}

// goCaches returns the host's Go module and build caches as "go env" reports
// them. Each is empty if there is no go or it is not an absolute path, and the
// module cache also if it is not an existing directory.
func goCaches(ctx context.Context) (modCache, buildCache string, err error) {
	exe, err := proc.LookPath("go", os.Getenv("PATH"))
	if err != nil {
		return "", "", nil // No Go on the host, so no caches to share.
	}
	env := proc.Env(os.Getenv, []string{"PATH", "HOME", "GOPATH", "GOMODCACHE", "GOCACHE", "GOENV",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME"})
	// Run outside the worktree, whose go.mod must not choose a toolchain.
	res, err := proc.Run(ctx, proc.Spec{Path: exe, Args: []string{"env", "GOMODCACHE", "GOCACHE"},
		Dir: string(filepath.Separator), Env: append(env, "GOTOOLCHAIN=local"), Limit: 16 << 10, Timeout: time.Minute})
	if err != nil {
		return "", "", fmt.Errorf("go env: %w: %s", err, excerpt(string(res.Stderr)))
	}
	lines := strings.Split(strings.TrimSuffix(string(res.Stdout), "\n"), "\n")
	if len(lines) != 2 {
		return "", "", errors.New("go env: unexpected output")
	}
	for i, p := range lines {
		// The build cache is only compared with, so it need not exist yet.
		if fi, err := os.Stat(p); !filepath.IsAbs(p) || i == 0 && (err != nil || !fi.IsDir()) {
			lines[i] = ""
		}
	}
	return lines[0], lines[1], nil
}
