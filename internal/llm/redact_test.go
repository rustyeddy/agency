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

// Overlapping formats: no fragment of the secret may survive any of them.
func TestRedactOverlappingFormats(t *testing.T) {
	const secret = "EXAMPLE123456"
	for _, in := range []string{
		"Authorization: Bearer " + secret,
		"access_token: Bearer " + secret,
		"access_token=Bearer " + secret,
		"Authorization: Basic " + secret,
		`token="sk-` + secret + `"`,
		"token='sk-" + secret + "'",
		"api_key=sk-" + secret,
		"API_KEY: " + secret,
		`{"apiKey":"` + secret + `","other":1}`,
		`{"access_token": "Bearer ` + secret + `"}`,
		"GET /v1/models?key=" + secret + "&token=" + secret + "&x=1",
		"url https://example.com/?token=" + secret + " failed",
		"password: " + secret + ", retrying",
		"OPENAI_API_KEY=" + secret + " Authorization: Bearer " + secret,
	} {
		out := Redact(in)
		for _, frag := range []string{secret, "EXAMPLE", "123456"} {
			if strings.Contains(out, frag) {
				t.Errorf("Redact(%q) = %q keeps %q", in, out, frag)
			}
		}
		if !strings.Contains(out, "[redacted]") {
			t.Errorf("Redact(%q) = %q shows no redaction", in, out)
		}
	}
	if got := Redact("GET /v1/models?key=abc&x=1"); !strings.Contains(got, "x=1") {
		t.Errorf("unrelated query parameters are kept: %q", got)
	}
}

func TestQuotaMessageMatchesExhaustionOnly(t *testing.T) {
	for _, yes := range []string{
		"You've hit your usage limit. Try again later.", "You've hit your session limit · resets 3:45pm", "You've hit your weekly limit",
		"You've hit your Sonnet limit", "Usage limit reached · wrapping up", "rate limit exceeded", "HTTP 429: too many requests",
		"Request rejected (429)", "You exceeded your current quota", "insufficient_quota", "Usage credits ran out before the response was finished.",
		"your quota has been exceeded",
	} {
		if !QuotaMessage(yes) {
			t.Errorf("%q should be exhaustion", yes)
		}
	}
	for _, no := range []string{
		"failed to read quota", "could not parse rate limit headers", "quota file is unreadable", "usage credits required for 1M context",
		"model not found", "checking usage limits failed to start", "rate limiting is enabled on the proxy", "wrote 4290 bytes", "connection reset",
	} {
		if QuotaMessage(no) {
			t.Errorf("%q must not switch to a paid fallback", no)
		}
	}
}
