// Package target turns what an operator types, such as "example 72" or a GitHub
// URL, into one confirmed issue or pull request and its local checkout. The
// repositories come from the operator's map; nothing is guessed, and nothing here
// writes to a checkout or to GitHub.
package target

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// MapEnv names a repository map to read instead of ~/.config/agency/repos.json.
const MapEnv = "AGENCY_REPOS"

// MapVersion is the only version of the repository map.
const MapVersion = 1

const (
	shortcutPattern = `[a-z][a-z0-9_-]{0,31}`
	namePattern     = `[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9_.][A-Za-z0-9_.-]{0,99}`
	githubURL       = "https://github.com/"
)

var (
	shortcutName = regexp.MustCompile(`^` + shortcutPattern + `$`)
	repoName     = regexp.MustCompile(`^` + namePattern + `$`)
	imageName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,199}$`)
)

// Repo is one repository of the operator's map.
type Repo struct {
	Shortcut  string
	GitHub    string // OWNER/NAME.
	Checkout  string // Absolute path of the local clone.
	Container string // Optional image to run the repository's checks in.
	// TrustHostChecks lets the repository's checks run on this machine, with the
	// operator's access, when no container is named.
	TrustHostChecks bool
}

// Map is the operator's repository map.
type Map struct {
	Path  string // Where it was read from, for messages.
	Repos []Repo // In file order.
}

// MapPath is the file LoadMap reads.
func MapPath() (string, error) {
	home, err := os.UserHomeDir()
	if v := os.Getenv(MapEnv); v != "" {
		if v != "~" && !strings.HasPrefix(v, "~/") {
			return v, nil
		}
		if err != nil {
			return "", err
		}
		return expandHome(v, home), nil
	}
	if err != nil {
		return "", err
	}
	return expandHome("~/.config/agency/repos.json", home), nil
}

// LoadMap reads the operator's repository map.
func LoadMap() (Map, error) {
	path, err := MapPath()
	if err != nil {
		return Map{}, fmt.Errorf("repository map: %w", err)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Map{}, fmt.Errorf("no repository map at %s: create it (see launcher/README.md) or point %s at one", path, MapEnv)
	}
	if err != nil {
		return Map{}, fmt.Errorf("repository map: %w", err)
	}
	home, _ := os.UserHomeDir() // Only needed for a checkout that starts with ~.
	return DecodeMap(data, path, home)
}

// DecodeMap parses and validates a repository map. Decoding is strict: unknown,
// missing and duplicate fields are errors, names are case-sensitive, and every
// message names source and the entry. home replaces a leading ~ in a checkout.
func DecodeMap(data []byte, source, home string) (Map, error) {
	m := Map{Path: source}
	top, err := object(data)
	if err != nil {
		return m, fmt.Errorf("%s: invalid JSON: %w", source, err)
	}
	if err := fields(top, []string{"version", "repos"}); err != nil {
		return m, fmt.Errorf("%s: %w", source, err)
	}
	var version int
	if json.Unmarshal(top["version"], &version) != nil || version != MapVersion {
		return m, fmt.Errorf(`%s: "version" must be %d`, source, MapVersion)
	}
	var rows []json.RawMessage
	if json.Unmarshal(top["repos"], &rows) != nil || len(rows) == 0 {
		return m, fmt.Errorf(`%s: "repos" must be a non-empty list`, source)
	}
	for i, row := range rows {
		r, err := decodeRepo(row, home)
		if err == nil {
			err = m.conflict(r)
		}
		if err != nil {
			return Map{Path: source}, fmt.Errorf("%s: repos[%d]: %w", source, i, err)
		}
		m.Repos = append(m.Repos, r)
	}
	return m, nil
}

func decodeRepo(data []byte, home string) (Repo, error) {
	var r Repo
	row, err := object(data)
	if err != nil {
		return r, err
	}
	if err := fields(row, []string{"shortcut", "github", "checkout"}, "container", "trust_host_checks"); err != nil {
		return r, err
	}
	var github, checkout string
	if json.Unmarshal(row["shortcut"], &r.Shortcut) != nil || !shortcutName.MatchString(r.Shortcut) || r.Shortcut == "issue" || r.Shortcut == "pr" {
		return r, errors.New(`shortcut must be lower-case letters, digits, "-" or "_" (not issue or pr)`)
	}
	if json.Unmarshal(row["github"], &github) != nil {
		github = ""
	}
	r.GitHub = strings.TrimSuffix(strings.TrimPrefix(github, githubURL), ".git")
	if !repoName.MatchString(r.GitHub) || strings.Contains(r.GitHub, "..") {
		return r, errors.New("github must be OWNER/NAME or https://github.com/OWNER/NAME")
	}
	if json.Unmarshal(row["checkout"], &checkout) != nil || strings.TrimSpace(checkout) == "" {
		return r, errors.New("checkout must be a directory path")
	}
	if r.Checkout = expandHome(checkout, home); !filepath.IsAbs(r.Checkout) {
		return r, errors.New("checkout must be absolute or start with ~/")
	}
	// Cleaning a path as text drops a ".." together with what precedes it, but
	// the system follows a symlink there first: they can be different clones.
	if slices.Contains(strings.Split(filepath.ToSlash(r.Checkout), "/"), "..") {
		return r, errors.New(`checkout must not contain ".."`)
	}
	r.Checkout = filepath.Clean(r.Checkout)
	if raw, ok := row["container"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &r.Container) != nil || !imageName.MatchString(r.Container) {
			return r, errors.New("container must be an image reference")
		}
	}
	if raw, ok := row["trust_host_checks"]; ok {
		if string(raw) == "null" || json.Unmarshal(raw, &r.TrustHostChecks) != nil {
			return r, errors.New("trust_host_checks must be true or false")
		}
	}
	return r, nil
}

// conflict reports what r shares with an entry already in the map. GitHub names
// are not case-sensitive.
func (m Map) conflict(r Repo) error {
	for _, o := range m.Repos {
		switch {
		case o.Shortcut == r.Shortcut:
			return fmt.Errorf("duplicate shortcut %q", r.Shortcut)
		case strings.EqualFold(o.GitHub, r.GitHub):
			return fmt.Errorf("%s is mapped twice", r.GitHub)
		case o.Checkout == r.Checkout:
			return fmt.Errorf("checkout %s is mapped twice", r.Checkout)
		}
	}
	return nil
}

// Lookup finds a repository by its shortcut.
func (m Map) Lookup(shortcut string) (Repo, error) {
	known := make([]string, 0, len(m.Repos))
	for _, r := range m.Repos {
		if r.Shortcut == shortcut {
			return r, nil
		}
		known = append(known, r.Shortcut)
	}
	sort.Strings(known)
	return Repo{}, fmt.Errorf("unknown repository shortcut %q in %s; known: %s", shortcut, m.Path, strings.Join(known, ", "))
}

// LookupGitHub finds a repository by its OWNER/NAME, in any case.
func (m Map) LookupGitHub(name string) (Repo, error) {
	for _, r := range m.Repos {
		if strings.EqualFold(r.GitHub, name) {
			return r, nil
		}
	}
	return Repo{}, fmt.Errorf("%s is not in the repository map %s", name, m.Path)
}

func expandHome(p, home string) string {
	if home != "" && (p == "~" || strings.HasPrefix(p, "~/")) {
		// Not filepath.Join, which would clean away a "..": see decodeRepo.
		return strings.TrimSuffix(home, "/") + p[1:]
	}
	return p
}

// object decodes exactly one JSON object. encoding/json alone would accept a
// repeated field, keeping the last, and match names in any case.
func object(data []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil {
		return nil, err
	} else if t != json.Delim('{') {
		return nil, errors.New("expected an object")
	}
	out := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		name := t.(string) // Inside an object the decoder yields only string names here.
		if _, ok := out[name]; ok {
			return nil, fmt.Errorf("duplicate field %q", name)
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		out[name] = v
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("expected a single object")
	}
	return out, nil
}

// fields requires every required name and allows only the optional ones besides.
func fields(o map[string]json.RawMessage, required []string, optional ...string) error {
	allowed := map[string]bool{}
	var missing, unknown []string
	for _, n := range required {
		allowed[n] = true
		if _, ok := o[n]; !ok {
			missing = append(missing, n)
		}
	}
	for _, n := range optional {
		allowed[n] = true
	}
	for n := range o {
		if !allowed[n] {
			unknown = append(unknown, n)
		}
	}
	sort.Strings(unknown)
	switch {
	case len(missing) > 0:
		return fmt.Errorf("missing field %s", strings.Join(missing, ", "))
	case len(unknown) > 0:
		return fmt.Errorf("unknown field %s", strings.Join(unknown, ", "))
	}
	return nil
}
