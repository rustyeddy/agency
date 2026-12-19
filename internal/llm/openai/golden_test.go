package openai

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// TestNoToolRequestBodyUnchanged compares the request body of a call that
// offers no tools with one captured from the engine before tool calling.
func TestNoToolRequestBodyUnchanged(t *testing.T) {
	var got []byte
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(respBody))
	}))
	defer s.Close()
	a := New("k", "m")
	a.Endpoint, a.MaxTokens = s.URL, 77
	if _, err := a.Run(context.Background(), llm.Request{Instructions: "be brief", Prompt: "hello"}); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/request.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("request body changed:\n got %s\nwant %s", got, want)
	}
}

const respBody = `{"status":"completed","usage":{"input_tokens":1,"output_tokens":1},"output":[{"content":[{"type":"output_text","text":"x"}]}]}`
