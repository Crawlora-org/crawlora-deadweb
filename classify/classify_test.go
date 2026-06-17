package classify

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestClassifyStatus(t *testing.T) {
	cases := []struct {
		status  int
		outcome Outcome
		reason  string
	}{
		{0, Dead, "no_response"},
		{-1, Dead, "no_response"},
		{100, Alive, "informational"},
		{200, Alive, "ok"},
		{204, Alive, "ok"},
		{299, Alive, "ok"},
		{301, Redirect, "redirect"}, // a 3xx as the FINAL status = unresolved redirect
		{302, Redirect, "redirect"},
		{399, Redirect, "redirect"},
		{400, Alive, "client_error"},
		{401, Blocked, "auth_required"},
		{402, Blocked, "payment_required"},
		{403, Blocked, "forbidden"},
		{404, Alive, "not_found"},
		{405, Alive, "client_error"},
		{410, Alive, "gone"},
		{429, Blocked, "rate_limited"},
		{451, Alive, "client_error"},
		{500, Alive, "server_error"},
		{503, Alive, "server_error"},
		{522, Alive, "server_error"}, // Cloudflare origin-down: the edge answered
		{599, Alive, "server_error"},
		{600, Blocked, "anti_bot"},
		{999, Blocked, "anti_bot"}, // LinkedIn / WAF "Request Denied"
	}
	for _, c := range cases {
		gotOutcome, gotReason := classifyStatus(c.status)
		if gotOutcome != c.outcome || gotReason != c.reason {
			t.Errorf("classifyStatus(%d) = (%s, %q), want (%s, %q)",
				c.status, gotOutcome, gotReason, c.outcome, c.reason)
		}
	}
}

func TestNormalizeHost(t *testing.T) {
	cases := map[string]string{
		"https://Example.com/path?q=1":  "example.com",
		"http://www.Foo.COM:8080/":      "www.foo.com",
		"example.com.":                  "example.com",
		"  EXAMPLE.com  ":               "example.com",
		"sub.domain.io/a/b":             "sub.domain.io",
		"crawlora.net":                  "crawlora.net",
	}
	for in, want := range cases {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTLDOf(t *testing.T) {
	cases := map[string]string{
		"example.com":  "com",
		"a.b.co.uk":    "uk",
		"foo.io":       "io",
		"localhost":    "",
		"":             "",
	}
	for in, want := range cases {
		if got := tldOf(in); got != want {
			t.Errorf("tldOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClassifyErr(t *testing.T) {
	cases := map[string]string{
		"dial tcp: i/o timeout":                         "timeout",
		"context deadline exceeded":                     "timeout",
		"connect: connection refused":                   "connection_refused",
		"read: connection reset by peer":                "connection_reset",
		"dial tcp: lookup x: no such host":              "dns_failed",
		"tls: handshake failure":                        "tls_error",
		"x509: certificate has expired":                 "tls_error",
		"stopped after 10 redirects":                    "too_many_redirects",
	}
	for in, want := range cases {
		if got := classifyErr(errString(in)); got != want {
			t.Errorf("classifyErr(%q) = %q, want %q", in, got, want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// TestLive is an opt-in integration test (network). Run with DEADWEB_LIVE=1.
// Asserts only the stable, client-independent fact: a domain with no DNS at all
// is dead, and a normally-reachable domain is not dead.
func TestLive(t *testing.T) {
	if os.Getenv("DEADWEB_LIVE") == "" {
		t.Skip("set DEADWEB_LIVE=1 to run the live network test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dead := Inspect(ctx, "this-domain-most-certainly-does-not-exist-9z8x7.example", Options{Timeout: 8 * time.Second})
	if dead.Outcome != Dead {
		t.Errorf("nonexistent domain: got %s/%s, want dead", dead.Outcome, dead.Reason)
	}
	live := Inspect(ctx, "example.com", Options{Timeout: 15 * time.Second, Retries: 1})
	if live.Outcome == Dead {
		t.Errorf("example.com: got dead/%s, want not-dead", live.Reason)
	}
}
