package develop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Result is what a Coder reports about its work.
type Result struct {
	Summary string
	// CostUSD is the cost in US dollars that the coder reported. Nil means the
	// cost is unknown, which is not the same as zero. For ClaudeCoder on a
	// subscription it is the CLI's notional figure, not an amount billed.
	CostUSD *float64
}

// Coder implements a plan by changing files in the worktree at dir.
type Coder interface {
	Code(ctx context.Context, dir string, plan Plan) (Result, error)
}

// FakeCoder is a Coder for tests. If Func is set it is the whole behavior.
// Otherwise Files (relative path to content) are written inside the worktree
// and Result and Err are returned.
type FakeCoder struct {
	Func   func(ctx context.Context, dir string, plan Plan) (Result, error)
	Files  map[string]string
	Result Result
	Err    error
}

// Code implements Coder.
func (f FakeCoder) Code(ctx context.Context, dir string, plan Plan) (Result, error) {
	if f.Func != nil {
		return f.Func(ctx, dir, plan)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Result{}, fmt.Errorf("fake coder: %w", err)
	}
	defer root.Close()
	for name, content := range f.Files {
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return Result{}, fmt.Errorf("fake coder: %w", err)
		}
		if err := root.WriteFile(name, []byte(content), 0o644); err != nil {
			return Result{}, fmt.Errorf("fake coder: %w", err)
		}
	}
	return f.Result, f.Err
}
