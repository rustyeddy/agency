package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/proc"
)

const (
	quotaTimeout = 20 * time.Second
	logTail      = 4 << 20
	logMaxAge    = 7 * 24 * time.Hour
	logMaxFiles  = 50
)

// Quota reads the plan's usage windows from the Codex app server, and from the
// newest session log if the app server cannot be used. It makes no model call.
// The only app-server methods used are initialize and account/rateLimits/read;
// the reset-credit method is never called.
func (a *Agent) Quota(ctx context.Context) (llm.Quota, error) {
	ctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	q, err := a.appServerQuota(ctx)
	if err == nil {
		return q, nil
	}
	if lq, lerr := a.logQuota(); lerr == nil {
		return lq, nil
	}
	return llm.Quota{}, fmt.Errorf("%w: app server: %s", llm.ErrQuotaUnknown, llm.Redact(err.Error()))
}

type window struct {
	UsedPercent *float64 `json:"usedPercent"`
	Minutes     *int64   `json:"windowDurationMins"`
	ResetsAt    *int64   `json:"resetsAt"`
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (a *Agent) appServerQuota(ctx context.Context) (llm.Quota, error) {
	dir, cleanup, err := a.workdir()
	if err != nil {
		return llm.Quota{}, err
	}
	defer cleanup()
	cmd := exec.CommandContext(ctx, a.Path, "app-server", "--listen", "stdio://")
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, append([]string{}, a.Env...), proc.WaitDelay
	proc.Isolate(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return llm.Quota{}, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return llm.Quota{}, err
	}
	if err := cmd.Start(); err != nil {
		return llm.Quota{}, err
	}
	defer func() { _ = in.Close(); proc.KillGroup(cmd); _ = cmd.Wait() }()

	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	send := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = in.Write(append(b, '\n'))
		return err
	}
	await := func(id int) (json.RawMessage, error) {
		for sc.Scan() {
			var m rpcMessage
			if json.Unmarshal(sc.Bytes(), &m) != nil || string(m.ID) != fmt.Sprint(id) {
				continue // A notification or another message.
			}
			if m.Error != nil {
				return nil, errors.New("app server: " + llm.Redact(m.Error.Message))
			}
			return m.Result, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("app server closed before answering")
	}
	if err := send(map[string]any{"id": 1, "method": "initialize",
		"params": map[string]any{"clientInfo": map[string]any{"name": "agency", "version": "1"}}}); err != nil {
		return llm.Quota{}, err
	}
	if _, err := await(1); err != nil {
		return llm.Quota{}, err
	}
	if err := send(map[string]any{"method": "initialized"}); err != nil {
		return llm.Quota{}, err
	}
	if err := send(map[string]any{"id": 2, "method": "account/rateLimits/read",
		"params": map[string]any{"excludeResetCreditDetails": true}}); err != nil {
		return llm.Quota{}, err
	}
	res, err := await(2)
	if err != nil {
		return llm.Quota{}, err
	}
	var r struct {
		Allowed   *bool `json:"ordinaryUsageAllowed"`
		RateLimit *struct {
			Primary, Secondary *window
			Reached            *string `json:"rateLimitReachedType"`
		} `json:"rateLimits"`
	}
	if err := json.Unmarshal(res, &r); err != nil || r.RateLimit == nil {
		return llm.Quota{}, errors.New("app server: unreadable rateLimits response")
	}
	q := llm.Quota{Source: "codex_app_server"}
	q.Windows = windows(map[string]*window{"primary": r.RateLimit.Primary, "secondary": r.RateLimit.Secondary}, a.now(), false)
	q.Reached = r.RateLimit.Reached != nil || (r.Allowed != nil && !*r.Allowed)
	if len(q.Windows) == 0 && !q.Reached {
		return llm.Quota{}, errors.New("app server: no usage windows reported")
	}
	return q, nil
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// windows lists the known windows in a fixed order. With skipStale, a window
// whose reset time has passed is dropped: a log snapshot older than its window
// says nothing about the present.
func windows(m map[string]*window, now time.Time, skipStale bool) []llm.QuotaWindow {
	var out []llm.QuotaWindow
	for _, name := range []string{"primary", "secondary"} {
		w := m[name]
		if w == nil || w.UsedPercent == nil {
			continue
		}
		if skipStale && (w.ResetsAt == nil || *w.ResetsAt <= now.Unix()) {
			continue
		}
		out = append(out, llm.QuotaWindow{Name: name, UsedPercent: *w.UsedPercent, WindowMinutes: w.Minutes, ResetsAt: w.ResetsAt})
	}
	return out
}

// logQuota reads the most recent valid rate_limits snapshot from the recent
// session logs: files modified within logMaxAge, at most logMaxFiles of them.
// Every one is read, and the snapshot with the newest event timestamp wins: a
// file's modification time says nothing about when its last snapshot was taken
// (an older session can be written to later). A snapshot without a readable
// timestamp ranks below any that has one. Only the rate_limits object is decoded; no conversation
// content is kept. Ephemeral runs (the ones agency starts) write no log, so
// this reflects the operator's own interactive use.
func (a *Agent) logQuota() (llm.Quota, error) {
	root := ""
	if h := a.Getenv("CODEX_HOME"); h != "" {
		root = filepath.Join(h, "sessions")
	} else if h := a.Getenv("HOME"); h != "" {
		root = filepath.Join(h, ".codex", "sessions")
	} else {
		return llm.Quota{}, errors.New("no session directory")
	}
	files, err := recentLogs(root, a.now().Add(-logMaxAge))
	if err != nil {
		return llm.Quota{}, err
	}
	var best llm.Quota
	var bestAt time.Time
	found := false
	for _, f := range files {
		// Files come newest-modified first, so among equal timestamps (or none)
		// the most recently written file is kept.
		if q, at, ok := a.snapshotIn(f); ok && (!found || at.After(bestAt)) {
			best, bestAt, found = q, at, true
		}
	}
	if !found {
		return llm.Quota{}, errors.New("no current rate_limits snapshot in the recent session logs")
	}
	return best, nil
}

// recentLogs lists *.jsonl files under root modified since cutoff, newest
// first, at most logMaxFiles.
func recentLogs(root string, cutoff time.Time) ([]string, error) {
	type logFile struct {
		path string
		mod  time.Time
	}
	var all []logFile
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && info.Mode().IsRegular() && info.ModTime().After(cutoff) {
			all = append(all, logFile{p, info.ModTime()})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod.After(all[j].mod) })
	if len(all) > logMaxFiles {
		all = all[:logMaxFiles]
	}
	paths := make([]string, len(all))
	for i, f := range all {
		paths[i] = f.path
	}
	return paths, nil
}

// snapshotIn finds the last rate_limits object of a log's tail whose windows
// have not all reset, and the event timestamp of its line (zero when absent or
// unreadable).
func (a *Agent) snapshotIn(file string) (llm.Quota, time.Time, bool) {
	f, err := os.Open(file)
	if err != nil {
		return llm.Quota{}, time.Time{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return llm.Quota{}, time.Time{}, false
	}
	off := max(st.Size()-logTail, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, off, st.Size()-off))
	if err != nil {
		return llm.Quota{}, time.Time{}, false
	}
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"rate_limits"`)) {
			continue
		}
		var l struct {
			Timestamp string `json:"timestamp"`
			Payload   struct {
				RateLimits *struct {
					Primary, Secondary *logWindow
					Reached            *string `json:"rate_limit_reached_type"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[i], &l) != nil || l.Payload.RateLimits == nil {
			continue
		}
		rl, ws := l.Payload.RateLimits, map[string]*window{}
		for name, w := range map[string]*logWindow{"primary": rl.Primary, "secondary": rl.Secondary} {
			if w != nil {
				ws[name] = &window{UsedPercent: w.Used, Minutes: w.Minutes, ResetsAt: w.Resets}
			}
		}
		if q := (llm.Quota{Source: "codex_session_log", Windows: windows(ws, a.now(), true), Reached: rl.Reached != nil}); len(q.Windows) > 0 {
			at, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
			return q, at, true
		}
		return llm.Quota{}, time.Time{}, false // The newest snapshot of this file is stale, so is the rest of it.
	}
	return llm.Quota{}, time.Time{}, false
}

type logWindow struct {
	Used    *float64 `json:"used_percent"`
	Minutes *int64   `json:"window_minutes"`
	Resets  *int64   `json:"resets_at"`
}
