package develop

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"unicode"
	"unicode/utf8"
)

// MaxPlanBytes bounds a plan file.
const MaxPlanBytes = 64 << 10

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
	switch {
	case err != nil:
		return "", fmt.Errorf("plan: %w", err)
	case len(data) > MaxPlanBytes:
		return "", fmt.Errorf("plan %s is larger than %d bytes", path, MaxPlanBytes)
	case !utf8.Valid(data):
		return "", fmt.Errorf("plan %s is not UTF-8", path)
	case len(bytes.TrimSpace(data)) == 0:
		return "", fmt.Errorf("plan %s is blank", path)
	}
	line := 1
	for _, c := range string(data) {
		switch {
		case c == '\n':
			line++
		case c != '\t' && (unicode.IsControl(c) || unicode.Is(unicode.Cf, c)):
			return "", fmt.Errorf("plan %s line %d holds the hidden character %U: remove it", path, line, c)
		}
	}
	return string(data), nil
}
