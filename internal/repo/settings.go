package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
)

// SettingsFile is the repository's settings file, read from the base commit.
const SettingsFile = ".agency.json"

// SettingsVersion is the only version of the settings file.
const SettingsVersion = 1

const (
	maxFileBytes   = 64 << 10 // Per settings or instruction file.
	maxListEntries = 16
)

// Settings is what a repository tells the workflows about itself. Decoding is
// strict: an unknown field is an error.
type Settings struct {
	Version       int      `json:"version"`
	DefaultBranch string   `json:"default_branch"`
	Instructions  []string `json:"instructions,omitempty"` // Files given to the agents, relative to the root.
	Checks        []string `json:"checks,omitempty"`       // Commands the repository runs. Recorded only: nothing here runs them.
	Format        []string `json:"format,omitempty"`       // Formatting commands. Recorded only, as Checks are.
}

// DecodeSettings parses and validates a settings file.
func DecodeSettings(data []byte) (Settings, error) {
	var s Settings
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return Settings{}, fmt.Errorf("%s: expected a single JSON object", SettingsFile)
	}
	return s, s.validate()
}

func (s Settings) validate() error {
	switch {
	case s.Version != SettingsVersion:
		return fmt.Errorf(`%s: "version" must be %d`, SettingsFile, SettingsVersion)
	case !branchName.MatchString(s.DefaultBranch) || strings.Contains(s.DefaultBranch, ".."):
		return fmt.Errorf("%s: default_branch %q is not a branch name", SettingsFile, s.DefaultBranch)
	case len(s.Instructions) > maxListEntries || len(s.Checks) > maxListEntries:
		return fmt.Errorf("%s: at most %d instructions and %d checks", SettingsFile, maxListEntries, maxListEntries)
	case len(s.Format) > maxListEntries:
		return fmt.Errorf("%s: format: at most %d commands", SettingsFile, maxListEntries)
	}
	seen := map[string]bool{}
	for _, p := range s.Instructions {
		if err := cleanPath(p); err != nil {
			return fmt.Errorf("%s: instructions: %w", SettingsFile, err)
		}
		if seen[p] {
			return fmt.Errorf("%s: instructions: %q is listed twice", SettingsFile, p)
		}
		seen[p] = true
	}
	if err := checkCommands("checks", s.Checks); err != nil {
		return err
	}
	return checkCommands("format", s.Format)
}

// checkCommands fails for a command of the list field that is blank, too long or
// has control characters.
func checkCommands(field string, commands []string) error {
	for _, c := range commands {
		if strings.TrimSpace(c) == "" || len(c) > 256 || strings.ContainsFunc(c, unicode.IsControl) {
			return fmt.Errorf("%s: %s: %q is empty, too long or has control characters", SettingsFile, field, c)
		}
	}
	return nil
}

// blob reads a regular file from a commit's tree. A missing path is found ==
// false. A symlink, directory or submodule, or a file over max bytes, is an
// error: nothing is followed and nothing is truncated.
func (r *Repo) blob(ctx context.Context, commit, path string, max int) (data []byte, found bool, err error) {
	if err := cleanPath(path); err != nil {
		return nil, false, err
	}
	line, err := r.git(ctx, "ls-tree", commit, "--", path)
	if err != nil {
		return nil, false, err
	}
	if line == "" {
		return nil, false, nil
	}
	meta, _, _ := strings.Cut(line, "\t")
	f := strings.Fields(meta)
	if len(f) != 3 || f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
		return nil, true, fmt.Errorf("%s at %.12s is not a regular file (mode %s): symlinks are never followed", path, commit, f[0])
	}
	size, err := r.git(ctx, "cat-file", "-s", f[2])
	if n, perr := strconv.Atoi(size); err != nil || perr != nil || n > max {
		return nil, true, fmt.Errorf("%s at %.12s is larger than %d bytes", path, commit, max)
	}
	out, err := r.gitRaw(ctx, "cat-file", "blob", f[2])
	return []byte(out), true, err
}

// settingsAt reads the settings file from commit. A missing file gives the
// documented defaults: the branch, no instruction files and no checks.
func (r *Repo) settingsAt(ctx context.Context, commit, branch string) (s Settings, fromFile bool, err error) {
	data, found, err := r.blob(ctx, commit, SettingsFile, maxFileBytes)
	if err != nil {
		return s, false, err
	}
	if !found {
		return Settings{Version: SettingsVersion, DefaultBranch: branch}, false, nil
	}
	s, err = DecodeSettings(data)
	return s, true, err
}

// instructionsAt reads each instruction file from commit. A listed file that
// is missing at that commit is an error, not silently skipped.
func (r *Repo) instructionsAt(ctx context.Context, commit string, paths []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range paths {
		data, found, err := r.blob(ctx, commit, p, maxFileBytes)
		switch {
		case err != nil:
			return nil, fmt.Errorf("instruction file: %w", err)
		case !found:
			return nil, fmt.Errorf("instruction file %q listed in %s does not exist at %.12s", p, SettingsFile, commit)
		}
		out[p] = string(data)
	}
	return out, nil
}
