package develop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

// podmanEnvNames are the only variables of the host the podman client receives,
// when set. None of them is passed on to the container. CONTAINERS_CONF_OVERRIDE
// is among what is left out.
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

// podmanConfig is all the containers.conf that agency's podman reads: nothing
// added to a container. The hooks directory is one that agency keeps empty.
const podmanConfig = `[containers]
volumes = []
mounts = []
devices = []
env = []
env_host = false
annotations = []

[engine]
env = []
hooks_dir = [%q]
`

// hostsFile is every container's /etc/hosts. Without it --no-hosts would leave
// none, and "localhost" would not resolve.
const hostsFile = "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n"

// mountsConfFiles lists the mounts.conf files rootless podman reads mounts from.
// A variable so that tests do not depend on the machine's.
var mountsConfFiles = func() []string {
	files := []string{"/etc/containers/mounts.conf", "/usr/share/containers/mounts.conf"}
	if home := os.Getenv("HOME"); home != "" {
		files = append(files, filepath.Join(home, ".config", "containers", "mounts.conf"))
	}
	return files
}

// checkMountsConf fails if a mounts.conf could add mounts to a container. No
// containers.conf setting turns those files off.
func checkMountsConf() error {
	for _, f := range mountsConfFiles() {
		fi, err := os.Stat(f)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("cannot tell whether %s adds mounts: %w", f, err)
		case !fi.Mode().IsRegular() || fi.Size() > 0:
			return fmt.Errorf("%s is not empty: podman would add its mounts to agency's containers", f)
		}
	}
	return nil
}

// podmanSetup is how agency runs one podman executable.
type podmanSetup struct {
	path  string
	env   []string // Of the podman client, CONTAINERS_CONF included.
	hosts string   // The -v argument for /etc/hosts.
}

// rootlessPodman holds the paths of the executables that have reported running
// rootless. Only success is kept.
var rootlessPodman sync.Map

// preparePodman checks the host's mounts.conf files (every time), writes
// agency's podman configuration, and refuses a podman that is not rootless.
func preparePodman(ctx context.Context, path string) (podmanSetup, error) {
	s := podmanSetup{path: path}
	if err := checkMountsConf(); err != nil {
		return s, err
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return s, fmt.Errorf("podman configuration: %w", err)
	}
	dir, err := privateDir(base, "agency", "podman")
	if err != nil {
		return s, fmt.Errorf("podman configuration: %w", err)
	}
	hooks, err := privateDir(base, "agency", "podman", "hooks.d")
	if err != nil {
		return s, fmt.Errorf("podman configuration: %w", err)
	}
	conf, hosts := filepath.Join(dir, "containers.conf"), filepath.Join(dir, "hosts")
	for file, content := range map[string]string{conf: fmt.Sprintf(podmanConfig, hooks), hosts: hostsFile} {
		if err := writeFile(file, content); err != nil {
			return s, fmt.Errorf("podman configuration: %w", err)
		}
	}
	if s.hosts, err = volume(hosts, "/etc/hosts", "ro"); err != nil {
		return s, err
	}
	s.env = append(proc.Env(os.Getenv, podmanEnvNames), "CONTAINERS_CONF="+conf)
	if _, ok := rootlessPodman.Load(path); ok {
		return s, nil
	}
	res, err := proc.Run(ctx, proc.Spec{Path: path, Args: []string{"info", "--format", "json"},
		Env: s.env, Limit: 1 << 20, Timeout: killTimeout})
	if err != nil {
		return s, fmt.Errorf("podman info: %w: %s", err, excerpt(string(res.Stderr)))
	}
	var info struct {
		Host struct {
			Security struct {
				Rootless bool `json:"rootless"`
			} `json:"security"`
		} `json:"host"`
	}
	if err := json.Unmarshal(res.Stdout, &info); err != nil {
		return s, fmt.Errorf("podman info: %w", err)
	}
	if !info.Host.Security.Rootless {
		return s, errors.New("podman does not report running rootless; refusing to run containers")
	}
	rootlessPodman.Store(path, true)
	return s, nil
}

// writeFile replaces path with content, so that a container being started never
// sees part of it. It is readable by all, as a container's user may differ.
func writeFile(path, content string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // Nothing to remove once renamed.
	_, werr := f.WriteString(content)
	if err := errors.Join(werr, f.Chmod(0o644), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// run is the start of every "podman run" argument list: a throwaway container
// from a local image, with a read-only root, the operator's user ID, no
// capabilities, no proxy variables or hosts entries from the host, and resource
// limits.
func (s podmanSetup) run(name string, timeout time.Duration) []string {
	seconds := int64((timeout + timeoutGrace + time.Second - 1) / time.Second)
	return []string{"run", "--rm", "--pull=never", "--name", name, "--read-only", "--userns=keep-id",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--http-proxy=false",
		"--pids-limit=512", "--memory=4g", "--cpus=2", "--timeout=" + strconv.FormatInt(seconds, 10),
		"--no-hosts", "-v", s.hosts}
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
func killContainer(ctx context.Context, podman podmanSetup, name string) error {
	res, err := proc.Run(context.WithoutCancel(ctx), proc.Spec{Path: podman.path, Args: []string{"kill", name},
		Env: podman.env, Limit: 4 << 10, Timeout: killTimeout})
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
