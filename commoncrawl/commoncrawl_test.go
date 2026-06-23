package commoncrawl

import (
	"math"
	"strings"
	"testing"
)

func TestParseCrawlIDs(t *testing.T) {
	collinfo := []byte(`[
		{"id":"CC-MAIN-2017-51","name":"x"},
		{"id":"CC-MAIN-2018-05","name":"x"},
		{"id":"CC-MAIN-2018-43","name":"x"},
		{"id":"CC-MAIN-2026-21","name":"x"},
		{"id":"CC-MAIN-2027-05","name":"x"},
		{"id":"not-a-crawl","name":"x"}
	]`)
	ids, err := parseCrawlIDs(collinfo, 2018, 2026)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"CC-MAIN-2018-05", "CC-MAIN-2018-43", "CC-MAIN-2026-21"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", ids, want)
	}
	// lexical sort must be chronological
	for i := 1; i < len(ids); i++ {
		if ids[i-1] > ids[i] {
			t.Fatalf("not sorted: %v", ids)
		}
	}
}

func TestFilterSubset(t *testing.T) {
	manifest := strings.Join([]string{
		"cc-index/table/cc-main/warc/crawl=CC-MAIN-2018-43/subset=crawldiagnostics/part-0.parquet",
		"cc-index/table/cc-main/warc/crawl=CC-MAIN-2018-43/subset=robotstxt/part-0.parquet",
		"cc-index/table/cc-main/warc/crawl=CC-MAIN-2018-43/subset=robotstxt/part-1.parquet",
		"cc-index/table/cc-main/warc/crawl=CC-MAIN-2018-43/subset=warc/part-0.parquet",
		"",
	}, "\n")
	got := filterSubset(manifest, "robotstxt")
	if len(got) != 2 {
		t.Fatalf("got %d robotstxt files, want 2: %v", len(got), got)
	}
	for _, u := range got {
		if !strings.HasPrefix(u, dataBase) || !strings.Contains(u, "/subset=robotstxt/") {
			t.Fatalf("bad url %q", u)
		}
	}
}

func TestApproxDate(t *testing.T) {
	// CC-MAIN-2018-05 → ISO 2018-W05 Monday = 2018-01-29.
	if d := approxDate("CC-MAIN-2018-05"); d != "2018-01-29" {
		t.Fatalf("approxDate 2018-05 = %q want 2018-01-29", d)
	}
	if d := approxDate("garbage"); d != "" {
		t.Fatalf("approxDate(garbage) = %q want empty", d)
	}
}

func TestGrainColumn(t *testing.T) {
	for in, want := range map[string]string{
		"registered_domain": "url_host_registered_domain",
		"regdomain":         "url_host_registered_domain",
		"host":              "url_host_name",
	} {
		got, err := grainColumn(in)
		if err != nil || got != want {
			t.Fatalf("grainColumn(%q) = %q,%v want %q", in, got, err, want)
		}
	}
	if _, err := grainColumn("bogus"); err == nil {
		t.Fatal("expected error for bogus grain")
	}
}

func TestBuildExtractSQL(t *testing.T) {
	sql := buildExtractSQL("CC-MAIN-2018-43",
		[]string{"https://data.commoncrawl.org/a.parquet", "https://data.commoncrawl.org/b.parquet"},
		"url_host_registered_domain", "panel/CC-MAIN-2018-43.parquet")
	for _, want := range []string{
		"read_parquet(['https://data.commoncrawl.org/a.parquet', 'https://data.commoncrawl.org/b.parquet'])",
		"'CC-MAIN-2018-43' AS crawl",
		"FILTER (WHERE fetch_status BETWEEN 200 AND 299)",
		"AS n_other",
		"TO 'panel/CC-MAIN-2018-43.parquet'",
		"COMPRESSION ZSTD",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("extract SQL missing %q\n%s", want, sql)
		}
	}
}

func TestBuildMergeSQLLabels(t *testing.T) {
	sql := buildMergeSQL("panel/*.parquet", "out.parquet", 4, 6)
	for _, want := range []string{"dead_candidate", "dark_ambiguous", "alive_present", "intermittent",
		"count(*) >= 4", ">= 6", "dense_rank() OVER (ORDER BY crawl)"} {
		if !strings.Contains(sql, want) {
			t.Fatalf("merge SQL missing %q", want)
		}
	}
}

func TestBuildPartitionSQL(t *testing.T) {
	sql := buildPartitionSQL("panel/*.parquet", "work/parts", 32)
	for _, want := range []string{
		"(hash(domain) % 32)::INT AS bkt",
		"PARTITION_BY (bkt)",
		"COMPRESSION ZSTD",
		"OVERWRITE_OR_IGNORE",
		"WHERE domain IS NOT NULL AND domain <> ''",
		"TO 'work/parts'",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("partition SQL missing %q\n%s", want, sql)
		}
	}
	// The literal % must survive fmt (not be eaten as a verb).
	if strings.Contains(sql, "%!") {
		t.Fatalf("partition SQL has a bad fmt verb:\n%s", sql)
	}
}

func TestBuildBucketAggSQL(t *testing.T) {
	sql := buildBucketAggSQL("work/parts/bkt=3", "work/crawls.csv", "out/part-3.parquet", 4, 6)
	for _, want := range []string{
		"CREATE TEMP TABLE crawls",
		"read_csv('work/crawls.csv'",
		"read_parquet('work/parts/bkt=3/*.parquet')",
		"arg_max(CASE WHEN n_2xx>0",
		"a.n_present >= 4",
		"lcc.ord >= 6",
		"JOIN crawls fcc ON a.fc = fcc.crawl",
		"dead_candidate", "dark_ambiguous", "alive_present", "intermittent",
		"TO 'out/part-3.parquet'",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("bucket-agg SQL missing %q\n%s", want, sql)
		}
	}
	// No per-row join to the full panel (the trap that spills the whole input).
	if strings.Contains(sql, "read_parquet('panel") {
		t.Fatalf("bucket-agg SQL should aggregate the partition, not the panel:\n%s", sql)
	}
}

func TestVerdictFor(t *testing.T) {
	cases := map[string]verdict{"dead": vDead, "blocked": vBlocked, "alive": vAlive, "redirect": vAlive, "": vAlive}
	for in, want := range cases {
		if got := verdictFor(in); got != want {
			t.Fatalf("verdictFor(%q)=%v want %v", in, got, want)
		}
	}
}

func TestWilson(t *testing.T) {
	if lo, hi := wilson(0, 0); lo != 0 || hi != 0 {
		t.Fatalf("wilson(0,0)=%v,%v", lo, hi)
	}
	// 50/100 → ~0.5 centered, CI roughly [0.40, 0.60].
	lo, hi := wilson(50, 100)
	if lo < 0.39 || lo > 0.41 || hi < 0.59 || hi > 0.61 {
		t.Fatalf("wilson(50,100)=[%.3f,%.3f] out of expected band", lo, hi)
	}
	if lo > hi || lo < 0 || hi > 1 {
		t.Fatalf("invalid interval [%.3f,%.3f]", lo, hi)
	}
}

func TestCalibrate(t *testing.T) {
	strata := map[string]string{
		"a.com": "ok", "b.com": "ok", "c.com": "ok", "d.com": "ok", // ok: 2 dead, 1 blocked, 1 alive
		"e.com": "notfound", "f.com": "notfound", // notfound: 2 dead
		"g.com": "ok", // sampled but not probed → excluded
	}
	verdicts := map[string]verdict{
		"a.com": vDead, "b.com": vDead, "c.com": vBlocked, "d.com": vAlive,
		"e.com": vDead, "f.com": vDead,
		"z.com": vDead, // probed but not sampled → ignored
	}
	r := calibrate(strata, verdicts)
	if r.Sampled != 7 || r.Probed != 6 {
		t.Fatalf("sampled=%d probed=%d want 7,6", r.Sampled, r.Probed)
	}
	if r.Overall.Dead != 4 || r.Overall.N != 6 {
		t.Fatalf("overall dead=%d n=%d want 4,6", r.Overall.Dead, r.Overall.N)
	}
	if math.Abs(r.Overall.PDead-4.0/6.0) > 1e-9 {
		t.Fatalf("overall p_dead=%.4f want %.4f", r.Overall.PDead, 4.0/6.0)
	}
	// by_last_state sorted: notfound, ok
	if len(r.ByState) != 2 || r.ByState[0].Name != "notfound" || r.ByState[1].Name != "ok" {
		t.Fatalf("by_state = %+v", r.ByState)
	}
	if r.ByState[0].PDead != 1.0 { // notfound: 2/2
		t.Fatalf("notfound p_dead=%.3f want 1.0", r.ByState[0].PDead)
	}
	if r.ByState[1].Dead != 2 || r.ByState[1].N != 4 { // ok: 2/4
		t.Fatalf("ok dead=%d n=%d want 2,4", r.ByState[1].Dead, r.ByState[1].N)
	}
}
