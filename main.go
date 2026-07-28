// Command crawlora-deadweb classifies a domain's reachability as
// alive / redirect / blocked / dead — telling a genuinely gone host from one
// that is alive but blocking your bot. It is the open companion to the
// Crawlora Dead-Web Index (https://crawlora.net/dead-web-index).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Crawlora-org/crawlora-deadweb/classify"
	"github.com/Crawlora-org/crawlora-deadweb/commoncrawl"
)

// version is overwritten by the goreleaser build (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	// `cc` is the Common Crawl longitudinal subcommand group; everything else is
	// the flat single-domain classifier (unchanged, backward-compatible).
	if len(os.Args) > 1 && os.Args[1] == "cc" {
		if err := commoncrawl.Run(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	jsonOut := flag.Bool("json", false, "Output NDJSON (one compact object per line).")
	browser := flag.Bool("browser", false, "Also fetch the measured browser-fingerprint arm from the Crawlora API (needs a key).")
	timeout := flag.Duration("timeout", 20*time.Second, "Per-attempt timeout for the local probe.")
	retries := flag.Int("retries", 1, "Retries on transient (timeout/reset) failures.")
	concurrency := flag.Int("concurrency", 8, "Domains probed in parallel (batch mode).")
	apiKey := flag.String("api-key", os.Getenv("CRAWLORA_API_KEY"), "Crawlora API key (for --browser).")
	apiBase := flag.String("api-base", apiBaseDefault(), "Crawlora API base URL.")
	ua := flag.String("user-agent", "", "User-Agent for the local probe (default: a current Chrome UA).")
	showVer := flag.Bool("version", false, "Print version and exit.")
	flag.Usage = usage
	flag.Parse()

	if *showVer {
		fmt.Printf("crawlora-deadweb %s\n", version)
		return
	}

	domains := gatherDomains(flag.Args())
	if len(domains) == 0 {
		usage()
		os.Exit(2)
	}
	if *browser && *apiKey == "" {
		fmt.Fprintln(os.Stderr, "--browser needs a Crawlora API key: set --api-key or $CRAWLORA_API_KEY (get one at https://crawlora.net?utm_source=github&utm_medium=referral&utm_campaign=crawlora-deadweb)")
		os.Exit(2)
	}

	opts := classify.Options{Timeout: *timeout, Retries: *retries, UserAgent: *ua}
	ctx := context.Background()

	results := make([]classify.Result, len(domains))
	sem := make(chan struct{}, capOf(*concurrency))
	var wg sync.WaitGroup
	for i, d := range domains {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, d string) {
			defer wg.Done()
			defer func() { <-sem }()
			r := classify.Inspect(ctx, d, opts)
			r.ProbedAt = time.Now().UTC().Format(time.RFC3339)
			results[i] = r
		}(i, d)
	}
	wg.Wait()

	enc := json.NewEncoder(os.Stdout)
	for i, r := range results {
		var m *measured
		if *browser {
			m = fetchMeasured(ctx, r.Domain, *apiBase, *apiKey, *timeout)
		}
		if *jsonOut {
			_ = enc.Encode(jsonRecord{Result: r, Measured: m})
			continue
		}
		printHuman(os.Stdout, r, m, *browser)
		if i < len(results)-1 {
			fmt.Println()
		}
	}
}

type jsonRecord struct {
	classify.Result
	Measured *measured `json:"measured,omitempty"`
}

// measured is the hosted measured-reachability result from --browser. It maps the
// Crawlora anti-bot-check engine, which probes a URL across escalating transports
// (direct HTTP → browser-impersonation → stealth) — so a domain the fleet can
// retrieve is reachable, whatever the local polite probe saw.
type measured struct {
	Scrapeable      *bool   `json:"scrapeable,omitempty"`
	DifficultyBand  string  `json:"difficulty_band,omitempty"`
	DifficultyScore float64 `json:"difficulty_score,omitempty"`
	Note            string  `json:"note,omitempty"` // set when the API call could not be completed
}

func printHuman(w io.Writer, r classify.Result, m *measured, askedBrowser bool) {
	fmt.Fprintln(w, r.Domain)
	fmt.Fprintf(w, "outcome %s\n", r.Outcome)
	line := fmt.Sprintf("reason  %s", r.Reason)
	if r.FinalStatus > 0 {
		line += fmt.Sprintf(" (%d)", r.FinalStatus)
	}
	switch r.Outcome {
	case classify.Blocked:
		line += " — alive but refusing this client"
	case classify.Dead:
		line += " — genuinely unreachable"
	}
	fmt.Fprintln(w, line)
	if r.Parked {
		fmt.Fprintf(w, "parked  yes (%s)\n", r.ParkVendor)
	}
	if !askedBrowser && r.Outcome == classify.Blocked {
		fmt.Fprintln(w, "        (run with --browser for the measured browser-fingerprint arm)")
	}
	if m != nil {
		fmt.Fprintln(w, "── measured (Crawlora API) ──")
		if m.Note != "" {
			fmt.Fprintf(w, "        %s\n", m.Note)
			return
		}
		mline := "browser arm"
		if m.Scrapeable != nil {
			if *m.Scrapeable {
				mline += ": reachable ✓"
			} else {
				mline += ": still blocked"
			}
		}
		if m.DifficultyBand != "" {
			mline += fmt.Sprintf(" (difficulty %s, %.0f/10)", m.DifficultyBand, m.DifficultyScore)
		}
		fmt.Fprintln(w, mline)
	}
}

// fetchMeasured calls Crawlora's hosted engine to re-probe a domain with a real
// browser TLS/JA3 fingerprint across the proxied fleet — the arm that recovers
// "blocked" domains the polite probe can't reach. It never fails the run: on any
// error it returns a measured{Note:...} so the local classification still prints.
func fetchMeasured(ctx context.Context, domain, apiBase, apiKey string, timeout time.Duration) *measured {
	body, _ := json.Marshal(map[string]any{"url": "https://" + domain, "fast": true})
	cctx, cancel := context.WithTimeout(ctx, timeout+45*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost,
		strings.TrimRight(apiBase, "/")+"/diagnostics/antibot-check", bytes.NewReader(body))
	if err != nil {
		return &measured{Note: "could not build API request: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return &measured{Note: "API request failed: " + err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode != http.StatusOK {
		return &measured{Note: fmt.Sprintf("measured arm unavailable (HTTP %d)", resp.StatusCode)}
	}
	// The API wraps its payload: {"code":200,"msg":"OK","data":{...}}.
	var env struct {
		Code int      `json:"code"`
		Msg  string   `json:"msg"`
		Data measured `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return &measured{Note: "could not parse API response"}
	}
	if env.Code != 0 && env.Code != http.StatusOK {
		note := env.Msg
		if note == "" {
			note = fmt.Sprintf("API returned code %d", env.Code)
		}
		return &measured{Note: note}
	}
	m := env.Data
	return &m
}

func gatherDomains(args []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || strings.HasPrefix(s, "#") {
			return
		}
		h := classify.NormalizeHost(s)
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, a := range args {
		add(a)
	}
	if stdinPiped() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			add(sc.Text())
		}
	}
	return out
}

func stdinPiped() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) == 0
}

func apiBaseDefault() string {
	if v := os.Getenv("CRAWLORA_API_BASE"); v != "" {
		return v
	}
	return "https://api.crawlora.net/api/v1"
}

func capOf(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

func usage() {
	fmt.Fprint(os.Stderr, `crawlora-deadweb — is a domain dead, or just blocking your bot?

USAGE:
  crawlora-deadweb [flags] <domain> [domain...]
  cat domains.txt | crawlora-deadweb [flags]

EXAMPLES:
  crawlora-deadweb grooveshark.com reuters.com
  cat domains.txt | crawlora-deadweb --json --concurrency 50 > out.ndjson
  crawlora-deadweb --browser reuters.com         # add the hosted browser arm

FLAGS:
`)
	flag.PrintDefaults()
	fmt.Fprint(os.Stderr, "\nThe open methodology behind https://crawlora.net/dead-web-index?utm_source=github&utm_medium=referral&utm_campaign=crawlora-deadweb · MIT\n")
}
