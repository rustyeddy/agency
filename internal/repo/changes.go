package repo

// Reads of what one commit changes, and of its message.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// maxChangedPaths is how many paths Changes takes.
	maxChangedPaths = 200
	// maxChangeBytes is the size above which Changes does not read a file.
	maxChangeBytes = 1 << 20
)

// Change is what one commit does to one path.
type Change struct {
	Status string // As `git diff-tree --raw` has it.
	Mode   string // Of the new side; 000000 for a deleted path.
	Path   string
	Size   int64  // Zero for a deleted path, a symlink and a submodule.
	Binary bool   // The patch holds a NUL or is not UTF-8.
	Lines  []Line // The lines the commit adds.
}

// Line is one added line, without its newline.
type Line struct {
	Number int // In the new file.
	Text   string
}

// Changes returns what commit changes compared with parent; a renamed file is a
// deletion and an addition. A deleted path, a symlink and a submodule have no
// Size and no Lines, and a file over 1 MiB has no Lines. More than 200
// paths is an error. No error holds a path or anything of a file.
func (r *Repo) Changes(ctx context.Context, parent, commit string) ([]Change, error) {
	if err := checkSHAs(parent, commit); err != nil {
		return nil, err
	}
	// git's own messages can quote a path, so they are not passed on.
	failed := func(what string) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s of commit %s: %w", what, commit, err)
		}
		return fmt.Errorf("%s of commit %s: git failed or its output is unexpected", what, commit)
	}
	out, err := r.gitRaw(ctx, "diff-tree", "-r", "--raw", "-z", "--no-renames", "--no-commit-id",
		"--ignore-submodules=none", parent, commit)
	if err != nil {
		return nil, failed("list the changes")
	}
	if out == "" {
		return nil, nil
	}
	// Each path is ":oldmode newmode oldsha newsha status" NUL path NUL.
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(f)%2 != 0 {
		return nil, failed("list the changes")
	}
	if len(f)/2 > maxChangedPaths {
		return nil, fmt.Errorf("commit %s changes more than %d paths", commit, maxChangedPaths)
	}
	var changes []Change
	for i := 0; i < len(f); i += 2 {
		meta := strings.Fields(f[i])
		if len(meta) != 5 || !strings.HasPrefix(meta[0], ":") {
			return nil, failed("list the changes")
		}
		c := Change{Status: meta[4], Mode: meta[1], Path: f[i+1]}
		if c.Status != "D" && c.Mode != "120000" && c.Mode != "160000" {
			if checkSHAs(meta[3]) != nil {
				return nil, failed("list the changes")
			}
			size, err := r.git(ctx, "cat-file", "-s", meta[3])
			if err != nil {
				return nil, failed("read the size of a file")
			}
			if c.Size, err = strconv.ParseInt(size, 10, 64); err != nil {
				return nil, failed("read the size of a file")
			}
			if c.Size <= maxChangeBytes {
				// --text: an attribute could otherwise hide a file as binary.
				patch, err := r.gitRaw(ctx, "--literal-pathspecs", "diff-tree", "-p", "-U0", "--text", "--no-renames",
					"--no-ext-diff", "--no-textconv", "--no-color", "--no-commit-id", parent, commit, "--", c.Path)
				if err != nil {
					return nil, failed("read a patch")
				}
				c.Binary = strings.ContainsRune(patch, 0) || !utf8.ValidString(patch)
				if c.Lines, err = addedLines(patch); err != nil {
					return nil, failed("read a patch")
				}
			}
		}
		changes = append(changes, c)
	}
	return changes, nil
}

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// addedLines returns the lines a patch adds. Hunks are read by the counts in
// their headers, not by how a line starts: an added line can look like a header.
func addedLines(patch string) ([]Line, error) {
	unfit := errors.New("a patch does not fit its hunk headers")
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	var added []Line
	hunks := false // Whether a hunk of the present file was read.
	for i := 0; i < len(lines); i++ {
		switch l := lines[i]; {
		case strings.HasPrefix(l, "diff --git "):
			hunks = false
		case strings.HasPrefix(l, "@@ "):
			m := hunkHeader.FindStringSubmatch(l)
			if m == nil {
				return nil, unfit
			}
			var n [3]int // Old count, new start, new count.
			for j, s := range m[1:] {
				if s == "" {
					n[j] = 1
					continue
				}
				v, err := strconv.Atoi(s)
				if err != nil {
					return nil, unfit
				}
				n[j] = v
			}
			old, number, new := n[0], n[1], n[2]
			for old > 0 || new > 0 {
				i++
				if i == len(lines) || lines[i] == "" {
					return nil, unfit
				}
				switch kind := lines[i][0]; {
				case kind == '+' && new > 0:
					added = append(added, Line{Number: number, Text: lines[i][1:]})
					number++
					new--
				case kind == '-' && old > 0:
					old--
				case kind != '\\': // Not "\ No newline at end of file".
					return nil, unfit
				}
			}
			hunks = true
		case hunks && !strings.HasPrefix(l, `\`):
			return nil, unfit
		}
	}
	return added, nil
}

// Message returns the whole message of commit, as its object holds it.
func (r *Repo) Message(ctx context.Context, commit string) (string, error) {
	if err := checkSHAs(commit); err != nil {
		return "", err
	}
	out, err := r.gitRaw(ctx, "cat-file", "commit", commit)
	if err != nil {
		return "", fmt.Errorf("read the message of commit %s: %w", commit, err)
	}
	_, message, _ := strings.Cut(out, "\n\n")
	return message, nil
}
