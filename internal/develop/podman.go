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
// is among what is left out, and so is XDG_CONFIG_HOME: podman then reads the
// operator's storage.conf and the like from $HOME/.config alone, where
// checkMountsConf looks.
var podmanEnvNames = []string{"PATH", "HOME", "USER", "LOGNAME", "XDG_RUNTIME_DIR",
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
// added to a container. The hooks directory is one that agency makes and
// requires to be empty.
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

// mountsConfFiles lists the mounts.conf files that rootless podman, run with
// env, may read mounts from. A variable so that tests do not depend on the
// machine's.
var mountsConfFiles = func(env []string) ([]string, error) {
	vars := map[string]string{}
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		vars[name] = value
	}
	// Without HOME podman finds a home directory itself, which this cannot know.
	if !filepath.IsAbs(vars["HOME"]) {
		return nil, errors.New("HOME is not an absolute path, so podman's mounts.conf cannot be found")
	}
	files := []string{"/etc/containers/mounts.conf", "/usr/share/containers/mounts.conf",
		filepath.Join(vars["HOME"], ".config", "containers", "mounts.conf")}
	if config := vars["XDG_CONFIG_HOME"]; config != "" {
		files = append(files, filepath.Join(config, "containers", "mounts.conf"))
	}
	return files, nil
}

// checkMountsConf fails if a mounts.conf could add mounts to a container. No
// containers.conf setting turns those files off.
func checkMountsConf(env []string) error {
	files, err := mountsConfFiles(env)
	if err != nil {
		return err
	}
	for _, f := range files {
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
	hooks string   // The hooks directory containers.conf names.
}

// preStart is checked immediately before every container is started: no
// mounts.conf adds mounts and the hooks directory is empty. A change between
// this and podman reading them is not seen.
func (s podmanSetup) preStart() error {
	if err := checkMountsConf(s.env); err != nil {
		return err
	}
	hooks, err := os.ReadDir(s.hooks)
	if err != nil {
		return fmt.Errorf("podman hooks directory: %w", err)
	}
	if len(hooks) > 0 {
		return fmt.Errorf("podman hooks directory %s is not empty: podman would run its hooks for agency's containers", s.hooks)
	}
	return nil
}

// executable identifies the file at a path, so that a replaced one is told apart.
type executable struct {
	path        string
	dev, ino    uint64
	size, mtime int64
}

// rootlessPodman holds the executables that have reported running rootless.
// Only success is kept.
var rootlessPodman sync.Map

// preparePodman writes agency's podman configuration, runs the preStart checks,
// and refuses a podman that is not rootless. Rootless status is cached per
// executable identity and is not rechecked when Podman's configuration changes.
func preparePodman(ctx context.Context, path string) (podmanSetup, error) {
	s := podmanSetup{path: path}
	base, err := os.UserCacheDir()
	if err != nil {
		return s, fmt.Errorf("podman configuration: %w", err)
	}
	dir, err := privateDir(base, "agency", "podman")
	if err != nil {
		return s, fmt.Errorf("podman configuration: %w", err)
	}
	if s.hooks, err = privateDir(base, "agency", "podman", "hooks.d"); err != nil {
		return s, fmt.Errorf("podman configuration: %w", err)
	}
	conf, hosts := filepath.Join(dir, "containers.conf"), filepath.Join(dir, "hosts")
	for file, content := range map[string]string{conf: fmt.Sprintf(podmanConfig, s.hooks), hosts: hostsFile} {
		if err := writeFile(file, content); err != nil {
			return s, fmt.Errorf("podman configuration: %w", err)
		}
	}
	if s.hosts, err = volume(hosts, "/etc/hosts", "ro"); err != nil {
		return s, err
	}
	s.env = append(proc.Env(os.Getenv, podmanEnvNames), "CONTAINERS_CONF="+conf)
	if err := s.preStart(); err != nil {
		return s, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return s, fmt.Errorf("podman: %w", err)
	}
	key := executable{path: path, size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	key.dev, key.ino = fileID(fi)
	if _, ok := rootlessPodman.Load(key); ok {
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
	rootlessPodman.Store(key, true)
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
//
// --init matters for the verdict. Without it the command is PID 1, and the
// kernel discards a signal PID 1 gets and has no handler for, even from itself:
// a script that ends itself with "kill $$" on failure would run on and exit 0.
func (s podmanSetup) run(name string, timeout time.Duration) []string {
	seconds := int64((timeout + timeoutGrace + time.Second - 1) / time.Second)
	return []string{"run", "--rm", "--init", "--pull=never", "--name", name, "--read-only", "--userns=keep-id",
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
// the container does not die with its client. A container that is already gone
// is no error.
func killContainer(ctx context.Context, podman podmanSetup, name string) error {
	res, err := proc.Run(context.WithoutCancel(ctx), proc.Spec{Path: podman.path, Args: []string{"kill", name},
		Env: podman.env, Limit: 4 << 10, Timeout: killTimeout})
	if err == nil {
		return nil
	}
	// "kill" also fails for a container that has ended and been removed. Only
	// exit status 1 of "container exists" says there is none.
	exists, _ := proc.Run(context.WithoutCancel(ctx), proc.Spec{Path: podman.path,
		Args: []string{"container", "exists", name}, Env: podman.env, Limit: 4 << 10, Timeout: killTimeout})
	if exists.ExitCode == 1 && !exists.TimedOut {
		return nil
	}
	return fmt.Errorf("podman kill %s: %w: %s", name, err, excerpt(string(res.Stderr)))
}

// requireImage fails unless image is in podman's local storage.
func requireImage(ctx context.Context, podman podmanSetup, image string) error {
	res, err := proc.Run(ctx, proc.Spec{Path: podman.path, Args: []string{"image", "exists", image},
		Env: podman.env, Limit: 4 << 10, Timeout: killTimeout})
	switch {
	case err == nil:
		return nil
	case res.ExitCode == 1 && !res.TimedOut && ctx.Err() == nil:
		return fmt.Errorf("image %q is not in podman's local storage (it is never pulled)", image)
	}
	return fmt.Errorf("podman image exists %q: %w: %s", image, err, excerpt(string(res.Stderr)))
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
