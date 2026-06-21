package commoncrawl

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// crawlIDRe matches a monthly main crawl id, e.g. CC-MAIN-2018-43.
var crawlIDRe = regexp.MustCompile(`^CC-MAIN-(\d{4})-\d{2}$`)

func httpGet(ctx context.Context, url string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "crawlora-deadweb/cc (+https://github.com/Crawlora-org/crawlora-deadweb)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// fetchCrawlIDs returns the sorted CC-MAIN crawl ids within [fromYear, toYear]
// (inclusive) from the authoritative collection list. Lexical sort of the ids
// is chronological because the year-week is zero-padded.
func fetchCrawlIDs(ctx context.Context, fromYear, toYear int) ([]string, error) {
	raw, err := httpGet(ctx, "https://index.commoncrawl.org/collinfo.json")
	if err != nil {
		return nil, err
	}
	return parseCrawlIDs(raw, fromYear, toYear)
}

// parseCrawlIDs is the pure, testable core of fetchCrawlIDs.
func parseCrawlIDs(collinfo []byte, fromYear, toYear int) ([]string, error) {
	var entries []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(collinfo, &entries); err != nil {
		return nil, fmt.Errorf("parse collinfo.json: %w", err)
	}
	var ids []string
	for _, e := range entries {
		m := crawlIDRe.FindStringSubmatch(e.ID)
		if m == nil {
			continue
		}
		y, _ := strconv.Atoi(m[1])
		if (fromYear == 0 || y >= fromYear) && (toYear == 0 || y <= toYear) {
			ids = append(ids, e.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// robotstxtFiles returns the full https URLs of the robotstxt-subset parquet
// files for a crawl, read from its public columnar-index manifest.
func robotstxtFiles(ctx context.Context, crawl string) ([]string, error) {
	url := dataBase + "crawl-data/" + crawl + "/cc-index-table.paths.gz"
	gz, err := httpGet(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest for %s: %w", crawl, err)
	}
	zr, err := gzip.NewReader(strings.NewReader(string(gz)))
	if err != nil {
		return nil, fmt.Errorf("gunzip manifest for %s: %w", crawl, err)
	}
	defer zr.Close()
	body, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	files := filterSubset(string(body), "robotstxt")
	if len(files) == 0 {
		return nil, fmt.Errorf("no robotstxt files in manifest for %s (subset missing — crawls before ~CC-MAIN-2016-36 lack it)", crawl)
	}
	return files, nil
}

// filterSubset is the pure, testable core: pick manifest paths in the given
// subset partition and prepend the data host.
func filterSubset(manifest, subset string) []string {
	needle := "/subset=" + subset + "/"
	var out []string
	for _, line := range strings.Split(manifest, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.Contains(line, needle) {
			continue
		}
		out = append(out, dataBase+line)
	}
	return out
}

// approxDate returns an ISO date for a crawl id's ISO year-week (Monday), for
// the optional CSV in `cc crawls`. Cosmetic; the panel uses ordinal position.
func approxDate(crawlID string) string {
	m := regexp.MustCompile(`^CC-MAIN-(\d{4})-(\d{2})$`).FindStringSubmatch(crawlID)
	if m == nil {
		return ""
	}
	y, _ := strconv.Atoi(m[1])
	wk, _ := strconv.Atoi(m[2])
	// ISO week 1 = the week containing Jan 4th; find that week's Monday, add (wk-1) weeks.
	jan4 := time.Date(y, 1, 4, 0, 0, 0, 0, time.UTC)
	isoMon := jan4.AddDate(0, 0, -int(jan4.Weekday()-time.Monday))
	return isoMon.AddDate(0, 0, (wk-1)*7).Format("2006-01-02")
}
