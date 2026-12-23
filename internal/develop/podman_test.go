package develop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

// fakePodman records the arguments of each "run" and "kill", and the standard
// input of a run, in the returned directory, then does body. A run of
// `auth status` is recorded as "auth" instead, and reports a subscription login.
func fakePodman(t *testing.T, body string) (path, seen string) {
	t.Helper()
	seen = t.TempDir()
	return script(t, `env > '`+seen+`'/env-"$1"
if [ "$1" = info ]; then echo x >> '`+seen+`/infos'; echo '{"host":{"security":{"rootless":true}}}'; exit 0; fi
printf '%s\n' "$@" > '`+seen+`'/"$1"
[ "$1" = run ] || exit 0
case "$*" in *"auth status --json") mv '`+seen+`/run' '`+seen+`/auth'; `+authReply+`; exit 0;; esac
cat > '`+seen+`/stdin'
`+body), seen
}

// recorded returns the recorded argument list, with the random container name
// checked and replaced by NAME.
func recorded(t *testing.T, seen, prefix string) (args []string, name string) {
	t.Helper()
	return recordedAs(t, seen, "run", prefix)
}

func recordedAs(t *testing.T, seen, file, prefix string) (args []string, name string) {
	t.Helper()
	args = strings.Split(strings.TrimSuffix(read(t, filepath.Join(seen, file)), "\n"), "\n")
	i := slices.Index(args, "--name") + 1
	if i == 0 || !regexp.MustCompile("^"+prefix+"[0-9a-f]{16}$").MatchString(args[i]) {
		t.Fatalf("no container name in %q", args)
	}
	name, args[i] = args[i], "NAME"
	return args, name
}

func assertArgs(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("podman arguments:\n got %q\nwant %q", got, want)
	}
}

// agencyCache is where agency keeps its files under the current XDG_CACHE_HOME.
func agencyCache(t *testing.T) string {
	t.Helper()
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(realPath(t, base), "agency")
}

// runFlags is what every "podman run" starts with.
func runFlags(t *testing.T, seconds string) []string {
	t.Helper()
	return []string{"run", "--rm", "--init", "--pull=never", "--name", "NAME", "--read-only", "--userns=keep-id",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--http-proxy=false",
		"--pids-limit=512", "--memory=4g", "--cpus=2", "--timeout=" + seconds,
		"--no-hosts", "-v", filepath.Join(agencyCache(t), "podman", "hosts") + ":/etc/hosts:ro"}
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunChecksContainerArguments(t *testing.T) {
	checkout, dir := fakeWorktree(t)
	mod, cache := realPath(t, t.TempDir()), realPath(t, t.TempDir())
	t.Setenv("GOMODCACHE", mod)
	t.Setenv("GOCACHE", cache)
	userCache := realPath(t, t.TempDir())
	t.Setenv("XDG_CACHE_HOME", userCache)
	dedicated := filepath.Join(userCache, "agency", "check-gocache")
	t.Setenv("GH_TOKEN", "secret")
	podman, seen := fakePodman(t, "echo out; echo err >&2")

	got, err := RunChecks(context.Background(), dir, []Check{check("go", "test", "./...", "a b;c")},
		CheckOptions{Image: "example/image", PodmanPath: podman})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ExitCode != 0 || got[0].StdoutTail != "out\n" || got[0].StderrTail != "err\n" {
		t.Errorf("results = %+v", got)
	}
	tree, common := realPath(t, dir), filepath.Join(realPath(t, checkout), ".git")
	args, _ := recorded(t, seen, "agency-check-")
	assertArgs(t, args, append(runFlags(t, "630"), "--network=none", "--tmpfs", "/tmp",
		"--workdir", tree, "-v", tree+":"+tree+":rw", "-v", tree+"/.git:"+tree+"/.git:ro",
		"-v", common+":"+common+":ro", "-v", mod+":"+mod+":ro", "-v", dedicated+":/var/cache/agency/go-build:rw",
		"--env", "HOME=/tmp", "--env", "GOPROXY=off", "--env", "GOTOOLCHAIN=local", "--env", "GOFLAGS=-mod=readonly",
		"--env", "PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"--env", "GOMODCACHE="+mod, "--env", "GOCACHE=/var/cache/agency/go-build",
		"example/image", "go", "test", "./...", "a b;c"))
	if runtime.GOOS == "linux" {
		if fi, err := os.Stat(dedicated); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("dedicated cache: %v, %v", fi, err)
		}
	}
	if strings.Contains(read(t, filepath.Join(seen, "run")), cache) {
		t.Error("the host GOCACHE is mentioned")
	}
}

func TestRunChecksContainerGoCache(t *testing.T) {
	_, dir := fakeWorktree(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := filepath.Join(agencyCache(t), "check-gocache")
	host := filepath.Join(root, "x", "host")
	t.Setenv("GOCACHE", filepath.Join(t.TempDir(), "elsewhere"))
	t.Setenv("GOMODCACHE", filepath.Join(root, "none"))
	podman, seen := fakePodman(t, "")
	run := func(cache string) error {
		_, err := RunChecks(context.Background(), dir, []Check{check("true")},
			CheckOptions{Image: "i", PodmanPath: podman, GoCache: cache})
		return err
	}
	if err := run(""); err != nil {
		t.Fatalf("the default: %v", err)
	}
	if args := read(t, filepath.Join(seen, "run")); !strings.Contains(args, "\n"+root+":/var/cache/agency/go-build:rw\n") {
		t.Errorf("the default is not mounted:\n%s", args)
	}
	if err := os.Remove(filepath.Join(seen, "run")); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GOCACHE", host)           // Not made yet.
	private := realPath(t, t.TempDir()) // Like ~/.ssh.
	mkdir := func(p string, mode os.FileMode) string {
		t.Helper()
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	symlink := func(to, p string) string {
		t.Helper()
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	open := mkdir(filepath.Join(root, "open"), 0o770)
	file := filepath.Join(root, "file")
	write(t, file, "", 0o600)
	cases := map[string]string{
		"relative":             "cache",
		"outside the root":     private,
		"dot-dot out":          root + "/../../x",
		"a link out":           symlink(private, filepath.Join(root, "out")),
		"below a link out":     filepath.Join(root, "out", "sub"),
		"a link inside":        symlink(mkdir(filepath.Join(root, "real"), 0o700), filepath.Join(root, "in")),
		"a link from outside":  symlink(root, filepath.Join(t.TempDir(), "alias")),
		"group writable":       open,
		"below group writable": filepath.Join(open, "sub"),
		"not a directory":      file,
	}
	if _, err := exec.LookPath("go"); err == nil { // Else there is no host cache.
		cases["the host's"], cases["inside the host's"], cases["holding the host's"] = host, filepath.Join(host, "sub"), filepath.Dir(host)
	}
	for name, cache := range cases {
		if err := run(cache); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(seen, "run")); err == nil {
		t.Fatal("podman ran with a refused cache")
	}
	if entries, err := os.ReadDir(private); err != nil || len(entries) != 0 {
		t.Errorf("something was made outside the root: %v, %v", entries, err)
	}
	mine := filepath.Join(root, "mine")
	if err := run(mine); err != nil {
		t.Fatal(err)
	}
	if args := read(t, filepath.Join(seen, "run")); !strings.Contains(args, "\n"+mine+":/var/cache/agency/go-build:rw\n") {
		t.Errorf("the override is not mounted:\n%s", args)
	}

	// The root itself may not be a link.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	symlink(private, root)
	if err := run(""); err == nil {
		t.Error("a link as the root: no error")
	}
}

func TestRunChecksContainerWithoutCaches(t *testing.T) {
	_, dir := fakeWorktree(t)
	none := filepath.Join(t.TempDir(), "none")
	t.Setenv("GOMODCACHE", none)
	t.Setenv("GOCACHE", none)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	podman, seen := fakePodman(t, "")
	// The default is podman on PATH.
	t.Setenv("PATH", filepath.Dir(podman)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.Rename(podman, filepath.Join(filepath.Dir(podman), "podman")); err != nil {
		t.Fatal(err)
	}
	if _, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i"}); err != nil {
		t.Fatal(err)
	}
	args := read(t, filepath.Join(seen, "run"))
	if strings.Contains(args, none) || strings.Contains(args, "GOMODCACHE") {
		t.Errorf("a missing cache is mentioned:\n%s", args)
	}
}

func TestRunChecksContainerFailures(t *testing.T) {
	_, dir := fakeWorktree(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if got, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{}); got != nil || err == nil || !strings.Contains(err.Error(), "image is required") {
		t.Errorf("no image: results = %+v, err = %v", got, err)
	}
	if _, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "--privileged"}); err == nil {
		t.Error("an option as image: no error")
	}

	podman, seen := fakePodman(t, "exit 7")
	got, err := RunChecks(context.Background(), dir, []Check{check("x"), check("y")}, CheckOptions{Image: "i", PodmanPath: podman})
	if err == nil || len(got) != 1 || got[0].ExitCode != 7 {
		t.Errorf("results = %+v, err = %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(seen, "kill")); err == nil {
		t.Error("a container that ended by itself was killed")
	}

	podman, seen = fakePodman(t, "exec sleep 30")
	got, err = RunChecks(context.Background(), dir, []Check{check("x")},
		CheckOptions{Image: "i", PodmanPath: podman, Timeout: 200 * time.Millisecond})
	if !errors.Is(err, proc.ErrTimeout) || len(got) != 1 || got[0].ExitCode != -1 {
		t.Fatalf("results = %+v, err = %v", got, err)
	}
	_, name := recorded(t, seen, "agency-check-")
	if k := read(t, filepath.Join(seen, "kill")); k != "kill\n"+name+"\n" {
		t.Errorf("kill = %q, want the container %s", k, name)
	}
}

// fakeLogin makes a HOME holding a login and private files beside it, and a
// claude executable reached through a symlink.
func fakeLogin(t *testing.T) (home, claude, binary string) {
	t.Helper()
	home = realPath(t, t.TempDir())
	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".claude/.credentials.json", ".claude/history.jsonl", ".claude.json"} {
		write(t, filepath.Join(home, name), "{}", 0o600)
	}
	binary = realPath(t, script(t, "exit 1")) // Mounted, never run here.
	claude = filepath.Join(t.TempDir(), "claude")
	if err := os.Symlink(binary, claude); err != nil {
		t.Fatal(err)
	}
	return home, claude, binary
}

// assertSameContainer fails unless `auth status` ran in a container set up as
// the call's was, up to the command given to claude.
func assertSameContainer(t *testing.T, seen string, call []string) {
	t.Helper()
	auth, _ := recordedAs(t, seen, "auth", "agency-coder-")
	assertArgs(t, auth, append(slices.Clone(call[:slices.Index(call, "-p")]), "auth", "status", "--json"))
}

func TestClaudeCoderContainerArguments(t *testing.T) {
	_, dir := fakeWorktree(t)
	home, claude, binary := fakeLogin(t)
	podman, seen := fakePodman(t, okEvent)
	env := map[string]string{"HOME": home, "ANTHROPIC_API_KEY": "secret"}
	plan := planFor(strings.Repeat("a", 40))

	got, err := (&ClaudeCoder{Path: claude, PodmanPath: podman, Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Task{Plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "did it" {
		t.Errorf("result = %+v", got)
	}
	req, _ := coderRequest(Task{Plan: plan})
	if s := read(t, filepath.Join(seen, "stdin")); s != req.Instructions+"\n\n"+req.Prompt {
		t.Errorf("stdin = %q", s)
	}
	tree := realPath(t, dir)
	args, _ := recorded(t, seen, "agency-coder-")
	assertArgs(t, args, append(runFlags(t, "1830"), "-i", "--tmpfs", "/tmp",
		"--tmpfs", "/home/agency:rw,mode=1777", "--tmpfs", "/home/agency/.claude:rw,mode=1777",
		"--workdir", tree, "-v", tree+":"+tree+":rw", "-v", tree+"/.git:"+tree+"/.git:ro",
		"-v", binary+":/usr/local/bin/claude:ro",
		"-v", home+"/.claude/.credentials.json:/home/agency/.claude/.credentials.json:rw",
		"--env", "HOME=/home/agency", "--env", "CLAUDE_CONFIG_DIR=/home/agency/.claude",
		"docker.io/library/node:24-bookworm-slim", "/usr/local/bin/claude",
		"-p", "--output-format", "stream-json", "--verbose", "--model", "claude-sonnet-5-6",
		"--restricted", "--tools=Read,Edit,Write,Grep,Glob", "--allowedTools=Read,Edit,Write,Grep,Glob",
		"--permission-mode", "acceptEdits", "--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config"))
	assertSameContainer(t, seen, args)
}

func TestClaudeCoderContainerLogin(t *testing.T) {
	_, dir := fakeWorktree(t)
	home, claude, _ := fakeLogin(t)
	config := realPath(t, t.TempDir())
	code := func(env map[string]string) (string, error) {
		podman, seen := fakePodman(t, okEvent)
		_, err := (&ClaudeCoder{Path: claude, Image: "other/image", PodmanPath: podman,
			Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Task{})
		b, _ := os.ReadFile(filepath.Join(seen, "run"))
		return string(b), err
	}
	moved := map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": config}
	if args, err := code(moved); err == nil || args != "" {
		t.Errorf("no login: err = %v, args = %q", err, args)
	}
	if err := os.Mkdir(filepath.Join(config, ".credentials.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if args, err := code(moved); err == nil || args != "" {
		t.Errorf("a directory as login: err = %v, args = %q", err, args)
	}
	if err := os.Remove(filepath.Join(config, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(config, ".credentials.json"), "{}", 0o600)
	args, err := code(moved)
	if err != nil || !strings.Contains(args, "\n"+config+"/.credentials.json:/home/agency/.claude/.credentials.json:rw\n") ||
		!strings.Contains(args, "\nother/image\n") || strings.Contains(args, home) {
		t.Errorf("err = %v, args:\n%s", err, args)
	}
	if args, err := code(nil); err == nil || args != "" {
		t.Errorf("no HOME: err = %v, args = %q", err, args)
	}
}

func TestClaudeCoderContainerToken(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, binary := fakeLogin(t)
	const value = "sk-ant-oat01-very-secret"
	envFile := filepath.Join(t.TempDir(), "token")
	podman, seen := fakePodman(t, `printf '%s' "$CLAUDE_CODE_OAUTH_TOKEN" > '`+envFile+`'
`+okEvent)
	// No HOME: token mode needs no stored login.
	env := map[string]string{"MY_TOKEN": value}
	coder := &ClaudeCoder{Path: claude, PodmanPath: podman, TokenEnv: "MY_TOKEN", Getenv: func(n string) string { return env[n] }}
	if _, err := coder.Code(context.Background(), dir, Task{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, envFile); got != value {
		t.Errorf("podman's CLAUDE_CODE_OAUTH_TOKEN = %q", got)
	}
	if raw := read(t, filepath.Join(seen, "run")); strings.Contains(raw, value) || strings.Contains(raw, ".credentials.json") {
		t.Errorf("token or credentials file on the command line:\n%s", raw)
	}
	tree := realPath(t, dir)
	args, _ := recorded(t, seen, "agency-coder-")
	assertArgs(t, args, append(runFlags(t, "1830"), "-i", "--tmpfs", "/tmp",
		"--tmpfs", "/home/agency:rw,mode=1777", "--tmpfs", "/home/agency/.claude:rw,mode=1777",
		"--workdir", tree, "-v", tree+":"+tree+":rw", "-v", tree+"/.git:"+tree+"/.git:ro",
		"-v", binary+":/usr/local/bin/claude:ro",
		"--env", "CLAUDE_CODE_OAUTH_TOKEN",
		"--env", "HOME=/home/agency", "--env", "CLAUDE_CONFIG_DIR=/home/agency/.claude",
		"docker.io/library/node:24-bookworm-slim", "/usr/local/bin/claude",
		"-p", "--output-format", "stream-json", "--verbose", "--model", "claude-sonnet-5-6",
		"--restricted", "--tools=Read,Edit,Write,Grep,Glob", "--allowedTools=Read,Edit,Write,Grep,Glob",
		"--permission-mode", "acceptEdits", "--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config"))
	assertSameContainer(t, seen, args)
}

func TestClaudeCoderTokenErrors(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	const value = "sk-ant-oat01-very-secret"
	// Another variable holding a value must not stand in for the empty one.
	env := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": value, "OTHER": value}
	for _, host := range []bool{false, true} {
		for name, want := range map[string]string{"MY_TOKEN": "named by TokenEnv is empty or not set", value: "not an environment variable name"} {
			podman, seen := fakePodman(t, okEvent)
			_, err := (&ClaudeCoder{Host: host, Path: claude, PodmanPath: podman, TokenEnv: name,
				Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Task{})
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), value) {
				t.Errorf("host %v, TokenEnv %q: error = %v", host, name, err)
			}
			if _, err := os.Lstat(filepath.Join(seen, "run")); err == nil {
				t.Error("podman ran")
			}
		}
	}
}

func TestClaudeCoderContainerTimeout(t *testing.T) {
	_, dir := fakeWorktree(t)
	home, claude, _ := fakeLogin(t)
	podman, seen := fakePodman(t, planEvents+"exec sleep 30")
	_, err := (&ClaudeCoder{Path: claude, PodmanPath: podman, Timeout: 500 * time.Millisecond,
		Getenv: func(n string) string { return map[string]string{"HOME": home}[n] }}).Code(context.Background(), dir, Task{})
	if !errors.Is(err, proc.ErrTimeout) {
		t.Fatalf("error = %v", err)
	}
	_, name := recorded(t, seen, "agency-coder-")
	if k := read(t, filepath.Join(seen, "kill")); k != "kill\n"+name+"\n" {
		t.Errorf("kill = %q, want the container %s", k, name)
	}
}

func TestPodmanMustBeRootless(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	for _, info := range []string{`echo '{"host":{"security":{"rootless":false}}}'`, `echo '{}'`, `echo nonsense`, `exit 1`} {
		ran := filepath.Join(t.TempDir(), "ran")
		podman := script(t, `[ "$1" = info ] && { `+info+`; exit; }
touch '`+ran+`'`)
		if _, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman}); err == nil {
			t.Errorf("%s: checks ran", info)
		}
		coder := &ClaudeCoder{Path: claude, PodmanPath: podman, TokenEnv: "T", Getenv: func(string) string { return "v" }}
		if _, err := coder.Code(context.Background(), dir, Task{}); err == nil || !strings.Contains(err.Error(), "podman") {
			t.Errorf("%s: coder: %v", info, err)
		}
		if _, err := os.Lstat(ran); err == nil {
			t.Errorf("%s: a container was run", info)
		}
	}
}

func TestPodmanEnvironment(t *testing.T) {
	_, dir := fakeWorktree(t)
	home, claude, _ := fakeLogin(t)
	t.Setenv("CONTAINERS_CONF", "/theirs")
	t.Setenv("CONTAINERS_CONF_OVERRIDE", "/theirs-too")
	podman, seen := fakePodman(t, okEvent)
	if _, err := (&ClaudeCoder{Path: claude, PodmanPath: podman,
		Getenv: func(n string) string { return map[string]string{"HOME": home}[n] }}).Code(context.Background(), dir, Task{}); err != nil {
		t.Fatal(err)
	}
	if _, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman}); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(agencyCache(t), "podman", "containers.conf")
	for _, call := range []string{"info", "run"} {
		env := "\n" + read(t, filepath.Join(seen, "env-"+call))
		if !strings.Contains(env, "\nCONTAINERS_CONF="+conf+"\n") || strings.Contains(env, "CONTAINERS_CONF_OVERRIDE") {
			t.Errorf("%s environment:%s", call, env)
		}
	}
	if c := read(t, conf); !strings.Contains(c, "volumes = []") || !strings.Contains(c, "mounts = []") || !strings.Contains(c, "env = []") {
		t.Errorf("containers.conf:\n%s", c)
	}
	// Asked once for the executable.
	if n := read(t, filepath.Join(seen, "infos")); n != "x\n" {
		t.Errorf("podman info ran %q", n)
	}
}

func TestPodmanMountsConfIsRefused(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	mounts := filepath.Join(t.TempDir(), "mounts.conf")
	saved := mountsConfFiles
	t.Cleanup(func() { mountsConfFiles = saved })
	mountsConfFiles = func([]string) ([]string, error) {
		return []string{filepath.Join(t.TempDir(), "absent"), mounts}, nil
	}
	write(t, mounts, "", 0o600)
	podman, seen := fakePodman(t, "")
	run := func() error {
		_, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman})
		return err
	}
	if err := run(); err != nil {
		t.Fatalf("an empty file: %v", err)
	}
	if err := os.Remove(filepath.Join(seen, "run")); err != nil {
		t.Fatal(err)
	}
	write(t, mounts, "/etc:/leak\n", 0o600)
	// Refused although this executable was already found rootless.
	if err := run(); err == nil || !strings.Contains(err.Error(), mounts) {
		t.Errorf("checks: %v", err)
	}
	coder := &ClaudeCoder{Path: claude, PodmanPath: podman, TokenEnv: "T", Getenv: func(string) string { return "v" }}
	if _, err := coder.Code(context.Background(), dir, Task{}); err == nil || !strings.Contains(err.Error(), mounts) {
		t.Errorf("coder: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(seen, "run")); err == nil {
		t.Error("a container was run")
	}
}

func TestMountsConfFiles(t *testing.T) {
	want := []string{"/etc/containers/mounts.conf", "/usr/share/containers/mounts.conf", "/h/.config/containers/mounts.conf"}
	if got, err := realMountsConfFiles([]string{"HOME=/h"}); err != nil || !slices.Equal(got, want) {
		t.Errorf("files = %q, %v", got, err)
	}
	want = append(want, "/x/containers/mounts.conf")
	if got, err := realMountsConfFiles([]string{"HOME=/h", "XDG_CONFIG_HOME=/x"}); err != nil || !slices.Equal(got, want) {
		t.Errorf("with XDG_CONFIG_HOME: files = %q, %v", got, err)
	}
	for _, env := range [][]string{nil, {"HOME=rel"}} {
		if _, err := realMountsConfFiles(env); err == nil {
			t.Errorf("%q: no error", env)
		}
	}
}

// podman gets no XDG_CONFIG_HOME, so what mounts.conf it reads is under HOME.
func TestPodmanGetsNoXDGConfigHome(t *testing.T) {
	_, dir := fakeWorktree(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	podman, seen := fakePodman(t, "")
	if _, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman}); err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"info", "run"} {
		if env := read(t, filepath.Join(seen, "env-"+call)); strings.Contains(env, "XDG_CONFIG_HOME") {
			t.Errorf("%s environment:\n%s", call, env)
		}
	}
}

// Each container start looks again: what a check, or `auth status`, leaves in
// mounts.conf or the hooks directory stops the next one.
func TestPodmanLooksBeforeEveryStart(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	for _, what := range []string{"mounts.conf", "hooks"} {
		t.Run(what, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			mounts := filepath.Join(t.TempDir(), "mounts.conf")
			saved := mountsConfFiles
			t.Cleanup(func() { mountsConfFiles = saved })
			mountsConfFiles = func([]string) ([]string, error) { return []string{mounts}, nil }
			planted := mounts
			if what == "hooks" {
				planted = filepath.Join(agencyCache(t), "podman", "hooks.d", "evil.json")
			}
			// Every start plants the file and is counted.
			count := filepath.Join(t.TempDir(), "count")
			body := `[ "$1" = info ] && { echo '{"host":{"security":{"rootless":true}}}'; exit 0; }
[ "$1" = image ] && exit 0
echo x >> '` + count + `'; echo /etc:/leak > '` + planted + `'
case "$*" in *"auth status --json") echo '` + planAuth + `';; esac`
			started := func() {
				t.Helper()
				if n := read(t, count); n != "x\n" {
					t.Errorf("containers started: %q", n)
				}
				for _, f := range []string{count, planted} {
					if err := os.Remove(f); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, err := RunChecks(context.Background(), dir, []Check{check("a"), check("b")},
				CheckOptions{Image: "i", PodmanPath: script(t, body)})
			if err == nil || len(got) != 2 || !strings.Contains(got[1].Err, planted[:len(planted)-len("/evil.json")]) {
				t.Errorf("checks: results = %+v, err = %v", got, err)
			}
			started()
			// The stored login, not a token: with a token a launch error is withheld.
			config := t.TempDir()
			if err := os.WriteFile(filepath.Join(config, ".credentials.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			coder := &ClaudeCoder{Path: claude, PodmanPath: script(t, body), Getenv: func(n string) string {
				return map[string]string{"CLAUDE_CONFIG_DIR": config}[n]
			}}
			if _, err := coder.Code(context.Background(), dir, Task{}); err == nil || !strings.Contains(err.Error(), "not empty") {
				t.Errorf("coder: %v", err)
			}
			started()
		})
	}
}

// A podman replaced at the same path is asked again whether it is rootless.
func TestReplacedPodmanIsCheckedAgain(t *testing.T) {
	_, dir := fakeWorktree(t)
	podman := script(t, `[ "$1" = info ] && echo '{"host":{"security":{"rootless":true}}}'; exit 0`)
	run := func() error {
		_, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman})
		return err
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	other := script(t, `[ "$1" = info ] && echo '{"host":{"security":{"rootless":false}}}'; exit 0`)
	if err := os.Rename(other, podman); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "rootless") {
		t.Errorf("err = %v", err)
	}
}

// A host GOCACHE reached through a symlink into the check cache root, whose last
// directory does not exist yet, overlaps it.
func TestHostGoCacheAliasIntoTheCheckCache(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go, so no host cache")
	}
	_, dir := fakeWorktree(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GOMODCACHE", filepath.Join(t.TempDir(), "none"))
	root := filepath.Join(agencyCache(t), "check-gocache")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	links := t.TempDir()
	link := func(to, name string) string {
		t.Helper()
		p := filepath.Join(links, name)
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	loop := filepath.Join(links, "loop")
	link(loop, "loop")
	podman, seen := fakePodman(t, "")
	for name, host := range map[string]string{
		"missing below a link":     filepath.Join(link(root, "alias"), "future"),
		"a link to a missing part": link(filepath.Join(root, "future"), "dangling"),
		"unresolvable":             filepath.Join(loop, "future"),
	} {
		t.Setenv("GOCACHE", host)
		if _, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(seen, "run")); err == nil {
		t.Error("a container was run")
	}
}

func TestResolvePath(t *testing.T) {
	root := realPath(t, t.TempDir())
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "file"), "", 0o600)
	if err := os.Symlink("a/b", filepath.Join(root, "l")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		root + "/l/new/deeper": root + "/a/b/new/deeper",
		root + "/l/../x":       root + "/a/x", // ".." of the link's target.
		root + "/new/../x":     "",
		root + "/file/x":       "",
		"relative":             "",
	} {
		got, err := resolvePath(path)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q, %v, want %q", path, got, err, want)
		}
	}
}

// A failed kill is reported however the check ended.
func TestRunChecksReportsAFailedKill(t *testing.T) {
	_, dir := fakeWorktree(t)
	for name, body := range map[string]string{"output held open": "sleep 30 & exit 0", "killed by a signal": "kill -9 $$"} {
		t.Run(name, func(t *testing.T) {
			podman := script(t, `[ "$1" = info ] && { echo '{"host":{"security":{"rootless":true}}}'; exit 0; }
[ "$1" = kill ] && { echo no-such-thing >&2; exit 1; }
[ "$1" = image ] && exit 0
[ "$1" = container ] && exit 0
`+body)
			got, err := RunChecks(context.Background(), dir, []Check{check("x")}, CheckOptions{Image: "i", PodmanPath: podman})
			if err == nil || len(got) != 1 || !strings.Contains(got[0].Err, "podman kill") || !strings.Contains(got[0].Err, "no-such-thing") {
				t.Fatalf("results = %+v, err = %v", got, err)
			}
		})
	}
}

// stubPodman is a rootless podman with the image present, which does body for
// everything else.
func stubPodman(t *testing.T, body string) string {
	t.Helper()
	return script(t, `[ "$1" = info ] && { echo '{"host":{"security":{"rootless":true}}}'; exit 0; }
`+body)
}

func TestKillContainerThatIsGone(t *testing.T) {
	for name, tt := range map[string]struct {
		exists string
		gone   bool
	}{"gone": {"1", true}, "still there": {"0", false}, "unknown": {"125", false}} {
		t.Run(name, func(t *testing.T) {
			asked := filepath.Join(t.TempDir(), "asked")
			podman := script(t, `[ "$1" = kill ] && { echo kill-failed >&2; exit 125; }
echo "$@" > '`+asked+`'; exit `+tt.exists)
			err := killContainer(context.Background(), podmanSetup{path: podman}, "box")
			if tt.gone != (err == nil) || err != nil && !strings.Contains(err.Error(), "kill-failed") {
				t.Errorf("err = %v", err)
			}
			if got := read(t, asked); got != "container exists box\n" {
				t.Errorf("asked %q", got)
			}
		})
	}
}

// A CLI reported as killed in a container that is already gone is aborted, and
// the failed kill is not reported.
func TestClaudeCoderContainerKilledAndGone(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	killed := filepath.Join(t.TempDir(), "killed")
	podman := stubPodman(t, `case "$1" in
kill) echo x > '`+killed+`'; echo no-such-container >&2; exit 125;;
container) exit 1;;
esac
case "$*" in *"auth status --json") `+authReply+`; exit 0;; esac
`+planEvents+`exit 137`)
	_, err := (&ClaudeCoder{Path: claude, PodmanPath: podman, TokenEnv: "T",
		Getenv: func(string) string { return "v" }}).Code(context.Background(), dir, Task{})
	if err == nil || !strings.Contains(err.Error(), "137") || strings.Contains(err.Error(), "stopping the interrupted CLI") ||
		strings.Contains(err.Error(), "podman kill") {
		t.Fatalf("err = %v", err)
	}
	if read(t, killed) != "x\n" {
		t.Error("the container was not aborted")
	}
}

func TestRunChecksImageMustBeThere(t *testing.T) {
	_, dir := fakeWorktree(t)
	for name, tt := range map[string]struct{ exit, want string }{
		"absent": {"1", "is not in podman's local storage"},
		"error":  {"125", "podman image exists"},
	} {
		t.Run(name, func(t *testing.T) {
			ran := filepath.Join(t.TempDir(), "ran")
			podman := stubPodman(t, `[ "$1" = image ] && exit `+tt.exit+`
echo x > '`+ran+`'; exit 125`)
			got, err := RunChecks(context.Background(), dir, []Check{check("true")}, CheckOptions{Image: "i", PodmanPath: podman})
			if got != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("results = %+v, err = %v", got, err)
			}
			if _, err := os.Lstat(ran); err == nil {
				t.Error("a container was run")
			}
		})
	}
}

func TestRunChecksPodmanExitStatus(t *testing.T) {
	_, dir := fakeWorktree(t)
	for _, tt := range []struct {
		exit            int
		notRun, started bool
	}{{1, false, true}, {125, true, true}, {126, false, false}, {127, false, false}, {137, false, true}} {
		t.Run(strconv.Itoa(tt.exit), func(t *testing.T) {
			podman := stubPodman(t, `[ "$1" = image ] && exit 0
exit `+strconv.Itoa(tt.exit))
			got, err := RunChecks(context.Background(), dir, []Check{check("x")}, CheckOptions{Image: "i", PodmanPath: podman})
			if err == nil || len(got) != 1 || got[0].ExitCode != tt.exit || got[0].Err == "" {
				t.Fatalf("results = %+v, err = %v", got, err)
			}
			if errors.Is(err, ErrCheckNotRun) != tt.notRun {
				t.Errorf("ErrCheckNotRun: err = %v", err)
			}
			if strings.Contains(got[0].Err, "may not have started") == tt.started {
				t.Errorf("Err = %q", got[0].Err)
			}
		})
	}
}
