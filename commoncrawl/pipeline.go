package commoncrawl

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ---- cc crawls ---------------------------------------------------------------

func runCrawls(args []string) error {
	fs := flag.NewFlagSet("cc crawls", flag.ContinueOnError)
	from := fs.Int("from", 2018, "Earliest crawl year (0 = no lower bound).")
	to := fs.Int("to", 0, "Latest crawl year (0 = no upper bound).")
	csv := fs.Bool("csv", false, "Emit crawl,ord,date CSV (ord = 1-based chronological index).")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ids, err := fetchCrawlIDs(context.Background(), *from, *to)
	if err != nil {
		return err
	}
	for i, id := range ids {
		if *csv {
			fmt.Printf("%s,%d,%s\n", id, i+1, approxDate(id))
		} else {
			fmt.Println(id)
		}
	}
	fmt.Fprintf(os.Stderr, "%d crawls\n", len(ids))
	return nil
}

// ---- cc extract --------------------------------------------------------------

func runExtract(args []string) error {
	fs := flag.NewFlagSet("cc extract", flag.ContinueOnError)
	crawl := fs.String("crawl", "", "Single crawl id, e.g. CC-MAIN-2018-43 (overrides --from/--to).")
	from := fs.Int("from", 2018, "Earliest crawl year for a range run.")
	to := fs.Int("to", 0, "Latest crawl year for a range run (0 = no upper bound).")
	out := fs.String("out", "panel", "Output directory for per-crawl panel parquet files.")
	grain := fs.String("grain", "registered_domain", "Aggregation grain: registered_domain | host.")
	threads := fs.Int("threads", 4, "DuckDB threads (keep low: data.commoncrawl.org 503s under high concurrency).")
	mem := fs.String("mem", "12GB", "DuckDB memory_limit.")
	tmp := fs.String("tmp", "", "DuckDB temp_directory for spill (default: system temp).")
	duck := fs.String("duckdb", "", "Path to the duckdb CLI (default: found on PATH).")
	overwrite := fs.Bool("overwrite", false, "Re-extract crawls whose output already exists.")
	maxFiles := fs.Int("max-files", 0, "If >0, read only the first N robotstxt files per crawl (quick partial extract / smoke test).")
	if err := fs.Parse(args); err != nil {
		return err
	}
	grainCol, err := grainColumn(*grain)
	if err != nil {
		return err
	}
	if _, err := resolveDuck(*duck); err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}

	ctx := context.Background()
	var crawls []string
	if *crawl != "" {
		crawls = []string{*crawl}
	} else {
		crawls, err = fetchCrawlIDs(ctx, *from, *to)
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "extracting %d crawl(s) → %s\n", len(crawls), *out)

	for _, c := range crawls {
		dest := filepath.Join(*out, c+".parquet")
		if !*overwrite {
			if _, statErr := os.Stat(dest); statErr == nil {
				fmt.Fprintf(os.Stderr, "skip %s (exists)\n", c)
				continue
			}
		}
		files, ferr := robotstxtFiles(ctx, c)
		if ferr != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", c, ferr)
			continue
		}
		if *maxFiles > 0 && *maxFiles < len(files) {
			files = files[:*maxFiles]
		}
		fmt.Fprintf(os.Stderr, "%s: %d robotstxt files\n", c, len(files))
		sql := duckSettings(*threads, *mem, *tmp) + buildExtractSQL(c, files, grainCol, dest)
		if err := runDuck(ctx, *duck, sql); err != nil {
			return fmt.Errorf("%s: %w", c, err)
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", dest)
	}
	return nil
}

func grainColumn(grain string) (string, error) {
	switch grain {
	case "registered_domain", "regdomain", "domain":
		return "url_host_registered_domain", nil
	case "host", "hostname":
		return "url_host_name", nil
	default:
		return "", fmt.Errorf("invalid --grain %q (want registered_domain or host)", grain)
	}
}

func buildExtractSQL(crawl string, files []string, grainCol, dest string) string {
	quoted := make([]string, len(files))
	for i, f := range files {
		quoted[i] = "'" + sqlString(f) + "'"
	}
	// n_other = anything not captured by the explicit buckets (mostly non-{404,410}
	// 4xx like 400/405/406, plus any out-of-range codes).
	return fmt.Sprintf(`COPY (
  SELECT %[1]s AS domain, '%[2]s' AS crawl,
    count(*) AS rows,
    count(*) FILTER (WHERE fetch_status BETWEEN 200 AND 299)  AS n_2xx,
    count(*) FILTER (WHERE fetch_status BETWEEN 300 AND 399)  AS n_3xx,
    count(*) FILTER (WHERE fetch_status IN (404,410))         AS n_404_410,
    count(*) FILTER (WHERE fetch_status IN (401,403,429,451)) AS n_blocked,
    count(*) FILTER (WHERE fetch_status BETWEEN 500 AND 599)  AS n_5xx,
    count(*) FILTER (WHERE NOT (fetch_status BETWEEN 200 AND 299 OR fetch_status BETWEEN 300 AND 399
                    OR fetch_status IN (404,410,401,403,429,451) OR fetch_status BETWEEN 500 AND 599)) AS n_other
  FROM read_parquet([%[3]s])
  WHERE %[1]s IS NOT NULL AND %[1]s <> ''
  GROUP BY 1
) TO '%[4]s' (FORMAT PARQUET, COMPRESSION ZSTD);
`, grainCol, sqlString(crawl), strings.Join(quoted, ", "), sqlString(dest))
}

// ---- cc merge ----------------------------------------------------------------

func runMerge(args []string) error {
	fs := flag.NewFlagSet("cc merge", flag.ContinueOnError)
	panel := fs.String("panel", "panel/*.parquet", "Glob of per-crawl panel parquet files.")
	out := fs.String("out", "labeled.parquet", "Output labeled longitudinal panel parquet.")
	k := fs.Int("k", 4, "Min crawls present to qualify a disappearance as a death candidate.")
	n := fs.Int("n", 6, "Min consecutive most-recent crawls absent to qualify a disappearance.")
	threads := fs.Int("threads", 0, "DuckDB threads (0 = DuckDB default).")
	mem := fs.String("mem", "0", "DuckDB memory_limit (0 = DuckDB default).")
	tmp := fs.String("tmp", "", "DuckDB temp_directory for spill.")
	duck := fs.String("duckdb", "", "Path to the duckdb CLI.")
	buckets := fs.Int("buckets", 0, "If >0, use the memory-safe 2-stage hash-partitioned merge (no-join, ZSTD) writing <out>/part-*.parquet. Recommended for full-scale panels on small/shared boxes — a single-pass GROUP BY over a 100M+-domain panel blows past memory_limit (string aggregates) and can swap-thrash the host.")
	workdir := fs.String("workdir", "", "Scratch dir for --buckets staging (default: <out>.work).")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := resolveDuck(*duck); err != nil {
		return err
	}
	memLimit := *mem
	if memLimit == "0" {
		memLimit = ""
	}
	if *buckets > 0 {
		return mergeBucketed(context.Background(), *panel, *out, *k, *n, *buckets, *workdir, memLimit, *threads, *tmp, *duck)
	}
	settings := "INSTALL httpfs; LOAD httpfs;\n"
	if *threads > 0 {
		settings += fmt.Sprintf("SET threads=%d;\n", *threads)
	}
	if memLimit != "" {
		settings += fmt.Sprintf("SET memory_limit='%s';\n", memLimit)
	}
	if *tmp != "" {
		settings += fmt.Sprintf("SET temp_directory='%s';\n", sqlString(*tmp))
	}
	sql := settings + buildMergeSQL(*panel, *out, *k, *n)
	if err := runDuck(context.Background(), *duck, sql); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s (labels: alive_present / dead_candidate / dark_ambiguous / intermittent)\n", *out)
	return nil
}

func buildMergeSQL(panelGlob, out string, k, n int) string {
	return fmt.Sprintf(`COPY (
  WITH crawls AS (
    SELECT crawl, dense_rank() OVER (ORDER BY crawl) AS ord
    FROM (SELECT DISTINCT crawl FROM read_parquet('%[1]s'))
  ),
  m AS (SELECT max(ord) AS maxord FROM crawls),
  panel AS (
    SELECT p.domain, c.ord,
      CASE WHEN n_2xx>0 THEN 'ok' WHEN n_3xx>0 THEN 'redirect' WHEN n_404_410>0 THEN 'notfound'
           WHEN n_blocked>0 THEN 'blocked' WHEN n_5xx>0 THEN 'servererror' ELSE 'other' END AS state
    FROM read_parquet('%[1]s') p JOIN crawls c USING (crawl)
  )
  SELECT
    domain,
    min(ord) AS first_ord,
    max(ord) AS last_ord,
    (SELECT maxord FROM m) AS total_crawls,
    count(*) AS n_present,
    arg_max(state, ord) AS last_state,
    (SELECT maxord FROM m) - max(ord) AS recent_absence_streak,
    CASE
      WHEN (SELECT maxord FROM m) - max(ord) = 0 THEN 'alive_present'
      WHEN count(*) >= %[2]d AND (SELECT maxord FROM m) - max(ord) >= %[3]d
           AND arg_max(state, ord) IN ('ok','redirect','notfound') THEN 'dead_candidate'
      WHEN count(*) >= %[2]d AND (SELECT maxord FROM m) - max(ord) >= %[3]d
           AND arg_max(state, ord) IN ('blocked','servererror') THEN 'dark_ambiguous'
      ELSE 'intermittent'
    END AS label
  FROM panel
  GROUP BY domain
) TO '%[4]s' (FORMAT PARQUET, COMPRESSION ZSTD);
`, sqlString(panelGlob), k, n, sqlString(out))
}

// mergeBucketed is the memory-safe merge for large panels: it (1) streams the
// panel into `buckets` hash partitions on disk (constant memory, ZSTD), then
// (2) aggregates each partition independently — avoiding the per-row crawl join
// (which spills the whole input) and the giant single hash table (string
// aggregates over 100M+ groups overshoot memory_limit). Output is a directory of
// <out>/part-NN.parquet readable as a glob by `cc analyze`/`cc sample`.
func mergeBucketed(ctx context.Context, panelGlob, out string, k, n, buckets int, workdir, memLimit string, threads int, tmp, duck string) error {
	if workdir == "" {
		workdir = out + ".work"
	}
	partsDir := filepath.Join(workdir, "parts")
	crawlsCSV := filepath.Join(workdir, "crawls.csv")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(partsDir, 0o755); err != nil {
		return err
	}
	set := bucketSettings(threads, memLimit, tmp)
	fmt.Fprintf(os.Stderr, "stage 1/2: partitioning panel into %d buckets → %s\n", buckets, partsDir)
	if err := runDuck(ctx, duck, set+buildPartitionSQL(panelGlob, partsDir, buckets)); err != nil {
		return fmt.Errorf("stage 1 (partition): %w", err)
	}
	if err := runDuck(ctx, duck, fmt.Sprintf(
		"COPY (SELECT crawl, dense_rank() OVER (ORDER BY crawl) AS ord FROM (SELECT DISTINCT crawl FROM read_parquet('%s'))) TO '%s' (FORMAT CSV, HEADER false);",
		sqlString(panelGlob), sqlString(crawlsCSV))); err != nil {
		return fmt.Errorf("crawl ordinals: %w", err)
	}
	fmt.Fprintf(os.Stderr, "stage 2/2: aggregating %d buckets\n", buckets)
	for b := 0; b < buckets; b++ {
		bdir := filepath.Join(partsDir, fmt.Sprintf("bkt=%d", b))
		if _, err := os.Stat(bdir); err != nil {
			continue
		}
		dest := filepath.Join(out, fmt.Sprintf("part-%d.parquet", b))
		if err := runDuck(ctx, duck, set+buildBucketAggSQL(bdir, crawlsCSV, dest, k, n)); err != nil {
			return fmt.Errorf("stage 2 (bucket %d): %w", b, err)
		}
	}
	_ = os.RemoveAll(partsDir)
	fmt.Fprintf(os.Stderr, "wrote %s/part-*.parquet (%d buckets; labels: alive_present / dead_candidate / dark_ambiguous / intermittent)\n", out, buckets)
	return nil
}

func bucketSettings(threads int, memLimit, tmp string) string {
	var b strings.Builder
	b.WriteString("SET preserve_insertion_order=false;\n")
	if threads > 0 {
		fmt.Fprintf(&b, "SET threads=%d;\n", threads)
	}
	if memLimit != "" {
		fmt.Fprintf(&b, "SET memory_limit='%s';\n", memLimit)
	}
	if tmp != "" {
		fmt.Fprintf(&b, "SET temp_directory='%s';\n", sqlString(tmp))
	}
	return b.String()
}

// buildPartitionSQL streams the panel into hash buckets on disk (ZSTD — the
// snappy default nearly doubles the size and can fill the volume).
func buildPartitionSQL(panelGlob, partsDir string, buckets int) string {
	return fmt.Sprintf(`COPY (
  SELECT domain, crawl, n_2xx, n_3xx, n_404_410, n_blocked, n_5xx, (hash(domain) %% %[3]d)::INT AS bkt
  FROM read_parquet('%[1]s') WHERE domain IS NOT NULL AND domain <> ''
) TO '%[2]s' (FORMAT PARQUET, PARTITION_BY (bkt), COMPRESSION ZSTD, OVERWRITE_OR_IGNORE);
`, sqlString(panelGlob), sqlString(partsDir), buckets)
}

// buildBucketAggSQL aggregates one partition with NO per-row join: it uses the
// crawl string as the order key (min/max/arg_max), then joins the small (~80-row)
// crawl→ord map afterward.
func buildBucketAggSQL(bucketDir, crawlsCSV, dest string, k, n int) string {
	return fmt.Sprintf(`CREATE TEMP TABLE crawls AS SELECT column0 AS crawl, column1::INT AS ord
  FROM read_csv('%[2]s', header=false, columns={'column0':'VARCHAR','column1':'INT'});
COPY (
  WITH total AS (SELECT max(ord) AS m FROM crawls),
  agg AS (
    SELECT domain, min(crawl) AS fc, max(crawl) AS lc, count(*) AS n_present,
      arg_max(CASE WHEN n_2xx>0 THEN 'ok' WHEN n_3xx>0 THEN 'redirect' WHEN n_404_410>0 THEN 'notfound'
                   WHEN n_blocked>0 THEN 'blocked' WHEN n_5xx>0 THEN 'servererror' ELSE 'other' END, crawl) AS last_state
    FROM read_parquet('%[1]s/*.parquet') GROUP BY domain
  )
  SELECT a.domain AS domain, fcc.ord AS first_ord, lcc.ord AS last_ord, (SELECT m FROM total) AS total_crawls,
    a.n_present AS n_present, a.last_state AS last_state, (SELECT m FROM total) - lcc.ord AS recent_absence_streak,
    CASE
      WHEN (SELECT m FROM total) - lcc.ord = 0 THEN 'alive_present'
      WHEN a.n_present >= %[4]d AND (SELECT m FROM total) - lcc.ord >= %[5]d AND a.last_state IN ('ok','redirect','notfound') THEN 'dead_candidate'
      WHEN a.n_present >= %[4]d AND (SELECT m FROM total) - lcc.ord >= %[5]d AND a.last_state IN ('blocked','servererror') THEN 'dark_ambiguous'
      ELSE 'intermittent'
    END AS label
  FROM agg a JOIN crawls fcc ON a.fc = fcc.crawl JOIN crawls lcc ON a.lc = lcc.crawl
) TO '%[3]s' (FORMAT PARQUET, COMPRESSION ZSTD);
`, sqlString(bucketDir), sqlString(crawlsCSV), sqlString(dest), k, n)
}

// ---- cc sample ---------------------------------------------------------------

func runSample(args []string) error {
	fs := flag.NewFlagSet("cc sample", flag.ContinueOnError)
	labeled := fs.String("labeled", "labeled.parquet", "Labeled panel parquet from `cc merge`.")
	n := fs.Int("n", 20000, "Sample size.")
	labels := fs.String("labels", "dead_candidate,dark_ambiguous", "Comma-separated labels to sample from.")
	out := fs.String("out", "", "Output CSV path (default: stdout).")
	seed := fs.Int("seed", 1, "Reservoir-sample seed (reproducible).")
	duck := fs.String("duckdb", "", "Path to the duckdb CLI.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := resolveDuck(*duck); err != nil {
		return err
	}
	dest := *out
	if dest == "" {
		dest = "/dev/stdout"
	}
	sql := buildSampleSQL(*labeled, dest, *labels, *n, *seed)
	return runDuck(context.Background(), *duck, sql)
}

func buildSampleSQL(labeled, dest, labels string, n, seed int) string {
	parts := strings.Split(labels, ",")
	quoted := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			quoted = append(quoted, "'"+sqlString(p)+"'")
		}
	}
	// Sample AFTER the WHERE: USING SAMPLE on a plain table samples before the
	// filter, so the candidate set must be a CTE first.
	return fmt.Sprintf(`COPY (
  WITH cand AS (
    SELECT domain, split_part(domain, '.', -1) AS tld, last_state, last_ord
    FROM read_parquet('%[1]s')
    WHERE label IN (%[2]s)
  )
  SELECT * FROM cand USING SAMPLE %[3]d ROWS (reservoir, %[4]d)
) TO '%[5]s' (FORMAT CSV, HEADER FALSE);
`, sqlString(labeled), strings.Join(quoted, ", "), n, seed, sqlString(dest))
}

// ---- cc analyze --------------------------------------------------------------

func runAnalyze(args []string) error {
	fs := flag.NewFlagSet("cc analyze", flag.ContinueOnError)
	labeled := fs.String("labeled", "labeled.parquet", "Labeled panel parquet from `cc merge`.")
	duck := fs.String("duckdb", "", "Path to the duckdb CLI.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := resolveDuck(*duck); err != nil {
		return err
	}
	sql := buildAnalyzeSQL(*labeled)
	return runDuck(context.Background(), *duck, sql)
}

func buildAnalyzeSQL(labeled string) string {
	p := "read_parquet('" + sqlString(labeled) + "')"
	return fmt.Sprintf(`.mode box
SELECT 'label distribution' AS section;
SELECT label, count(*) AS domains, round(100.0*count(*)/sum(count(*)) OVER (),2) AS pct
FROM %[1]s GROUP BY label ORDER BY domains DESC;
SELECT 'disappeared by last-seen state (dead_candidate + dark_ambiguous)' AS section;
SELECT last_state, count(*) AS domains
FROM %[1]s WHERE label IN ('dead_candidate','dark_ambiguous') GROUP BY last_state ORDER BY domains DESC;
SELECT 'coverage' AS section;
SELECT max(total_crawls) AS crawls, count(*) AS distinct_domains,
       round(100.0*avg((recent_absence_streak=0)::int),1) AS pct_present_in_latest
FROM %[1]s;
`, p)
}
