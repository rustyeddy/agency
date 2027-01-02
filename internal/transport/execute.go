package transport

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/strictjson"
)

const (
	maxBundleBytes = 1 << 20
	// maxStartBytes leaves room around the largest input.
	maxStartBytes = content.MaxBytes + 64<<10
)

// Host is what the executing API needs of a flowrun.Host.
type Host interface {
	Workflows() ([]flowrun.HostedWorkflow, error)
	Register(ctx context.Context, bundle []byte) (flowrun.WorkflowRef, bool, error)
	Runs() []flowrun.HostedRun
	StartOnce(ctx context.Context, r flowrun.StartRequest) (flowrun.HostedRun, bool, error)
	Inspect(runID string) (flowrun.RunDetail, error)
	Today() (flowrun.DayUsage, bool)
}

var _ Host = (*flowrun.Host)(nil)

type runView struct {
	flowrun.HostedRun
	Input    json.RawMessage            `json:"input"`
	Outputs  map[string]json.RawMessage `json:"outputs"`
	Approval *approvalView              `json:"approval,omitempty"`
	Work     *workView                  `json:"work,omitempty"`
}

type approvalView struct {
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Step     uint64   `json:"step"`
	Outcomes []string `json:"outcomes"`
}

// workView never holds the token of a claim.
type workView struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	Step     uint64    `json:"step"`
	Outcomes []string  `json:"outcomes"`
	Attempts int       `json:"attempts"`
	Lost     bool      `json:"lost"`
	Worker   string    `json:"worker,omitempty"` // While it is claimed.
	Expires  time.Time `json:"expires,omitzero"` // While it is claimed.
}

func viewOf(d flowrun.RunDetail) runView {
	v := runView{HostedRun: d.HostedRun, Input: d.Input, Outputs: d.Outputs}
	if a := d.Approval; a != nil {
		v.Approval = &approvalView{Name: a.Name, State: a.State, Step: a.Step, Outcomes: a.Outcomes}
	}
	if w := d.Work; w != nil {
		v.Work = &workView{Name: w.Name, State: w.State, Step: w.Step, Outcomes: w.Outcomes,
			Attempts: w.Attempts, Lost: w.Lost}
		if w.Worker != "" && !w.Lost {
			v.Work.Worker, v.Work.Expires = w.Worker, w.Expires
		}
	}
	return v
}

// ExecuteHandler is the API over a host, whose runs call real models. Every
// request but that of the health needs the token.
func ExecuteHandler(host Host, token string) http.Handler {
	a := api{host}
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			fail(w, http.StatusForbidden, "the Host header must name localhost or a loopback address")
			return
		}
		if _, ok := r.Header["Origin"]; ok {
			fail(w, http.StatusForbidden, "requests with an Origin header are refused")
			return
		}
		path := r.URL.Path
		if path == "/api/health" && r.Method == http.MethodGet {
			write(w, http.StatusOK, map[string]any{"ok": true, "mode": "execute"})
			return
		}
		given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(given))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 || !bearer || token == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, "a valid bearer token is required")
			return
		}
		switch id, isRun := strings.CutPrefix(path, "/api/v1/runs/"); {
		case path == "/api/health":
			method(w, r, handlers{"GET": nil})
		case path == "/api/v1/workflows":
			method(w, r, handlers{"GET": a.workflows, "POST": a.register})
		case path == "/api/v1/runs":
			method(w, r, handlers{"GET": a.runs, "POST": a.start})
		case path == "/api/v1/usage":
			method(w, r, handlers{"GET": a.usage})
		case isRun && id != "" && !strings.Contains(id, "/"):
			method(w, r, handlers{"GET": func(w http.ResponseWriter, _ *http.Request) { a.run(w, id) }})
		default:
			fail(w, http.StatusNotFound, "no such path")
		}
	})
}

type handlers map[string]http.HandlerFunc

// method calls the handler of the request's method.
func method(w http.ResponseWriter, r *http.Request, h handlers) {
	if f := h[r.Method]; f != nil {
		f(w, r)
		return
	}
	allowed := "GET"
	if _, ok := h["POST"]; ok {
		allowed = "GET, POST"
	}
	w.Header().Set("Allow", allowed)
	fail(w, http.StatusMethodNotAllowed, "method not allowed")
}

// loopbackHost reports whether a Host header, with or without a port, names
// localhost or a loopback address.
func loopbackHost(header string) bool {
	host, _, err := net.SplitHostPort(header)
	if err != nil {
		host = header
		if inner, ok := strings.CutPrefix(host, "["); ok {
			if inner, ok = strings.CutSuffix(inner, "]"); ok {
				host = inner
			}
		}
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type api struct{ host Host }

func (a api) workflows(w http.ResponseWriter, _ *http.Request) {
	list, err := a.host.Workflows()
	if err != nil {
		failWith(w, err)
		return
	}
	write(w, http.StatusOK, map[string]any{"workflows": list})
}

func (a api) register(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r, maxBundleBytes)
	if !ok {
		return
	}
	ref, created, err := a.host.Register(r.Context(), body)
	if err != nil {
		failWith(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	write(w, status, map[string]any{"id": ref.ID, "version": ref.Version, "created": created})
}

func (a api) runs(w http.ResponseWriter, _ *http.Request) {
	list := a.host.Runs()
	if list == nil { // Only a closed host has no list.
		failWith(w, flowrun.ErrHostClosed)
		return
	}
	write(w, http.StatusOK, map[string]any{"runs": list})
}

func (a api) start(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r, maxStartBytes)
	if !ok {
		return
	}
	request, err := decodeStart(body)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	// Here, with its white space: the body may be longer than the input, and a
	// repeated start is answered without preparing it.
	if len(request.Input) > content.MaxBytes {
		fail(w, http.StatusRequestEntityTooLarge, "the input is too large")
		return
	}
	run, created, err := a.host.StartOnce(r.Context(), request)
	if err != nil {
		failWith(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", "/api/v1/runs/"+run.RunID)
	}
	write(w, status, run)
}

func (a api) run(w http.ResponseWriter, id string) {
	d, err := a.host.Inspect(id)
	if err != nil {
		failWith(w, err)
		return
	}
	write(w, http.StatusOK, viewOf(d))
}

func (a api) usage(w http.ResponseWriter, _ *http.Request) {
	u, ok := a.host.Today()
	if !ok {
		failWith(w, errors.New("the host has no daily cap"))
		return
	}
	write(w, http.StatusOK, u)
}

// readBody reads a body of at most limit bytes, and answers if it cannot.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		fail(w, http.StatusRequestEntityTooLarge, "the body is too large")
	case err != nil:
		fail(w, http.StatusBadRequest, "the body could not be read")
	}
	return body, err == nil
}

// decodeStart decodes the body of a start. Every field is known by its exact
// name and no key is given twice. All but input must be there and not be null.
func decodeStart(body []byte) (flowrun.StartRequest, error) {
	var none flowrun.StartRequest
	if err := strictjson.CheckObject(body); err != nil {
		return none, err
	}
	var fields, ref map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return none, errors.New("not one JSON object")
	}
	for name := range fields {
		if name != "request_id" && name != "workflow" && name != "input" {
			return none, errors.New("unknown field: the fields are request_id, workflow and input")
		}
	}
	r := flowrun.StartRequest{Input: fields["input"]}
	if err := required(fields["request_id"], "request_id", &r.ID); err != nil {
		return none, err
	}
	if err := required(fields["workflow"], "workflow", &ref); err != nil {
		return none, err
	}
	for name := range ref {
		if name != "id" && name != "version" {
			return none, errors.New("unknown field: the fields of workflow are id and version")
		}
	}
	if err := required(ref["id"], "workflow.id", &r.Workflow.ID); err != nil {
		return none, err
	}
	if err := required(ref["version"], "workflow.version", &r.Workflow.Version); err != nil {
		return none, err
	}
	return r, nil
}

// required decodes the value of a field that must be there.
func required(value json.RawMessage, name string, into any) error {
	switch {
	case value == nil:
		return errors.New(name + " is missing")
	case string(value) == "null" || json.Unmarshal(value, into) != nil:
		return errors.New(name + " has the wrong type")
	}
	return nil
}

// failWith answers with the error of a host. The cause of an unexpected one is
// logged and not told.
func failWith(w http.ResponseWriter, err error) {
	var status int
	switch {
	case errors.Is(err, flowrun.ErrHostClosed):
		status = http.StatusServiceUnavailable
	case errors.Is(err, content.ErrTooLarge):
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, flowrun.ErrReserved), errors.Is(err, flowrun.ErrRegistered),
		errors.Is(err, flowrun.ErrRequestReused):
		status = http.StatusConflict
	case errors.Is(err, flowrun.ErrNoWorkflow), errors.Is(err, flowrun.ErrNoRun):
		status = http.StatusNotFound
	case errors.Is(err, flowrun.ErrRefused):
		status = http.StatusUnprocessableEntity
	default:
		slog.Error("the request failed", "error", err)
		fail(w, http.StatusInternalServerError, "internal error")
		return
	}
	fail(w, status, err.Error())
}

func fail(w http.ResponseWriter, status int, message string) {
	write(w, status, map[string]string{"error": message})
}
