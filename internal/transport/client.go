package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"syscall"
	"time"

	"github.com/rustyeddy/agency/internal/flowrun"
)

// Client calls, as the operator, the executing API of a server on this computer.
type Client struct {
	address, token string
	http           *http.Client
}

// NewClient is a client of the server at address, a host and port that must be
// loopback, with the operator's token kept in dir. It makes no token. The token
// is sent to a loopback address only, through no proxy and after no redirect.
func NewClient(address, dir string) (*Client, error) {
	_, port, err := net.SplitHostPort(address)
	if err == nil {
		_, err = strconv.ParseUint(port, 10, 16)
	}
	if err != nil || !loopbackHost(address) {
		return nil, fmt.Errorf("server address %q is not a loopback address with a port: use 127.0.0.1:PORT, [::1]:PORT or localhost:PORT", address)
	}
	token, err := ReadOperatorToken(dir)
	if err != nil {
		return nil, err
	}
	// Looked at again once a name is resolved, before anything is connected.
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: loopbackOnly}
	return &Client{address: address, token: token, http: &http.Client{
		Timeout:       2 * time.Minute,
		Transport:     &http.Transport{Proxy: nil, DialContext: dialer.DialContext, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// loopbackOnly refuses to connect to an address that is not loopback.
func loopbackOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s is not a loopback address", address)
	}
	return nil
}

// Runs returns every hosted run, oldest first.
func (c *Client) Runs(ctx context.Context) ([]flowrun.HostedRun, error) {
	var out struct {
		Runs []flowrun.HostedRun `json:"runs"`
	}
	err := c.do(ctx, http.MethodGet, "/runs", nil, &out)
	return out.Runs, err
}

// Run returns a run with its content.
func (c *Client) Run(ctx context.Context, runID string) (RunView, error) {
	var out RunView
	err := c.do(ctx, http.MethodGet, runPath(runID), nil, &out)
	return out, err
}

// Decide decides the approval that waits at a step.
func (c *Client) Decide(ctx context.Context, runID string, step uint64, d flowrun.Decision) error {
	return c.act(ctx, stepPath(runID, step, "decide"), map[string]any{"outcome": d.Outcome, "reason": d.Reason})
}

// OfferAgain lets a lost step be claimed once more.
func (c *Client) OfferAgain(ctx context.Context, runID string, step uint64, by, reason string) error {
	return c.act(ctx, stepPath(runID, step, "offer"), map[string]any{"by": by, "reason": reason})
}

// Settle finishes a lost step. The reason of result is not used: it is reason.
func (c *Client) Settle(ctx context.Context, runID string, step uint64, by, reason string, result flowrun.WorkerResult) error {
	body := map[string]any{"by": by, "reason": reason, "outcome": result.Outcome}
	if len(result.Output) > 0 {
		body["output"] = result.Output
	}
	return c.act(ctx, stepPath(runID, step, "settle"), body)
}

// Resume takes up a failed run again.
func (c *Client) Resume(ctx context.Context, runID string) error {
	return c.act(ctx, runPath(runID)+"/resume", nil)
}

// act sends a request of the operator, which is done only if the answer says so.
func (c *Client) act(ctx context.Context, path string, body any) error {
	var answer map[string]any
	if err := c.do(ctx, http.MethodPost, path, body, &answer); err != nil {
		return err
	}
	if len(answer) != 1 || answer["ok"] != true {
		return errors.New("the answer of the server does not say that it was done")
	}
	return nil
}

func runPath(runID string) string { return "/runs/" + url.PathEscape(runID) }

func stepPath(runID string, step uint64, action string) string {
	return runPath(runID) + "/steps/" + strconv.FormatUint(step, 10) + "/" + action
}

// do sends a request, with body as JSON unless it is nil, and decodes the answer,
// which must be a 200 and one JSON value, into into.
func (c *Client) do(ctx context.Context, method, path string, body, into any) error {
	var reader io.Reader
	if body != nil {
		var data bytes.Buffer
		// Escaping of HTML would make an output larger.
		enc := json.NewEncoder(&data)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(body); err != nil {
			return err
		}
		reader = &data
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.address+"/api/v1"+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("no answer from %s: is `agency serve --execute` running? %w", c.address, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var told struct{ Error string }
		if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&told) != nil || told.Error == "" {
			told.Error = http.StatusText(res.StatusCode)
		}
		return fmt.Errorf("the server answered %d: %w", res.StatusCode, errors.New(told.Error))
	}
	data, err := io.ReadAll(res.Body)
	if err == nil {
		err = json.Unmarshal(data, into)
	}
	if err != nil {
		return fmt.Errorf("the answer of the server cannot be read: %w", err)
	}
	return nil
}
