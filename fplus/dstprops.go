package fplus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"exfun.app/fplus/api"
)

// A job's properties (docs/api.md, Properties) for people: grouped as
// Antithesis's triage report groups them, failing first, then the
// assertions that never happened, then the passing ones.
var propGroups = []struct{ status, title string }{
	{"violation", "violated"},
	{"not-reached", "never reached"},
	{"not-exercised", "never true"},
	{"ok", "passing"},
}

// fewProps is how many properties status lists in full; past it, it lists
// only the ones that need a look and counts the passing ones.
const fewProps = 6

// groupProps is a result's properties by status, in propGroups' order, with
// any status we don't know after them under its own name.
func groupProps(props []map[string]any) (titles []string, groups map[string][]map[string]any) {
	groups = map[string][]map[string]any{}
	title := map[string]string{}
	for _, g := range propGroups {
		title[g.status] = g.title
		titles = append(titles, g.title)
	}
	for _, p := range props {
		s, _ := p["status"].(string)
		t, ok := title[s]
		if !ok {
			t = s
			title[s] = s
			titles = append(titles, s)
		}
		groups[t] = append(groups[t], p)
	}
	return titles, groups
}

// propCounts is a property's runs in words: "held in 1520 runs, failed in
// 7", or its informational figure.
func propCounts(p map[string]any) string {
	if p["runs"] == nil {
		if p["peak_mib"] != nil {
			return fmt.Sprintf("informational: peak %v of %v MiB", p["peak_mib"], p["memory_mib"])
		}
		return "informational"
	}
	switch p["status"] {
	case "not-reached":
		if j, _ := p["last_seen_job"].(string); j != "" {
			return "never reached in this job, last seen in " + j
		}
		return "declared, never reached"
	case "not-exercised":
		return fmt.Sprintf("never true in %s runs", whole(p["runs"]))
	}
	return fmt.Sprintf("held in %s runs, failed in %s", whole(p["runs_passed"]), whole(p["runs_failed"]))
}

// propName is a property's ID, marked when it is one of ours.
func propName(p map[string]any) string {
	if p["source"] == "default" {
		return fmt.Sprintf("%v [default]", p["id"])
	}
	return fmt.Sprint(p["id"])
}

// oneLine is s on one line, at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if t := truncRunes(s, n); t != s {
		return t + "…"
	}
	return s
}

func propsSummary(titles []string, groups map[string][]map[string]any) string {
	var parts []string
	for _, t := range titles {
		if n := len(groups[t]); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, t))
		}
	}
	defaults := 0
	for _, p := range groups["passing"] {
		if p["source"] == "default" {
			defaults++
		}
	}
	s := strings.Join(parts, ", ")
	if defaults > 0 {
		s += fmt.Sprintf(" (%d of them f+ DST's defaults)", defaults)
	}
	return s
}

func recordsLine(r map[string]any) string {
	rec, ok := r["records"].(map[string]any)
	if !ok {
		return ""
	}
	line := fmt.Sprintf("SDK records: %s delivered, %s lost", whole(rec["delivered"]), whole(rec["lost"]))
	if num(rec["lost"]) > 0 {
		why, _ := rec["lost_reasons"].(map[string]any)
		var parts []string
		for _, k := range []string{"too_long", "budget", "other"} {
			if num(why[k]) > 0 {
				parts = append(parts, fmt.Sprintf("%s %s", whole(why[k]), strings.ReplaceAll(k, "_", " ")))
			}
		}
		line += " (" + strings.Join(parts, ", ") + ")"
	}
	return line
}

// propertiesOut prints a done job's properties under its status line: the
// violated and never-reached ones each with its counts (a violation with its
// first failure), the passing ones listed only when there are few.
func propertiesOut(r map[string]any, job string, out io.Writer) {
	props := asList(r["properties"])
	if len(props) == 0 {
		return
	}
	titles, groups := groupProps(props)
	_, _ = fmt.Fprintf(out, "Properties: %s\n", propsSummary(titles, groups))
	read, searched, hasRead := 0.0, 0.0, false
	for _, p := range props {
		if n, ok := p["runs"].(float64); ok {
			read, hasRead = max(read, n), true
		}
	}
	if exercised, ok := r["exercised"].(map[string]any); ok {
		searched = num(exercised["schedules"])
	}
	if hasRead && searched > read {
		failed := 0.0
		for _, f := range asList(r["findings"]) {
			failed += num(f["seen"])
		}
		if failed > 0 {
			_, _ = fmt.Fprintf(out, "  (counted over the %.0f runs whose SDK records were read, of %.0f schedules searched; the search itself saw %.0f failing schedules: the finding's seen count)\n", read, searched, failed)
		} else {
			_, _ = fmt.Fprintf(out, "  (counted over the %.0f runs whose SDK records were read, of %.0f schedules searched)\n", read, searched)
		}
	}
	for _, t := range titles {
		ps := groups[t]
		if len(ps) == 0 {
			continue
		}
		if t == "passing" && len(props) > fewProps {
			_, _ = fmt.Fprintf(out, "  passing: %d, not listed (all: fplus dst status %s -md)\n", len(ps), job)
			continue
		}
		_, _ = fmt.Fprintf(out, "  %s:\n", t)
		for _, p := range ps {
			line := fmt.Sprintf("    %s (%v): ", propName(p), p["kind"])
			if m, _ := p["message"].(string); m != "" && p["status"] != "ok" {
				line += oneLine(m, 120) + "; "
			}
			_, _ = fmt.Fprintln(out, line+propCounts(p))
			if ff, ok := p["first_failure"].(map[string]any); ok {
				_, _ = fmt.Fprintf(out, "      first failure: %s\n", oneLine(firstFailure(r, p, ff), 200))
			}
		}
	}
	if l := recordsLine(r); l != "" {
		_, _ = fmt.Fprintln(out, l)
	}
}

// mdCell is s for a markdown table's cell.
func mdCell(s string) string {
	return strings.ReplaceAll(oneLine(s, 200), "|", `\|`)
}

// tailLines is s's last n lines, and how many it left out.
func tailLines(s string, n int) (string, int) {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) <= n {
		return strings.Join(l, "\n"), 0
	}
	return strings.Join(l[len(l)-n:], "\n"), len(l) - n
}

// triageExcerpt is the part of the default triage's output a reader needs
// first: the processes (one line each, no threads) and the tails of the
// logs, the section the script prints last.
func triageExcerpt(s string) string {
	var procs []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "== pid ") {
			procs = append(procs, l)
		}
	}
	if len(procs) > 12 {
		procs = append(procs[:12], fmt.Sprintf("… %d more processes", len(procs)-12))
	}
	logs := ""
	if _, after, ok := strings.Cut(s, "\n== logs\n"); ok {
		logs, _, _ = strings.Cut(after, "\n== loadavg")
		var cut int
		if logs, cut = tailLines(logs, 30); cut > 0 {
			logs = fmt.Sprintf("… %d lines above\n%s", cut, logs)
		}
	}
	return strings.TrimSpace(strings.Join(procs, "\n") + "\n" + logs)
}

func fence(out io.Writer, s string) {
	_, _ = fmt.Fprintf(out, "\n```\n%s\n```\n\n", strings.TrimRight(strings.ReplaceAll(s, "```", "'''"), "\n"))
}

// triageMD writes a done job's triage report as markdown: the job, its
// properties, and each finding with its rate, schedule, failure, console,
// triage and the commands that go on from it. filed is the job's findings
// as GET findings/{id} answered them, matched to the result's own by
// signature or fingerprint.
func triageMD(m, r map[string]any, filed []map[string]any, out io.Writer) {
	id := fmt.Sprint(m["job"])
	name := fmt.Sprint(m["job"])
	if n, _ := m["name"].(string); n != "" {
		name = fmt.Sprintf("%s (%v)", n, m["job"])
	}
	p := func(f string, a ...any) { _, _ = fmt.Fprintf(out, f, a...) }
	p("# f+ DST triage report: %s\n\n", name)
	p("| | |\n|---|---|\n")
	p("| Test | %s |\n| Image | %v |\n", mdCell(fmt.Sprint(m["test"])), m["image"])
	outcome := fmt.Sprint(m["outcome"])
	if why := cmpStr(m["reason"], r["reason"]); why != "" {
		outcome += ": " + why
	}
	p("| %v outcome | %s |\n", m["kind"], mdCell(outcome))
	runs := num(r["schedules"])
	if x, ok := m["exercised"].(map[string]any); ok && runs == 0 {
		runs = num(x["schedules"])
	}
	props := asList(r["properties"])
	read := 0.0
	for _, q := range props {
		read = max(read, num(q["runs"]))
	}
	if runs > 0 || read > 0 {
		line := fmt.Sprintf("%.0f schedules", max(runs, read))
		if read > 0 && read < runs {
			line += fmt.Sprintf("; properties read from %.0f of them", read)
		}
		p("| Runs | %s |\n", line)
	}
	if fs, ok := r["faults"].([]any); ok && len(fs) > 0 {
		var s []string
		for _, f := range fs {
			s = append(s, fmt.Sprint(f))
		}
		p("| Faults | %s |\n", mdCell(strings.Join(s, ", ")))
	}
	if mt, ok := m["meter"].(map[string]any); ok {
		tier := ""
		if t, _ := m["tier"].(string); t != "" {
			tier = " " + t
		}
		p("| Simulation-hours | %.2f%s ($%.2f) |\n", num(mt["simulation_hours"]), tier, num(m["cost_usd"]))
	}
	found := asList(r["findings"])
	p("| Findings | %d |\n\n", len(found))

	p("## Properties\n\n")
	if len(props) == 0 {
		p("None: the test's runs carried no assertions, and no default was read (an old result, or a job kind without them).\n\n")
	} else {
		titles, groups := groupProps(props)
		p("%s.\n\n", propsSummary(titles, groups))
		p("| Status | Property | Kind | Runs | Detail |\n|---|---|---|---|---|\n")
		for _, t := range titles {
			for _, q := range groups[t] {
				detail, _ := q["message"].(string)
				if ff, ok := q["first_failure"].(map[string]any); ok {
					detail = "first failure: " + firstFailure(r, q, ff)
				}
				p("| %s | %s | %v | %s | %s |\n", t, mdCell(propName(q)), q["kind"], propCounts(q), mdCell(detail))
			}
		}
		p("\n")
		if n := num(r["properties_dropped"]); n > 0 {
			p("%.0f more not kept (at most 200 a job).\n\n", n)
		}
	}
	if l := recordsLine(r); l != "" {
		p("%s.\n\n", l)
	}

	if len(found) > 0 {
		p("## Findings\n\n")
	}
	for i, f := range found {
		var fnd map[string]any
		for _, x := range filed {
			if f["signature"] != nil && x["signature"] == f["signature"] || f["fingerprint"] != nil && x["fingerprint"] == f["fingerprint"] {
				fnd = x
				break
			}
		}
		fid := ""
		if fnd != nil {
			fid, _ = fnd["finding"].(string)
		}
		exLog := explanationLog(f)
		if exLog == "" && fnd != nil {
			exLog = explanationLog(fnd)
		}
		head := joinTestifyError(findingTitle(cmpStr(f["signature"], f["error"])), exLog)
		if fid != "" {
			head += " (" + fid + ")"
		}
		p("### %d. %s\n\n", i+1, mdCell(head))
		if prop, _ := f["property"].(string); prop != "" {
			p("- **Property:** `%s` violated: %s\n", prop, oneLine(fmt.Sprint(f["details"]), 300))
		}
		if e, _ := f["error"].(string); e != "" {
			p("- **Error:** %s\n", oneLine(joinTestifyError(e, exLog), 300))
		}
		if h, ok := f["harness_suspect"].([]any); ok && len(h) > 0 {
			p("- **Harness suspect:** %s (the failure may be the test's own expectation, not the target: check this first)\n",
				strings.Trim(fmt.Sprint(h), "[]"))
		}
		if rt, ok := f["rate"].(map[string]any); ok {
			line := fmt.Sprintf("failed in %s of %s runs", whole(rt["failing_runs"]), whole(rt["runs"]))
			if num(f["seen"]) > num(rt["failing_runs"]) {
				line += fmt.Sprintf(" (of the runs whose SDK records were read; the search kept %.0f failing schedules)", num(f["seen"]))
			}
			if f["rare"] == true {
				line += " (rare: under a third)"
			}
			p("- **Rate:** %s\n", line)
		}
		sched := cmpStr(f["minimal_schedule"], f["schedule"])
		ex, _ := f["explanation"].(map[string]any)
		if ex == nil && fnd != nil {
			ex, _ = fnd["explanation"].(map[string]any)
		}
		if sched != "" {
			p("- **Minimal schedule:** `%s`\n", sched)
			for _, w := range faultsInWords(ex) {
				p("  - %s\n", w)
			}
		}
		if fl, ok := ex["failure"].(map[string]any); ok && fl["text"] != nil {
			line := fmt.Sprint(fl["text"])
			if w, _ := fl["what"].(string); w != "" {
				line += ": " + oneLine(joinTestifyError(w, exLog), 200)
			}
			p("- **Failure:** %s\n", line)
		}
		if l, _ := ex["log"].(string); strings.TrimSpace(l) != "" {
			l, _ = tailLines(l, 40)
			p("- **Console around the failure:**\n")
			fence(out, l)
		}
		tr, _ := ex["triage"].(map[string]any)
		if tr == nil && fnd != nil {
			fex, _ := fnd["explanation"].(map[string]any)
			tr, _ = fex["triage"].(map[string]any)
		}
		switch {
		case tr == nil:
			p("- **Triage:** none (the team's automatic triage was off, or the finding predates it).\n")
		case tr["outcome"] != "triaged":
			p("- **Triage:** %v: %v\n", tr["outcome"], tr["reason"])
		default:
			for _, mo := range asList(tr["moments"]) {
				at := fmt.Sprint(mo["at"])
				if ld, ok := mo["landed"].(map[string]any); ok && ld["ns"] != nil {
					at += fmt.Sprintf(", guest %.3f s", num(ld["ns"])/1e9)
				}
				p("- **Triage at %s** (%v):\n", at, mo["state"])
				if e, ok := mo["error"].(map[string]any); ok {
					p("  error: %v\n", e["message"])
					continue
				}
				if d, ok := mo["default"].(map[string]any); ok {
					fence(out, triageExcerpt(fmt.Sprint(d["output"])))
				}
				if c, ok := mo["customer"].(map[string]any); ok {
					s, cut := tailLines(fmt.Sprint(c["output"]), 30)
					if cut > 0 {
						s = fmt.Sprintf("… %d lines above\n%s", cut, s)
					}
					p("  The image's own .fplus/triage/*.sh:\n")
					fence(out, s)
				}
			}
		}
		if fid == "" {
			p("- Not filed as a finding of the team's, so nothing replays it by ID.\n\n")
			continue
		}
		p("- **Go on:**\n")
		fence(out, strings.Join([]string{
			"fplus dst finding " + fid + " -json    # all of it, the triage's whole output too",
			"fplus dst replay " + fid,
			"fplus dst debug " + fid + " -at failure-1s,failure -- sh -c 'tail -n 100 /tmp/*.log'",
			"fplus dst causality " + fid,
			"fplus dst fixcheck " + fid + " IMAGE    # once a fix is pushed",
		}, "\n"))
	}
	p("Every run's console: `fplus dst logs %s`.\n", id)
}

// cmpStr is the first of a and b that is a non-empty string.
func cmpStr(a, b any) string {
	x, _ := a.(string)
	y, _ := b.(string)
	return cmp.Or(x, y)
}

// statusMD is status -md: the job m, done, as its triage report, from its
// result and its findings as the team has them (their triage, when the
// result lacks it).
func statusMD(ctx context.Context, client *api.Client, m map[string]any, out io.Writer) error {
	id := fmt.Sprint(m["job"])
	if m["state"] != "done" {
		return fmt.Errorf("%s has not ended (%v): -md reports a done job; add -wait", id, m["state"])
	}
	r := map[string]any{}
	res, err := client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(id)+"/result", nil)
	var se *api.StatusError
	if err != nil && (!errors.As(err, &se) || se.Status != http.StatusNotFound) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(res, &r); err != nil {
			return err
		}
	}
	var filed []map[string]any
	for _, f := range asStrings(m["findings"]) {
		raw, err := client.Dst(ctx, http.MethodGet, "/findings/"+url.PathEscape(f), nil)
		if err != nil {
			return err
		}
		var x map[string]any
		if err := json.Unmarshal(raw, &x); err != nil {
			return err
		}
		filed = append(filed, x)
	}
	// Warnings lead the report; fall back to the quiet-period warning when none are supplied.
	if warnings := asStrings(m["warnings"]); len(warnings) > 0 {
		for _, w := range warnings {
			_, _ = fmt.Fprintf(out, "> **Warning:** %s\n\n", w)
		}
	} else if q, ok := m["quiet_dropped"].(map[string]any); ok && q["warn"] == true {
		note, _ := q["note"].(string)
		if note == "" {
			note = fmt.Sprintf("%v of %v planned faults were dropped: they fell after the test ended", q["dropped"], q["planned"])
		}
		_, _ = fmt.Fprintf(out, "> **Warning:** %s%s\n\n", note, quietFix(q))
	}
	triageMD(m, r, filed, out)
	return nil
}

// firstFailure is a property's first failure for people. The test-passes property's own detail is the harness's
// summary plus whatever line followed it, which can be a log line of a test that passed (a FATAL a passing jest test
// logged); the run's finding carries the runner's failing assertion, so that is shown when there is one.
func firstFailure(r, p, ff map[string]any) string {
	if id, _ := p["id"].(string); id == "cold.test_passes" {
		for _, f := range asList(r["findings"]) {
			if e, _ := f["error"].(string); strings.TrimSpace(e) != "" {
				return joinTestifyError(e, explanationLog(f))
			}
		}
	}
	details := fmt.Sprint(ff["details"])
	if details == "" || details == "{}" {
		return cmpStr(ff["schedule"], ff["minimal_schedule"])
	}
	return joinTestifyError(details, "")
}

// findingTitle is a finding's heading without the harness's banner: "rc=# ran=# failed=# skipped=# | AssertionError
// [...]" reads "AssertionError [...]" (else a triage is titled "rc=# ran=# failed=#").
func findingTitle(s string) string {
	if strings.HasPrefix(s, "rc=") {
		if _, rest, ok := strings.Cut(s, "|"); ok && strings.TrimSpace(rest) != "" {
			return strings.TrimSpace(rest)
		}
	}
	return s
}

var (
	logTimestampRE  = regexp.MustCompile(`^\[\s*\d+(?:\.\d+)?\s*s\]\s+`)
	logWorkloadRE   = regexp.MustCompile(`^[A-Za-z0-9._-]+-test: `)
	trailingLocRE   = regexp.MustCompile(`(\s+\([^()\n]+\.\w+:\d+\))$`)
	testifyLabelRE  = regexp.MustCompile(`(?i)(?:^|[:|]\s*)(?:received unexpected error|error|not equal|expected|actual|should [^:\n]+|condition never satisfied|messages):$`)
	testifyHeaderRE = regexp.MustCompile(`^(?:Error Trace|Error|Test|Messages|Diff):`)
	goTestMarkerRE  = regexp.MustCompile(`^(?:--- (?:FAIL|PASS|SKIP):|=== (?:RUN|PAUSE|CONT)|FAIL\b|PASS\b|ok\s|\S+_test\.go:\d+:)`)
)

func explanationLog(m map[string]any) string {
	if ex, ok := m["explanation"].(map[string]any); ok {
		if l, ok := ex["log"].(string); ok {
			return l
		}
	}
	return ""
}

func stripLogPrefix(line string) string {
	s := strings.TrimRight(line, "\r")
	s = logTimestampRE.ReplaceAllString(s, "")
	s = logWorkloadRE.ReplaceAllString(s, "")
	return s
}

func isIndented(s string) bool {
	return len(s) > 0 && (s[0] == ' ' || s[0] == '\t')
}

func appendContinuation(base string, cont []string) string {
	out := base
	for _, c := range cont {
		if strings.HasSuffix(out, ":") {
			out += " " + c
		} else {
			out += ", " + c
		}
	}
	return out
}

func collectIndented(lines []string, start int) ([]string, int) {
	var cont []string
	i := start
	for i < len(lines) && len(cont) < 2 {
		s := stripLogPrefix(lines[i])
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || !isIndented(s) || testifyHeaderRE.MatchString(trimmed) || goTestMarkerRE.MatchString(trimmed) {
			break
		}
		cont = append(cont, trimmed)
		i++
	}
	return cont, i
}

// joinTestifyError joins Go testify multi-line error labels (such as
// "Received unexpected error:", "Error:", or "Not equal:") with their
// following indented message lines, either inside errStr itself or by
// looking up the matching label line in log.
func joinTestifyError(errStr, log string) string {
	if strings.TrimSpace(errStr) == "" {
		return errStr
	}
	// Case 1: errStr itself has multiple lines; merge label lines with their indented continuations.
	if strings.Contains(errStr, "\n") {
		lines := strings.Split(errStr, "\n")
		var out []string
		changed := false
		for i := 0; i < len(lines); {
			s := stripLogPrefix(lines[i])
			collapsed := strings.Join(strings.Fields(s), " ")
			if testifyLabelRE.MatchString(collapsed) {
				if cont, next := collectIndented(lines, i+1); len(cont) > 0 {
					out = append(out, appendContinuation(strings.TrimSpace(s), cont))
					changed = true
					i = next
					continue
				}
			}
			out = append(out, lines[i])
			i++
		}
		if changed {
			return strings.Join(out, "\n")
		}
		return errStr
	}
	// Case 2: errStr is a single line ending with a testify label (optionally followed by "(file.go:N)");
	// look up its indented continuation lines in log.
	if strings.TrimSpace(log) == "" {
		return errStr
	}
	core := strings.TrimSpace(errStr)
	suffix := ""
	if m := trailingLocRE.FindStringSubmatch(core); m != nil {
		suffix = m[1]
		core = strings.TrimSpace(strings.TrimSuffix(core, suffix))
	}
	collapsedCore := strings.Join(strings.Fields(core), " ")
	if !testifyLabelRE.MatchString(collapsedCore) {
		return errStr
	}
	needle := collapsedCore
	if strings.HasPrefix(needle, "rc=") {
		if _, rest, ok := strings.Cut(needle, "|"); ok && strings.TrimSpace(rest) != "" {
			needle = strings.TrimSpace(rest)
		}
	}
	logLines := strings.Split(log, "\n")
	for i, raw := range logLines {
		collapsed := strings.Join(strings.Fields(stripLogPrefix(raw)), " ")
		if strings.HasSuffix(collapsed, needle) {
			if cont, _ := collectIndented(logLines, i+1); len(cont) > 0 {
				return appendContinuation(core, cont) + suffix
			}
		}
	}
	return errStr
}
