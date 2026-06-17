// Package classify probes a domain and labels its reachability as
// alive / redirect / blocked / dead — distinguishing a genuinely gone host
// (no DNS, nothing listening) from one that is alive but refusing automated
// clients (403/429/anti-bot). It is the open methodology behind the Crawlora
// Dead-Web Index. It is a classifier, not an unblocker: it does DNS + TCP +
// one honest GET, reads the response, and labels it.
package classify

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Outcome is the top-level reachability label.
type Outcome string

const (
	Alive    Outcome = "alive"    // a usable HTTP response (2xx, or a 4xx/5xx the server answered)
	Redirect Outcome = "redirect" // ended on an unresolved redirect
	Blocked  Outcome = "blocked"  // host up but won't serve us (anti-bot / auth / rate-limit / tarpit)
	Dead     Outcome = "dead"     // no DNS, connection refused/reset, or nothing listening
)

// Result is the classification of a single domain.
type Result struct {
	Domain      string  `json:"domain"`
	TLD         string  `json:"tld"`
	Outcome     Outcome `json:"outcome"`
	Reason      string  `json:"reason"`
	FirstStatus int     `json:"first_status"`
	FinalStatus int     `json:"final_status"`
	FinalURL    string  `json:"final_url,omitempty"`
	Scheme      string  `json:"scheme,omitempty"`
	Hops        int     `json:"hops"`
	Parked      bool    `json:"parked"`
	ParkVendor  string  `json:"park_vendor,omitempty"`
	ProbedAt    string  `json:"probed_at,omitempty"`
}

// Options configures a probe. The zero value is usable; defaults are applied.
type Options struct {
	Timeout   time.Duration // per-attempt timeout (default 20s)
	Retries   int           // extra retries on transient (timeout/reset) failures (default 0)
	UserAgent string        // default: a current Chrome UA
	Resolvers []string      // DNS servers ("host" or "host:port"); default: 8 public resolvers
	Client    *http.Client  // optional override (tests); CheckRedirect is set internally
}

const defaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

// DefaultResolvers are public DNS servers tried in order until one resolves.
var DefaultResolvers = []string{
	"8.8.8.8", "1.1.1.1", "9.9.9.9", "8.8.4.4",
	"1.0.0.1", "208.67.222.222", "8.26.56.26", "64.6.64.6",
}

func (o *Options) withDefaults() Options {
	c := *o
	if c.Timeout <= 0 {
		c.Timeout = 20 * time.Second
	}
	if c.Retries < 0 {
		c.Retries = 0
	}
	if c.UserAgent == "" {
		c.UserAgent = defaultUA
	}
	if len(c.Resolvers) == 0 {
		c.Resolvers = DefaultResolvers
	}
	return c
}

// Inspect probes one domain and returns its classification. It never logs in,
// submits a form, or attempts to defeat any protection.
func Inspect(ctx context.Context, domain string, opts Options) Result {
	o := opts.withDefaults()
	host := NormalizeHost(domain)
	res := Result{Domain: host, TLD: tldOf(host)}
	if host == "" {
		res.Outcome, res.Reason = Dead, "invalid_domain"
		return res
	}

	// 1. DNS — cross-resolver, IPv4-first. No resolution anywhere is the one
	// client-independent signal of a genuinely dead domain.
	if !resolveDNS(ctx, host, o.Resolvers, o.Timeout) {
		res.Outcome, res.Reason = Dead, "dns_failed"
		return res
	}

	// 2. HTTP probe — HTTPS-first with HTTP fallback, redirects followed,
	// one retry on transient failures.
	pr := probe(ctx, host, o)
	res.Scheme, res.FirstStatus, res.FinalStatus = pr.scheme, pr.firstStatus, pr.finalStatus
	res.FinalURL, res.Hops = pr.finalURL, pr.hops

	if pr.gotResponse {
		res.Outcome, res.Reason = classifyStatus(pr.finalStatus)
		if res.Outcome == Alive && pr.finalStatus >= 200 && pr.finalStatus < 300 {
			if vendor, ok := detectParking(pr.finalURL, pr.body); ok {
				res.Parked, res.ParkVendor = true, vendor
			}
		}
		return res
	}

	// 3. No HTTP response, but DNS resolved — so the name exists. A raw TCP
	// connect separates "up but won't serve" (blocked) from "gone" (dead).
	reason := pr.errReason
	if tcpReachable(ctx, host) {
		if reason == "" || reason == "connection_refused" {
			reason = "no_http"
		}
		res.Outcome, res.Reason = Blocked, reason
		return res
	}
	if reason == "" {
		reason = "connection_refused"
	}
	res.Outcome, res.Reason = Dead, reason
	return res
}

// classifyStatus maps a received HTTP status to an outcome. A received status
// is never "dead": the server answered. This is the core honest-classification
// rule set, kept pure for known-answer testing.
func classifyStatus(status int) (Outcome, string) {
	switch {
	case status <= 0:
		return Dead, "no_response"
	case status >= 600:
		return Blocked, "anti_bot" // non-standard, e.g. 999 (LinkedIn / WAF "Request Denied")
	case status >= 500:
		return Alive, "server_error" // the server answered (incl. Cloudflare 52x)
	case status == 401:
		return Blocked, "auth_required"
	case status == 402:
		return Blocked, "payment_required"
	case status == 403:
		return Blocked, "forbidden"
	case status == 429:
		return Blocked, "rate_limited"
	case status == 404:
		return Alive, "not_found"
	case status == 410:
		return Alive, "gone"
	case status >= 400:
		return Alive, "client_error" // other 4xx: the server answered
	case status >= 300:
		return Redirect, "redirect" // unresolved final 3xx (loop / too many)
	case status >= 200:
		return Alive, "ok"
	case status >= 100:
		return Alive, "informational"
	default:
		return Alive, "other"
	}
}

// NormalizeHost reduces user input to a bare hostname (no scheme, path, or port).
func NormalizeHost(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if strings.Contains(s, ":") {
		if h, _, err := net.SplitHostPort(s); err == nil {
			s = h
		}
	}
	return strings.TrimSuffix(strings.ToLower(s), ".")
}

func tldOf(host string) string {
	if i := strings.LastIndex(host, "."); i >= 0 && i < len(host)-1 {
		return host[i+1:]
	}
	return ""
}

func resolveDNS(ctx context.Context, host string, resolvers []string, timeout time.Duration) bool {
	if net.ParseIP(host) != nil {
		return true // literal IP
	}
	per := 4 * time.Second
	if timeout > 0 && timeout < per {
		per = timeout
	}
	for _, server := range resolvers {
		addr := server
		if !strings.Contains(addr, ":") {
			addr += ":53"
		}
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: per}).DialContext(ctx, "udp", addr)
			},
		}
		cctx, cancel := context.WithTimeout(ctx, per)
		if ips, err := r.LookupIP(cctx, "ip4", host); err == nil && len(ips) > 0 {
			cancel()
			return true
		}
		ips, err := r.LookupIP(cctx, "ip6", host)
		cancel()
		if err == nil && len(ips) > 0 {
			return true
		}
	}
	return false
}

type probeResult struct {
	gotResponse bool
	firstStatus int
	finalStatus int
	finalURL    string
	scheme      string
	hops        int
	body        []byte
	errReason   string
}

func probe(ctx context.Context, host string, o Options) probeResult {
	var last probeResult
	for _, scheme := range []string{"https", "http"} {
		for a := 0; a < 1+o.Retries; a++ {
			pr := probeOnce(ctx, scheme, host, o)
			if pr.gotResponse {
				return pr
			}
			last = pr
			if !isTransient(pr.errReason) {
				break // hard failure on this scheme; fall through to the next scheme
			}
		}
	}
	return last
}

func probeOnce(ctx context.Context, scheme, host string, o Options) probeResult {
	pr := probeResult{scheme: scheme}
	cctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	client := o.Client
	if client == nil {
		client = &http.Client{
			Timeout: o.Timeout,
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: o.Timeout}).DialContext,
				TLSHandshakeTimeout:   o.Timeout,
				ResponseHeaderTimeout: o.Timeout,
				TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS10},
				DisableKeepAlives:     true,
			},
		}
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if pr.firstStatus == 0 && req.Response != nil {
			pr.firstStatus = req.Response.StatusCode
		}
		pr.hops = len(via)
		return nil
	}

	req, err := http.NewRequestWithContext(cctx, http.MethodGet, scheme+"://"+host+"/", nil)
	if err != nil {
		pr.errReason = "bad_request"
		return pr
	}
	req.Header.Set("User-Agent", o.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		pr.errReason = classifyErr(err)
		return pr
	}
	defer resp.Body.Close()
	pr.gotResponse = true
	pr.finalStatus = resp.StatusCode
	if pr.firstStatus == 0 {
		pr.firstStatus = resp.StatusCode
	}
	if resp.Request != nil && resp.Request.URL != nil {
		pr.finalURL = resp.Request.URL.String()
	}
	pr.body, _ = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	return pr
}

func classifyErr(err error) string {
	s := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(s, "timeout"), strings.Contains(s, "deadline"):
		return "timeout"
	case strings.Contains(s, "refused"):
		return "connection_refused"
	case strings.Contains(s, "reset"):
		return "connection_reset"
	case strings.Contains(s, "no such host"), strings.Contains(s, "server misbehaving"), strings.Contains(s, "name resolution"):
		return "dns_failed"
	case strings.Contains(s, "certificate"), strings.Contains(s, "tls"), strings.Contains(s, "handshake"), strings.Contains(s, "x509"):
		return "tls_error"
	case strings.Contains(s, "redirects"):
		return "too_many_redirects"
	default:
		return "connect_error"
	}
}

func isTransient(reason string) bool {
	return reason == "timeout" || reason == "connection_reset"
}

func tcpReachable(ctx context.Context, host string) bool {
	d := net.Dialer{Timeout: 8 * time.Second}
	for _, port := range []string{"443", "80"} {
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
		if err == nil {
			_ = c.Close()
			return true
		}
	}
	return false
}

// parkVendors maps a known parking/for-sale host (seen in the final URL) to a vendor label.
var parkVendors = map[string]string{
	"sedoparking.com": "sedo", "sedo.com": "sedo", "parkingcrew.net": "parkingcrew",
	"bodis.com": "bodis", "above.com": "above", "dan.com": "dan", "afternic.com": "afternic",
	"hugedomains.com": "hugedomains", "voodoo.com": "voodoo", "parklogic.com": "parklogic",
}

func detectParking(finalURL string, body []byte) (string, bool) {
	lu := strings.ToLower(finalURL)
	for host, vendor := range parkVendors {
		if strings.Contains(lu, host) {
			return vendor, true
		}
	}
	b := strings.ToLower(string(body))
	switch {
	case strings.Contains(b, "parked free, courtesy of"),
		strings.Contains(b, "this domain is for sale"),
		strings.Contains(b, "buy this domain"),
		strings.Contains(b, "the domain name") && strings.Contains(b, "is for sale"):
		return "unknown", true
	}
	return "", false
}
