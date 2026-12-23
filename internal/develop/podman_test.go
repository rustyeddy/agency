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
	return script(t, `printf '%s\n' "$@" > '`+seen+`'/"$1"
[ "$1" = run ] || exit 0
case "$*" in *"auth status --json") mv '`+seen+`/run' '`+seen+`/auth'; echo '`+planAuth+`'; exit 0;; esac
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

// runFlags is what every "podman run" starts with.
func runFlags(seconds string) []string {
	return []string{"run", "--rm", "--pull=never", "--name", "NAME", "--read-only", "--userns=keep-id",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--http-proxy=false",
		"--pids-limit=512", "--memory=4g", "--cpus=2", "--timeout=" + seconds}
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
	assertArgs(t, args, append(runFlags("630"), "--network=none", "--tmpfs", "/tmp",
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
	parent := realPath(t, t.TempDir())
	host := filepath.Join(parent, "host")
	t.Setenv("GOCACHE", host) // Not made yet.
	t.Setenv("GOMODCACHE", filepath.Join(parent, "none"))
	podman, seen := fakePodman(t, "")
	run := func(cache string) error {
		_, err := RunChecks(context.Background(), dir, []Check{check("true")},
			CheckOptions{Image: "i", PodmanPath: podman, GoCache: cache})
		return err
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	for name, cache := range map[string]string{"relative": "cache", "the host's": host,
		"inside the host's": filepath.Join(host, "sub"), "holding the host's": parent, "a link holding it": link} {
		if _, err := exec.LookPath("go"); err != nil && name != "relative" {
			continue // Without go there is no host cache to compare with.
		}
		if err := run(cache); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(seen, "run")); err == nil {
		t.Fatal("podman ran with a refused cache")
	}
	mine := filepath.Join(realPath(t, t.TempDir()), "mine")
	if err := run(mine); err != nil {
		t.Fatal(err)
	}
	if args := read(t, filepath.Join(seen, "run")); !strings.Contains(args, "\n"+mine+":/var/cache/agency/go-build:rw\n") {
		t.Errorf("the override is not mounted:\n%s", args)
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

	got, err := (&ClaudeCoder{Path: claude, PodmanPath: podman, Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, plan)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "did it" {
		t.Errorf("result = %+v", got)
	}
	req := coderRequest(plan)
	if s := read(t, filepath.Join(seen, "stdin")); s != req.Instructions+"\n\n"+req.Prompt {
		t.Errorf("stdin = %q", s)
	}
	tree := realPath(t, dir)
	args, _ := recorded(t, seen, "agency-coder-")
	assertArgs(t, args, append(runFlags("1830"), "-i", "--tmpfs", "/tmp",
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
			Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Plan{})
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
	if _, err := coder.Code(context.Background(), dir, Plan{}); err != nil {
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
	assertArgs(t, args, append(runFlags("1830"), "-i", "--tmpfs", "/tmp",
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
		for name, want := range map[string]string{"MY_TOKEN": "MY_TOKEN", value: "not an environment variable name"} {
			podman, seen := fakePodman(t, okEvent)
			_, err := (&ClaudeCoder{Host: host, Path: claude, PodmanPath: podman, TokenEnv: name,
				Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Plan{})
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
		Getenv: func(n string) string { return map[string]string{"HOME": home}[n] }}).Code(context.Background(), dir, Plan{})
	if !errors.Is(err, proc.ErrTimeout) {
		t.Fatalf("error = %v", err)
	}
	_, name := recorded(t, seen, "agency-coder-")
	if k := read(t, filepath.Join(seen, "kill")); k != "kill\n"+name+"\n" {
		t.Errorf("kill = %q, want the container %s", k, name)
	}
}
