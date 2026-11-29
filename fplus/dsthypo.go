package fplus

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"exfun.app/fplus/api"
)

// fplus dst hypo and fplus dst modules: a team's hypotheses, its agents'
// shared list of what could go wrong in its code, each rooted in source
// lines, that a swarm works through (docs/dst-hypotheses.md): next claims
// the best open one with a lease, heartbeat renews it, attach links the
// jobs and findings that test it, update and close say what the evidence
// shows. modules is the module map, with each module's progress. start
// begins a swarm on this checkout: its first task, setup, is to build and push
// the image the hypotheses run on, which the first worker's next hands out
// (docs/dst-hypotheses.md, "Setup and envs").
const hypoUsage = `usage: fplus dst hypo COMMAND [-json]   (a team's hypotheses: exfun.app/api.md, "Hypotheses")
  start [-repo URL] [-commit C]          start the swarm on this checkout (default: origin and HEAD): its first task,
                                         setup, builds the image; run again at a new commit or recipe to rebuild
  done TASK -image IMG [-check TEST] -as NAME   a setup or env:NAME task's image, built here and pushed: every worker
                                         uses it. It needs a passed check: -check runs one first and waits for it
  add -statement S -class C -ref PATH:START-END [-ref ...] [-module M] [-plan P] [-priority 50] [-commit C] [-needs env:NAME]
                                         -needs: it runs on its own image (a multi-node services one, say), an env task
  add -file hypotheses.jsonl             many at once, one JSON object a line ("-": stdin); repeats are skipped
                                         classes: time, randomness, concurrency, network, disk, ordering, resource, other
  list [-module M] [-status S] [-class C] [-q WORDS]   best first; -status: some of open, claimed, testing, supported,
                                         refuted, inconclusive, wontfix, duplicate, or active / done. Search before adding
  show H                                 one, with its refs, lease, jobs, findings and history
  next -as NAME [-lease 30m] [-module M] [-class C] [-wait] [-max-claims 2]   claim the best open one (or one whose
                                         lease lapsed): a setup or env task first; a hypothesis whose image isn't built
                                         yet waits. -wait: until there is one; an agent holds at most 2 unless -max-claims
  heartbeat H -as NAME [-lease 90m]      renew your lease, for as long as you claimed it (or -lease); without
                                         one, a lapsed claim goes to the next worker
  attach H JOB|FINDING [-note N] -as NAME   link a job or finding that tests it (your claim becomes testing)
  update H [-status testing|open] [-evidence E] [-priority N] [-how faults] [-needs env:NAME] [-image IMG [-check TEST]]
                                         -as NAME   say what you did; open gives it back; -how faults on a supported
                                         one: now reproduced under DST faults too; -image: the image you built with its
                                         own test, which the next worker on it reuses; on a task, -evidence is a note
  close H -status supported|refuted|inconclusive|wontfix -evidence E [-how mock|real|faults] -as NAME   the verdict,
                                         with its evidence; supported needs -how: mock (logic confirmed by a test
                                         with mocks), real (the real code path fails with no fault: a fault-free check
                                         or a hunt's base run) or faults (it fails only under DST's injected faults)
  dup H OF [-note N]                     H repeats OF: it ends, pointing at OF
  release H [-note WHY] -as NAME         give your claim back: open for the next worker, or, while its jobs run,
                                         parked until they end (then open, their outcomes in its history)
H is H12, 12 or hyp_…, or a task: setup or env:NAME (heartbeat, release, update, show and done take one); -as defaults to $FPLUS_AGENT. Pick one unique name per worker and pass it on every call.
fplus dst modules [-json]                the module map: each module's hypotheses by status (done/total counts verdicts),
                                         whether it was classified and seeded
fplus dst modules add NAME [-path P] [-notes N] | modules add -file modules.jsonl   map modules ({name, path?, notes?})
fplus dst modules done NAME...           the classifier pass ran on these modules (classified)
fplus dst modules seeded NAME...         their hypotheses are written (seeded)`

// hypoNeed is each command's count of arguments (LLM mode reads it, with
// the flags, to refuse a command that doesn't exist).
var hypoNeed = map[string]int{"hypo start": 0, "hypo done": 1, "hypo add": 0, "hypo list": 0, "hypo show": 1, "hypo next": 0, "hypo heartbeat": 1, "hypo attach": 2, "hypo update": 1, "hypo close": 1, "hypo dup": 2, "hypo release": 1, "modules": 0, "modules add": -1, "modules done": -1, "modules seeded": -1}

func dstHypoCmd(ctx context.Context, client *api.Client, args []string, out io.Writer) error {
	cmd := args[0]
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		cmd, args = args[0]+" "+args[1], args[1:]
	}
	if cmd == "hypo help" || (cmd == "hypo" && (len(args) == 1 || isHelpArg(args[1]))) {
		return errors.New(hypoUsage)
	}
	if _, ok := hypoNeed[cmd]; !ok {
		return fmt.Errorf("unknown command %q\n%s", cmd, hypoUsage)
	}
	fs := flag.NewFlagSet("dst "+cmd, flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the API's answer as it came")
	statement := fs.String("statement", "", "hypo add: what could go wrong, one falsifiable sentence or a few")
	class := fs.String("class", "", "hypo add, hypo list, hypo next: time, randomness, concurrency, network, disk, ordering, resource or other")
	var refs stringList
	fs.Var(&refs, "ref", "hypo add: a source reference, PATH:START-END (repeat for more)")
	module := fs.String("module", "", "hypo add, hypo list, hypo next: the module (list and next: it and its submodules)")
	plan := fs.String("plan", "", "hypo add: how to test it: faults, a fault plan, a test or property")
	priority := fs.Int("priority", -1, "hypo add, hypo update: 0 to 100, higher first (default 50)")
	commit := fs.String("commit", "", "hypo add: the commit the refs are at; hypo start: the commit the swarm tests (default HEAD)")
	file := fs.String("file", "", "hypo add, modules add: a JSONL file, one object a line (-: stdin)")
	status := fs.String("status", "", "hypo list, hypo update, hypo close: list: statuses to show (comma-separated, or active, done); update: testing or open; close: the verdict")
	query := fs.String("q", "", "hypo list: words that must all appear in its statement, module, plan or paths")
	as := fs.String("as", os.Getenv("FPLUS_AGENT"), "hypo next, hypo heartbeat, hypo attach, hypo update, hypo close, hypo dup, hypo release: this worker's name (default $FPLUS_AGENT)")
	waitFree := fs.Bool("wait", false, "hypo next: wait until there is one to claim")
	how := fs.String("how", "", "hypo close, hypo update: how a supported verdict was shown: mock (logic, by a test with mocks), real (the real code path fails with no fault) or faults (it fails only under DST's injected faults)")
	maxClaims := fs.Int("max-claims", 0, "hypo next: the most live claims this agent may hold, 1 to 10 (default 2)")
	lease := fs.Duration("lease", 0, "hypo next, hypo heartbeat: how long the claim lasts unless renewed, 5m to 240m (default 30m)")
	evidence := fs.String("evidence", "", "hypo update, hypo close: what you ran and what it showed")
	note := fs.String("note", "", "hypo attach, hypo dup, hypo release: a note kept with it")
	path := fs.String("path", "", "modules add: the module's path in the repository")
	notes := fs.String("notes", "", "modules add: what the module does")
	needs := fs.String("needs", "", "hypo add, hypo update: the env it runs on, env:NAME (its own image; default the setup task's)")
	image := fs.String("image", "", "hypo done, hypo update: the image you built and pushed (img_…): a task's, or one with the hypothesis' own test")
	checkTest := fs.String("check", "", "hypo done, hypo update -image: run this test once on the image first (a check, about $0.01), and wait for it to pass")
	repo := fs.String("repo", "", "hypo start: the repository's URL (default: git remote get-url origin)")
	team := fs.String("team", "", "a team of yours other than this machine's")
	rest, err := ParseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	if *team != "" {
		client = client.ForTeam(*team)
	}
	if n := hypoNeed[cmd]; (n >= 0 && len(rest) != n) || ((cmd == "modules done" || cmd == "modules seeded") && len(rest) == 0) || (cmd == "modules add" && len(rest) > 1) {
		return errors.New(hypoUsage)
	}
	show := func(raw json.RawMessage, human func(map[string]any)) error {
		if *asJSON {
			_, err := fmt.Fprintln(out, string(raw))
			return err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		human(m)
		return nil
	}
	who := map[string]any{}
	if *as != "" {
		who["agent"] = *as
	}
	withWho := func(m map[string]any) map[string]any {
		for k, v := range who {
			m[k] = v
		}
		return m
	}
	leaseMin := func(m map[string]any) map[string]any {
		if *lease != 0 {
			m["lease_min"] = int(lease.Round(time.Minute) / time.Minute)
		}
		return m
	}
	hpath := func(h string) string { return "/hypotheses/" + url.PathEscape(h) }
	one := func(raw json.RawMessage) error {
		return show(raw, func(m map[string]any) {
			if m["task"] != nil {
				taskOut(m, true, *as, out)
			} else {
				hypoOut(m, true, out)
			}
		})
	}
	post := func(path string, in map[string]any) error {
		raw, err := client.Dst(ctx, http.MethodPost, path, in)
		if err != nil {
			return err
		}
		return one(raw)
	}
	switch cmd {
	case "hypo add":
		if *file != "" {
			items, err := readJSONL(*file)
			if err != nil {
				return err
			}
			var added, dups int
			for len(items) > 0 {
				n := min(len(items), 500)
				raw, err := client.Dst(ctx, http.MethodPost, "/hypotheses", map[string]any{"hypotheses": items[:n]})
				if err != nil {
					return fmt.Errorf("after %d added: %w", added, err)
				}
				var r struct {
					Added      []map[string]any `json:"added"`
					Duplicates []map[string]any `json:"duplicates"`
				}
				if err := json.Unmarshal(raw, &r); err != nil {
					return err
				}
				if *asJSON {
					_, _ = fmt.Fprintln(out, string(raw))
				} else {
					for _, h := range r.Added {
						hypoOut(h, false, out)
					}
					for _, d := range r.Duplicates {
						_, _ = fmt.Fprintf(out, "skipped line %v: the same as %v\n", num(d["index"])+float64(added+dups)+1, d["of"])
					}
				}
				added, dups, items = added+len(r.Added), dups+len(r.Duplicates), items[n:]
			}
			if !*asJSON {
				_, _ = fmt.Fprintf(out, "%d added, %d skipped as repeats\n", added, dups)
			}
			return nil
		}
		if *statement == "" || *class == "" || len(refs) == 0 {
			return errors.New("hypo add needs -statement, -class and at least one -ref PATH:START-END (or -file)\n" + hypoUsage)
		}
		in := map[string]any{"statement": *statement, "class": *class, "refs": []string(refs)}
		for k, v := range map[string]string{"module": *module, "test_plan": *plan, "commit": *commit, "needs": *needs} {
			if v != "" {
				in[k] = v
			}
		}
		if *priority >= 0 {
			in["priority"] = *priority
		}
		return post("/hypotheses", in)
	case "hypo list":
		v := url.Values{}
		for k, x := range map[string]string{"module": *module, "status": *status, "class": *class, "q": *query} {
			if x != "" {
				v.Set(k, x)
			}
		}
		p := "/hypotheses"
		if len(v) > 0 {
			p += "?" + v.Encode()
		}
		raw, err := client.Dst(ctx, http.MethodGet, p, nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			for _, t := range asList(m["tasks"]) {
				taskOut(t, false, *as, out)
			}
			for _, h := range asList(m["hypotheses"]) {
				hypoOut(h, false, out)
			}
			_, _ = fmt.Fprintf(out, "%d hypotheses%s%s\n", len(asList(m["hypotheses"])), countsLine(m["counts"]), supportLine(m["support_counts"]))
		})
	case "hypo show":
		raw, err := client.Dst(ctx, http.MethodGet, hpath(rest[0]), nil)
		if err != nil {
			return err
		}
		return one(raw)
	case "hypo next":
		in := leaseMin(withWho(map[string]any{}))
		if *maxClaims != 0 {
			in["max_claims"] = *maxClaims
		}
		if *module != "" {
			in["module"] = *module
		}
		if *class != "" {
			in["class"] = *class
		}
		// -wait: none free, it waits for the next change to a hypothesis
		// (or a minute: a lease may lapse), then claims again. The claim is
		// always the server's, never taken from an event.
		var raw json.RawMessage
		for {
			seq, err := eventSeq(ctx, client)
			if err != nil {
				return err
			}
			if raw, err = client.Dst(ctx, http.MethodPost, "/hypotheses/next", in); err != nil {
				return err
			}
			if raw != nil || !*waitFree {
				break
			}
			if awaitEvent(ctx, client, seq, "hypothesis", time.Minute) != nil {
				time.Sleep(30 * time.Second) // no live events here: try again in a while
			}
		}
		if raw == nil {
			if *asJSON {
				_, err := fmt.Fprintln(out, "null")
				return err
			}
			_, err := fmt.Fprintln(out, "Nothing open to claim: every hypothesis is held, done, or waits for an image being built (fplus dst hypo list -status active).")
			return err
		}
		return show(raw, func(m map[string]any) {
			if m["task"] != nil {
				taskOut(m, true, *as, out)
				return
			}
			hypoOut(m, true, out)
			if img, _ := m["image"].(string); img != "" {
				_, _ = fmt.Fprintf(out, "Image: %s. Test it: fplus dst hunt %s TEST -hypo %v -as %s\n", img, img, m["name"], *as)
			}
			_, _ = fmt.Fprintf(out, "Yours until %v. Renew: fplus dst hypo heartbeat %v -as %s. Give it back: fplus dst hypo release %v -as %s\n", m["lease_until"], m["name"], *as, m["name"], *as)
		})
	case "hypo heartbeat":
		return post(hpath(rest[0])+"/heartbeat", leaseMin(withWho(map[string]any{})))
	case "hypo attach":
		in := withWho(map[string]any{})
		if *note != "" {
			in["note"] = *note
		}
		ref := rest[1]
		kind := "job"
		if strings.HasPrefix(ref, "fnd_") {
			kind = "finding"
		}
		in[kind] = ref
		raw, err := client.Dst(ctx, http.MethodPost, hpath(rest[0])+"/attach", in)
		var se *api.StatusError
		// A name: a job's, else a finding's.
		if kind == "job" && !strings.HasPrefix(ref, "job_") && errors.As(err, &se) && se.Status == http.StatusNotFound && strings.Contains(se.Message, "no job") {
			delete(in, "job")
			in["finding"] = ref
			raw, err = client.Dst(ctx, http.MethodPost, hpath(rest[0])+"/attach", in)
		}
		if err != nil {
			return err
		}
		return one(raw)
	case "hypo update", "hypo close":
		in := withWho(map[string]any{})
		if cmd == "hypo close" {
			switch *status {
			case "supported", "refuted", "inconclusive", "wontfix":
			default:
				return errors.New("hypo close needs -status supported, refuted, inconclusive or wontfix, and -evidence")
			}
			if *status == "supported" && *how == "" {
				return errors.New("hypo close -status supported needs -how: mock (its logic confirmed by a test with mocks), real (the real code path fails with no fault: a fault-free check or a hunt's base run) or faults (it fails only under DST's injected faults)")
			}
		}
		if *how != "" {
			in["support"] = *how
		}
		if *status != "" {
			in["status"] = *status
		}
		if *evidence != "" {
			in["evidence"] = *evidence
		}
		if *priority >= 0 {
			in["priority"] = *priority
		}
		if *needs != "" {
			in["needs"] = *needs
		}
		if *image != "" {
			in["image"] = *image
			return checkedPost(ctx, client, hpath(rest[0])+"/update", in, *image, *checkTest, out, one)
		}
		return post(hpath(rest[0])+"/update", in)
	case "hypo dup":
		in := withWho(map[string]any{"of": rest[1]})
		if *note != "" {
			in["note"] = *note
		}
		return post(hpath(rest[0])+"/dup", in)
	case "hypo release":
		in := withWho(map[string]any{})
		if *note != "" {
			in["note"] = *note
		}
		return post(hpath(rest[0])+"/release", in)
	case "hypo start":
		in := map[string]any{"recipes": recipeHashes()}
		r, c := *repo, *commit
		if r == "" {
			r = gitOut(ctx, "remote", "get-url", "origin")
		}
		if c == "" {
			c = gitOut(ctx, "rev-parse", "HEAD")
		}
		if r != "" {
			in["repo"] = r
		}
		if c != "" {
			in["commit"] = c
		}
		raw, err := client.Dst(ctx, http.MethodPost, "/hypotheses/start", in)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			for _, t := range asList(m["tasks"]) {
				taskOut(t, false, *as, out)
			}
			_, _ = fmt.Fprintln(out, "The swarm is started. Each worker runs: fplus dst hypo next -as NAME (the fplus-dst skill's hypotheses.md, section 3); the first takes setup and builds the image.")
		})
	case "hypo done":
		if *image == "" {
			return errors.New("hypo done TASK needs -image IMG: the image you built and pushed (fplus dst image push prints it)")
		}
		in := withWho(map[string]any{"image": *image})
		if h := recipeHashes()[taskEnv(rest[0])]; h != "" {
			in["recipe"] = h
		}
		// Built from the swarm's commit when HEAD is it or a descendant (a recipe committed on top), else HEAD.
		if c := gitOut(ctx, "rev-parse", "HEAD"); c != "" {
			in["commit"] = c
			if raw, err := client.Dst(ctx, http.MethodGet, hpath(rest[0]), nil); err == nil {
				var t struct {
					Commit string `json:"commit"`
				}
				if json.Unmarshal(raw, &t) == nil && t.Commit != "" && exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", t.Commit, "HEAD").Run() == nil {
					in["commit"] = t.Commit
				}
			}
		}
		return checkedPost(ctx, client, hpath(rest[0])+"/done", in, *image, *checkTest, out, one)
	case "modules", "modules add", "modules done", "modules seeded":
		var raw json.RawMessage
		var err error
		switch cmd {
		case "modules":
			raw, err = client.Dst(ctx, http.MethodGet, "/modules", nil)
		case "modules add":
			var mods []any
			if *file != "" {
				items, e := readJSONL(*file)
				if e != nil {
					return e
				}
				mods = items
			} else if len(rest) == 1 {
				mods = []any{map[string]any{"name": rest[0], "path": *path, "notes": *notes}}
			} else {
				return errors.New("modules add NAME [-path P] [-notes N], or modules add -file modules.jsonl")
			}
			for len(mods) > 500 {
				if _, err = client.Dst(ctx, http.MethodPost, "/modules", map[string]any{"modules": mods[:500]}); err != nil {
					return err
				}
				mods = mods[500:]
			}
			raw, err = client.Dst(ctx, http.MethodPost, "/modules", map[string]any{"modules": mods})
		case "modules done", "modules seeded":
			key := map[string]string{"modules done": "classified", "modules seeded": "seeded"}[cmd]
			var mods []any
			for _, n := range rest {
				mods = append(mods, map[string]any{"name": n, key: true})
			}
			raw, err = client.Dst(ctx, http.MethodPost, "/modules", map[string]any{"modules": mods})
		}
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) { modulesOut(m, out) })
	}
	return errors.New(hypoUsage)
}

// readJSONL reads one JSON object a line from path ("-": stdin), skipping
// blank lines; a bad line is refused with its number.
func readJSONL(path string) ([]any, error) {
	var r io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	var out []any
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			return nil, fmt.Errorf("%s line %d: %v", path, n, err)
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no objects", path)
	}
	return out, nil
}

// refsLine is a hypothesis' refs as PATH:START-END, comma-separated.
func refsLine(v any) string {
	var parts []string
	for _, r := range asList(v) {
		s := fmt.Sprintf("%v:%v", r["path"], r["start"])
		if r["end"] != nil && fmt.Sprint(r["end"]) != fmt.Sprint(r["start"]) {
			s += fmt.Sprintf("-%v", r["end"])
		}
		if c, _ := r["commit"].(string); c != "" {
			s += "@" + c[:min(len(c), 12)]
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

func countsLine(v any) string {
	c, _ := v.(map[string]any)
	var parts []string
	for _, s := range []string{"open", "claimed", "testing", "supported", "refuted", "inconclusive", "wontfix", "duplicate"} {
		if n := num(c[s]); n > 0 {
			parts = append(parts, fmt.Sprintf("%v %s", n, s))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, ", ")
}

// hypoOut prints a hypothesis: one line, or (full) everything with its
// history.
func hypoOut(m map[string]any, full bool, out io.Writer) {
	line := fmt.Sprintf("%v  %v  [%v] p%v", m["name"], m["status"], m["class"], m["priority"])
	if mod, _ := m["module"].(string); mod != "" {
		line += "  " + mod
	}
	if c, _ := m["claimant"].(string); c != "" {
		line += fmt.Sprintf("  held by %s until %v", c, m["lease_until"])
		if m["lease_lapsed"] == true {
			line += " (lapsed)"
		}
	}
	if sp, _ := m["support"].(string); sp != "" {
		line += map[string]string{"mock": " (confirmed: logic, mock)", "real": " (reproduced: real path, no fault needed)", "faults": " (reproduced under DST faults)"}[sp]
	}
	if d, _ := m["dup_of"].(string); d != "" {
		line += "  duplicate of " + d
	}
	if m["parked"] == true {
		line += "  parked: its jobs run; open again when they end"
	}
	if b, _ := m["blocked"].(string); b != "" {
		line += "  waits for " + b + " (its image)"
	}
	if !full {
		st, _ := m["statement"].(string)
		if len(st) > 120 {
			st = st[:117] + "..."
		}
		line += "\n    " + st + "\n    " + refsLine(m["refs"])
		if j := asStrings(m["jobs"]); len(j) > 0 {
			line += "  jobs: " + strings.Join(j, ", ")
		}
		if f := asStrings(m["findings"]); len(f) > 0 {
			line += "  findings: " + strings.Join(f, ", ")
		}
		_, _ = fmt.Fprintln(out, line)
		return
	}
	_, _ = fmt.Fprintf(out, "%s  (%v)\n  %v\n  refs: %s\n", line, m["hypothesis"], m["statement"], refsLine(m["refs"]))
	if p, _ := m["test_plan"].(string); p != "" {
		_, _ = fmt.Fprintf(out, "  how to test: %s\n", p)
	}
	if img, _ := m["image"].(string); img != "" {
		_, _ = fmt.Fprintf(out, "  image: %s\n", img)
	}
	if j := asStrings(m["jobs"]); len(j) > 0 {
		_, _ = fmt.Fprintf(out, "  jobs: %s\n", strings.Join(j, ", "))
	}
	if f := asStrings(m["findings"]); len(f) > 0 {
		_, _ = fmt.Fprintf(out, "  findings: %s\n", strings.Join(f, ", "))
	}
	for _, n := range asList(m["notes"]) {
		s := fmt.Sprintf("  %v %v", n["at"], n["by"])
		if st, _ := n["status"].(string); st != "" {
			s += " → " + st
		}
		for _, k := range []string{"job", "finding"} {
			if v, _ := n[k].(string); v != "" {
				s += fmt.Sprintf(" %s %s", k, v)
			}
		}
		if t, _ := n["text"].(string); t != "" {
			s += ": " + strings.ReplaceAll(t, "\n", "\n    ")
		}
		_, _ = fmt.Fprintln(out, s)
	}
}

func modulesOut(m map[string]any, out io.Writer) {
	for _, x := range asList(m["modules"]) {
		line := fmt.Sprintf("%v  %v/%v done%s", x["module"], x["done"], x["total"], countsLine(x["counts"]))
		if p, _ := x["path"].(string); p != "" {
			line += "  " + p
		}
		if x["classified"] == true {
			line += "  classified"
		} else {
			line += "  not classified"
		}
		if x["seeded"] == true {
			line += ", seeded"
		}
		if x["unmapped"] == true {
			line += "  (not in the map: fplus dst modules add)"
		}
		_, _ = fmt.Fprintln(out, line)
	}
	_, _ = fmt.Fprintf(out, "%v of %v hypotheses have a verdict; %v modules classified, %v seeded%s%s\n", m["done"], m["total"], m["classified"], num(m["seeded"]), countsLine(m["counts"]), supportLine(m["support_counts"]))
}

func asStrings(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// recipeDir is where an env's recipe lives: base's in .fplus/environment/,
// another's in .fplus/environment-NAME/.
func recipeDir(env string) string {
	if env == "base" {
		return ".fplus/environment"
	}
	return ".fplus/environment-" + env
}

// taskEnv is the env a task names: setup is base, env:NAME is NAME.
func taskEnv(task string) string {
	if e, ok := strings.CutPrefix(strings.ToLower(task), "env:"); ok && e != "" {
		return e
	}
	return "base"
}

// recipeHashes is each env recipe here, by env: the sha256 of its folder's
// files (their paths and contents), so the swarm knows when one changed.
func recipeHashes() map[string]string {
	out := map[string]string{}
	dirs, _ := filepath.Glob(".fplus/environment*")
	for _, d := range dirs {
		env := "base"
		if d != ".fplus/environment" {
			env = strings.TrimPrefix(d, ".fplus/environment-")
			if env == d || env == "" {
				continue
			}
		}
		if h := dirHash(d); h != "" {
			out[env] = h
		}
	}
	return out
}

func dirHash(dir string) string {
	var lines []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		lines = append(lines, fmt.Sprintf("%x %s", sha256.Sum256(b), filepath.ToSlash(rel)))
		return nil
	})
	if len(lines) == 0 {
		return ""
	}
	sort.Strings(lines)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, "\n"))))
}

func gitOut(ctx context.Context, args ...string) string {
	b, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// taskOut prints a setup or env task: one line, or (full) with what to do.
func taskOut(m map[string]any, full bool, as string, out io.Writer) {
	line := fmt.Sprintf("%v  %v", m["task"], m["status"])
	if m["rebuild"] == true {
		line += " (rebuild: the swarm moved to a new commit or recipe)"
	}
	if c, _ := m["claimant"].(string); c != "" {
		line += fmt.Sprintf("  held by %s until %v", c, m["lease_until"])
	}
	if img, _ := m["image"].(string); img != "" {
		line += "  image " + img
		if b, _ := m["built_commit"].(string); b != "" {
			line += " from " + b[:min(len(b), 12)]
		}
	}
	if n := num(m["waiting"]); n > 0 {
		line += fmt.Sprintf("  %v hypotheses wait for it", n)
	}
	if nb := asStrings(m["needed_by"]); len(nb) > 0 {
		line += "  needed by " + strings.Join(nb, ", ")
	}
	_, _ = fmt.Fprintln(out, line)
	if n, _ := m["note"].(string); n != "" {
		_, _ = fmt.Fprintf(out, "  note: %s\n", n)
	}
	if !full || m["status"] == "done" {
		return
	}
	if as == "" {
		as = "NAME"
	}
	task, _ := m["task"].(string)
	env, _ := m["env"].(string)
	repo, _ := m["repo"].(string)
	commit, _ := m["commit"].(string)
	at := "this repository"
	if repo != "" {
		at = repo
	}
	if commit != "" {
		at += " at " + commit
	}
	dir := recipeDir(env)
	if env == "base" {
		_, _ = fmt.Fprintf(out, `  Build the swarm's test image: %s.
  1. Check it out. The recipe is %s/ (a Dockerfile that sets WORKDIR, and verify.sh TEST that runs one test
     offline); if it's missing, make it as the fplus-dst skill's section 3 says, and commit it.
     Build every package's tests into it, not one (the skill's section 3 shows how for Go).
  2. Build and push it: fplus dst image push -build (no Docker: the skill's other ways). It prints img_….
  3. In the checkout: fplus dst hypo done setup -image IMG -check TEST -as %s
     (it runs TEST once on f+'s machines and records the image only if it passed)
`, at, dir, as)
	} else {
		_, _ = fmt.Fprintf(out, `  Build env %s: an image with what its hypotheses need (read their test plans: fplus dst hypo show H), from
  %s. Its recipe is %s/: a Dockerfile that ends with COPY %s/ .fplus/environment/,
  so its verify.sh and services.yaml (a multi-node image: api.md "Services") sit where f+ DST reads them.
  1. Make or update the recipe; build it: docker build --platform linux/amd64 -f %s/Dockerfile -t %s .
  2. fplus dst image push -from docker:%s       (it prints img_…)
  3. fplus dst hypo done %s -image IMG -check TEST -as %s
`, env, at, dir, dir, dir, env, env, task, as)
	}
	_, _ = fmt.Fprintf(out, "  Renew while you build: fplus dst hypo heartbeat %s -as %s. Can't finish: fplus dst hypo release %s -note WHY -as %s\n", task, as, task, as)
}

// checkedPost records an image (done, update -image): the swarm takes only an
// image a check passed on. Refused for want of one and given test, it runs that
// check, waits for it to pass, and records the image then.
func checkedPost(ctx context.Context, client *api.Client, path string, in map[string]any, image, test string, out io.Writer, one func(json.RawMessage) error) error {
	raw, err := client.Dst(ctx, http.MethodPost, path, in)
	var se *api.StatusError
	if err != nil && test != "" && errors.As(err, &se) && se.Status == http.StatusConflict && strings.Contains(se.Message, "no passed check") {
		if err := checkImage(ctx, client, image, test, out); err != nil {
			return err
		}
		raw, err = client.Dst(ctx, http.MethodPost, path, in)
	}
	if err != nil {
		return err
	}
	return one(raw)
}

// checkImage runs test once on image (a check) and waits for it to pass.
func checkImage(ctx context.Context, client *api.Client, image, test string, out io.Writer) error {
	raw, err := client.Dst(ctx, http.MethodPost, "/jobs", map[string]any{"kind": "check", "image": image, "test": test})
	if err != nil {
		return err
	}
	var j struct {
		Job, State, Outcome, Live string
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Checking %s on %s: %s (the first job on an image waits while it converts)...\n", test, image, j.Job)
	for j.State != "done" {
		if raw, err = client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(j.Job)+"?wait=20", nil); err != nil {
			return fmt.Errorf("%w\nNothing is recorded yet. The check %s goes on: once fplus dst status %s -wait says passed, run this again without -check", err, j.Job, j.Job)
		}
		if err := json.Unmarshal(raw, &j); err != nil {
			return err
		}
	}
	if j.Outcome != "passed" {
		return fmt.Errorf("the check of %s on %s ended %s, not passed: read fplus dst logs %s, fix the image, and push it again", test, image, j.Outcome, j.Job)
	}
	_, _ = fmt.Fprintf(out, "Passed (%s).\n", j.Job)
	return nil
}

// supportLine is how the supported ones were shown: "; supported: 5 mock, 2 real, 1 faults".
func supportLine(v any) string {
	c, _ := v.(map[string]any)
	var parts []string
	for _, k := range []string{"mock", "real", "faults"} {
		if n := num(c[k]); n > 0 {
			parts = append(parts, fmt.Sprintf("%v %s", n, k))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; supported: " + strings.Join(parts, ", ")
}
