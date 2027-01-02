package develop

// Deleting the files that a coder, which has no tool for it, asks to have
// deleted in its report.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// DeleteMarker begins a line of a coder's report that names a file to delete.
const DeleteMarker = "DELETE FILE:"

// maxDeletions is how many names of one report are looked at.
const maxDeletions = 20

// Deletion is what became of a coder's request to delete a file.
type Deletion struct {
	Path    string `json:"path"`              // As the coder wrote it.
	Refused string `json:"refused,omitempty"` // Why it was not deleted; empty if it was.
}

// deleteRequests are the files that report asks to delete, each once.
func deleteRequests(report string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(report, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), DeleteMarker)
		if name := strings.TrimSpace(rest); ok && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// refusals says which requests of list were refused and why; it is empty if none
// was.
func refusals(list []Deletion) string {
	var out []string
	for _, d := range list {
		if d.Refused != "" {
			out = append(out, fmt.Sprintf("%.200q (%s)", d.Path, d.Refused))
		}
	}
	return strings.Join(out, ", ")
}

// untracked lists the files of the worktree that the index does not have, the
// ignored ones included.
func (t *tree) untracked(ctx context.Context) (map[string]bool, error) {
	out, err := t.git(ctx, nil, listLimit, "ls-files", "-z", "--others")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	set := map[string]bool{}
	for _, name := range strings.Split(out, "\x00") {
		if name != "" {
			set[name] = true
		}
	}
	return set, nil
}

// remove deletes the files that report asks to delete and that are of this run:
// not in the plan's base, and either in head, the commit the coder worked on, or
// made since before was listed. The index must have been reset to head. before
// are the untracked files and nested the nested repositories from before the
// coder ran. It returns what became of each request, also with an error.
func (t *tree) remove(ctx context.Context, head, report string, before, nested map[string]bool) ([]Deletion, error) {
	requests := deleteRequests(report)
	if len(requests) == 0 {
		return nil, nil
	}
	inBase, err := t.paths(ctx, t.base)
	if err != nil {
		return nil, err
	}
	inHead, err := t.paths(ctx, head)
	if err != nil {
		return nil, err
	}
	now, err := t.untracked(ctx)
	if err != nil {
		return nil, err
	}
	// Nothing outside the worktree can be reached through it.
	root, err := os.OpenRoot(t.wt.Path)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	var out []Deletion
	for i, name := range requests {
		if i == maxDeletions {
			return append(out, Deletion{Path: name, Refused: fmt.Sprintf(
				"at most %d files are deleted for one report: this one and %d more were not looked at", maxDeletions, len(requests)-i-1)}), nil
		}
		why, err := unfit(root, name, nested)
		if err != nil {
			return out, err
		}
		// The names are git's, so another spelling that the file system takes for
		// the same file is not one of this run.
		switch {
		case why != "":
		case inBase[name]:
			why = "the plan's base has it"
		case before[name]:
			why = "it was there untracked before the coder ran"
		case !inHead[name] && !now[name]:
			why = "it is not shown to be a file of this run"
		default:
			if err := root.Remove(name); err != nil {
				return out, err
			}
		}
		out = append(out, Deletion{Path: name, Refused: why})
	}
	return out, nil
}

// paths are the names of what commit rev has.
func (t *tree) paths(ctx context.Context, rev string) (map[string]bool, error) {
	files, err := t.files(ctx, rev)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, f := range files {
		set[f.path] = true
	}
	return set, nil
}

// unfit says why name, below root, is not a file that could be deleted, whoever
// made it; it is empty if it could be.
func unfit(root *os.Root, name string, nested map[string]bool) (string, error) {
	if !filepath.IsLocal(name) || path.Clean(name) != name || strings.ContainsAny(name, "\\\x00") {
		return "not a plain relative path", nil
	}
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if strings.EqualFold(part, ".git") {
			return "it is in .git", nil
		}
	}
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "there is no such file", nil
		case errors.Is(err, syscall.ENAMETOOLONG):
			return "the name is too long", nil
		case err != nil:
			return "", err
		}
		link, last := fi.Mode()&fs.ModeSymlink != 0, i == len(parts)-1
		switch {
		case !last && link:
			return "it is below a symlink", nil
		case !last && !fi.IsDir():
			return "it is below something that is not a directory", nil
		case !last && nested[prefix]:
			return "it is in a nested repository", nil
		case last && link:
			return "it is a symlink", nil
		case last && fi.IsDir():
			return "it is a directory", nil
		case last && !fi.Mode().IsRegular():
			return "it is not a regular file", nil
		}
	}
	return "", nil
}
