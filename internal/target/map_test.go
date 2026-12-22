package target

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const entry = `{"shortcut":"example","github":"owner/example","checkout":"/work/example"}`

func decode(t *testing.T, text string) (Map, error) {
	t.Helper()
	return DecodeMap([]byte(text), "repos.json", "/home/op")
}

// with adds JSON fields to entry.
func with(extra string) string {
	return `{"version":1,"repos":[` + strings.TrimSuffix(entry, "}") + "," + extra + `}]}`
}

func one(shortcut, github, checkout string) string {
	return `{"shortcut":"` + shortcut + `","github":"` + github + `","checkout":"` + checkout + `"}`
}

func list(entries ...string) string {
	return `{"version":1,"repos":[` + strings.Join(entries, ",") + `]}`
}

func TestDecodeMap(t *testing.T) {
	m, err := decode(t, list(
		one("example", "https://github.com/owner/example.git", "~/src/example"),
		`{"shortcut":"boxed","github":"owner/boxed","checkout":"/srv/boxed/","container":"docker.io/library/golang:1","trust_host_checks":true}`,
		`{"shortcut":"plain","github":"owner/plain","checkout":"/srv/plain","container":null,"trust_host_checks":false}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Repo{
		{Shortcut: "example", GitHub: "owner/example", Checkout: "/home/op/src/example"},
		{Shortcut: "boxed", GitHub: "owner/boxed", Checkout: "/srv/boxed", Container: "docker.io/library/golang:1", TrustHostChecks: true},
		{Shortcut: "plain", GitHub: "owner/plain", Checkout: "/srv/plain"},
	}
	for i, r := range want {
		if m.Repos[i] != r {
			t.Errorf("repos[%d] = %+v, want %+v", i, m.Repos[i], r)
		}
	}
}

func TestDecodeMapIsStrict(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"not JSON":                  {`{`, "invalid JSON"},
		"not an object":             {`[]`, "expected an object"},
		"trailing data":             {list(entry) + `{}`, "single object"},
		"invalid UTF-8":             {strings.Replace(list(entry), "/work", "/\xff", 1), "UTF-8"},
		"unknown top-level field":   {`{"version":1,"extra":1,"repos":[` + entry + `]}`, "unknown field extra"},
		"missing version":           {`{"repos":[` + entry + `]}`, "missing field version"},
		"another version":           {`{"version":2,"repos":[` + entry + `]}`, "must be 1"},
		"version as a string":       {`{"version":"1","repos":[` + entry + `]}`, "must be 1"},
		"null version":              {`{"version":null,"repos":[` + entry + `]}`, "must be 1"},
		"empty list":                {`{"version":1,"repos":[]}`, "non-empty"},
		"repos not a list":          {`{"version":1,"repos":{}}`, "non-empty"},
		"entry not an object":       {list(entry, `"x"`), "repos[1]: expected an object"},
		"null entry":                {list(`null`), "repos[0]: expected an object"},
		"unknown field":             {with(`"branch":"main"`), "repos[0]: unknown field branch"},
		"a name in another case":    {with(`"Container":"img"`), "unknown field Container"},
		"missing fields":            {list(`{"shortcut":"example","checkout":"/a"}`), "missing field github"},
		"duplicate top-level field": {`{"version":1,"version":1,"repos":[` + entry + `]}`, `duplicate field "version"`},
		"duplicate entry field":     {with(`"checkout":"/other"`), `duplicate field "checkout"`},
		"duplicate shortcut":        {list(one("a", "o/a", "/a"), one("a", "o/b", "/b")), `repos[1]: duplicate shortcut "a"`},
		"duplicate repository":      {list(one("a", "o/a", "/a"), one("b", "O/A", "/b")), "O/A is mapped twice"},
		"duplicate checkout":        {list(one("a", "o/a", "/a"), one("b", "o/b", "/a/")), "checkout /a is mapped twice"},
		"bad shortcut":              {list(one("Ex ample", "o/a", "/a")), "shortcut must"},
		"reserved shortcut":         {list(one("pr", "o/a", "/a")), "shortcut must"},
		"another host":              {list(one("a", "https://example.invalid/o/a", "/a")), "github must"},
		"dots in the repository":    {list(one("a", "o/a..b", "/a")), "github must"},
		"relative checkout":         {list(one("a", "o/a", "src/a")), "checkout must be absolute"},
		"another user's home":       {list(one("a", "o/a", "~other/a")), "checkout must be absolute"},
		"empty checkout":            {list(one("a", "o/a", " ")), "directory path"},
		"checkout not a string":     {list(`{"shortcut":"a","github":"o/a","checkout":1}`), "directory path"},
		"bad container":             {with(`"container":"has space"`), "image reference"},
		"empty container":           {with(`"container":""`), "image reference"},
		"trust as a string":         {with(`"trust_host_checks":"yes"`), "true or false"},
		"null trust":                {with(`"trust_host_checks":null`), "true or false"},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := decode(t, tc.text)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "repos.json: ") {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if len(m.Repos) != 0 {
				t.Errorf("a refused map still has repositories: %+v", m.Repos)
			}
		})
	}
}

func TestLoadMap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(MapEnv, "")
	def := filepath.Join(home, ".config", "agency", "repos.json")
	if _, err := LoadMap(); err == nil || !strings.Contains(err.Error(), "no repository map at "+def) {
		t.Fatalf("a missing map: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(def), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, name := range map[string]string{def: "default", filepath.Join(home, "other.json"): "named"} {
		if err := os.WriteFile(path, []byte(list(one(name, "o/a", "~/a"))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for env, want := range map[string]string{"": "default", "~/other.json": "named", filepath.Join(home, "other.json"): "named"} {
		t.Setenv(MapEnv, env)
		m, err := LoadMap()
		if err != nil || m.Repos[0].Shortcut != want || m.Repos[0].Checkout != filepath.Join(home, "a") {
			t.Errorf("%s=%q: %+v %v", MapEnv, env, m, err)
		}
	}
}
