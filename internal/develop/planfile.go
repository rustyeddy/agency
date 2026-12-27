package develop

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxPlanBytes bounds a plan.
const MaxPlanBytes = 64 << 10

// PlanHeading is the first line of an issue comment that holds a plan.
const PlanHeading = "## Plan"

// CommentPlan returns the plan that the body of an issue comment holds, and
// whether it holds one. name is what an error calls it. The plan is what follows
// the heading line, with CRLF made LF, leading blank lines dropped and trailing
// white space made one line break; it is checked as that of ReadPlan.
func CommentPlan(name, body string) (plan string, ok bool, err error) {
	first, rest, _ := strings.Cut(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if strings.TrimRightFunc(first, unicode.IsSpace) != PlanHeading {
		return "", false, nil
	}
	for {
		line, after, more := strings.Cut(rest, "\n")
		if !more || strings.TrimSpace(line) != "" {
			break
		}
		rest = after
	}
	if rest = strings.TrimRightFunc(rest, unicode.IsSpace); rest != "" {
		rest += "\n"
	}
	if err := checkPlan(name, []byte(rest)); err != nil {
		return "", true, err
	}
	return rest, true, nil
}

// ReadPlan returns the exact bytes of the plan file. A plan must be all visible
// to the person who approves it, so control and format characters are refused.
func ReadPlan(path string) (string, error) {
	// Looked at before opening: opening a pipe would wait for a writer.
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("plan: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("plan %s is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("plan: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxPlanBytes+1))
	if err != nil {
		return "", fmt.Errorf("plan: %w", err)
	}
	if err := checkPlan(path, data); err != nil {
		return "", err
	}
	return string(data), nil
}

// checkPlan refuses a plan that is too large, not UTF-8 or blank, or that holds
// a hidden character; name is what an error calls it.
func checkPlan(name string, data []byte) error {
	switch {
	case len(data) > MaxPlanBytes:
		return fmt.Errorf("plan %s is larger than %d bytes", name, MaxPlanBytes)
	case !utf8.Valid(data):
		return fmt.Errorf("plan %s is not UTF-8", name)
	case len(bytes.TrimSpace(data)) == 0:
		return fmt.Errorf("plan %s is blank", name)
	}
	line := 1
	for _, c := range string(data) {
		switch {
		case c == '\n':
			line++
		case c != '\t' && (unicode.IsControl(c) || unicode.Is(unicode.Cf, c)):
			return fmt.Errorf("plan %s line %d holds the hidden character %U: remove it", name, line, c)
		}
	}
	return nil
}
