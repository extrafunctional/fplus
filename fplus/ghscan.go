package fplus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"exfun.app/fplus/fplusconfig"
)

// fplus dst scan reads a repository's recent GitHub Actions runs
// with its person's own GitHub sign-in (no gh needed): every attempt's
// jobs, and the logs of those that can show a test result (failed, or
// long enough to hold a retry). It writes OUT/runs.jsonl, OUT/jobs.jsonl
// and, for each log read, OUT/obs/<job>.json: the tests it shows not
// passing (failedObs), not the log itself, which is many times larger. A
// second run fetches only what is new. Logs are data: parsed, never run.

type ghClient struct {
	base string // GitHub's API, or f+'s reads of it for public repositories
	auth string
	repo string
	// calls counts the requests made; past max (0: none) a read stops with errCapped.
	calls *atomic.Int64
	max   int64
}

// errCapped is a read past the scan's request cap (-max-requests): the scan stops there, keeping what it read.
var errCapped = errors.New("capped")

// quotaErr is f+'s refusal of a read for today's quota (this team's reads, or f+'s shared GitHub quota): the scan stops
// there as at its own cap, keeping and reporting what it read (GTM 2026-11-28: a capped first scan printed nothing).
type quotaErr struct{ msg string }

func (e quotaErr) Error() string { return e.msg }
func (e quotaErr) Unwrap() error { return errCapped }

// ghAPI is GitHub's API; f+'s reads of it for public repositories
// (docs/api.md "Scan") answer the same paths under a team's github/.
const ghAPI = "https://api.github.com/"

var errGone = errors.New("gone")

// errUnreachable is a read that failed after its tries (a timeout, a reset,
// GitHub's 5xx): a job's log that does is skipped, not the whole scan.
var errUnreachable = errors.New("unreachable")

// fplusError is f+'s own refusal in a body ({"error": …}); GitHub's own answers say "message".
func fplusError(b []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	return e.Error
}

// scanQuota prints the reads f+ will make for this team today, as the cap that binds says it (this team's daily reads,
// or f+'s shared GitHub quota when that is lower), and returns how many are left (-1: unknown, or not through f+).
func scanQuota(ctx context.Context, route scanRoute) int {
	if route.base == ghAPI || !strings.HasSuffix(route.base, "/github/") {
		return -1
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(route.base, "github/")+"github/quota", nil)
	if err != nil {
		return -1
	}
	req.Header.Set("authorization", route.auth)
	res, err := ghHTTP.Do(req)
	if err != nil {
		return -1
	}
	defer func() { _ = res.Body.Close() }()
	var quota struct {
		Cap        int    `json:"cap"`
		Left       int    `json:"left"`
		Binding    string `json:"binding"`
		SharedLeft *int   `json:"shared_left"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&quota) != nil || quota.Cap <= 0 {
		return -1
	}
	if quota.Binding == "shared" && quota.SharedLeft != nil {
		fmt.Fprintf(os.Stderr, "f+ reads GitHub for this team: %d reads left today, limited by f+'s shared GitHub quota (this team's own cap is %d a day); answers already kept are free.\n", quota.Left, quota.Cap)
	} else {
		fmt.Fprintf(os.Stderr, "f+ reads GitHub for this team: %d of %d reads left today (resets 00:00 UTC); answers already kept are free.\n", quota.Left, quota.Cap)
	}
	return quota.Left
}

// ghHTTP bounds each request: a connection GitHub leaves hanging is tried
// again, never waited on for ever in silence.
var ghHTTP = &http.Client{Timeout: 3 * time.Minute}

// get is a GET of GitHub's API, as JSON into out or, with out nil, raw. A
// connection that fails or is reset is tried again, three times in all,
// and a limit GitHub sets is waited out, saying until when.
func (g ghClient) get(ctx context.Context, path string, out any) ([]byte, error) {
	if g.calls != nil && g.max > 0 && g.calls.Load() >= g.max {
		return nil, errCapped
	}
	for try := 0; ; try++ {
		if g.calls != nil {
			g.calls.Add(1)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("authorization", g.auth)
		req.Header.Set("accept", "application/vnd.github+json")
		res, err := ghHTTP.Do(req)
		var b []byte
		if err == nil {
			b, err = io.ReadAll(res.Body)
			_ = res.Body.Close()
		}
		if err != nil {
			if try < 2 && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "reading %s: %v; trying again\n", path, err)
				time.Sleep(time.Duration(try+1) * 5 * time.Second)
				continue
			}
			return nil, fmt.Errorf("could not read %s from GitHub: %w; run the scan again (it fetches only what is new)", path, errors.Join(errUnreachable, err))
		}
		switch {
		case res.StatusCode == http.StatusOK:
			if out != nil {
				return nil, json.Unmarshal(b, out)
			}
			return b, nil
		case (res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnauthorized) && g.base != ghAPI && fplusError(b) != "":
			// f+'s own answer (no such public repository, not this team's, not signed in): its words, never "gone".
			return nil, errors.New(fplusError(b))
		case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
			return nil, errGone // logs expired, or a job gone
		case (res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests) && (res.Header.Get("x-ratelimit-remaining") == "0" || res.Header.Get("retry-after") != "") && try < 5:
			var reset, after int64
			_, _ = fmt.Sscan(res.Header.Get("x-ratelimit-reset"), &reset)
			_, _ = fmt.Sscan(res.Header.Get("retry-after"), &after)
			wait := max(10*time.Second, time.Until(time.Unix(reset, 0))+5*time.Second)
			if after > 0 {
				wait = time.Duration(after+1) * time.Second
			}
			if g.base != ghAPI {
				// f+'s own refusal: whose limit (this team's daily reads, or f+'s shared GitHub quota) and until when,
				// at once rather than after a wait (pay sim 2026-11-27: 4m37s of waiting, then the same refusal).
				var e struct {
					Error string `json:"error"`
				}
				_ = json.Unmarshal(b, &e)
				return nil, quotaErr{cmp.Or(e.Error, fmt.Sprintf("f+ can't read GitHub for this team until %s UTC", time.Now().Add(wait).UTC().Format("15:04")))}
			}
			fmt.Fprintf(os.Stderr, "GitHub limits this sign-in's reads: waiting %s, until %s UTC, then going on (or stop and scan fewer days with -days N: what was read is kept)\n", wait.Round(time.Second), time.Now().Add(wait).UTC().Format("15:04"))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		case res.StatusCode == http.StatusForbidden && g.base != ghAPI:
			var e struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(b, &e)
			return nil, errors.New(cmp.Or(e.Error, fmt.Sprintf("f+ refused to read %s for %s (403)", path, g.repo)))
		case res.StatusCode == http.StatusForbidden:
			return nil, fmt.Errorf("GitHub refused %s to your sign-in (403): f+'s GitHub App needs read access to Actions on %s", path, g.repo)
		default:
			if try < 2 && res.StatusCode >= 500 {
				continue
			}
			if res.StatusCode >= 500 {
				return nil, fmt.Errorf("GitHub answered %d for %s: %w", res.StatusCode, path, errUnreachable)
			}
			return nil, fmt.Errorf("GitHub answered %d for %s", res.StatusCode, path)
		}
	}
}

// scanRoute is where scan reads GitHub, as what, and what that is.
type scanRoute struct{ base, auth, source string }

// scanAuth is where scan reads GitHub: the person's own token, given
// explicitly in GH_TOKEN or GITHUB_TOKEN; else f+ itself, on our server,
// which reads public repositories (as the team's DST token in
// EXFUN_DST_TOKEN, or this machine's f+ credential). signIn is this
// machine's fplus GitHub sign-in, for a private repository or quota f+ refuses,
// when there is one. gh's own sign-in is never used: a scan must not read
// GitHub as someone's personal login unasked. Each is
// read when asked for, never stored or printed.
func scanAuth(ctx context.Context, cfg *fplusconfig.Config, team string) (main scanRoute, signIn *scanRoute, err error) {
	var fplus string // this machine's f+ credential, not a GitHub one
	if cfg != nil {
		if a, err := Auth(*cfg); err == nil {
			if h, err := a(ctx); err == nil {
				if strings.HasPrefix(h, "Bearer ghu_") || strings.HasPrefix(h, "Bearer gho_") {
					signIn = &scanRoute{ghAPI, h, "your fplus GitHub sign-in"}
				}
				fplus = h
			}
		}
	}
	for _, v := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if t := strings.TrimSpace(os.Getenv(v)); t != "" {
			return scanRoute{ghAPI, "Bearer " + t, "your token in " + v}, nil, nil
		}
	}
	const via = "f+ (public repos; a private one needs fplus login or GH_TOKEN)"
	// The team whose reads f+ makes: -team, else the DST token's or this machine's. A team's DST token (an agent's, CI's)
	// reads through f+, never as anyone's GitHub sign-in.
	if t := os.Getenv("EXFUN_DST_TOKEN"); t != "" && cmp.Or(team, os.Getenv("EXFUN_TEAM")) != "" {
		server := strings.TrimSuffix(cmp.Or(os.Getenv("EXFUN_SERVER"), "https://exfun.app"), "/")
		return scanRoute{server + "/v1/dst/teams/" + cmp.Or(team, os.Getenv("EXFUN_TEAM")) + "/github/", "Bearer " + t, via}, signIn, nil
	}
	// A person signed in with GitHub (fplus login) reads as that sign-in: GitHub's own limit for it (5,000 an hour) is
	// far past f+'s daily share, so a big repository's first scan finishes (GTM 2026-11-28).
	if signIn != nil {
		return scanRoute{ghAPI, signIn.auth, "your fplus GitHub sign-in"}, nil, nil
	}
	if cfg != nil && fplus != "" {
		return scanRoute{strings.TrimSuffix(cfg.Server, "/") + "/v1/dst/teams/" + cmp.Or(team, cfg.Tenant) + "/github/", fplus, via}, signIn, nil
	}
	return scanRoute{}, nil, errors.New("scan found no way to read GitHub: sign in with fplus login (f+ then reads public repositories, and private ones you can see), or set EXFUN_DST_TOKEN and EXFUN_TEAM, or GH_TOKEN for a token of your own")
}

// scanOpts are what a scan reads and how much: Team (whose f+ reads; default this machine's), Days of history,
// Workflows (default every active one), MinSuccess (a passing job read when at least this long), MaxRuns a workflow
// in all (sampled evenly past it; a retried run always read; 0: all), MaxRequests (it stops there, keeping what it read; 0:
// none) and Enough (it stops once this many jobs show failing tests; 0: never early).
type scanOpts struct {
	Team                         string
	Days                         int
	Workflows                    []string
	MinSuccess                   time.Duration
	MaxRuns, MaxRequests, Enough int
	// Partial, when not nil, is set to why the scan ended before its window did, for its report.
	Partial *string
}

func flakeScan(ctx context.Context, cfg *fplusconfig.Config, repo, out string, o scanOpts) error {
	route, signIn, err := scanAuth(ctx, cfg, o.Team)
	if err != nil {
		return err
	}
	say := func(r scanRoute) {
		how := "through"
		if r.base == ghAPI {
			how = "as"
		}
		fmt.Fprintf(os.Stderr, "fplus: reading %s's GitHub Actions %s %s\n", repo, how, r.source)
	}
	say(route)
	left := scanQuota(ctx, route)
	calls := &atomic.Int64{}
	g := ghClient{base: route.base, auth: route.auth, repo: repo, calls: calls, max: int64(o.MaxRequests)}
	// Switch before budgeting the scan if f+ refuses discovery or run counting.
	getEarly := func(path string, dst any, privateFallback bool) error {
		_, err := g.get(ctx, path, dst)
		var quota quotaErr
		if err != nil && route.base != ghAPI && signIn != nil && (errors.As(err, &quota) || (privateFallback && strings.Contains(err.Error(), "private"))) {
			if errors.As(err, &quota) {
				fmt.Fprintf(os.Stderr, "fplus: %v; falling back to your fplus GitHub sign-in\n", err)
			}
			route = *signIn
			say(route)
			left = -1
			g = ghClient{base: route.base, auth: route.auth, repo: repo, calls: calls, max: int64(o.MaxRequests)}
			_, err = g.get(ctx, path, dst)
		}
		return err
	}
	earlyStop := func(err error) error {
		var quota quotaErr
		if !errors.As(err, &quota) {
			return err
		}
		const hint = "set GH_TOKEN or run fplus login to continue"
		if cached, statErr := os.Stat(filepath.Join(out, "runs.jsonl")); statErr == nil && !cached.IsDir() && cached.Size() > 0 {
			msg := fmt.Sprintf("partial: %v; showing cached runs; %s", err, hint)
			fmt.Fprintln(os.Stderr, "fplus:", msg)
			if o.Partial != nil {
				*o.Partial = msg
			}
			return nil
		}
		return fmt.Errorf("%w; %s", err, hint)
	}
	// The repository's workflows, read first also to learn whether f+ may
	// read it: a private one it refuses is read with this machine's fplus
	// GitHub sign-in, when it has one.
	var w struct {
		Workflows []struct {
			ID    int64  `json:"id"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	err = getEarly("repos/"+repo+"/actions/workflows?per_page=100", &w, true)
	if err != nil {
		if errors.Is(err, errGone) {
			return fmt.Errorf("GitHub shows no repository %s to %s: check the name; a private one needs f+'s GitHub App on it (read access to Actions) and fplus login, or GH_TOKEN", repo, route.source)
		}
		return earlyStop(err)
	}
	workflows := o.Workflows
	if len(workflows) == 0 {
		for _, x := range w.Workflows {
			if x.State == "active" {
				workflows = append(workflows, fmt.Sprint(x.ID))
			}
		}
	}
	since := time.Now().UTC().AddDate(0, 0, -o.Days)
	// The cost up front: each workflow's runs in the window (one read each), the runs it will read (sampled evenly past
	// MaxRuns), and about how many reads of GitHub that takes.
	total := 0
	var sample []int64 // a newest run of each workflow, to size a run's reads from
	for _, wf := range workflows {
		var c struct {
			Total int `json:"total_count"`
			Runs  []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		if err := getEarly(fmt.Sprintf("repos/%s/actions/workflows/%s/runs?created=%%3E%%3D%s&per_page=1", repo, wf, since.Format("2006-01-02")), &c, false); err != nil && !errors.Is(err, errGone) {
			return earlyStop(err)
		}
		total += c.Total
		for _, r := range c.Runs {
			sample = append(sample, r.ID)
		}
	}
	// A run costs a read of its jobs (a page each 100) and one of each job's log that can show a test result: sized
	// from up to 3 sampled runs (loki: about 12 a run, where 2 were assumed).
	perRun, sized := 2.0, 0
	if len(sample) > 0 {
		reads := 0
		for _, id := range sample[:min(3, len(sample))] {
			var d struct {
				Jobs []map[string]any `json:"jobs"`
			}
			if _, err := g.get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=1", repo, id), &d); err != nil {
				continue
			}
			reads += 1 + len(d.Jobs)/100
			for _, j := range d.Jobs {
				jc, _ := j["conclusion"].(string)
				if jc == "failure" || jc == "timed_out" || (jc == "success" && jobSecs(j) >= o.MinSuccess.Seconds()) {
					reads++
				}
			}
			sized++
		}
		if sized > 0 {
			perRun = float64(reads) / float64(sized)
		}
	}
	// Past MaxRuns in all, every workflow's runs are sampled evenly (one in stride).
	stride := 1
	if o.MaxRuns > 0 && total > o.MaxRuns {
		stride = (total + o.MaxRuns - 1) / o.MaxRuns
	}
	reading := (total + stride - 1) / stride
	estimate := len(workflows)*(o.Days+1) + int(perRun*float64(reading)+0.5)
	capNote := ""
	if o.MaxRequests > 0 {
		capNote = fmt.Sprintf(", stopping at %d (-max-requests)", o.MaxRequests)
	}
	sampled := ""
	if reading < total {
		sampled = fmt.Sprintf(" (one in %d, sampled evenly past %d runs; retried runs always; -max-runs)", stride, o.MaxRuns)
	}
	fmt.Fprintf(os.Stderr, "fplus: %s has %d runs in %d workflows over %d days; reading %d of them%s, about %d reads of GitHub (%.1f a run, from %d sampled)%s\n", repo, total, len(workflows), o.Days, reading, sampled, estimate, perRun, sized, capNote)
	// Too little CI to find flakes in (sims #4: a quiet repository's 14 days held 0 or 1 runs, and 180 days read for
	// 15 minutes in silence): said up front.
	if total < 10 {
		fmt.Fprintf(os.Stderr, "fplus: only %d CI runs in the window: too few to find flakes from; hunt a test directly (fplus dst hunt IMAGE TEST), or scan more -days\n", total)
	}
	budgeted := false // the request cap is f+'s reads left today, not -max-requests
	// Through f+, the scan budgets itself to the reads f+ has left for the team today: it stops there and reports what
	// it read, instead of running into f+'s refusal.
	if left >= 0 && estimate > left && (o.MaxRequests == 0 || left < o.MaxRequests) {
		fmt.Fprintf(os.Stderr, "fplus: f+ can read %d more for this team today, fewer than the about %d this scan needs: it reads that many and reports what it found; `fplus login` (your own GitHub sign-in) or GH_TOKEN reads it all\n", left, estimate)
		o.MaxRequests = max(1, left)
		g.max = int64(o.MaxRequests)
		budgeted = true
	}
	if o.MaxRequests > 0 && estimate > o.MaxRequests {
		fmt.Fprintf(os.Stderr, "fplus: that is past -max-requests %d: about %d runs will be read before it stops (fewer -days or -max-runs read them all)\n", o.MaxRequests, int(float64(max(0, o.MaxRequests-len(workflows)*(o.Days+1)))/perRun))
	}
	if err := os.MkdirAll(filepath.Join(out, "obs"), 0o755); err != nil {
		return err
	}
	seen := map[int64]bool{}
	if b, err := os.ReadFile(filepath.Join(out, "runs.jsonl")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			var r struct{ ID int64 }
			if json.Unmarshal([]byte(l), &r) == nil && r.ID > 0 {
				seen[r.ID] = true
			}
		}
	}
	runsF, err := os.OpenFile(filepath.Join(out, "runs.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = runsF.Close() }()
	jobsF, err := os.OpenFile(filepath.Join(out, "jobs.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = jobsF.Close() }()
	var mu sync.Mutex
	line := func(f *os.File, v any) {
		b, _ := json.Marshal(v)
		mu.Lock()
		_, _ = f.Write(append(b, '\n'))
		mu.Unlock()
	}
	// evidence counts the jobs whose logs show failing tests: past Enough, the scan has what it needs.
	var evidence atomic.Int64
	enough := func() bool { return o.Enough > 0 && evidence.Load() >= int64(o.Enough) }
	doRun := func(r map[string]any) error {
		if enough() {
			return nil
		}
		id := int64(r["id"].(float64))
		rec := map[string]any{}
		for _, k := range []string{"id", "name", "event", "head_branch", "head_sha", "created_at", "run_attempt", "conclusion", "html_url", "workflow_id"} {
			rec[k] = r[k]
		}
		c, _ := r["conclusion"].(string)
		attempt, _ := r["run_attempt"].(float64)
		if (c == "skipped" || c == "cancelled" || c == "action_required" || c == "") && attempt <= 1 {
			rec["jobs"] = 0
			line(runsF, rec)
			return nil
		}
		var jobs []map[string]any
		for page := 1; ; page++ {
			var d struct {
				Jobs []map[string]any `json:"jobs"`
			}
			if _, err := g.get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d", repo, id, page), &d); err != nil {
				if errors.Is(err, errGone) {
					break
				}
				return err
			}
			jobs = append(jobs, d.Jobs...)
			if len(d.Jobs) < 100 {
				break
			}
		}
		rec["jobs"] = len(jobs)
		for _, j := range jobs {
			jid := int64(j["id"].(float64))
			jc, _ := j["conclusion"].(string)
			secs := jobSecs(j)
			want := jc == "failure" || jc == "timed_out" || (jc == "success" && secs >= o.MinSuccess.Seconds())
			lp := filepath.Join(out, "obs", fmt.Sprintf("%d.json", jid))
			_, statErr := os.Stat(lp)
			got := statErr == nil
			if want && !got {
				log, err := g.get(ctx, fmt.Sprintf("repos/%s/actions/jobs/%d/logs", repo, jid), nil)
				if errors.Is(err, errUnreachable) {
					// One log that won't come after its tries: skipped (kept as not read, so a later scan
					// doesn't retry it), not the scan.
					fmt.Fprintf(os.Stderr, "skipped the log of job %d: %v\n", jid, err)
				} else if err != nil && !errors.Is(err, errGone) {
					return err
				}
				if err == nil {
					obs := failedObs(log)
					if err := writeObs(lp, obs); err != nil {
						return err
					}
					if len(obs) > 0 {
						evidence.Add(1)
					}
					got = true
				}
			}
			line(jobsF, map[string]any{"run": id, "job": jid, "attempt": j["run_attempt"], "name": j["name"], "conclusion": j["conclusion"], "secs": secs, "html_url": j["html_url"], "head_sha": j["head_sha"], "log": got})
		}
		line(runsF, rec)
		return nil
	}
	// stopped says why a scan ended before its window did; what it read is kept, and a second scan goes on from there.
	var runsRead atomic.Int64
	// hint is how to finish the window: the request cap is raised or the scan run again (it goes on where it stopped); f+'s
	// share is passed with a GitHub sign-in of one's own, which a scan already reading as one doesn't need told (GTM
	// 2026-11-28: a signed-in scan stopped by -max-requests was told to sign in).
	stopped := func(why, hint string) error {
		fmt.Fprintf(os.Stderr, "fplus: %s after %d reads of GitHub; what was read is kept (a second scan fetches only what is new)\n", why, calls.Load())
		if o.Partial != nil && !enough() {
			*o.Partial = fmt.Sprintf("partial: this scan read %d of the %d new runs it set out to read (%s); %s", runsRead.Load(), reading, why, hint)
		}
		return nil
	}
	again := "scan again to go on from here"
	// capStop is how a read past a cap ends the scan: f+'s quota in its own words, f+'s reads left today, or -max-requests.
	capStop := func(err error) error {
		var q quotaErr
		switch {
		case errors.As(err, &q):
			return stopped(q.msg, "run `fplus login` or set GH_TOKEN to finish now, or "+again+" tomorrow")
		case budgeted:
			return stopped(fmt.Sprintf("f+'s %d reads left for this team today are used", o.MaxRequests), "run `fplus login` or set GH_TOKEN to finish now, or "+again+" tomorrow")
		default:
			return stopped(fmt.Sprintf("stopped at the request cap (-max-requests %d)", o.MaxRequests), "raise -max-requests, or "+again)
		}
	}
	for _, wf := range workflows {
		// One progress line a workflow, not one a day: a quiet repository's 30 days were 60 lines of "0 new runs".
		read, listed := 0, 0
		for d := since; !d.After(time.Now().UTC()); d = d.AddDate(0, 0, 1) {
			if enough() {
				return stopped(fmt.Sprintf("enough flake evidence (%d jobs show failing tests; -enough %d)", evidence.Load(), o.Enough), "")
			}
			day := d.Format("2006-01-02")
			// Progress on a long window: a line every 30 days of it.
			if d != since && d.Sub(since)%(30*24*time.Hour) == 0 {
				fmt.Fprintf(os.Stderr, "%s: up to %s, %d runs read so far\n", wf, day, read)
			}
			var runs []map[string]any
			for page := 1; ; page++ {
				var r struct {
					Runs []map[string]any `json:"workflow_runs"`
				}
				if _, err := g.get(ctx, fmt.Sprintf("repos/%s/actions/workflows/%s/runs?created=%s&per_page=100&page=%d", repo, wf, day, page), &r); err != nil {
					if errors.Is(err, errGone) {
						break
					}
					if errors.Is(err, errCapped) {
						return capStop(err)
					}
					return err
				}
				for _, x := range r.Runs {
					if seen[int64(x["id"].(float64))] {
						continue
					}
					listed++
					// Sampled evenly past MaxRuns; a retried run (attempt > 1) is flake evidence, always read.
					if attempt, _ := x["run_attempt"].(float64); stride <= 1 || attempt > 1 || listed%stride == 1 {
						runs = append(runs, x)
					}
				}
				if len(r.Runs) < 100 {
					break
				}
			}
			read += len(runs)
			errs := make(chan error, len(runs))
			sem := make(chan struct{}, 4)
			var wg sync.WaitGroup
			for _, r := range runs {
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer func() { <-sem; wg.Done() }()
					err := doRun(r)
					if err == nil {
						runsRead.Add(1)
					}
					errs <- err
				}()
			}
			wg.Wait()
			close(errs)
			var capped error
			for err := range errs {
				if errors.Is(err, errCapped) {
					capped = err
				} else if err != nil {
					return err
				}
			}
			if capped != nil {
				return capStop(capped)
			}
		}
		if read > 0 {
			fmt.Fprintf(os.Stderr, "%s: %d new runs read\n", wf, read)
		}
	}
	return nil
}

func jobSecs(j map[string]any) float64 {
	a, _ := time.Parse(time.RFC3339, fmt.Sprint(j["started_at"]))
	b, _ := time.Parse(time.RFC3339, fmt.Sprint(j["completed_at"]))
	if a.IsZero() || b.IsZero() {
		return 0
	}
	return b.Sub(a).Seconds()
}

// writeObs writes a job's observations whole or not at all: a scan cut
// short leaves no half file that a second run would take as read. Its temp
// file is its own: two scans of one repository at once (agents sharing the
// cache) wrote the same path.tmp, and the second rename failed.
func writeObs(path string, obs []testObs) error {
	b, err := json.Marshal(obs)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// stringList is a flag given again for each value.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }
