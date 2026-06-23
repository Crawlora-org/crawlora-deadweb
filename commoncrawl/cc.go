// Package commoncrawl builds a longitudinal, host-level "dead-web" panel from
// Common Crawl's robotstxt subset: which registered domains were reachable in
// each monthly crawl, when they went dark, and — after a calibration probe —
// what share of disappearances are truly dead vs. merely blocked or dropped.
//
// It is the open Common-Crawl arm of crawlora-deadweb. The heavy columnar work
// (reading CC's parquet over anonymous HTTPS, aggregating tens of millions of
// rows per crawl) is delegated to the DuckDB CLI; manifest handling and the
// calibration statistics are pure Go. The live re-probe used by calibration is
// the existing `crawlora-deadweb` classifier — nothing here connects to target
// hosts, so `cc extract/merge/analyze` are safe to run anywhere (they only pull
// from data.commoncrawl.org). Run the probe step responsibly (see `cc sample`).
package commoncrawl

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// dataBase is Common Crawl's anonymous HTTPS front for the S3 corpus. Anonymous
// S3 *listing* is blocked, so files are enumerated via the per-crawl manifest
// (see manifest.go) and read directly over HTTPS.
const dataBase = "https://data.commoncrawl.org/"

// Run dispatches a `crawlora-deadweb cc <subcommand>` invocation.
func Run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "crawls":
		return runCrawls(rest)
	case "extract":
		return runExtract(rest)
	case "merge":
		return runMerge(rest)
	case "sample":
		return runSample(rest)
	case "calibrate":
		return runCalibrate(rest)
	case "analyze":
		return runAnalyze(rest)
	case "-h", "--help", "help":
		usage()
		return nil
	default:
		return fmt.Errorf("unknown `cc` subcommand %q (try: crawls, extract, merge, sample, calibrate, analyze)", sub)
	}
}

// duckSettings returns the SET statements shared by every DuckDB step. threads
// is capped low by default because data.commoncrawl.org (CloudFront) returns
// HTTP 503 under high concurrency.
func duckSettings(threads int, memLimit, tmpDir string) string {
	if threads < 1 {
		threads = 4
	}
	if memLimit == "" {
		memLimit = "12GB"
	}
	var b strings.Builder
	b.WriteString("INSTALL httpfs; LOAD httpfs;\n")
	fmt.Fprintf(&b, "SET threads=%d; SET memory_limit='%s';\n", threads, memLimit)
	if tmpDir != "" {
		fmt.Fprintf(&b, "SET temp_directory='%s';\n", sqlString(tmpDir))
	}
	b.WriteString("SET http_retries=12; SET http_retry_wait_ms=1000; SET http_timeout=300000;\n")
	return b.String()
}

// runDuck pipes sql to the DuckDB CLI (in-memory). It streams duckdb's stdout
// and stderr through so COPY progress and errors are visible.
func runDuck(ctx context.Context, duckPath, sql string) error {
	bin, err := resolveDuck(duckPath)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin = strings.NewReader(sql)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("duckdb failed: %w", err)
	}
	return nil
}

func resolveDuck(duckPath string) (string, error) {
	if duckPath == "" {
		duckPath = "duckdb"
	}
	bin, err := exec.LookPath(duckPath)
	if err != nil {
		return "", fmt.Errorf("the DuckDB CLI was not found (looked for %q): install it from https://duckdb.org "+
			"(e.g. `brew install duckdb`) or pass --duckdb <path>", duckPath)
	}
	return bin, nil
}

// sqlString escapes a value for a single-quoted SQL literal.
func sqlString(s string) string { return strings.ReplaceAll(s, "'", "''") }

func usage() {
	fmt.Fprint(os.Stderr, `crawlora-deadweb cc — longitudinal dead-web panel from Common Crawl's robotstxt subset

USAGE:
  crawlora-deadweb cc <command> [flags]

COMMANDS:
  crawls      List Common Crawl monthly crawls (optionally as a crawl,ord,date CSV).
  extract     Build a per-registered-domain reachability panel for one crawl (or a range).
  merge       Merge per-crawl panels into a labeled longitudinal panel (alive/dead_candidate/…).
              At full scale (100M+ domains) add --buckets 32: a memory-safe 2-stage
              hash-partitioned merge that won't OOM or swap-thrash a small/shared box.
  sample      Draw a stratified calibration sample of disappearance candidates.
  calibrate   Turn probe results (from "crawlora-deadweb --json") into a calibrated dead %.
  analyze     Summary stats over a labeled panel (label mix, last-state split, per-crawl coverage).

PIPELINE (typical):
  crawlora-deadweb cc extract --from 2018 --to 2026 --out panel/
  crawlora-deadweb cc merge   --panel 'panel/*.parquet' --out labeled.parquet
      # at full scale, write a memory-safe partitioned panel instead:
      #   crawlora-deadweb cc merge --panel 'panel/*.parquet' --out labeled/ --buckets 32
      #   (then point sample/analyze at 'labeled/*.parquet')
  crawlora-deadweb cc sample  --labeled labeled.parquet -n 20000 > sample.csv
  cut -d, -f1 sample.csv | crawlora-deadweb --json --concurrency 50 > probe.ndjson
  crawlora-deadweb cc calibrate --sample sample.csv --probe probe.ndjson

The extract/merge/analyze steps only pull from data.commoncrawl.org (a CDN — not a scan).
The probe step (the bare crawlora-deadweb command) connects to many target hosts: run it from
controlled egress or via --browser (the Crawlora API), and keep --concurrency sane, so you don't
trip your provider's abuse detection. Most steps need the DuckDB CLI on PATH (https://duckdb.org). MIT.
`)
}
