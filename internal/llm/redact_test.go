package llm

import (
	"strings"
	"testing"
)

func TestRedactRemovesLikelySecrets(t *testing.T) {
	for _, in := range []string{
		"OPENAI_API_KEY=sk-abcdef123456", "export ANTHROPIC_AUTH_TOKEN: tok12345678", "Authorization: Bearer abcDEF123456789",
		"key sk-proj-abcdef123456 used", "ghp_abcdefghij1234567890", "my_secret = hunter2hunter2",
		"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.abc123def456", `password="correct horse"`,
	} {
		out := Redact(in)
		for _, leak := range []string{"abcdef", "tok12345678", "abcDEF", "hunter2", "eyJhbGci", "correct horse"} {
			if strings.Contains(out, leak) {
				t.Errorf("Redact(%q) = %q leaks %q", in, out, leak)
			}
		}
	}
	if got := Redact("model not found at step 3"); got != "model not found at step 3" {
		t.Errorf("plain text changed: %q", got)
	}
}
