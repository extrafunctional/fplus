package fplus

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// dstSample is fplus dst sample: a real flake f+ DST found and fixed (Consul's TestClient_LANReap), from recorded
// results, in seconds and with no sign-in: what failed, the smallest schedule of faults that makes it fail, how often
// it failed, where the failure is decided, and the fix's check. Step one of /dst.md.
func dstSample(ctx context.Context, out io.Writer, args ...string) error {
	fs := flag.NewFlagSet("dst sample", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the API's answer as it came")
	rest, err := ParseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("usage: fplus dst sample [-json]")
	}
	server := strings.TrimSuffix(cmp.Or(os.Getenv("EXFUN_SERVER"), "https://exfun.app"), "/")
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server+"/v1/dst/sample", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach f+ for the sample: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("f+ answered %d for the sample: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	if *asJSON {
		_, err := fmt.Fprintln(out, string(b))
		return err
	}
	var s struct {
		Repo, Test, Source, Fix, Failure, Cause, Verdict string
		MinimalSchedule                                  string                  `json:"minimal_schedule"`
		VerdictReason                                    string                  `json:"verdict_reason"`
		FixKind                                          string                  `json:"fix_kind"`
		Faults                                           []struct{ Text string } `json:"faults"`
		Replays                                          int                     `json:"replays"`
		Rate                                             float64                 `json:"rate_before_pct"`
		HowOften                                         string                  `json:"how_often"`
		Nearby                                           int                     `json:"nearby_pass"`
		Cost                                             float64                 `json:"cost_usd"`
		Causality                                        *struct {
			Points []struct {
				T, P           float64
				Runs, Failures int
			} `json:"points"`
		} `json:"causality"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	p := func(f string, a ...any) { _, _ = fmt.Fprintf(out, f, a...) }
	p("A sample: a real flake f+ DST reproduced and fixed, from its recorded results.\n\n")
	p("%s  %s\n  source %s\n  fix (its proof page) %s\n\n", s.Repo, s.Test, s.Source, s.Fix)
	p("Failure (as in CI):  %s\n", s.Failure)
	if s.HowOften != "" {
		p("How often:           %s (a hunt keeps only some of its failing schedules, so more may have failed); replayed bit for bit %d times\n", s.HowOften, s.Replays)
	} else {
		p("How often:           failed in %g %% of the hunt's schedules; replayed bit for bit %d times\n", s.Rate, s.Replays)
	}
	p("Smallest schedule:   %s\n", s.MinimalSchedule)
	for _, f := range s.Faults {
		p("                     %s\n", f.Text)
	}
	p("Cause:               %s\n", s.Cause)
	if s.Causality != nil && len(s.Causality.Points) > 0 {
		p("Where it is decided (P of failing if the run is replayed up to t, then fresh faults):\n")
		for _, c := range s.Causality.Points {
			p("  t=%7.3f s  P=%.2f  (%d of %d)\n", c.T, c.P, c.Failures, c.Runs)
		}
	}
	if s.Verdict == "fixed" && s.FixKind == "test" {
		// A test fix is never called verified (claims audit 2026-11-28; the proof page says the same): it says what held.
		p("Fix check:           Test fix (the change is to the test, not the code): the failing schedule and %d nearby schedules pass with it (95 %% confidence); f+ DST does not call a test fix verified\n", s.Nearby)
	} else if s.Verdict == "fixed" {
		p("Fix check:           Fix verified: the failing schedule and %d nearby schedules pass with the fix (95 %% confidence)\n", s.Nearby)
	} else if s.VerdictReason != "" {
		p("Fix check:           %s\n", s.VerdictReason)
	} else if s.Verdict != "" {
		p("Fix check:           %s\n", s.Verdict)
	}
	p("Evidence cost:       $%.2f (hunt, replay, fix check%s)\n\n", s.Cost, map[bool]string{true: ", causality"}[s.Causality != nil])
	p("Next: the same for your repository's flaky test. Your agent sets it up from exfun.app/dst.md.\n")
	return nil
}
