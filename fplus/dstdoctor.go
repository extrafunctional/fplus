package fplus

import (
	"fmt"
	"io"
	"regexp"
	"strings"
)

type doctorRule struct {
	match *regexp.Regexp
	cause string
	fix   string
}

var doctorRules = []doctorRule{
	{
		match: regexp.MustCompile(`(?i)exec format error`),
		cause: "Image or binary was built for the wrong CPU architecture (e.g. arm64 instead of linux/amd64).",
		fix:   "Rebuild with --platform linux/amd64 (docker build --platform linux/amd64 ...) and push again.",
	},
	{
		match: regexp.MustCompile(`(?i)/bin/bash[^\n]*(no such file|not found)|bad interpreter[^\n]*bash|verify\.sh[^\n]*(no such file|not found|permission denied)`),
		cause: "/bin/bash or .fplus/environment/verify.sh is missing or not executable in the image.",
		fix:   "Use a Debian/Ubuntu base (or install bash), ensure WORKDIR contains executable .fplus/environment/verify.sh (chmod +x), and rebuild.",
	},
	{
		match: regexp.MustCompile(`(?i)/data/t\b|rm\s+-rf\s+/data\b|COLD-SUMMARY\s+rc=(?:\s|$)`),
		cause: "The test or verify.sh removed /data (wiping /data/t, where the runner records results) or used exec in workload.run.",
		fix:   "Use a subdirectory like /data/run instead of cleaning /data directly (and omit exec from workload.run).",
	},
	{
		match: regexp.MustCompile(`(?i)(127\.0\.0\.1|localhost)[^\n]*(connection refused|connect:|dial tcp)|services\.yaml[^\n]*(127\.0\.0\.1|localhost)`),
		cause: "A service or workload connected to 127.0.0.1/localhost, but each service in services.yaml runs in its own network namespace.",
		fix:   "Bind and connect using {addr:<service>} (10.89.x.y) instead of 127.0.0.1/localhost.",
	},
	{
		match: regexp.MustCompile(`(?i)no such host|temporary failure in name resolution|could not resolve host|name or service not known|network is unreachable|dial tcp|ENOTFOUND|EAI_AGAIN|proxy\.golang\.org|registry\.npmjs\.org|pypi\.org|crates\.io`),
		cause: "The test tried to reach the network, but simulation guests run completely offline.",
		fix:   "Pre-download dependencies and pre-compile test binaries during docker build (set GOPROXY=off / CARGO_NET_OFFLINE=true).",
	},
	{
		match: regexp.MustCompile(`(?i)cannot be run as root|do not run[^\n]*as root|running as root is not|must not be run as root|refusing to run as root|root execution of[^\n]*not permitted`),
		cause: "A tool or daemon refused to run as root (simulation tests run as UID 0).",
		fix:   "Run the process under an unprivileged user (e.g. su -s /bin/bash postgres -c '...') or pass its allow-root flag.",
	},
	{
		match: regexp.MustCompile(`(?im)no tests to run|no tests ran|no tests found|collected 0 items|^Ran 0 tests|running 0 tests|tests: +0 total|0 passing|no tests matched`),
		cause: "The TEST argument matched zero tests in the runner.",
		fix:   "Pass an exact test name accepted by .fplus/environment/verify.sh (test locally with: fplus dst image push -build -check <TEST>).",
	},
}

func isDoctorOutcome(m, r map[string]any) bool {
	for _, v := range []any{m["outcome"], m["verdict"], r["outcome"]} {
		s := strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
		switch s {
		case "fails-without-faults", "fails_without_faults", "harness", "check-failed":
			return true
		}
	}
	return false
}

func doctorCorpus(m, r map[string]any) string {
	var parts []string
	add := func(v any) {
		if s, ok := v.(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	for _, k := range []string{"reason", "hint", "services_error", "says", "error"} {
		add(m[k])
		add(r[k])
	}
	for _, k := range []string{"log", "stdout", "stderr"} {
		add(r[k])
	}
	for _, f := range asList(r["findings"]) {
		add(f["error"])
		add(f["signature"])
		add(f["details"])
		if ex, ok := f["explanation"].(map[string]any); ok {
			add(ex["log"])
			if fl, ok := ex["failure"].(map[string]any); ok {
				add(fl["what"])
				add(fl["text"])
			}
		}
	}
	for _, p := range asList(r["properties"]) {
		if ff, ok := p["first_failure"].(map[string]any); ok {
			add(ff["details"])
		}
	}
	return strings.Join(parts, "\n")
}

// doctorHint prints an inline Likely cause + Fix when status shows a
// FAILS_WITHOUT_FAULTS or harness failure matching a known recipe pitfall.
func doctorHint(m, r map[string]any, out io.Writer) {
	if !isDoctorOutcome(m, r) {
		return
	}
	corpus := doctorCorpus(m, r)
	if corpus == "" {
		return
	}
	// If the job uses services.yaml and failed with a loopback address, prefer the namespace hint.
	if m["services"] != nil && (strings.Contains(corpus, "127.0.0.1") || strings.Contains(strings.ToLower(corpus), "localhost")) {
		_, _ = fmt.Fprintf(out, "Likely cause: %s\nFix: %s\n", doctorRules[3].cause, doctorRules[3].fix)
		return
	}
	for _, rule := range doctorRules {
		if rule.match.MatchString(corpus) {
			_, _ = fmt.Fprintf(out, "Likely cause: %s\nFix: %s\n", rule.cause, rule.fix)
			return
		}
	}
}

var sourceLocRE = regexp.MustCompile(`([A-Za-z0-9_./-]+\.(?:go|rs|py|ts|tsx|js|jsx|mjs|cjs|java|kt|c|cc|cpp|cxx|h|hpp|cs)):(\d+)`)

// findingLocation extracts the first source file:line location from a finding's
// error, failure summary, or console excerpt.
func findingLocation(m map[string]any) string {
	var texts []string
	if s, ok := m["error"].(string); ok && s != "" {
		texts = append(texts, s)
	}
	if ex, ok := m["explanation"].(map[string]any); ok {
		if fl, ok := ex["failure"].(map[string]any); ok {
			if w, ok := fl["what"].(string); ok && w != "" {
				texts = append(texts, w)
			}
		}
		if l, ok := ex["log"].(string); ok && l != "" {
			texts = append(texts, l)
		}
	}
	for _, t := range texts {
		if loc := sourceLocRE.FindString(t); loc != "" {
			return loc
		}
	}
	return ""
}

// findingTimeline returns a plain-English fault timeline for a finding: the
// server's explanation faults first, falling back to decoding raw schedule
// tokens when no structured explanation is present.
func findingTimeline(m map[string]any) []string {
	if lines := faultsInWords(m["explanation"]); len(lines) > 0 {
		return lines
	}
	sched := cmpStr(m["minimal_schedule"], m["schedule"])
	if sched == "" {
		return nil
	}
	var lines []string
	for _, tok := range strings.Fields(sched) {
		if tok == "|" || tok == "run" || strings.HasSuffix(tok, "=none") || strings.HasPrefix(tok, "V=") {
			continue
		}
		if desc := describeScheduleToken(tok); desc != "" {
			lines = append(lines, desc)
		}
	}
	return lines
}

func describeScheduleToken(tok string) string {
	switch {
	case strings.HasPrefix(tok, "stx="):
		at, dur, ok := strings.Cut(strings.TrimPrefix(tok, "stx="), ":")
		if ok {
			return fmt.Sprintf("CPU steal for %s µs at branch %s", dur, at)
		}
		return "CPU steal (" + tok + ")"
	case strings.HasPrefix(tok, "P="):
		body := strings.TrimPrefix(tok, "P=")
		if who, rest, ok := strings.Cut(body, "~"); ok {
			if at, dur, ok2 := strings.Cut(rest, ":"); ok2 {
				return fmt.Sprintf("pause %s for %s ms at %s ms", who, dur, at)
			}
		}
		return "thread pause (" + body + ")"
	case strings.HasPrefix(tok, "K="):
		return "kill/restart service (" + strings.TrimPrefix(tok, "K=") + ")"
	case strings.HasPrefix(tok, "C="):
		return "clock step (" + strings.TrimPrefix(tok, "C=") + ")"
	case strings.HasPrefix(tok, "disk="):
		return "disk fault (" + strings.TrimPrefix(tok, "disk=") + ")"
	case strings.HasPrefix(tok, "net="):
		return "network fault (" + strings.TrimPrefix(tok, "net=") + ")"
	}
	return ""
}

// findingFooter prints the failure moment (when available) and the pre-filled
// fixcheck next-step command for an open finding.
func findingFooter(m map[string]any, out io.Writer) {
	if ex, ok := m["explanation"].(map[string]any); ok {
		if fl, ok := ex["failure"].(map[string]any); ok && fl["text"] != nil {
			line := fmt.Sprint(fl["text"])
			if w, _ := fl["what"].(string); w != "" {
				line += ": " + oneLine(w, 200)
			}
			_, _ = fmt.Fprintf(out, "  Failure: %s\n", line)
		}
	}
	if fid, _ := m["finding"].(string); fid != "" && m["status"] != "closed" {
		_, _ = fmt.Fprintf(out, "Next: fplus dst fixcheck %s -build -proof\n", fid)
	}
}
