package fplus

// flakeparse turns CI test output into flake records, for fplus
// dst scan.
//
// Two layers:
//  1. parseTestOutput: per-test outcomes from ONE job's output. Formats,
//     auto-detected: JUnit XML (nextest flakyFailure/rerunFailure,
//     gotestsum's duplicate testcases, jest-junit, Surefire); jest --json;
//     go test -json; text logs, raw or GitHub Actions job logs (timestamps
//     and ANSI stripped): cargo-nextest (FLAKY n/m, TRY n FAIL, FAIL/TIMEOUT/
//     SIGSEGV [..]), go test / gotestsum (--- FAIL:, === FAIL:), jest
//     (● Suite › test blocks). An obs's outcome is "flaky" (failed then
//     passed inside the job), "fail" (failed in every try) or "pass".
//  2. correlate: across jobs of many runs. A record's kind is "in-job" (the
//     job's own retry passed it), "rerun-passed" (it failed in a job, and a
//     job with the same name at the same commit succeeded) or "suspect"
//     (failed on >= 2 commits with no pass on retry seen: a lead, not a
//     proof).
//
// Inputs are untrusted data: parsed, never run.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
)

type testObs struct {
	Test    string `json:"test"`    // canonical test id (suite/binary + name)
	Outcome string `json:"outcome"` // flaky | fail | pass
	Tries   int    `json:"tries"`   // attempts seen in this job
	Error   string `json:"error"`   // best one-line excerpt of the failure
	Detail  string `json:"detail"`  // a few more lines of context (<= 1500 chars)
	Fmt     string `json:"fmt"`     // which parser produced it
}

var (
	ansiRe  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07]*\x07`)
	ghaTSRe = regexp.MustCompile(`^\x{feff}?\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z ?`)
	wsRe    = regexp.MustCompile(`\s+`)
)

// Lines that name the failure, in order of preference (first hit wins).
var excerptPrefs = []*regexp.Regexp{
	regexp.MustCompile(`^\s*Message:\s*(.+)`),
	regexp.MustCompile(`panicked at [^:]+:\d+:\d+:\s*(.+)`),
	regexp.MustCompile("^\\s*(assertion `?left == right`? failed.*|assertion failed: .+)"),
	regexp.MustCompile(`^\s*(Error:.*)`),
	regexp.MustCompile(`^\s*(\S+_test\.go:\d+: .+)`),
	regexp.MustCompile(`^\s*(panic: .+)`),
	regexp.MustCompile(`^\s*((?:\w*Error|AssertionError|TimeoutError): .+)`),
	regexp.MustCompile(`^\s*(expect\(.+\)\..+)`),
	regexp.MustCompile(`^\s*(thrown: .+)`),
	regexp.MustCompile(`^\s*(Exceeded timeout of .+)`),
}

var (
	noiseRe      = regexp.MustCompile(`^\s*(\d+: |at |Location:|Backtrace|Run with |stack backtrace|note: run with|={3,}|-{3,}|\s*$|\x1b)`)
	panicTailRe  = regexp.MustCompile(`panicked at \S+:\d+:\d+:\s*$`)
	chainLineRe  = regexp.MustCompile(`^\s*\d+: `)
	chainStripRe = regexp.MustCompile(`^\s*\d+:\s*`)
)

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// excerpt is a failure block's headline and a few lines of context.
func excerpt(text string) (string, string) {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		lines = append(lines, strings.TrimRight(ansiRe.ReplaceAllString(l, ""), " \t\r"))
	}
	if text == "" {
		lines = nil
	}
	head, at := "", -1
	for _, rx := range excerptPrefs {
		// go test output: the last t.Errorf line is nearest the failure
		if strings.Contains(rx.String(), "_test") {
			for k := len(lines) - 1; k >= 0; k-- {
				if m := rx.FindStringSubmatch(lines[k]); m != nil {
					head, at = strings.TrimSpace(m[1]), k
					break
				}
			}
		} else {
			for k := range lines {
				if m := rx.FindStringSubmatch(lines[k]); m != nil {
					head, at = strings.TrimSpace(m[1]), k
					break
				}
			}
		}
		if head != "" {
			break
		}
	}
	if head == "" { // Rust >= 1.73: "panicked at f.rs:9:9:" and the message on the next line
		for k := 0; k+1 < len(lines); k++ {
			if panicTailRe.MatchString(lines[k]) && strings.TrimSpace(lines[k+1]) != "" {
				head, at = strings.TrimSpace(lines[k+1]), k+1
				break
			}
		}
	}
	// color-eyre: "Message:  Error: " with the cause chain on the next lines
	if h := strings.TrimSpace(strings.TrimRight(head, ":")); (h == "Error" || h == "") && at >= 0 {
		var chain []string
		for _, l := range lines[at+1 : min(len(lines), at+4)] {
			if chainLineRe.MatchString(l) {
				chain = append(chain, strings.TrimSpace(chainStripRe.ReplaceAllString(l, "")))
			}
		}
		if len(chain) > 0 {
			head = "Error: " + strings.Join(chain, " / ")
		}
	}
	if head == "" {
		for _, l := range lines {
			if strings.TrimSpace(l) != "" && !noiseRe.MatchString(l) {
				head = strings.TrimSpace(l)
				break
			}
		}
	}
	var ctx []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" && !noiseRe.MatchString(l) {
			ctx = append(ctx, l)
		}
	}
	if head != "" {
		i := 0
		key := truncRunes(head, 60)
		for k, l := range ctx {
			if strings.Contains(l, key) {
				i = k
				break
			}
		}
		ctx = ctx[max(0, i-3):min(len(ctx), i+8)]
	}
	return truncRunes(strings.TrimSpace(wsRe.ReplaceAllString(head, " ")), 400), truncRunes(strings.Join(ctx, "\n"), 1500)
}

// --- JUnit XML

type junitNode struct {
	XMLName  xml.Name
	Attrs    []xml.Attr  `xml:",any,attr"`
	Text     string      `xml:",chardata"`
	Children []junitNode `xml:",any"`
}

func (n junitNode) attr(k string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == k {
			return a.Value
		}
	}
	return ""
}

func (n junitNode) childText(k string) string {
	for _, c := range n.Children {
		if c.XMLName.Local == k {
			return c.Text
		}
	}
	return ""
}

func (n junitNode) cases(out *[]junitNode) {
	for _, c := range n.Children {
		if c.XMLName.Local == "testcase" {
			*out = append(*out, c)
		} else {
			c.cases(out)
		}
	}
}

type junitTry struct{ status, kind, body string }

func parseJUnit(data []byte) ([]testObs, error) {
	var root junitNode
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	var cases []junitNode
	if root.XMLName.Local == "testcase" {
		cases = []junitNode{root}
	} else {
		root.cases(&cases)
	}
	groups := map[string][]junitTry{}
	var order []string
	for _, c := range cases {
		cls, name := c.attr("classname"), c.attr("name")
		tid := name
		if cls != "" && !strings.HasPrefix(name, cls) {
			tid = cls + " " + name
		}
		var tries []junitTry
		kinds := map[string]bool{}
		for _, ch := range c.Children {
			t := ch.XMLName.Local
			switch t {
			case "flakyFailure", "flakyError", "rerunFailure", "rerunError", "failure", "error":
				msg := ch.attr("message")
				if m := strings.TrimSpace(msg); m == "Failed" || m == "failed" || m == "Failure" {
					msg = "" // gotestsum's placeholder
				}
				var parts []string
				for _, x := range []string{msg, ch.Text, ch.childText("system-out"), ch.childText("system-err"), ch.childText("stackTrace")} {
					if x != "" {
						parts = append(parts, x)
					}
				}
				body := strings.Join(parts, "\n")
				if strings.TrimSpace(body) == "" { // nextest: output in the testcase's own system-out/err
					body = c.childText("system-out") + "\n" + c.childText("system-err")
				}
				tries = append(tries, junitTry{"fail", t, body})
				kinds[t] = true
			case "skipped":
				tries = append(tries, junitTry{"skip", t, ""})
				kinds[t] = true
			}
		}
		if (kinds["flakyFailure"] || kinds["flakyError"]) && !kinds["failure"] && !kinds["error"] {
			tries = append(tries, junitTry{"pass", "pass", ""}) // failed tries, final pass
		} else if len(tries) == 0 {
			tries = append(tries, junitTry{"pass", "pass", ""})
		}
		if _, ok := groups[tid]; !ok {
			order = append(order, tid)
		}
		groups[tid] = append(groups[tid], tries...)
	}
	var out []testObs
	for _, tid := range order {
		var st, fails []string
		for _, t := range groups[tid] {
			if t.status != "skip" {
				st = append(st, t.status)
			}
			if t.status == "fail" {
				fails = append(fails, t.body)
			}
		}
		if len(st) == 0 {
			continue
		}
		outcome := "pass"
		if len(fails) > 0 {
			outcome = "fail"
			for _, s := range st {
				if s == "pass" {
					outcome = "flaky"
				}
			}
		}
		var head, det string
		if len(fails) > 0 {
			head, det = excerpt(fails[0])
		}
		out = append(out, testObs{tid, outcome, len(st), head, det, "junit"})
	}
	return out, nil
}

// --- jest --json, go test -json

func parseJestJSON(d map[string]any) []testObs {
	files, _ := d["testResults"].([]any)
	var names []string
	for _, f := range files {
		if m, ok := f.(map[string]any); ok {
			n, _ := m["name"].(string)
			names = append(names, n)
		}
	}
	root := ""
	if len(names) > 1 {
		root = path.Dir(commonPrefix(names))
	} else if len(names) == 1 {
		root = path.Dir(names[0])
	}
	var out []testObs
	for _, f := range files {
		m, _ := f.(map[string]any)
		name, _ := m["name"].(string)
		if root != "" && root != "." {
			if rel, ok := strings.CutPrefix(name, root+"/"); ok {
				name = rel
			}
		}
		asserts, _ := m["assertionResults"].([]any)
		for _, a := range asserts {
			am, _ := a.(map[string]any)
			st, _ := am["status"].(string)
			inv := 1
			if n, ok := am["invocations"].(float64); ok && n > 0 {
				inv = int(n)
			}
			if st != "passed" && st != "failed" {
				continue
			}
			title, _ := am["fullName"].(string)
			if title == "" {
				title, _ = am["title"].(string)
			}
			tid := strings.TrimSpace(name + " " + title)
			strs := func(k string) []string {
				var s []string
				xs, _ := am[k].([]any)
				for _, x := range xs {
					if v, ok := x.(string); ok {
						s = append(s, v)
					}
				}
				return s
			}
			reasons, msgs := strs("retryReasons"), strs("failureMessages")
			switch {
			case st == "failed":
				first := ""
				if len(msgs) > 0 {
					first = msgs[0]
				}
				head, det := excerpt(first)
				out = append(out, testObs{tid, "fail", inv, head, det, "jest-json"})
			case inv > 1:
				head, det := "(retried; enable logErrorsBeforeRetry for the error)", ""
				if len(reasons) > 0 {
					head, det = excerpt(reasons[0])
				}
				out = append(out, testObs{tid, "flaky", inv, head, det, "jest-json"})
			default:
				out = append(out, testObs{Test: tid, Outcome: "pass", Tries: 1, Fmt: "jest-json"})
			}
		}
	}
	return out
}

func commonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	p := ss[0]
	for _, s := range ss[1:] {
		for !strings.HasPrefix(s, p) {
			p = p[:len(p)-1]
		}
	}
	return p
}

func parseGoJSON(lines []string) []testObs {
	type try struct{ action, output string }
	res := map[string][]try{}
	var order []string
	outp := map[string][]string{}
	for _, l := range lines {
		var e struct{ Test, Package, Action, Output string }
		if json.Unmarshal([]byte(l), &e) != nil || e.Test == "" {
			continue
		}
		tid := e.Package + " " + e.Test
		switch e.Action {
		case "output":
			outp[tid] = append(outp[tid], e.Output)
		case "pass", "fail":
			if _, ok := res[tid]; !ok {
				order = append(order, tid)
			}
			res[tid] = append(res[tid], try{e.Action, strings.Join(outp[tid], "")})
			delete(outp, tid)
		}
	}
	var out []testObs
	for _, tid := range order {
		var fails []string
		passed := false
		for _, t := range res[tid] {
			if t.action == "fail" {
				fails = append(fails, t.output)
			} else {
				passed = true
			}
		}
		outcome := "pass"
		if len(fails) > 0 {
			outcome = "fail"
			if passed {
				outcome = "flaky"
			}
		}
		var head, det string
		if len(fails) > 0 {
			head, det = excerpt(fails[0])
		}
		out = append(out, testObs{tid, outcome, len(res[tid]), head, det, "go-json"})
	}
	return out
}

// --- text logs

var (
	nxResRe     = regexp.MustCompile(`^\s*(FLAKY \d+/\d+|TRY \d+ (?:FAIL|PASS|TMT|TIMEOUT|SIG\w+|ABORT|LEAK\w*)|FAIL|PASS|TIMEOUT|SIGSEGV|SIGABRT|SIGKILL|SIGTERM|ABORT|LEAK-FAIL)\s+\[\s*[\d.]+s\]\s+(?:\([^)]*\)\s+)?(\S+)\s+(\S+)\s*$`)
	goFailRe    = regexp.MustCompile(`^(\s*)--- FAIL: (\S+) \(`)
	goPassRe    = regexp.MustCompile(`^\s*--- PASS: (\S+) \(|^PASS (\S+) \(re-run \d+\)`)
	gotsFailRe  = regexp.MustCompile(`^=== FAIL: (\S+) (\S+) \(`)
	goPkgRe     = regexp.MustCompile(`^(?:FAIL|ok)\s*\t(\S+)`)
	goRunRe     = regexp.MustCompile(`^=== (?:RUN|CONT)\s+(\S+)`)
	jestFileRe  = regexp.MustCompile(`^\s*(FAIL|PASS)\s+(\S+\.(?:[cm]?[jt]sx?))\b`)
	jestCaseRe  = regexp.MustCompile(`^\s*● (.+ › .+|[^●]+?)\s*$`)
	jestRetryRe = regexp.MustCompile(`^\s*RETRY \d+`)
	jestSumRe   = regexp.MustCompile(`^\s*(Test Suites:|Tests:)`)
)

func cleanLog(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		out = append(out, ghaTSRe.ReplaceAllString(ansiRe.ReplaceAllString(strings.TrimRight(l, "\r"), ""), ""))
	}
	return out
}

func parseNextestLog(lines []string) []testObs {
	type st struct {
		f, p   int
		flaky  bool
		blocks [][]string
		seen   map[string]bool
	}
	tests := map[string]*st{}
	var order []string
	var cur *[]string
	for _, l := range lines {
		m := nxResRe.FindStringSubmatch(l)
		if m == nil {
			if cur != nil {
				*cur = append(*cur, l)
			}
			continue
		}
		kind, test := m[1], m[2]+" "+m[3]
		s := tests[test]
		if s == nil {
			s = &st{seen: map[string]bool{}}
			tests[test] = s
			order = append(order, test)
		}
		cur = nil
		switch {
		case strings.HasPrefix(kind, "FLAKY"):
			s.flaky = true
		case kind == "PASS" || strings.HasSuffix(kind, "PASS"):
			s.p++
		default:
			tn := "final"
			if strings.HasPrefix(kind, "TRY") {
				tn = strings.Fields(kind)[1]
			}
			if !s.seen[tn] && (strings.HasPrefix(kind, "TRY") || len(s.blocks) == 0) {
				s.seen[tn] = true // nextest repeats final results in its summary
				s.f++
				s.blocks = append(s.blocks, nil)
				cur = &s.blocks[len(s.blocks)-1]
			}
		}
	}
	var out []testObs
	for _, t := range order {
		s := tests[t]
		if s.f == 0 && !s.flaky {
			out = append(out, testObs{Test: t, Outcome: "pass", Tries: 1, Fmt: "nextest-log"})
			continue
		}
		outcome := "fail"
		if s.flaky || s.p > 0 {
			outcome = "flaky"
		}
		block := ""
		if len(s.blocks) > 0 {
			b := s.blocks[0]
			block = strings.Join(b[:min(len(b), 20000)], "\n")
		}
		head, det := excerpt(block)
		out = append(out, testObs{t, outcome, s.f + s.p, head, det, "nextest-log"})
	}
	return out
}

func parseGoLog(lines []string) []testObs {
	fails := map[string][][]string{}
	var order []string
	add := func(tid string, blk []string) {
		if _, ok := fails[tid]; !ok {
			order = append(order, tid)
		}
		fails[tid] = append(fails[tid], blk)
	}
	passes := map[string]bool{}
	type pend struct {
		test string
		blk  []string
	}
	var pending []pend
	lastRun := map[string]int{}
	for i, l := range lines {
		if m := gotsFailRe.FindStringSubmatch(l); m != nil { // gotestsum summary: output FOLLOWS the header
			end := min(len(lines), i+400)
			for k := i + 1; k < min(len(lines), i+400); k++ {
				if strings.HasPrefix(lines[k], "=== ") || strings.HasPrefix(lines[k], "DONE ") {
					end = k
					break
				}
			}
			add(m[1]+" "+m[2], lines[i+1:end])
			continue
		}
		if m := goRunRe.FindStringSubmatch(l); m != nil {
			lastRun[m[1]] = i
			continue
		}
		if m := goFailRe.FindStringSubmatch(l); m != nil && m[1] == "" { // top-level only
			start, ok := lastRun[m[2]]
			if !ok {
				start = i - 40
			}
			pending = append(pending, pend{m[2], lines[max(0, start, i-400):i]})
			continue
		}
		if m := goPassRe.FindStringSubmatch(l); m != nil {
			passes[m[1]+m[2]] = true
			continue
		}
		if m := goPkgRe.FindStringSubmatch(l); m != nil && len(pending) > 0 {
			for _, p := range pending {
				add(m[1]+" "+p.test, p.blk)
			}
			pending = nil
		}
	}
	for _, p := range pending {
		qual := false
		for k := range fails {
			if strings.HasSuffix(k, " "+p.test) {
				qual = true
			}
		}
		if !qual {
			add(p.test, p.blk)
		}
	}
	var out []testObs
	for _, tid := range order {
		blks := fails[tid]
		var keep []string
		for _, l := range blks[0] {
			if strings.Contains(l, "_test.go:") || strings.Contains(l, "panic:") {
				keep = append(keep, l)
			}
		}
		text := strings.Join(keep, "\n")
		if text == "" {
			b := blks[0]
			text = strings.Join(b[max(0, len(b)-10):], "\n")
		}
		head, det := excerpt(text)
		parts := strings.Split(tid, " ")
		reran := passes[parts[len(parts)-1]]
		outcome, tries := "fail", len(blks)
		if reran {
			outcome, tries = "flaky", tries+1
		}
		out = append(out, testObs{tid, outcome, tries, head, det, "go-log"})
	}
	return out
}

func parseJestLog(lines []string) []testObs {
	var out []testObs
	curFile, cur := "", ""
	var buf []string
	flush := func() {
		if cur == "" {
			return
		}
		head, det := excerpt(strings.Join(buf[:min(len(buf), 200)], "\n"))
		retry := 0
		for _, x := range buf {
			if jestRetryRe.MatchString(x) {
				retry = 1
				break
			}
		}
		out = append(out, testObs{strings.TrimSpace(curFile + " " + cur), "fail", 1 + retry, head, det, "jest-log"})
	}
	for _, l := range lines {
		if m := jestFileRe.FindStringSubmatch(l); m != nil {
			flush()
			cur, buf = "", nil
			curFile = m[2]
			continue
		}
		if m := jestCaseRe.FindStringSubmatch(l); m != nil && curFile != "" {
			flush()
			cur, buf = strings.TrimSpace(m[1]), nil
			continue
		}
		if cur != "" {
			if jestSumRe.MatchString(l) {
				flush()
				cur, buf = "", nil
				continue
			}
			buf = append(buf, l)
		}
	}
	flush()
	seen := map[string]bool{}
	var res []testObs
	for _, o := range out { // jest prints each failure once per file block
		if !seen[o.Test] {
			seen[o.Test] = true
			res = append(res, o)
		}
	}
	return res
}

func parseText(lines []string) []testObs {
	has := func(f func(string) bool) bool {
		for _, l := range lines {
			if f(l) {
				return true
			}
		}
		return false
	}
	var out []testObs
	if has(nxResRe.MatchString) {
		out = append(out, parseNextestLog(lines)...)
	}
	if has(func(l string) bool { return goFailRe.MatchString(l) || gotsFailRe.MatchString(l) }) {
		out = append(out, parseGoLog(lines)...)
	}
	if has(jestFileRe.MatchString) {
		out = append(out, parseJestLog(lines)...)
	}
	return out
}

// parseTestOutput auto-detects one job's output's format (gzipped or not).
func parseTestOutput(data []byte) []testObs {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		if z, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			if b, err := io.ReadAll(z); err == nil {
				data = b
			}
		}
	}
	text := strings.ToValidUTF8(string(data), "\uFFFD")
	s := strings.TrimLeft(text, "\ufeff \n\r\t")
	if strings.HasPrefix(s, "<") {
		if obs, err := parseJUnit([]byte(s)); err == nil {
			return leaves(obs)
		}
	}
	if strings.HasPrefix(s, "{") {
		var d map[string]any
		if err := json.Unmarshal([]byte(s), &d); err == nil {
			if _, ok := d["testResults"]; ok {
				return leaves(parseJestJSON(d))
			}
		} else if first, _, _ := strings.Cut(s, "\n"); strings.Contains(first, `"Action"`) {
			return leaves(parseGoJSON(strings.Split(s, "\n")))
		}
	}
	return leaves(parseText(cleanLog(text)))
}

// leaves keeps the most specific failing tests: Go reports a parent failed
// when a subtest fails.
func leaves(obs []testObs) []testObs {
	bad := map[string]*testObs{}
	for i := range obs {
		if obs[i].Outcome != "pass" {
			bad[obs[i].Test] = &obs[i]
		}
	}
	for _, o := range bad { // a leaf with no output of its own takes its parent's
		p := o.Test
		for o.Error == "" && strings.Contains(p, "/") {
			p = p[:strings.LastIndex(p, "/")]
			if b, ok := bad[p]; ok && b.Error != "" {
				o.Error, o.Detail = b.Error, b.Detail
			}
		}
	}
	var out []testObs
	for _, o := range obs {
		keep := true
		if o.Outcome != "pass" {
			for b := range bad {
				if strings.HasPrefix(b, o.Test+"/") {
					keep = false
					break
				}
			}
		}
		if keep {
			out = append(out, o)
		}
	}
	return out
}

// --- correlation across jobs

// ciJob is one job (one attempt) of one CI run, with what was parsed from it.
type ciJob struct {
	Key        string // workflow + job name (matrix included): the same across attempts
	Commit     string
	Conclusion string
	URL        string
	Attempt    int
	Branch     string
	Event      string
	Created    string
	Obs        []testObs
}

var runnerOf = map[string]string{"nextest-log": "nextest", "junit": "junit", "jest-json": "jest", "jest-log": "jest", "go-json": "gotest", "go-log": "gotest"}

// genericErrRe: messages a harness prints for many failures; matching one
// doesn't show a reproduction hit CI's failure.
var genericErrRe = regexp.MustCompile(`(?i)^(?:Error:\s*)?(?:test child (?:process|output) deadline elapsed|deadline has elapsed|Elapsed\(\(\)\)|context deadline exceeded|timed? ?out|timeout|Failed|signal: killed|unexpected test task hang|test failure with exit code \d+)\.?$`)

func isGenericErr(e string) bool { return e == "" || genericErrRe.MatchString(strings.TrimSpace(e)) }

var digitsRe = regexp.MustCompile(`\d+`)

// errorRegex is the headline with numbers generalised, at most ~100 chars.
func errorRegex(e string) string {
	s := truncRunes(strings.TrimSpace(wsRe.ReplaceAllString(e, " ")), 100)
	if s == "" {
		return ""
	}
	var parts []string
	for _, p := range digitsRe.Split(s, -1) {
		parts = append(parts, strings.ReplaceAll(regexp.QuoteMeta(p), `\ `, " "))
	}
	return strings.Join(parts, `\d+`)
}

// flakeRecord is one flaky occurrence, as fplus dst scan writes it.
type flakeRecord struct {
	Repo         string  `json:"repo"`
	Test         string  `json:"test"`
	Commit       string  `json:"commit"`
	Error        string  `json:"error"`
	ErrorRegex   string  `json:"error_regex"`
	ErrorGeneric bool    `json:"error_generic"`
	RunURL       string  `json:"run_url"`
	Kind         string  `json:"kind"`
	Runner       string  `json:"runner"`
	FixCommit    *string `json:"fix_commit"`
	Job          string  `json:"job"`
	Attempt      int     `json:"attempt"`
	Branch       string  `json:"branch"`
	Event        string  `json:"event"`
	When         string  `json:"when"`
	Tries        int     `json:"tries"`
	Detail       string  `json:"detail"`
	PassedURL    string  `json:"passed_url,omitempty"`
	Commits      int     `json:"commits,omitempty"`
}

func newRecord(o testObs, j ciJob, kind string) flakeRecord {
	runner := runnerOf[o.Fmt]
	if runner == "" {
		runner = o.Fmt
	}
	if runner == "junit" { // tell nextest/gotestsum/jest JUnit apart by the id's shape
		switch {
		case strings.Contains(o.Test, "::"):
			runner = "nextest"
		case strings.Contains(o.Test, " Test"):
			runner = "gotest"
		}
	}
	return flakeRecord{Test: o.Test, Commit: j.Commit, Error: o.Error, ErrorRegex: errorRegex(o.Error), ErrorGeneric: isGenericErr(o.Error),
		RunURL: j.URL, Kind: kind, Runner: runner, Job: j.Key, Attempt: j.Attempt, Branch: j.Branch, Event: j.Event, When: j.Created, Tries: o.Tries, Detail: o.Detail}
}

func correlate(jobs []ciJob, suspectMinCommits int) []flakeRecord {
	var recs []flakeRecord
	passed := map[[2]string]string{}
	for _, j := range jobs {
		if j.Conclusion == "success" {
			k := [2]string{j.Key, j.Commit}
			if _, ok := passed[k]; !ok {
				passed[k] = j.URL
			}
		}
	}
	type fail struct {
		j ciJob
		o testObs
	}
	failed := map[string][]fail{}
	var order []string
	for _, j := range jobs {
		for _, o := range j.Obs {
			switch o.Outcome {
			case "flaky":
				recs = append(recs, newRecord(o, j, "in-job"))
			case "fail":
				if pu, ok := passed[[2]string{j.Key, j.Commit}]; ok {
					r := newRecord(o, j, "rerun-passed")
					r.PassedURL = pu
					recs = append(recs, r)
				} else {
					if _, ok := failed[o.Test]; !ok {
						order = append(order, o.Test)
					}
					failed[o.Test] = append(failed[o.Test], fail{j, o})
				}
			}
		}
	}
	flaked := map[string]bool{}
	for _, r := range recs {
		flaked[r.Test] = true
	}
	for _, t := range order {
		fl := failed[t]
		commits := map[string]bool{}
		for _, f := range fl {
			commits[f.j.Commit] = true
		}
		if flaked[t] || len(commits) >= suspectMinCommits {
			for _, f := range fl {
				r := newRecord(f.o, f.j, "suspect")
				r.Commits = len(commits)
				recs = append(recs, r)
			}
		}
	}
	return recs
}

// flakyTest is one row per test.
type flakyTest struct {
	Test     string         `json:"test"`
	Runner   string         `json:"runner"`
	Kinds    map[string]int `json:"kinds"`
	Proved   int            `json:"proved"` // flaky occurrences that aren't only suspects
	Commits  int            `json:"commits"`
	Branches int            `json:"branches"`
	First    string         `json:"first"`
	Last     string         `json:"last"`
	Error    string         `json:"error"`
	Example  string         `json:"example"`
	Flaked   bool           `json:"flaked"`
	// Suite: one error line, not a test's own, failing many tests at once (console noise, a setup that broke): one
	// entry for them all, ranked below real test flakes. Tests is how many; Members a few of them.
	Suite   bool     `json:"suite,omitempty"`
	Tests   int      `json:"tests,omitempty"`
	Members []string `json:"members,omitempty"`
	// Noise: a test whose only CI line is console output (console.error/warn, jest's "Console" block): listed, ranked
	// below real failures, as it is likely no assertion failing.
	Noise bool `json:"console_noise,omitempty"`
}

// consoleLine is CI output that is a console print, not an assertion: console.error/warn/log/info/debug, or jest's
// "Console" heading.
var consoleLine = regexp.MustCompile(`(?i)^\s*(console\.(error|warn|log|info|debug)\b|console\s*$)`)

// consoleNoise says a test's row shows only console output: its CI line is a console print, or jest names its failure
// for the Console block ("file.test.tsx Console").
func consoleNoise(r flakyTest) bool {
	return !r.Suite && (consoleLine.MatchString(r.Error) || strings.HasSuffix(r.Test, " Console"))
}

// suiteMinTests is how many tests one shared error line must fail to be a suite-level failure, not each test's own.
const suiteMinTests = 5

func rollup(recs []flakeRecord) []flakyTest {
	by := map[string][]flakeRecord{}
	var order []string
	for _, r := range recs {
		if _, ok := by[r.Test]; !ok {
			order = append(order, r.Test)
		}
		by[r.Test] = append(by[r.Test], r)
	}
	var rows []flakyTest
	for _, t := range order {
		rs := by[t]
		row := flakyTest{Test: t, Runner: rs[0].Runner, Kinds: map[string]int{}, First: rs[0].When, Last: rs[0].When, Example: rs[0].RunURL}
		commits, branches, errs := map[string]bool{}, map[string]bool{}, map[string]int{}
		exampleSet := false
		for _, r := range rs {
			row.Kinds[r.Kind]++
			commits[r.Commit] = true
			branches[r.Branch] = true
			row.First, row.Last = min(row.First, r.When), max(row.Last, r.When)
			errs[truncRunes(digitsRe.ReplaceAllString(r.Error, "#"), 160)]++
			if r.Kind != "suspect" {
				row.Flaked = true
				row.Proved++
				if !exampleSet {
					row.Example, exampleSet = r.RunURL, true
				}
			}
		}
		row.Commits, row.Branches = len(commits), len(branches)
		best := -1
		for e, n := range errs {
			if n > best || (n == best && e < row.Error) {
				row.Error, best = e, n
			}
		}
		rows = append(rows, row)
	}
	rows = suiteLevel(rows, by)
	for i := range rows {
		rows[i].Noise = consoleNoise(rows[i])
	}
	// Real test flakes first, then suite-level failures, then console noise, then suspects.
	rank := func(r flakyTest) int {
		switch {
		case r.Flaked && !r.Suite && !r.Noise:
			return 0
		case r.Suite:
			return 1
		case r.Noise:
			return 2
		}
		return 3
	}
	sort.SliceStable(rows, func(i, k int) bool {
		a, b := rows[i], rows[k]
		if rank(a) != rank(b) {
			return rank(a) < rank(b)
		}
		if a.Commits != b.Commits {
			return a.Commits > b.Commits
		}
		return a.Test < b.Test
	})
	return rows
}

// suiteLevel folds the rows whose error is one shared line, not generic and not a test's own (the same line failing at
// least suiteMinTests tests: prometheus's React tests failing on a lone console.error), into one suite-level row.
func suiteLevel(rows []flakyTest, by map[string][]flakeRecord) []flakyTest {
	shared := map[string][]int{}
	for i, r := range rows {
		if strings.TrimSpace(r.Error) != "" && !isGenericErr(r.Error) {
			shared[r.Error] = append(shared[r.Error], i)
		}
	}
	fold := map[int]bool{}
	var out []flakyTest
	var lines []string
	for e, idx := range shared {
		if len(idx) >= suiteMinTests {
			lines = append(lines, e)
		}
	}
	sort.Strings(lines)
	for _, e := range lines {
		idx := shared[e]
		s := flakyTest{Test: "suite-level failure", Suite: true, Tests: len(idx), Error: e, Kinds: map[string]int{}, First: rows[idx[0]].First, Last: rows[idx[0]].Last, Runner: rows[idx[0]].Runner}
		commits, branches := map[string]bool{}, map[string]bool{}
		for _, i := range idx {
			r := rows[i]
			fold[i] = true
			if len(s.Members) < 5 {
				s.Members = append(s.Members, r.Test)
			}
			s.Proved += r.Proved
			s.Flaked = s.Flaked || r.Flaked
			s.First, s.Last = min(s.First, r.First), max(s.Last, r.Last)
			if s.Example == "" || (r.Flaked && !strings.Contains(s.Example, "/job/")) {
				s.Example = r.Example
			}
			for k, n := range r.Kinds {
				s.Kinds[k] += n
			}
			for _, rec := range by[r.Test] {
				commits[rec.Commit], branches[rec.Branch] = true, true
			}
		}
		s.Commits, s.Branches = len(commits), len(branches)
		out = append(out, s)
	}
	for i, r := range rows {
		if !fold[i] {
			out = append(out, r)
		}
	}
	return out
}

// huntTest is the TEST to give `fplus dst hunt IMAGE TEST` for a flaky
// test, in the form each runner's verify.sh usually takes: a Go test's name
// (verify.sh runs it in its package: pkg is said apart), a cargo test path,
// a jest test file and name, a JUnit Class#method.
func huntTest(t flakyTest) (test, note string) {
	parts := strings.Fields(t.Test)
	switch t.Runner {
	case "gotest":
		if len(parts) >= 2 {
			return parts[len(parts)-1], "package " + strings.Join(parts[:len(parts)-1], " ")
		}
	case "nextest":
		if len(parts) >= 2 {
			return parts[len(parts)-1], "test binary " + strings.Join(parts[:len(parts)-1], " ")
		}
	case "junit":
		if len(parts) == 2 {
			return parts[0] + "#" + parts[1], ""
		}
	}
	return t.Test, ""
}

// formatFlaky is the scan's report in words.
func formatFlaky(rows []flakyTest, runs, jobs, days int) string {
	var b strings.Builder
	proved, suites, noise := 0, 0, 0
	for _, r := range rows {
		switch {
		case r.Suite:
			suites++
		case r.Noise:
			noise++
		case r.Flaked:
			proved++
		}
	}
	if proved == 0 {
		fmt.Fprintf(&b, "No proved flaky tests in %d runs (%d jobs) over %d days", runs, jobs, days)
		if suspects := len(rows) - suites - noise; suspects > 0 {
			fmt.Fprintf(&b, "; %d suspect test(s) failed on 2+ commits with no pass on retry seen (a lead, not a proof):", suspects)
		} else if suites+noise > 0 {
			b.WriteString(":")
		} else {
			b.WriteString(": no failed-then-passed test at the same commit, and none failing on two commits.\n")
			return b.String()
		}
		b.WriteString("\n")
	} else {
		fmt.Fprintf(&b, "%d flaky test(s) in %d runs (%d jobs) over %d days: each failed and passed at the same commit.\n", proved, runs, jobs, days)
	}
	if suites > 0 {
		fmt.Fprintf(&b, "%d suite-level failure(s): one error line failing many tests at once, not each test's own, listed after the tests.\n", suites)
	}
	if noise > 0 {
		fmt.Fprintf(&b, "%d test(s) whose only CI line is console output (console noise, likely no assertion failing), listed after them.\n", noise)
	}
	for i, r := range rows {
		if r.Suite {
			fmt.Fprintf(&b, "\n%d. suite-level failure: one error line in %d tests, not a test's own (console noise or a broken setup; fix it once, not per test)  (%d time(s) on %d commit(s), %s to %s)\n", i+1, r.Tests, r.Proved, r.Commits, day(r.First), day(r.Last))
			fmt.Fprintf(&b, "   CI: %s\n", r.Error)
			more := ""
			if r.Tests > len(r.Members) {
				more = fmt.Sprintf(" and %d more", r.Tests-len(r.Members))
			}
			fmt.Fprintf(&b, "   tests: %s%s\n", strings.Join(r.Members, ", "), more)
			fmt.Fprintf(&b, "   %s\n", r.Example)
			continue
		}
		test, note := huntTest(r)
		state := fmt.Sprintf("flaked %d time(s) on %d commit(s)", r.Proved, r.Commits)
		if r.Noise {
			state = fmt.Sprintf("console noise: only console output in CI, %d time(s) on %d commit(s)", max(r.Proved, 1), r.Commits)
		} else if !r.Flaked {
			state = fmt.Sprintf("suspect: failed on %d commits", r.Commits)
		}
		fmt.Fprintf(&b, "\n%d. %s  (%s, %s to %s)\n", i+1, test, state, day(r.First), day(r.Last))
		if note != "" {
			fmt.Fprintf(&b, "   %s\n", note)
		}
		if r.Error != "" {
			fmt.Fprintf(&b, "   CI: %s\n", r.Error)
		}
		fmt.Fprintf(&b, "   %s\n", r.Example)
	}
	b.WriteString("\nNext: build the image (fplus dst image push -build), then fplus dst check IMAGE TEST and fplus dst hunt IMAGE TEST.\n")
	return b.String()
}

func day(when string) string {
	if len(when) >= 10 {
		return when[:10]
	}
	return when
}

// failedObs is what a job's log shows of tests not passing: all a scan
// keeps of the log.
func failedObs(log []byte) []testObs {
	var obs []testObs
	for _, o := range parseTestOutput(log) {
		if o.Outcome != "pass" {
			obs = append(obs, o)
		}
	}
	return obs
}

// loadScan reads a scan directory (ghscan's runs.jsonl, jobs.jsonl and
// obs/) into jobs with what each one's log showed, from runs created on or
// after since (YYYY-MM-DD), as report.py's load_gha did.
func loadScan(dir, since string, read func(string) ([]byte, error)) (jobs []ciJob, runs int, err error) {
	type run struct {
		ID         int64  `json:"id"`
		HeadBranch string `json:"head_branch"`
		HeadSHA    string `json:"head_sha"`
		CreatedAt  string `json:"created_at"`
		Event      string `json:"event"`
		WorkflowID int64  `json:"workflow_id"`
	}
	b, err := read(path.Join(dir, "runs.jsonl"))
	if err != nil {
		return nil, 0, err
	}
	byID := map[int64]run{}
	for _, l := range strings.Split(string(b), "\n") {
		var r run
		if json.Unmarshal([]byte(l), &r) == nil && r.ID > 0 && day(r.CreatedAt) >= since {
			byID[r.ID] = r
		}
	}
	jb, err := read(path.Join(dir, "jobs.jsonl"))
	if err != nil {
		return nil, len(byID), err
	}
	seen := map[int64]bool{}
	for _, l := range strings.Split(string(jb), "\n") {
		var j struct {
			Run        int64  `json:"run"`
			Job        int64  `json:"job"`
			Attempt    int    `json:"attempt"`
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
		}
		if json.Unmarshal([]byte(l), &j) != nil || j.Job == 0 {
			continue
		}
		r, ok := byID[j.Run]
		if !ok || seen[j.Job] {
			continue
		}
		seen[j.Job] = true
		var obs []testObs
		if j.Conclusion == "failure" || j.Conclusion == "timed_out" || j.Conclusion == "success" {
			if b, err := read(path.Join(dir, "obs", fmt.Sprintf("%d.json", j.Job))); err == nil {
				_ = json.Unmarshal(b, &obs)
			}
		}
		jobs = append(jobs, ciJob{Key: fmt.Sprintf("%d/%s", r.WorkflowID, j.Name), Commit: r.HeadSHA, Conclusion: j.Conclusion, URL: j.HTMLURL,
			Attempt: j.Attempt, Branch: r.HeadBranch, Event: r.Event, Created: r.CreatedAt, Obs: obs})
	}
	return jobs, len(byID), nil
}
