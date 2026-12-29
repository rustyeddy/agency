package github

import (
	"errors"
	"testing"
)

const (
	inlinePath = "repos/owner/docs/pulls/comments/11"
	parentPath = "repos/owner/docs/pulls/comments/10"
	reviewPath = "repos/owner/docs/pulls/7/reviews/5"
	topPath    = "repos/owner/docs/issues/comments/21"
)

func inlineReply(extra string) string {
	return `{"id":11,"pull_request_url":"https://api.github.com/repos/Owner/Docs/pulls/7","pull_request_review_id":5,` +
		`"user":{"login":"u"},"body":"b","commit_id":"` + sha + `","original_commit_id":"` + otherSHA +
		`","path":"a.go","line":3` + extra + `}`
}

func TestInlineComment(t *testing.T) {
	review := `{"id":5,"state":"COMMENTED","commit_id":"` + sha + `"}`
	f := &fake{replies: map[string][]string{inlinePath: {inlineReply("")}, reviewPath: {review}}}
	got, err := reader(t, f).InlineComment(t.Context(), id, 11, sha)
	if err != nil || got.Kind != ReviewComment || got.Author != "u" || got.Body != "b" || got.CommitID != sha || got.Line != 3 {
		t.Fatalf("%v %+v", err, got)
	}

	// A reply on the same file and line as what it replies to is taken.
	parent := func(extra string) string { return inlineReply(`,"id":10` + extra) }
	reply := inlineReply(`,"in_reply_to_id":10`)
	f = &fake{replies: map[string][]string{inlinePath: {reply}, parentPath: {parent("")}, reviewPath: {review}}}
	if got, err := reader(t, f).InlineComment(t.Context(), id, 11, sha); err != nil || got.InReplyTo != 10 || got.ReviewCommitID != sha {
		t.Fatalf("reply: %v %+v", err, got)
	}

	for name, replies := range map[string]map[string][]string{
		"review of another commit": {inlinePath: {inlineReply("")}, reviewPath: {`{"id":5,"state":"COMMENTED","commit_id":"` + otherSHA + `"}`}},
		"review of no commit":      {inlinePath: {inlineReply("")}, reviewPath: {`{"id":5,"state":"COMMENTED"}`}},
		"parent on another file":   {inlinePath: {reply}, parentPath: {parent(`,"path":"b.go"`)}, reviewPath: {review}},
		"parent on another line":   {inlinePath: {reply}, parentPath: {parent(`,"line":9`)}, reviewPath: {review}},

		"missing":           {},
		"outdated commit":   {inlinePath: {inlineReply(`,"commit_id":"` + otherSHA + `"`)}, reviewPath: {review}},
		"outdated line":     {inlinePath: {inlineReply(`,"line":null`)}, reviewPath: {review}},
		"another pull":      {inlinePath: {inlineReply(`,"pull_request_url":"https://api.github.com/repos/owner/docs/pulls/8"`)}},
		"draft":             {inlinePath: {inlineReply("")}, reviewPath: {`{"id":5,"state":"PENDING"}`}},
		"unverifiable root": {inlinePath: {inlineReply(`,"in_reply_to_id":10`)}, reviewPath: {review}, parentPath: {"null"}},
	} {
		_, err := reader(t, &fake{replies: replies}).InlineComment(t.Context(), id, 11, sha)
		if !errors.Is(err, ErrUnusableComment) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTopComment(t *testing.T) {
	reply := func(number string) string {
		return `{"id":21,"issue_url":"https://api.github.com/repos/owner/docs/issues/` + number +
			`","html_url":"https://github.com/Owner/Docs/pull/` + number + `#issuecomment-21","user":{"login":"u"},"body":"b"}`
	}
	f := &fake{replies: map[string][]string{topPath: {reply("7")}}}
	got, err := reader(t, f).TopComment(t.Context(), id, 21)
	if err != nil || got.Kind != PRComment || got.CommitID != "" || got.Body != "b" {
		t.Fatalf("%v %+v", err, got)
	}
	f = &fake{replies: map[string][]string{topPath: {reply("8")}}}
	if _, err := reader(t, f).TopComment(t.Context(), id, 21); !errors.Is(err, ErrUnusableComment) {
		t.Errorf("another pull request: %v", err)
	}
}
