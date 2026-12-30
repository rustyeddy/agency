package github

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	sha      = "1111111111111111111111111111111111111111"
	otherSHA = "2222222222222222222222222222222222222222"

	pullPath    = "repos/owner/docs/pulls/7"
	reviewsPath = "repos/owner/docs/pulls/7/reviews?per_page=100"
	runsPath    = "repos/owner/docs/commits/" + sha + "/check-runs?filter=all&per_page=100"
	statusPath  = "repos/owner/docs/commits/" + sha + "/status?per_page=100"
)

var id = PullRequestID{Repo: "owner/docs", Number: 7}

func pull(state, head string) string {
	return `{"number":7,"html_url":"https://github.com/Owner/Docs/pull/7","state":"` + state + `","head":{"ref":"topic","sha":"` + head + `"}}`
}

// fake answers each path with its replies in turn, the last one repeatedly.
type fake struct {
	replies map[string][]string
	paths   []string
}

func good() *fake {
	return &fake{replies: map[string][]string{
		pullPath:    {pull("open", sha)},
		reviewsPath: {`[{"id":1,"state":"APPROVED","commit_id":"` + otherSHA + `"},{"id":2,"state":"PENDING"}]`},
		runsPath:    {`{"total_count":2,"check_runs":[{"name":"build","status":"completed","conclusion":"failure"},{"name":"test","status":"queued","conclusion":null}]}`},
		statusPath:  {`{"state":"pending","total_count":1,"statuses":[{"context":"lint","state":"pending"}]}`},
	}}
}

func (f *fake) get(_ context.Context, path string, v any) error {
	f.paths = append(f.paths, path)
	replies := f.replies[path]
	if len(replies) == 0 {
		return errors.New("unexpected path " + path)
	}
	if len(replies) > 1 {
		f.replies[path] = replies[1:]
	}
	return json.Unmarshal([]byte(replies[0]), v)
}

func reader(t *testing.T, f *fake) *Reader {
	t.Helper()
	r, err := NewReader(f.get)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestEvidence(t *testing.T) {
	f := good()
	got, err := reader(t, f).Evidence(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	want := Evidence{
		Head:      Head{PR: id, URL: "https://github.com/Owner/Docs/pull/7", State: "open", SHA: sha},
		Reviews:   []Review{{ID: 1, State: "APPROVED", CommitID: otherSHA}},
		CheckRuns: []CheckRun{{Name: "build", Status: "completed", Conclusion: "failure"}, {Name: "test", Status: "queued"}},
		Statuses:  []CommitStatus{{Context: "lint", State: "pending"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("evidence:\n got %+v\nwant %+v", got, want)
	}
	paths := []string{pullPath, reviewsPath, runsPath, statusPath, pullPath}
	if !reflect.DeepEqual(f.paths, paths) {
		t.Errorf("paths %q, want %q", f.paths, paths)
	}
}

func TestHeadReadsOnlyThePull(t *testing.T) {
	f := good()
	head, err := reader(t, f).Head(t.Context(), id)
	if err != nil || head.SHA != sha || head.State != StateOpen {
		t.Fatalf("head %+v, %v", head, err)
	}
	if !reflect.DeepEqual(f.paths, []string{pullPath}) {
		t.Errorf("paths %q", f.paths)
	}
}

// Head needs nothing of what only PullRequest reads, and does not even decode it.
func TestHeadOfAMinimalReply(t *testing.T) {
	for name, extra := range map[string]string{
		"absent":     "",
		"ill-typed":  `,"merged":"no","base":7`,
		"ill-formed": `,"merged":null,"base":null`,
	} {
		f := good()
		f.replies[pullPath] = []string{`{"number":7,"html_url":"https://github.com/owner/docs/pull/7","state":"closed","head":{"sha":"` + sha + `"}` + extra + `}`}
		head, err := reader(t, f).Head(t.Context(), id)
		want := Head{PR: id, URL: "https://github.com/owner/docs/pull/7", State: StateClosed, SHA: sha}
		if err != nil || head != want {
			t.Errorf("%s: head %+v, %v", name, head, err)
		}
		if _, err := reader(t, f).PullRequest(t.Context(), id); err == nil {
			t.Errorf("%s: PullRequest took it", name)
		}
	}
}

func TestEmptyListsAreValid(t *testing.T) {
	f := good()
	f.replies[reviewsPath] = []string{`[]`}
	f.replies[runsPath] = []string{`{"total_count":0,"check_runs":[]}`}
	f.replies[statusPath] = []string{`{"state":"pending","total_count":0,"statuses":[]}`}
	got, err := reader(t, f).Evidence(t.Context(), id)
	if err != nil || len(got.Reviews)+len(got.CheckRuns)+len(got.Statuses) != 0 {
		t.Fatalf("evidence %+v, %v", got, err)
	}
}

func TestBadReplies(t *testing.T) {
	list := func(entry string, n int) string {
		return strings.TrimSuffix(strings.Repeat(entry+",", n), ",")
	}
	full := "[" + list(`{"id":1,"state":"COMMENTED","commit_id":"`+sha+`"}`, 100) + "]"
	tests := []struct {
		name, path, reply string
		want              error // nil for any error
	}{
		{"null pull", pullPath, `null`, ErrUnexpectedReply},
		{"wrong number", pullPath, strings.Replace(pull("open", sha), `"number":7`, `"number":8`, 1), ErrUnexpectedReply},
		{"wrong URL", pullPath, strings.Replace(pull("open", sha), `Docs/`, `Other/`, 1), ErrUnexpectedReply},
		{"unknown state", pullPath, pull("merged", sha), ErrUnexpectedReply},
		{"short SHA", pullPath, pull("open", "1111111"), ErrUnexpectedReply},
		{"no head", pullPath, `{"number":7,"html_url":"https://github.com/owner/docs/pull/7","state":"open"}`, ErrUnexpectedReply},
		{"not JSON", pullPath, `{`, nil},
		{"null reviews", reviewsPath, `null`, ErrUnexpectedReply},
		{"null review", reviewsPath, `[null]`, ErrUnexpectedReply},
		{"review without commit", reviewsPath, `[{"id":1,"state":"APPROVED","commit_id":null}]`, ErrUnexpectedReply},
		{"full page of reviews", reviewsPath, full, ErrIncomplete},
		{"no total of runs", runsPath, `{"check_runs":[]}`, ErrUnexpectedReply},
		{"no runs", runsPath, `{"total_count":0}`, ErrUnexpectedReply},
		{"truncated runs", runsPath, `{"total_count":101,"check_runs":[]}`, ErrIncomplete},
		{"run without status", runsPath, `{"total_count":1,"check_runs":[{"name":"build"}]}`, ErrUnexpectedReply},
		{"completed without conclusion", runsPath, `{"total_count":1,"check_runs":[{"name":"build","status":"completed"}]}`, ErrUnexpectedReply},
		{"unknown review state", reviewsPath, `[{"id":1,"state":"UNKNOWN","commit_id":"` + sha + `"}]`, ErrUnexpectedReply},
		{"lower-case review state", reviewsPath, `[{"id":1,"state":"pending","commit_id":"` + sha + `"}]`, ErrUnexpectedReply},
		{"unknown run status", runsPath, `{"total_count":1,"check_runs":[{"name":"build","status":"done","conclusion":null}]}`, ErrUnexpectedReply},
		{"unknown conclusion", runsPath, `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"ok"}]}`, ErrUnexpectedReply},
		{"omitted conclusion", runsPath, `{"total_count":1,"check_runs":[{"name":"build","status":"queued"}]}`, ErrUnexpectedReply},
		{"early conclusion", runsPath, `{"total_count":1,"check_runs":[{"name":"build","status":"queued","conclusion":"success"}]}`, ErrUnexpectedReply},
		{"unknown commit state", statusPath, `{"total_count":1,"statuses":[{"context":"lint","state":"ok"}]}`, ErrUnexpectedReply},
		{"101 runs", runsPath, `{"total_count":101,"check_runs":[` + list(`{"name":"build","status":"queued","conclusion":null}`, 101) + `]}`, ErrIncomplete},
		{"101 statuses", statusPath, `{"total_count":101,"statuses":[` + list(`{"context":"lint","state":"success"}`, 101) + `]}`, ErrIncomplete},
		{"no statuses", statusPath, `{"total_count":0}`, ErrUnexpectedReply},
		{"truncated statuses", statusPath, `{"total_count":2,"statuses":[{"context":"lint","state":"success"}]}`, ErrIncomplete},
		{"status without state", statusPath, `{"total_count":1,"statuses":[{"context":"lint"}]}`, ErrUnexpectedReply},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := good()
			f.replies[tt.path] = []string{tt.reply}
			got, err := reader(t, f).Evidence(t.Context(), id)
			if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Errorf("got %+v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestChangeDuringObservation(t *testing.T) {
	for name, after := range map[string]string{
		"head moved": pull("open", otherSHA),
		"closed":     pull("closed", sha),
	} {
		t.Run(name, func(t *testing.T) {
			f := good()
			f.replies[pullPath] = []string{pull("open", sha), after}
			if _, err := reader(t, f).Evidence(t.Context(), id); !errors.Is(err, ErrChanged) {
				t.Errorf("error %v, want ErrChanged", err)
			}
		})
	}
}

func TestInvalidTarget(t *testing.T) {
	for _, bad := range []PullRequestID{
		{Repo: "docs", Number: 1}, {Repo: "owner/..", Number: 1}, {Repo: "owner/docs/x", Number: 1},
		{Repo: "owner/docs?x", Number: 1}, {Repo: "owner/docs", Number: 0},
	} {
		f := good()
		if _, err := reader(t, f).Evidence(t.Context(), bad); err == nil || len(f.paths) != 0 {
			t.Errorf("%+v: error %v, paths %q", bad, err, f.paths)
		}
	}
	if _, err := NewReader(nil); err == nil {
		t.Error("NewReader accepted nil")
	}
}
