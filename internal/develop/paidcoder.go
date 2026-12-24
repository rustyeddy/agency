package develop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/llm/claudecode"
	"github.com/rustyeddy/agency/internal/proc"
)

// minPaidBudget is the smallest --max-budget-usd a paid coder is started with.
const minPaidBudget = 0.10

// OpenRouterCoder is the PaidCoder: the Claude Code CLI as ClaudeCoder runs it,
// in the same kind of container, but billed per use by OpenRouter (see
// claudecode.OpenRouter) as anthropic/claude-sonnet-5.6.
//
// No Claude login is mounted and no setup token is passed. The key reaches the
// container as ClaudeCoder's setup token does: in the podman client's
// environment, copied in by name. It is in the CLI's environment, so possibly
// readable by the model. The plan and the code go to OpenRouter. There is no
// host mode.
//
// # Cost
//
// The CLI checks --max-budget-usd only after each request, so a call may pass it
// by one whole request: at most a full context of input and the largest answer,
// at the highest listed rates. The budget given is what is left of the cap, or
// less, so that with that request it stays within the run's ceiling. This rests
// on the CLI's behaviour as seen with Claude Code 2.1.358 and on the listed
// prices being what is charged; neither is enforced here.
type OpenRouterCoder struct {
	Path       string        // The claude executable; empty means "claude" on PATH.
	Image      string        // As ClaudeCoder.Image.
	PodmanPath string        // As ClaudeCoder.PodmanPath.
	Timeout    time.Duration // Zero means 30 minutes.
	KeyEnv     string        // The name of the variable holding the OpenRouter key.
	Getenv     func(string) string
	Prices     PriceSource
}

var _ PaidCoder = (*OpenRouterCoder)(nil)

// worstRequest is the most one request of a paid coder can cost.
func worstRequest(p Price) float64 {
	return claudecode.MaxContextTokens*p.Input + claudecode.MaxOutputTokens*p.Output
}

type paidBox struct {
	exe    string
	podman podmanSetup
	getenv func(string) string
}

// prepare finds what a call needs, so that what is missing is known before a
// call is recorded as made.
func (c *OpenRouterCoder) prepare(ctx context.Context) (paidBox, error) {
	b := paidBox{getenv: c.Getenv}
	if b.getenv == nil {
		b.getenv = os.Getenv
	}
	if err := CheckKey(b.getenv(c.KeyEnv)); err != nil {
		return b, err
	}
	name := c.Path
	if name == "" {
		name = "claude"
	}
	var err error
	if b.exe, err = proc.LookPath(name, b.getenv("PATH")); err != nil {
		return b, err
	}
	path, err := lookPodman(c.PodmanPath, os.Getenv("PATH"))
	if err != nil {
		return b, err
	}
	if b.podman, err = preparePodman(ctx, path); err != nil {
		return b, err
	}
	return b, requireImage(ctx, b.podman, c.image())
}

func (c *OpenRouterCoder) image() string {
	if c.Image == "" {
		return defaultCoderImage
	}
	return c.Image
}

// QuoteCode implements PaidCoder. A call is expected to cost at least the
// smallest budget it is started with.
func (c *OpenRouterCoder) QuoteCode(ctx context.Context, _ Task) (Quote, error) {
	if c.Prices == nil {
		return Quote{}, errors.New("claude coder: no prices")
	}
	price, err := c.Prices.Price(ctx, PaidCoderModel)
	if err == nil {
		_, err = c.prepare(ctx)
	}
	if err != nil {
		return Quote{}, fmt.Errorf("claude coder: %w", err)
	}
	return Quote{Expected: minPaidBudget, Least: worstRequest(price) + minPaidBudget}, nil
}

// CodePaid implements PaidCoder; dir is as for ClaudeCoder.Code.
func (c *OpenRouterCoder) CodePaid(ctx context.Context, dir string, task Task, room Room) (Result, error) {
	// Until a container is about to be started, a failure is known to be free.
	fail := func(err error) (Result, error) {
		return Result{Billing: llm.BillingMetered, CostUSD: new(float64)}, fmt.Errorf("claude coder: %w", err)
	}
	if err := requireWorktree(ctx, dir); err != nil {
		return fail(err)
	}
	if c.Prices == nil {
		return fail(errors.New("no prices"))
	}
	price, err := c.Prices.Price(ctx, PaidCoderModel)
	if err != nil {
		return fail(err)
	}
	// Rounded down to a millionth of a dollar, which is what the CLI is told.
	budget := math.Floor(min(room.Left, room.Ceiling-worstRequest(price))*1e6+1e-3) / 1e6
	if !(budget >= minPaidBudget) {
		return fail(fmt.Errorf("%w: a budget of $%.4f is below the $%.2f a paid call needs", errLimit, budget, minPaidBudget))
	}
	box, err := c.prepare(ctx)
	if err != nil {
		return fail(err)
	}
	req, err := coderRequest(task)
	if err != nil {
		return fail(err)
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultCoderTimeout
	}
	agent := claudecode.New(box.exe, PaidCoderModel, "", box.getenv)
	agent.Tools, agent.PermissionMode = claudeTools, claudePermissionMode
	agent.Timeout, agent.Strict = timeout, true
	agent.OpenRouter = &claudecode.OpenRouter{KeyEnv: c.KeyEnv}
	launch, launched := c.launch(box.podman, box.exe, timeout), false
	res, err := agent.RunIn(ctx, dir, req, claudecode.WithMaxBudget(budget),
		claudecode.WithLaunch(func(dir string, args, env []string) (claudecode.Command, error) {
			cmd, err := launch(dir, args, env)
			launched = launched || err == nil
			return cmd, err
		}))
	if err != nil && !launched {
		return fail(err)
	}
	out := Result{Summary: res.Text, Billing: llm.BillingMetered, Model: PaidCoderModel, Served: res.Served.Model}
	if usd, ok := res.Usage.TrustedCost(); ok {
		out.CostUSD = &usd
	}
	switch {
	case errors.Is(err, claudecode.ErrBudget):
		return out, fmt.Errorf("claude coder: %w: %w", errLimit, err)
	case err != nil:
		return out, fmt.Errorf("claude coder: %w", err)
	}
	return out, nil
}

// launch is ClaudeCoder's, with the paid mode's variables in place of a login.
func (c *OpenRouterCoder) launch(podman podmanSetup, exe string, timeout time.Duration) claudecode.LaunchFunc {
	box := &ClaudeCoder{Image: c.Image}
	return launchCoder(podman, timeout, func(run []string, dir string, args, env []string) ([]string, []string, error) {
		var login, podmanEnv []string
		for _, v := range env {
			name, _, _ := strings.Cut(v, "=")
			switch {
			case name == claudecode.AuthTokenVar:
				// Never on the command line: podman copies it in by name.
				login, podmanEnv = append(login, "--env", name), append(podmanEnv, v)
			case slices.Contains(claudecode.OpenRouterEnvNames, name):
				login = append(login, "--env", v)
			}
		}
		boxArgs, err := box.boxArgs(run, dir, exe, login, args)
		return boxArgs, podmanEnv, err
	})
}
