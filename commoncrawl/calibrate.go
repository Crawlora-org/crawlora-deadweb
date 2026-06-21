package commoncrawl

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

// runCalibrate turns a live probe of a disappearance sample into a calibrated
// dead rate. It joins the probe outcomes (from `crawlora-deadweb
// --json`) back to the sampled strata and reports, overall and per last-seen
// state, the share that is genuinely dead — with Wilson 95% confidence
// intervals — so a raw "disappeared from Common Crawl" count becomes a
// defensible "% truly dead".
func runCalibrate(args []string) error {
	fs := flag.NewFlagSet("cc calibrate", flag.ContinueOnError)
	sampleCSV := fs.String("sample", "", "Sample CSV from `cc sample` (domain,tld,last_state,last_ord).")
	probe := fs.String("probe", "", "Probe NDJSON from `crawlora-deadweb --json`.")
	asJSON := fs.Bool("json", false, "Emit the calibration as a JSON object.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sampleCSV == "" || *probe == "" {
		return fmt.Errorf("both --sample and --probe are required")
	}
	strata, err := readSampleStrata(*sampleCSV)
	if err != nil {
		return err
	}
	verdicts, err := readProbeVerdicts(*probe)
	if err != nil {
		return err
	}

	report := calibrate(strata, verdicts)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	report.printHuman(os.Stdout)
	return nil
}

// verdict is the death classification of one probed domain.
type verdict int

const (
	vAlive   verdict = iota // alive/redirect — a false positive for "dead"
	vBlocked                // up but refusing the client (anti-bot/auth/rate-limit)
	vDead                   // no DNS / nothing listening — genuinely gone
)

// readSampleStrata maps domain -> last_state (the stratum we calibrate within).
func readSampleStrata(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	strata := map[string]string{}
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	for _, rec := range rows {
		if len(rec) < 3 {
			continue
		}
		domain := strings.ToLower(strings.TrimSpace(rec[0]))
		if domain == "" || domain == "domain" { // tolerate an accidental header
			continue
		}
		strata[domain] = strings.TrimSpace(rec[2]) // last_state
	}
	if len(strata) == 0 {
		return nil, fmt.Errorf("no rows read from sample %s", path)
	}
	return strata, nil
}

// readProbeVerdicts maps domain -> verdict from `crawlora-deadweb --json` NDJSON.
func readProbeVerdicts(path string) (map[string]verdict, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]verdict{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec struct {
			Domain   string `json:"domain"`
			Outcome  string `json:"outcome"`
			Measured *struct {
				Scrapeable *bool `json:"scrapeable"`
			} `json:"measured"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Domain == "" {
			continue
		}
		out[strings.ToLower(rec.Domain)] = verdictFor(rec.Outcome)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no probe records read from %s", path)
	}
	return out, nil
}

// verdictFor maps a classify outcome to a death verdict. Only "dead" (no DNS /
// nothing listening) counts as dead; "blocked" responded at the TCP layer so it
// is alive-but-refusing, never dead.
func verdictFor(outcome string) verdict {
	switch outcome {
	case "dead":
		return vDead
	case "blocked":
		return vBlocked
	default: // alive, redirect, ""
		return vAlive
	}
}

// Report is the calibration result.
type Report struct {
	Sampled  int       `json:"sampled"`
	Probed   int       `json:"probed"`
	Overall  Stratum   `json:"overall"`
	ByState  []Stratum `json:"by_last_state"`
	Coverage float64   `json:"probe_coverage"` // probed/sampled
}

// Stratum is the dead/blocked/alive breakdown for a group, with a Wilson 95% CI
// on the dead share.
type Stratum struct {
	Name     string  `json:"name"`
	N        int     `json:"n"`
	Dead     int     `json:"dead"`
	Blocked  int     `json:"blocked"`
	Alive    int     `json:"alive"`
	PDead    float64 `json:"p_dead"`
	DeadCILo float64 `json:"dead_ci_lo"`
	DeadCIHi float64 `json:"dead_ci_hi"`
	PBlocked float64 `json:"p_blocked"`
	PAliveFP float64 `json:"p_alive_fp"`
}

func calibrate(strata map[string]string, verdicts map[string]verdict) Report {
	type acc struct{ dead, blocked, alive int }
	overall := acc{}
	byState := map[string]*acc{}
	probed := 0
	for domain, state := range strata {
		v, ok := verdicts[domain]
		if !ok {
			continue
		}
		probed++
		a := byState[state]
		if a == nil {
			a = &acc{}
			byState[state] = a
		}
		switch v {
		case vDead:
			overall.dead++
			a.dead++
		case vBlocked:
			overall.blocked++
			a.blocked++
		default:
			overall.alive++
			a.alive++
		}
	}
	mk := func(name string, a acc) Stratum {
		n := a.dead + a.blocked + a.alive
		lo, hi := wilson(a.dead, n)
		s := Stratum{Name: name, N: n, Dead: a.dead, Blocked: a.blocked, Alive: a.alive,
			DeadCILo: lo, DeadCIHi: hi}
		if n > 0 {
			s.PDead = float64(a.dead) / float64(n)
			s.PBlocked = float64(a.blocked) / float64(n)
			s.PAliveFP = float64(a.alive) / float64(n)
		}
		return s
	}
	rep := Report{Sampled: len(strata), Probed: probed, Overall: mk("overall", overall)}
	names := make([]string, 0, len(byState))
	for name := range byState {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rep.ByState = append(rep.ByState, mk(name, *byState[name]))
	}
	if len(strata) > 0 {
		rep.Coverage = float64(probed) / float64(len(strata))
	}
	return rep
}

// wilson returns the Wilson score 95% confidence interval for k successes in n.
func wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return 0, 0
	}
	const z = 1.959963984540054 // 97.5th percentile of the standard normal
	p := float64(k) / float64(n)
	nn := float64(n)
	denom := 1 + z*z/nn
	center := (p + z*z/(2*nn)) / denom
	margin := z * math.Sqrt(p*(1-p)/nn+z*z/(4*nn*nn)) / denom
	lo = center - margin
	hi = center + margin
	if lo < 0 {
		lo = 0
	}
	if hi > 1 {
		hi = 1
	}
	return lo, hi
}

func (r Report) printHuman(w *os.File) {
	fmt.Fprintf(w, "calibration: probed %d of %d sampled (%.0f%% coverage)\n\n", r.Probed, r.Sampled, 100*r.Coverage)
	pr := func(s Stratum) {
		fmt.Fprintf(w, "  %-12s n=%-7d dead %5.1f%% [%.1f–%.1f]   blocked %4.1f%%   alive %4.1f%%\n",
			s.Name, s.N, 100*s.PDead, 100*s.DeadCILo, 100*s.DeadCIHi, 100*s.PBlocked, 100*s.PAliveFP)
	}
	fmt.Fprintln(w, "OVERALL (share of disappearances that are truly dead):")
	pr(r.Overall)
	if len(r.ByState) > 0 {
		fmt.Fprintln(w, "\nBY LAST-SEEN STATE:")
		for _, s := range r.ByState {
			pr(s)
		}
	}
	fmt.Fprintln(w, "\nApply p_dead per stratum to the full labeled panel for the calibrated dead count.")
}
