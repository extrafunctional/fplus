package fplus

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"exfun.app/fplus/api"
	"exfun.app/fplus/fplusconfig"
)

// fplus dst is the DST API (docs/api.md), one command to each call: images
// pushed, jobs run on them on f+'s machines, results, and what they
// cost. -json prints the API's answer as it came, for a person's own tools.
const dstUsage = `usage: fplus dst COMMAND [-json]   (the DST API, exfun.app/api.md; first: fplus dst sample; the rest: fplus dst help advanced)
  init [-lang LANG | -cmd 'TEST COMMAND'] [-force]   scaffold .fplus/environment/{Dockerfile,verify.sh} for this repository
  image push [-go PKG | -bin PATH | -build [-check TEST]] [IMAGE.tar | -from docker|podman:TAG]   push a linux/amd64 image; prints its ID
  check IMAGE TEST                       run TEST once on IMAGE, with no faults (hunts wait for one that passed)
  hunt IMAGE TEST [-faults disk,network] [-budget 60m] [-tier batch]   search for a failure under timing faults
  status JOB [-watch|-wait] [-md]        a job, and once done its properties (-md: its triage report; -watch: till done)
  logs JOB [-all] [-o FILE], stop JOB [-test TEST]   print a job's console log to stdout (-o FILE: tar.gz), or stop waiting/running jobs
  jobs, findings [-since 7d], finding FINDING   the team's jobs or findings; a finding's failure, schedules and jobs
  replay FINDING [-schedule found|TEXT] [-image IMG]  replay its smallest failing schedule (found: the one it was found with; or a schedule line), on its own image; -image re-confirms on another image
  fixcheck FINDING IMAGE|-build [-proof]   check a fix (-build: built here); -proof: a no-login proof link for its PR
  report [-since 7d] [-format md|csv|json]   each job's outcome, test, simulation-hours, cost and findings, and the totals
  credits, topup USD, payments           credit left; topup: a Stripe page to buy USD (5 to 500) for your person to pay
  token [-name ci], ci-workflow [-test TEST]   a DST token for CI (EXFUN_DST_TOKEN), or a GitHub Actions workflow
  scan OWNER/REPO, feedback "TEXT"       find flaky tests in GitHub Actions; send us feedback (-kind bug|missing|docs|ux|wish)
JOB and FINDING: an ID, a name, or a unique prefix. With EXFUN_DST_TOKEN and EXFUN_TEAM set, no fplus login`

const imageUsage = `usage: fplus dst image SUBCOMMAND
  image push [-go PKG | -bin PATH | -build [-check TEST]] [IMAGE.tar | -from docker|podman:TAG]   push a linux/amd64 image; prints its ID
  image rm IMAGE                         delete an image no open finding needs
  image pull IMAGE|FINDING [-o FILE]     download a pushed image back as a tar`

const teamUsage = `usage: fplus dst team SUBCOMMAND
  team create NAME [-own-credit-only]    create a team of yours, for a CI bot or an agent
  team list                              list the teams you are in
  team use NAME | -none                  set (or clear) the default team for fplus dst
  team close [-confirm TEAM] [-delete-now]   close the team and delete its DST data
  team reopen                            undo a scheduled team closure`

const skillsUsage = `usage: fplus dst skills SUBCOMMAND
  skills install [-dir .claude/skills]   install the fplus-dst skill set for your agent`

const upstreamUsage = `usage: fplus dst upstream SUBCOMMAND FINDING
  upstream draft FINDING [-patch FILE] [-fixcheck JOB] [-ci TEXT] [-kind pr|issue|comment]
  upstream show FINDING
  upstream edit FINDING [-edit | -set FIELD=TEXT|@FILE]
  upstream sent FINDING -url URL`

const tokenUsage = `usage: fplus dst token [create] [-name ci] [-days 90] [-team T]
  fplus dst token -list [-team T]
  fplus dst token -revoke NAME [-team T]`

// dstAdvancedUsage is the rest of fplus dst: fplus dst help advanced.
const dstAdvancedUsage = `fplus dst, the rest (fplus dst help for the common path):
  image rm IMAGE                         delete an image no open finding needs: a team keeps 50 GB of images
  image pull IMAGE|FINDING [-o FILE]     a pushed image back as a tar (a finding's: the one it was found on), to build its fix from
  check IMAGE TEST                       run TEST once on IMAGE, with no faults (hunts of IMAGE wait for one that passed)
  check, hunt: -command JSON             what runs instead of verify.sh ({"argv"?: [..], "script"?, "env"?, "cwd"?}: argv, a script or both; exit 0 passes)
  check, hunt: -group                    TEST is a group of tests, in the runner's own filter (go -run 'A|B', NUnit --filter
                                         Class, pytest -k, cargo test module::); each failing test is its own finding
  hunt: -fault-plan JSON                 {"schedules"?: [...], "window"?: {"from_ms", "to_ms"} | "phase"?: NAME}
  hunt: -stop-at-first                   end at the first failing schedule (then confirm and shrink it), not at the budget
  hunt: -full                            search the whole budget (an image's first hunt stops at its first failure by default)
  share FINDING [-job FIXCHECK] [-cause TEXT] [-patch FILE] | -list | -revoke R   a read-only, no-login report of a
                                         finding, its fix check, cause and diff
  caps [-daily 25] [-per-job 10]         the team's spend caps in dollars: a UTC day's, one job's (0: none)
  check, hunt, replay, fixcheck: -memory MiB   guest RAM per VM, 2048 to 32768 (default 4096)
  check, hunt, replay, fixcheck: -vcpus N     vCPUs per VM: 1, 2 or 4 (default 2; a finding's jobs: its own)
  feedback "TEXT" [-job JOB] [-finding FINDING] [-file PATH]   with the job, finding or a text file it is about;
                                         feedback list: yours, with our replies
  a submit: -name NAME                   the job's name (default "<kind> <short test> #<n>")
  a submit: -hypo H [-as NAME]           the hypothesis it tests (fplus dst hypo): attached once queued
  replay, fixcheck, debug, causality: -job JOB   the finding's find to run as (default its first)
  image push -commit C -label L          the commit it was built from (default HEAD with -build, else image label); a note kept with the image
  jobs, findings: -label L               only those of images pushed with this label
  debug FINDING -at 45.9s[,failure-2s] [-in SVC] [-file PATH]... [-job JOB] -- CMD...
                                         run CMD at moments of the finding's run, each on a fresh branch; waits, prints
                                         each moment's output, writes the files to JOB-files.tar.gz. Moments: a guest
                                         time, failure[-10s], fault:N[+100ms], stop:N, end
  debug FINDING -probe 'FILE:LINE EXPR...' [-probe ...] [-probe-bin /path/in/guest]
                                         zero-time DWARF probes during the finding's run (unperturbed fp verified)
  causality FINDING [-points 12] [-runs 12] [-simulation-hours N]   the failure's probability over guest time
  brief FINDING                          the bug brief: the failure, its faults, the decisive moment, and how to write a
                                         test aimed at it that fails before the fix and passes after
  triage [-on | -off]                    the automatic triage of new findings (default on; about one replay each)
  logs JOB [-all] [-o FILE]              print a job's console log to stdout (last 200 lines; -all for full; -o FILE for tar.gz)
  stop JOB | stop -test TEST [-yes]      stop a job, or every waiting or running job of a test
  coverage                               each test's state: reproduced, fix verified, searched, never hunted
  close FINDING [-note "why"]            close a finding: dealt with, or not to be (findings lists it again with -all)
  finding reopen FINDING -note "why"     open it again: its fix checks that said fixed no longer stand
  finding delete FINDING                 delete it: here at once, and its evidence on our hosts and in our archive
  upstream draft FINDING [-patch FILE] [-fixcheck JOB] [-ci TEXT] [-kind pr|issue|comment]   a pull request (with
                                         -patch), issue or comment for the project, drafted from the finding's evidence
  upstream show|edit FINDING [-edit | -set body=@FILE]   show or edit the draft; upstream sent FINDING -url URL:
                                         where it went (f+ then follows it on GitHub until it is merged or closed)
  token [create] [-name ci] [-days 90] [-team T] | -list | -revoke NAME   mint, list, or revoke DST tokens
  team list                              the teams you are in (then -team NAME after a command)
  team use NAME | -none                  the team fplus dst targets without -team, for this sign-in
  team close [-confirm TEAM] [-delete-now] | reopen  delete DST data after 30 days (reopen undoes it before), or now; the team's admin, signed in (fplus login), not a DST token
  team create NAME [-own-credit-only]    a team of yours, for a CI bot or an agent: then fplus dst token -team NAME
  -tenant NAME picks the sign-in; -team T a team of it (default the sign-in's own); both work before or after the command
  ci-workflow -name NAME                 the workflow's name (default dst)
  scan OWNER/REPO [-days 14] [-workflow NAME] [-team TEAM] [-max-runs 400] [-max-requests 1500] [-enough 40] [-dir DIR]   span, workflow, team, cost caps, where it is kept
  ask "QUESTION" [-agent setup|strategy|triage|expert]   (beta) ask our agents about this team's jobs and findings;
                                         agents lists them, agents forget NAME
  skills install [-dir .claude/skills]   the DST skill set, fplus-dst, for your own agent (the text our agents follow)
  codemode [-team T] [-new-token]        (beta) connect your agent to code mode (exfun.app/codemode.md)
  codemode -share APP [-days 7] [-label L] | -shares APP | -share APP -unshare SHARE   a read-only, revocable link to one app
  hypo start|next|done|add|list|show|heartbeat|attach|update|close|dup|release   a swarm's shared list of what could
                                         go wrong, rooted in source lines, and the tasks that build its images (fplus
                                         dst hypo help); modules [add|done]: the module map`

// takesFinding is the commands whose first argument is a FINDING; fullFindingID a finding's whole ID.
var takesFinding = map[string]bool{"replay": true, "fixcheck": true, "causality": true, "brief": true, "debug": true, "finding": true, "finding reopen": true, "finding delete": true, "close": true, "share": true, "upstream draft": true, "upstream show": true, "upstream edit": true, "upstream sent": true}
var fullFindingID = regexp.MustCompile(`^fnd_[0-9a-f]{20}$`)

func dstCmd(ctx context.Context, client *api.Client, args []string, out io.Writer, configs ...*fplusconfig.Config) error {
	var cfg *fplusconfig.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	if len(args) == 0 {
		return errors.New(dstUsage)
	}
	cmd := args[0]
	// Offline repo scaffold: dstinit.go.
	if cmd == "init" {
		return dstInit(out, args[1:])
	}
	// Hypotheses and the module map: dsthypo.go.
	if cmd == "hypo" || cmd == "modules" {
		return dstHypoCmd(ctx, client, args, out)
	}
	// Code mode (beta): codemode.go, its own flags.
	if cmd == "codemode" {
		return dstCodemodeCmd(ctx, client, args[1:], out)
	}
	// Installed DST skills older than ours: say so, on a terminal, once a day.
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 && cmd != "skills" {
		if note := staleSkills(ctx, client.Server(), ".claude/skills", time.Now()); note != "" {
			_, _ = fmt.Fprintln(os.Stderr, "fplus: "+note)
		}
	}
	if cmd == "image" {
		if len(args) < 2 || isHelpArg(args[1]) {
			return errors.New(imageUsage)
		}
		if args[1] != "push" && args[1] != "rm" && args[1] != "pull" {
			return fmt.Errorf("unknown command %q\n%s", "image "+args[1], imageUsage)
		}
		cmd, args = "image "+args[1], args[1:]
	}
	if cmd == "team" {
		if len(args) < 2 || isHelpArg(args[1]) {
			return errors.New(teamUsage)
		}
		if args[1] != "create" && args[1] != "list" && args[1] != "use" && args[1] != "close" && args[1] != "reopen" {
			return fmt.Errorf("unknown command %q\n%s", "team "+args[1], teamUsage)
		}
		if args[1] == "use" && len(args) == 3 && args[2] == "-none" {
			args = append(args[:2], "--", args[2])
		}
		cmd, args = "team "+args[1], args[1:]
	}
	if cmd == "finding" && len(args) > 1 && (args[1] == "reopen" || args[1] == "delete") {
		cmd, args = "finding "+args[1], args[1:]
	}
	if cmd == "feedback" && len(args) > 1 && args[1] == "list" {
		cmd, args = "feedback list", args[1:]
	}
	if cmd == "upstream" {
		if len(args) < 2 || isHelpArg(args[1]) {
			return errors.New(upstreamUsage)
		}
		if !slices.Contains([]string{"draft", "show", "edit", "sent"}, args[1]) {
			return fmt.Errorf("unknown command %q\n%s", "upstream "+args[1], upstreamUsage)
		}
		cmd, args = "upstream "+args[1], args[1:]
	}
	if cmd == "agents" && len(args) > 1 && args[1] == "forget" {
		cmd, args = "agents forget", args[1:]
	}
	if cmd == "skills" {
		if len(args) < 2 || isHelpArg(args[1]) {
			return errors.New(skillsUsage)
		}
		if args[1] != "install" {
			return fmt.Errorf("unknown command %q\n%s", "skills "+args[1], skillsUsage)
		}
		cmd, args = "skills install", args[1:]
	}
	if cmd == "token" && len(args) > 1 && args[1] == "create" {
		args = append(args[:1], args[2:]...)
	}
	// debug: what follows -- is the command to run at each moment, as it is
	// (shell words, quoted back), so its own flags are not fplus's.
	var debugCmd []string
	if cmd == "debug" {
		for i, a := range args {
			if a == "--" {
				args, debugCmd = args[:i], args[i+1:]
				break
			}
		}
	}
	// An unknown command says so before its flags are read (and never exits 0 on --help).
	if _, ok := dstArgs[cmd]; !ok && cmd != "image push" && cmd != "stop" && cmd != "share" {
		return dstUnknownCmd(cmd)
	}
	fs := flag.NewFlagSet("dst "+cmd, flag.ContinueOnError)
	// -h shows the flags this command takes, not every command's: a flag's
	// help names its commands first ("check, hunt: …"), and one naming none
	// is everyone's.
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage of dst %s:\n", cmd)
		if cmd == "token" {
			_, _ = fmt.Fprintln(w, tokenUsage)
		}
		fs.VisitAll(func(f *flag.Flag) {
			if flagFor(f.Usage, cmd) {
				name, usage := flag.UnquoteUsage(f)
				_, _ = fmt.Fprintf(w, "  -%s %s\n    \t%s\n", f.Name, name, usage)
			}
		})
	}
	asJSON := fs.Bool("json", false, "print the API's answer as it came")
	since := fs.String("since", "", "jobs, findings, report: 7d, 2h, 30m, or an ISO time")
	wait := fs.Bool("wait", false, "status: wait until the job ends")
	watch := fs.Bool("watch", false, "status: alias of -wait with live progress display")
	md := fs.Bool("md", false, "status: a done job's triage report, in markdown: the job, its properties, and each finding's rate, schedule, failure, triage and the commands that go on from it")
	faults := fs.String("faults", "", "hunt: kinds of fault added to the timing search, which always runs: some of network, disk, process (pauses), thread, timer, clock (the last three are the timing search; load isn't live yet)")
	budget := fs.Duration("budget", 0, "hunt, fixcheck, replay -image: minutes of search, 5m to 240m (default 60m a hunt, 20m a fixcheck or replay on another image)")
	format := fs.String("format", "md", "report: md, csv or json")
	build := fs.Bool("build", false, "image push, fixcheck: build .fplus/environment/ here, for linux/amd64, from the tracked files (as they are now, uncommitted changes too) and submodules; fixcheck then checks the fix on that image")
	check := fs.String("check", "", "image push -build: run this test once here, under f+'s limits, before pushing")
	commit := fs.String("commit", "", "image push: the commit it was built from, its whole ID (40 hex digits; a short one is resolved with git, in a checkout that has it); default: HEAD for -build, else the image's org.opencontainers.image.revision label (or none)")
	from := fs.String("from", "", "image push: a local image, docker:TAG or podman:TAG")
	goPkg := fs.String("go", "", "image push: cross-compile Go tests (PKG or ./...) into a linux/amd64 image without Docker")
	binPath := fs.String("bin", "", "image push: pack a linux/amd64 ELF binary into a linux/amd64 image without Docker")
	label := fs.String("label", "", "codemode -share: a note on the share; image push: a note kept with the image (the repository's name, the fix, a config), up to 200 characters; jobs, findings: only those of images pushed with this label")
	planJSON := fs.String("fault-plan", "", `hunt: {"schedules"?: ["<schedule> | run <…>"], "window"?: {"from_ms", "to_ms"} | "phase"?: "<name>"}`)
	hypo := fs.String("hypo", "", "check, hunt, replay, fixcheck, causality: the hypothesis this job tests (H12 or hyp_…), attached to it once queued")
	hypoAs := fs.String("as", os.Getenv("FPLUS_AGENT"), "check, hunt, replay, fixcheck, causality: with -hypo, this agent's name (default $FPLUS_AGENT)")
	tokenName := fs.String("name", "", "check, hunt, replay, fixcheck, debug, causality: the job's name (default \"<kind> <short test> #<n>\"); token: its name (default ci); ci-workflow: the workflow's name (default dst)")
	ciTest := fs.String("test", "", "ci-workflow: the test to check and hunt, as verify.sh takes it (default TEST); stop: every waiting or running job of this test, by its exact full ID (asks for -yes past one job of your own)")
	tokenDays := fs.Int("days", 90, "token: days it lasts, 1 to 365; codemode -share: days the link lasts, at most 30 (default 7)")
	tokenList := fs.Bool("list", false, "token: list the team's DST tokens; share: list the team's shared reports")
	revoke := fs.String("revoke", "", "token: revoke the token of this name; share: revoke the report of this ID")
	teamFlag := fs.String("team", "", "a team of yours other than this machine's (one just made with team create)")
	closeConfirm := fs.String("confirm", "", "team close: the team's exact name, to confirm deleting its DST data")
	closeNow := fs.Bool("delete-now", false, "team close: delete live DST data immediately instead of after 30 days (requires fplus login)")
	ownOnly := fs.Bool("own-credit-only", false, "team create: its jobs spend only its own credit, never your welcome credit (for good)")
	logsTo := fs.String("o", "", "logs: write the full tar.gz archive to FILE instead of printing to stdout; image pull: the tar to write (default IMAGE.tar); debug: the files tar to write (default JOB-files.tar.gz)")
	logsAll := fs.Bool("all", false, "logs: print the full console log instead of the last 200 lines; findings: closed findings too")
	agentName := fs.String("agent", "", "ask: the agent to ask (triage, strategy, expert, setup); default the one its words suit")
	capDaily := fs.Float64("daily", 0, "caps: the most the team may spend and hold in a UTC day, in dollars (0: no cap)")
	capJob := fs.Float64("per-job", 0, "caps: the most one job may hold, in dollars (0: no cap)")
	skillsDir := fs.String("dir", ".claude/skills", "skills install: where to write them")
	schedule := fs.String("schedule", "", "replay: the schedule to replay: found (the one the finding was found with) or a schedule line with '| run' (default: its smallest failing schedule)")
	image := fs.String("image", "", "replay: re-confirm the finding on this image (img_…, one the team pushed) instead of its own: a search of nearby schedules there, as a fix check runs, with no fix claimed (default 20m, -budget to change)")
	control := fs.String("job", "", "replay, fixcheck, debug, causality, feedback, share: the find of the finding to run as (a job fplus dst finding lists; default its first), the fixcheck job to share, or the job feedback is about")
	points := fs.Int("points", 0, "causality: the curve's points before its refinement round, 2 to 64 (default 12)")
	runs := fs.Int("runs", 0, "causality: the most probes a point runs, 6 to 40 (default 12; a point stops at 0/6 or 6/6)")
	simHours := fs.Float64("simulation-hours", 0, "causality: the most it may use, in simulation-hours, at most 25 (default: sized from the finding's test length, at least 1)")
	tier := fs.String("tier", "live", "check, hunt, replay, fixcheck, debug, causality: live (default, $0.30 a simulation-hour: priority spot capacity with on-demand fallback), batch ($0.25: spot only, may wait or be interrupted and resumes from its progress; for agents running unattended) or on-demand ($0.60: never preempted)")
	vcpus := fs.Int("vcpus", 0, "check, hunt, replay, fixcheck: vCPUs per VM, 1, 2 or 4 (default 2; a finding's jobs: its own)")
	memory := fs.Int("memory", 0, "check, hunt, replay, fixcheck: guest RAM per VM in MiB, 2048 to 32768 (default 4096); above 10 GiB a simulation-hour costs more, in proportion")
	at := fs.String("at", "", "debug: moments of the finding's run, comma-separated: 45.9s, 46000ms, failure, failure-10s, fault:3+100ms, stop:7650, end")
	in := fs.String("in", "", "debug: the service whose network namespace the command runs in (default the guest's own)")
	var debugFiles stringList
	fs.Var(&debugFiles, "file", "debug: a file to bring back from each moment, read after the command (absolute; repeat for more); feedback: a text file to attach")
	var debugProbes stringList
	fs.Var(&debugProbes, "probe", "debug: zero-time DWARF probe '[PROG:]FILE:LINE EXPR...' (1 to 3; repeat for more; requires no -at)")
	probeBin := fs.String("probe-bin", "", "debug: absolute path to the binary in the guest to probe (optional, with -probe)")
	fbKind := fs.String("kind", "", "feedback: bug, missing, docs, ux or wish (default wish); upstream draft: pr, issue or comment (default pr with -patch, else issue)")
	fbFinding := fs.String("finding", "", "feedback: the finding it is about")
	upFixcheck := fs.String("fixcheck", "", "upstream draft: the fixcheck the draft cites (default the one that fixed the finding, else its newest)")
	upPatch := fs.String("patch", "", "upstream draft, fixcheck, share: the fix's diff, a file (fixcheck's default: this checkout against the commit the finding's image was built from, without the recipe, gitignored files or build output, listed before it is sent; fixcheck refuses with no diff; share: attaches it to the page and, on a fixcheck that read Fixed, not verified for want of a diff, sends it for review)")
	proof := fs.Bool("proof", false, "fixcheck: make the fix's proof link at once (a read-only, no-login report that fills in when the fix check ends: the failure, where it is decided, the cause, the diff, the verdict), to paste into the pull request")
	note := fs.String("note", "", "finding reopen: why the finding is open again (a fix check that ran another command, a fix reverted); close: why it is closed (a duplicate, fixed, not a bug)")
	cause := fs.String("cause", "", "fixcheck -proof, share: the cause and the fix in a few sentences, shown on the proof link")
	upCI := fs.String("ci", "", "upstream draft: how often it fails in CI, in words (\"340 flaky jobs in 30 days\")")
	upEdit := fs.Bool("edit", false, "upstream edit: edit the title and body in $EDITOR")
	upURL := fs.String("url", "", "upstream sent: the GitHub pull request, issue or comment it went to")
	var upSet stringList
	fs.Var(&upSet, "set", "upstream edit: FIELD=TEXT or FIELD=@FILE, for title, body, kind or patch (repeat for more)")
	triageOn := fs.Bool("on", false, "triage: turn the automatic triage of new findings on")
	triageOff := fs.Bool("off", false, "triage: turn it off")
	allFaults := fs.Bool("all-faults", false, "hunt: every fault kind on (f+'s own teams only, while f+ measures the default mix)")
	stopAtFirst := fs.Bool("stop-at-first", false, "hunt: end at the first failing schedule (then confirm and shrink it), not at the budget (an image's first hunt does by default)")
	fullHunt := fs.Bool("full", false, "hunt: search the whole budget, even on an image's first hunt (which stops at its first failure by default)")
	group := fs.Bool("group", false, "check, hunt: TEST is a group of tests (the runner's own filter); each test that fails is its own finding")
	yes := fs.Bool("yes", false, "stop: stop a hunt that has seen failures (it files none); stop -test: stop them all, even more than one job or another's")
	cmdJSON := fs.String("command", "", `check, hunt: what runs instead of the image's verify.sh, as JSON: {"argv"?: [..], "script"?: "..", "env"?: {..}, "cwd"?: "/.."} (argv, a script or both); TEST may then be left out`)
	// Flags go anywhere, before or after the arguments, stopping at "--".
	rest, err := ParseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	// A flag whose help does not name the command is refused, never dropped (the same rule -h lists flags by) (check -faults ran
	// with none, hunt -image hunted the other image, replay -budget searched for the default).
	var unused []string
	fs.Visit(func(f *flag.Flag) {
		if !flagFor(f.Usage, cmd) || cmd == "replay" && f.Name == "budget" && *image == "" {
			unused = append(unused, "-"+f.Name)
		}
	})
	if len(unused) > 0 {
		why := ""
		if cmd == "replay" && slices.Contains(unused, "-budget") {
			why = " (-budget goes with -image: a replay of the finding's own schedule has no budget)"
		}
		return fmt.Errorf("fplus dst %s takes no %s%s: fplus dst %s -h lists its flags", cmd, strings.Join(unused, ", "), why, cmd)
	}
	var command json.RawMessage
	if *cmdJSON != "" {
		if !json.Valid([]byte(*cmdJSON)) {
			return errors.New(`-command is JSON: {"argv": ["go", "test", "-run", "^TestX$", "./pkg"]}`)
		}
		command = json.RawMessage(*cmdJSON)
		if (cmd == "check" || cmd == "hunt") && len(rest) == 1 {
			rest = append(rest, "") // the command is its own label
		}
	}
	need := dstArgs
	// fixcheck FINDING -build takes no IMAGE: its fix is built here.
	builtFix := cmd == "fixcheck" && *build && len(rest) == 1
	if n, ok := need[cmd]; (ok && len(rest) != n && !builtFix) || (!ok && cmd != "image push" && cmd != "stop" && cmd != "codemode" && cmd != "share") {
		return dstArgError(cmd)
	}
	if len(rest) > 0 && strings.TrimSpace(rest[0]) == "" && cmd != "image push" {
		return dstArgError(cmd)
	}
	if cmd == "fixcheck" && !*build && len(rest) == 2 && strings.TrimSpace(rest[1]) == "" {
		return dstArgError(cmd)
	}
	if *teamFlag != "" {
		client = client.ForTeam(*teamFlag)
	} else if takesFinding[cmd] && len(rest) > 0 && fullFindingID.MatchString(rest[0]) {
		// A finding is in the team that found it: by its whole ID, f+ says which (any of the caller's), so -team
		// needn't be guessed.
		if team, err := client.DstFindingTeam(ctx, rest[0]); err == nil && team != "" && team != client.Tenant() {
			_, _ = fmt.Fprintf(os.Stderr, "fplus: %s is in team %s\n", rest[0], team)
			client = client.ForTeam(team)
		}
	}
	q := func(path string) string {
		v := url.Values{}
		if *since != "" {
			v.Set("since", *since)
		}
		if *label != "" {
			v.Set("label", *label)
		}
		if len(v) > 0 {
			return path + "?" + v.Encode()
		}
		return path
	}
	// With -json, a refusal is JSON too: the API's {error}, and its status
	// (not while -wait tries a failed poll again).
	retrying := false
	call := func(method, path string, in any) (json.RawMessage, error) {
		raw, err := client.Dst(ctx, method, path, in)
		if err != nil && *asJSON && !retrying {
			// The API's {error} and status; or, if it never answered, why.
			e := map[string]any{"error": err.Error()}
			var se *api.StatusError
			if errors.As(err, &se) {
				e = map[string]any{"error": se.Message, "status": se.Status}
			}
			b, _ := json.Marshal(e)
			_, _ = fmt.Fprintln(out, string(b))
		}
		return raw, err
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
	job := func(m map[string]any) {
		// Its name first (what people call it), then the ID it's keyed by.
		line := fmt.Sprintf("%v  %v  %v", m["job"], m["kind"], m["state"])
		if n, _ := m["name"].(string); n != "" {
			line = fmt.Sprintf("%s (%v)  %v", n, m["job"], m["state"])
		}
		for _, k := range []string{"says", "outcome", "verdict", "reason", "hint", "isolation", "test", "image", "faults", "memory_mib", "live"} {
			if v, ok := m[k]; ok && v != nil && v != "" {
				label := k
				if k == "live" {
					label = "detail"
				}
				line += fmt.Sprintf("  %s: %v", label, v)
			}
		}
		// Warnings lead, each on its own line. Without them, a hunt still warns if the quiet period dropped most faults.
		if warnings := asStrings(m["warnings"]); len(warnings) > 0 {
			for _, w := range warnings {
				_, _ = fmt.Fprintf(out, "WARNING: %s\n", w)
			}
		} else if q, ok := m["quiet_dropped"].(map[string]any); ok && q["warn"] == true {
			note, _ := q["note"].(string)
			if note == "" {
				note = fmt.Sprintf("%v of %v planned faults were dropped: they fell after the test ended", q["dropped"], q["planned"])
			}
			line = "WARNING: " + note + quietFix(q) + "\n" + line
		}
		// A fix check the per-job cap bound: what a full verdict needs, and how a person raises the cap.
		if n, ok := m["needs"].(map[string]any); ok {
			line += fmt.Sprintf("  needs: %v simulation-hours ($%v) for a 95 %% verdict; this check could spend %v (about %v %% confidence): %v", n["simulation_hours"], n["usd"], n["could_spend_simulation_hours"], n["confidence_at_cap"], n["raise"])
		}
		if mu, ok := m["metered_usd"]; ok && mu != nil {
			line += fmt.Sprintf("  cost: metered $%v, not charged", mu)
		} else if c, ok := m["cost_usd"]; ok {
			line += fmt.Sprintf("  cost: $%v", c)
		}
		if reasons, ok := m["verdict_reasons"].([]any); ok && len(reasons) > 0 {
			var texts []string
			for _, reason := range reasons {
				if t, ok := reason.(string); ok {
					texts = append(texts, t)
				}
			}
			line += "  WHY: " + strings.Join(texts, "; ")
		}
		line += exercisedLine(m)
		line += planUsedLine(m)
		line += firstFailureLine(m)
		// A group fixcheck's other tests that failed nearby: listed apart, never this finding's verdict.
		if ot := asList(m["other_tests_failed"]); len(ot) > 0 {
			var names []string
			for _, x := range ot {
				if t, _ := x["test"].(string); t != "" && !slices.Contains(names, t) {
					names = append(names, t)
				}
			}
			line += fmt.Sprintf("  OTHER TESTS of the group failed nearby (each its own finding, not this verdict): %s", strings.Join(names, ", "))
		}
		if nr, ok := m["faults_not_run"].([]any); ok && len(nr) > 0 {
			// A services hunt partitions its services itself (services_landed): network ran there, whatever the
			// engine's own arms say (T6: "NOT RUN: [network]" beside partitions landed on every service).
			if partitionsLanded(m["services_landed"]) {
				nr = slices.DeleteFunc(slices.Clone(nr), func(x any) bool { return x == "network" })
			}
			if len(nr) > 0 {
				line += fmt.Sprintf("  NOT RUN: %v (the machines had no such fault; the search ran without it)", nr)
			}
		}
		if g, ok := m["guest"].(map[string]any); ok {
			line += fmt.Sprintf("  guest: %v VM(s) × %v vCPUs, %.0f GiB", g["vms"], g["vcpus_per_vm"], num(g["memory_mib"])/1024)
		}
		if r, _ := m["fp_reason"].(string); r != "" {
			line += "  fingerprint differs: " + r
		}
		if r, _ := m["set_reference"].(string); r != "" {
			line += "  " + r
		}
		if r, _ := m["fingerprint_compared"].(string); r != "" {
			line += "  fingerprint " + r
		}
		if mu, ok := m["memory"].(map[string]any); ok && mu["touched_mib"] != nil {
			line += fmt.Sprintf("  memory: needs %.1f GB (touched)", num(mu["touched_mib"])/1024)
			if mu["resident_mib"] != nil {
				line += fmt.Sprintf(", holds %.1f GB after zero-dropping", num(mu["resident_mib"])/1024)
			}
		}
		line += servicesLine(m)
		if mt, ok := m["meter"].(map[string]any); ok {
			if r, ok := mt["refunded"].(map[string]any); ok && num(r["seconds"]) > 0 {
				line += fmt.Sprintf("  refunded: %v s (host memory overbooking)", r["seconds"])
			}
		}
		if f, ok := m["findings"].([]any); ok && len(f) > 0 {
			line += fmt.Sprintf("  findings: %v (fplus dst finding ID)", f)
		}
		_, _ = fmt.Fprintln(out, line)
	}
	finding := func(m map[string]any) {
		line := fmt.Sprintf("%v  %v  %v", m["finding"], m["status"], m["test"])
		if n, _ := m["name"].(string); n != "" {
			line = fmt.Sprintf("%s (%v)  %v  %v", n, m["finding"], m["status"], m["test"])
		}
		for _, k := range []string{"error", "image", "job"} {
			if v, ok := m[k]; ok && v != nil && v != "" {
				if k == "error" {
					if s, ok := v.(string); ok {
						v = joinTestifyError(s, explanationLog(m))
					}
				}
				line += fmt.Sprintf("  %s: %v", k, v)
			}
		}
		if t, ok := m["tests_failed"].([]any); ok && len(t) > 0 {
			line += fmt.Sprintf("  tests failed: %v", strings.Trim(fmt.Sprint(t), "[]"))
		}
		if w, _ := m["closed_why"].(string); w != "" {
			line += "  closed: " + w
		}
		if l, _ := m["label"].(string); l != "" {
			line += fmt.Sprintf("  [%s]", l)
			if n, _ := m["note"].(string); n != "" {
				line += ": " + n
			}
		}
		if h, ok := m["harness_suspect"].([]any); ok && len(h) > 0 {
			line += fmt.Sprintf("  [harness suspect: %s]", strings.Trim(fmt.Sprint(h), "[]"))
		}
		_, _ = fmt.Fprintln(out, line)
	}
	// explain prints each fault of a finding's smallest schedule in words,
	// under the raw schedule.
	explain := func(m map[string]any) {
		for _, f := range faultsInWords(m["explanation"]) {
			_, _ = fmt.Fprintf(out, "    %s\n", f)
		}
	}
	var started map[string]any // the job startJob submitted, as the API answered
	startJob := func(in map[string]any) error {
		if *tokenName != "" {
			in["name"] = *tokenName
		}
		if *tier != "" {
			in["tier"] = *tier
		}
		if *hypo != "" {
			in["hypothesis"] = *hypo
			if *hypoAs != "" {
				in["agent"] = *hypoAs
			}
		}
		if *planJSON != "" {
			if !json.Valid([]byte(*planJSON)) {
				return errors.New(`-fault-plan is JSON: {"schedules": ["stx=1200000:800 | run P=workload/raft@3~100:250"]}`)
			}
			in["fault_plan"] = json.RawMessage(*planJSON)
		}
		if command != nil {
			in["command"] = command
		}
		if *memory != 0 {
			in["memory_mib"] = *memory
		}
		if *vcpus != 0 {
			in["vcpus"] = *vcpus
		}
		if *allFaults {
			in["all_faults"] = true
		}
		if *stopAtFirst {
			in["stop_at_first"] = true
		}
		if *group {
			in["group"] = true
		}
		if t, ok := in["test"]; ok && t == "" {
			delete(in, "test")
		}
		raw, err := call(http.MethodPost, "/jobs", in)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(raw, &started)
		return show(raw, func(m map[string]any) {
			job(m)
			if c, ok := m["budget_cut"].(string); ok {
				_, _ = fmt.Fprintf(out, "Budget %s.\n", c)
			}
			if n, ok := m["budget_note"].(string); ok {
				_, _ = fmt.Fprintf(out, "Budget %s.\n", n)
			}
			if p, ok := m["plan"].(map[string]any); ok && p["test_s"] != nil {
				_, _ = fmt.Fprintf(out, "Sized from its test's %v s: about %v simulation-hours (budget %v).\n", p["test_s"], p["estimate_simulation_hours"], p["budget_simulation_hours"])
			}
			if h, ok := m["hypothesis"].(string); ok {
				_, _ = fmt.Fprintf(out, "Attached to %s (now %v).\n", h, m["hypothesis_status"])
			}
			tierStr, _ := m["tier"].(string)
			tierPart := ""
			if tierStr != "" {
				tierPart = " " + tierStr
			}
			usdEst := ""
			if maxH := num(m["max_simulation_hours"]); maxH > 0 {
				if rate := tierPricePerSimHour(m); rate > 0 {
					est := maxH * rate
					if est >= 0.01 {
						est = math.Round(est*100) / 100
					}
					usdEst = fmt.Sprintf(" (~%s)", money(est))
				}
			}
			_, _ = fmt.Fprintf(out, "It may use up to %s%s simulation-hours%s (held now; charged what it uses). Follow it: %s status %v -wait\n", short2(num(m["max_simulation_hours"])), tierPart, usdEst, dstCmdPrefix(*teamFlag), m["job"])
			if line := capsLine(m["caps"]); line != "" {
				_, _ = fmt.Fprintln(out, line)
			}
		})
	}
	// pushImage builds the recipe here (doBuild, running checkTest once first) or reads the image from file or
	// -from, sends what f+ lacks of it, and records it: the API's answer, its size and the commit it names.
	dirty := false // the last -build had uncommitted changes
	pushImage := func(file string, doBuild bool, checkTest string) (json.RawMessage, int64, string, bool, error) {
		if doBuild {
			// The repository's services.yaml, checked before a build.
			if err := checkServices(ctx, true, ""); err != nil {
				return nil, 0, "", false, err
			}
			tag, err := buildRecipe(ctx)
			if err != nil {
				return nil, 0, "", false, err
			}
			if checkTest != "" {
				warn, err := checkLocally(ctx, tag, checkTest)
				if err != nil {
					return nil, 0, "", false, err
				}
				if warn != "" {
					fmt.Fprintln(os.Stderr, warn)
				}
			}
			*from = "docker:" + tag
			// Built from the working tree: a change not committed is in the image but not in its commit, so the
			// image's label says so (two pushes of one HEAD, before and after a fix, are told apart).
			if st, err := exec.CommandContext(ctx, "git", "status", "--porcelain", "--untracked-files=no").Output(); err == nil && len(bytes.TrimSpace(st)) > 0 {
				dirty = true
				if note := " (HEAD plus uncommitted changes)"; !strings.Contains(*label, "uncommitted") {
					*label = strings.TrimSpace((*label)[:min(len(*label), 200-len(note))] + note)
				}
			}
		} else if checkTest != "" {
			return nil, 0, "", false, errors.New("-check runs with -build")
		} else if err := checkServices(ctx, false, *from); err != nil {
			return nil, 0, "", false, err
		}
		c := *commit
		noCommitWarn := false
		switch {
		case c != "":
		case doBuild:
			// Built here: this checkout's HEAD is its commit (none outside a checkout).
			if _, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output(); err != nil {
				c = "-"
			}
		default:
			// An image built elsewhere: its own commit (its org.opencontainers.image.revision label), never this
			// folder's HEAD, which may be another commit entirely; none without the label.
			c = cmp.Or(imageRevision(ctx, *from), "-")
			if c == "-" {
				noCommitWarn = true
			}
		}
		sha, size, parts, c, hasServices, err := sendImage(ctx, file, *from, c, true, func(sha string) ([]int, error) { return client.DstImageParts(ctx, sha) }, func(ctx context.Context, sha string, n int, b []byte) error {
			return client.PutDstImagePart(ctx, sha, n, b)
		})
		if err != nil {
			return nil, 0, "", false, err
		}
		in := map[string]any{"sha256": sha, "size": size, "parts": parts, "commit": c, "label": *label}
		if hasServices {
			in["services"] = true // its fault plans may kill, cut power and step clocks
		}
		raw, err := call(http.MethodPost, "/images", in)
		if err == nil && noCommitWarn {
			fmt.Fprintln(os.Stderr, "fplus: the image names no commit (no org.opencontainers.image.revision label): pushed without one; give -commit SHA to record it")
		}
		return raw, size, c, hasServices, err
	}
	switch cmd {
	case "share":
		// A read-only, no-login report of a finding and its fixcheck, to paste into a pull request; or the list, or
		// one revoked.
		var raw json.RawMessage
		var err error
		switch {
		case *tokenList && len(rest) == 0:
			raw, err = call(http.MethodGet, "/reports", nil)
		case *revoke != "" && len(rest) == 0:
			raw, err = call(http.MethodDelete, "/reports/"+url.PathEscape(*revoke), nil)
		case len(rest) == 1:
			in := map[string]any{"job": *control, "cause": *cause}
			if *upPatch != "" {
				b, err := os.ReadFile(*upPatch)
				if err != nil {
					return err
				}
				in["patch"] = string(b)
			}
			raw, err = call(http.MethodPost, "/findings/"+url.PathEscape(rest[0])+"/report", in)
		default:
			return errors.New("usage: fplus dst share FINDING [-job FIXCHECK] [-cause TEXT] [-patch FILE] | share -list | share -revoke REPORT")
		}
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			if m["revoked"] == true {
				_, _ = fmt.Fprintf(out, "Revoked %v: its link no longer opens.\n", m["report"])
				return
			}
			rs := asList(m["reports"])
			if m["url"] != nil {
				rs = []map[string]any{m}
				defer func() {
					_, _ = fmt.Fprintf(out, "Anyone with the link may read it, no login needed; revoke it with fplus dst share -revoke %v\n", m["report"])
				}()
			} else if len(rs) == 0 {
				_, _ = fmt.Fprintln(out, "No shared reports.")
			}
			for _, r := range rs {
				_, _ = fmt.Fprintf(out, "%v  finding %v%s  (%v)\n", r["url"], r["finding"], map[bool]string{true: fmt.Sprintf(", fixcheck %v", r["job"])}[r["job"] != nil], r["report"])
			}
			if m["late_diff"] == "sent for review" {
				_, _ = fmt.Fprintf(out, "The diff was sent to the fix check %v: f+ DST reads it for test changes (fplus dst status %v), with no new runs and no charge. It can only lower the verdict, never make it \"Fix verified\": nothing ties a diff sent later to the image that ran. For that, run the fix check again with the diff (-patch FILE, or -build).\n", m["job"], m["job"])
			}
		})
	case "caps":
		in := map[string]any{}
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "daily":
				in["daily_usd"] = capValue(*capDaily)
			case "per-job":
				in["job_usd"] = capValue(*capJob)
			}
		})
		method := http.MethodGet
		if len(in) > 0 {
			method = http.MethodPut
		}
		raw, err := call(method, "/caps", in)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "%s%s\n", capsLine(m), map[bool]string{true: " (the defaults for a new team; set your own with -daily N and -per-job N, 0 for none)"}[m["default"] == true])
		})
	case "image push":
		file, commitOut, cleanup, err := resolveImagePushInput(ctx, rest, *from, *build, *goPkg, *binPath, *check, *commit)
		if err != nil {
			return err
		}
		defer cleanup()
		*commit = commitOut
		raw, size, c, hasServices, err := pushImage(file, *build, *check)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			from := map[bool]string{true: ", built from " + c, false: ""}[c != ""]
			if dirty {
				from += " plus uncommitted changes (labelled so)"
			}
			_, _ = fmt.Fprintf(out, "%v (%d MB)%s: fplus dst check %v TEST\n", m["image"], size>>20, from, m["image"])
			// Whether f+ runs it as services (its services.yaml found at the image's WORKDIR), said, not left to the check.
			if hasServices {
				_, _ = fmt.Fprintf(out, "It carries %s: its jobs start those services and run its workload as the test; hunts may kill, partition and cut power.\n", servicesFile)
			} else {
				_, _ = fmt.Fprintf(out, "No %s in it: its jobs run TEST through verify.sh, as one process tree.\n", servicesFile)
			}
		})
	case "ask":
		// LLM mode (docs/llm-mode.md, beta): our agent answers, calling this
		// team's API as you.
		in := map[string]any{"ask": rest[0]}
		if *agentName != "" {
			in["agent"] = *agentName
		}
		// An ask takes up to the server's 100 s budget: more than calls' 30 s.
		raw, err := client.WithTimeout(150*time.Second).Dst(ctx, http.MethodPost, "/agent", in)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "[%v] %v\n", m["agent"], m["answer"])
			if cited, ok := m["cited"].([]any); ok && len(cited) > 0 {
				_, _ = fmt.Fprintf(out, "\nFrom: %v\n", cited)
			}
			if calls, ok := m["calls"].([]any); ok && len(calls) > 0 {
				_, _ = fmt.Fprintln(out, "\nIt called:")
				for _, c := range calls {
					if c, ok := c.(map[string]any); ok {
						mark := ""
						if c["mutating"] == true {
							mark = "  (changes what runs)"
						}
						_, _ = fmt.Fprintf(out, "  %v %v → %v%s\n", c["method"], c["path"], c["status"], mark)
					}
				}
			}
			_, _ = fmt.Fprintf(out, "cost: $%v (%v)\n", m["cost_usd"], m["provider"])
		})
	case "agents":
		raw, err := call(http.MethodGet, "/agent", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			list, _ := m["agents"].([]any)
			for _, a := range list {
				if a, ok := a.(map[string]any); ok {
					_, _ = fmt.Fprintf(out, "%-9v %v  (asks: %v)\n", a["agent"], a["about"], a["asks"])
					if mem, ok := a["memory"].(string); ok && mem != "" {
						_, _ = fmt.Fprintf(out, "          remembers: %s\n", strings.ReplaceAll(mem, "\n", " / "))
					}
				}
			}
		})
	case "image pull":
		// A pushed image back as a tar: the one a finding was found on, to build its fix FROM (a fixcheck's image is
		// built as the found one was; else the found image's workload binary may be gone from the checkout).
		img := rest[0]
		if strings.HasPrefix(img, "fnd_") || !strings.HasPrefix(img, "img_") && !regexp.MustCompile(`^[0-9a-f]{12,64}$`).MatchString(img) {
			raw, err := call(http.MethodGet, "/findings/"+url.PathEscape(img), nil)
			if err != nil {
				return err
			}
			var f map[string]any
			_ = json.Unmarshal(raw, &f)
			if img, _ = f["image"].(string); img == "" || strings.Contains(img, "@") {
				return fmt.Errorf("%s was found on a public image (%v): pull it from its registry", rest[0], f["image"])
			}
		}
		raw, err := call(http.MethodGet, "/images/"+url.PathEscape(img), nil)
		if err != nil {
			return err
		}
		var im struct {
			Image  string `json:"image"`
			Size   int64  `json:"size"`
			Parts  int    `json:"parts"`
			Commit string `json:"commit"`
		}
		_ = json.Unmarshal(raw, &im)
		// Its ID names the file: only an image ID, never a path the server's answer would make of it.
		if !imageIDRe.MatchString(im.Image) {
			return fmt.Errorf("image pull: the server named the image %q, not an image ID", im.Image)
		}
		to := cmp.Or(*logsTo, im.Image+".tar")
		f, err := os.Create(to)
		if err != nil {
			return err
		}
		for n := 0; n < im.Parts; n++ {
			b, err := client.DstImagePart(ctx, im.Image, n)
			if err == nil {
				_, err = f.Write(b)
			}
			if err != nil {
				_ = f.Close()
				return fmt.Errorf("part %d of %s: %w", n, im.Image, err)
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%s (%d MB%s) in %s: docker load -i %s (or podman load -i), then build the fix FROM it and fplus dst fixcheck FINDING -build, or push it and fplus dst fixcheck FINDING IMAGE\n", im.Image, im.Size>>20, map[bool]string{true: ", commit " + im.Commit, false: ""}[im.Commit != ""], to, to)
		return nil
	case "image rm":
		raw, err := call(http.MethodDelete, "/images/"+url.PathEscape(rest[0]), nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "Deleted %v: %v GB freed.\n", m["image"], m["freed_gb"])
		})
	case "agents forget":
		raw, err := call(http.MethodDelete, "/agent/"+url.PathEscape(rest[0]), nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) { _, _ = fmt.Fprintf(out, "The %v agent forgot this team.\n", m["agent"]) })
	case "skills install":
		return installDstSkills(*skillsDir, client.Server(), out)
	case "feedback":
		in := map[string]any{"text": rest[0], "source": "cli", "context": map[string]any{"fplus_version": versionLine(), "command": "fplus dst " + strings.Join(args, " ")}}
		if *fbKind != "" {
			in["kind"] = *fbKind
		}
		if *control != "" {
			in["job"] = *control
		}
		if *fbFinding != "" {
			in["finding"] = *fbFinding
		}
		if len(debugFiles) > 0 {
			b, err := os.ReadFile(debugFiles[0])
			if err != nil {
				return err
			}
			in["file"] = map[string]any{"name": filepath.Base(debugFiles[0]), "content": string(b)}
		}
		raw, err := call(http.MethodPost, "/feedback", in)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) { _, _ = fmt.Fprintln(out, m["message"]) })
	case "feedback list":
		raw, err := call(http.MethodGet, "/feedback", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			list, _ := m["feedback"].([]any)
			if len(list) == 0 {
				_, _ = fmt.Fprintln(out, "No feedback from this team yet.")
			}
			for _, x := range list {
				f, _ := x.(map[string]any)
				_, _ = fmt.Fprintf(out, "%v  %v  %v  %v\n", f["id"], f["received_at"], f["kind"], f["text"])
				if f["reply"] != nil {
					_, _ = fmt.Fprintf(out, "  our reply (%v): %v\n", f["replied_at"], f["reply"])
				}
			}
		})
	case "check":
		return startJob(map[string]any{"kind": "check", "image": rest[0], "test": rest[1]})
	case "hunt":
		// An image's first hunt stops at its first failure (a first result in minutes, not at the budget); a later one,
		// or -full, searches the whole budget. -stop-at-first and -full say it themselves.
		if *stopAtFirst && *fullHunt {
			return errors.New("fplus dst hunt takes -stop-at-first or -full, not both")
		}
		if !*stopAtFirst && !*fullHunt && firstHunt(call, rest[0]) {
			*stopAtFirst = true
			if !*asJSON {
				_, _ = fmt.Fprintln(out, "This image's first hunt: stopping at the first failure (pass -full to search the whole budget).")
			}
		}
		in := map[string]any{"kind": "hunt", "image": rest[0], "test": rest[1]}
		if *faults != "" {
			in["faults"] = strings.Split(*faults, ",")
		}
		if *budget > 0 {
			in["budget_min"] = int(budget.Minutes())
		}
		return startJob(in)
	case "replay":
		if *image != "" {
			if *schedule != "" {
				return errors.New("replay -image re-confirms by searching nearby schedules on that image; -schedule replays one exact schedule on the finding's own image: use one or the other")
			}
			in := map[string]any{"kind": "fixcheck", "finding": rest[0], "image": *image, "reconfirm": true}
			if *control != "" {
				in["job"] = *control
			}
			if *budget > 0 {
				in["budget_min"] = int(budget.Minutes())
			}
			return startJob(in)
		}
		in := map[string]any{"kind": "replay", "finding": rest[0]}
		if *control != "" {
			in["job"] = *control
		}
		if *schedule != "" {
			in["schedule"] = *schedule
		}
		return startJob(in)
	case "fixcheck":
		// A fix check runs the finding's own command: a fix in -command proves nothing of it (f+ refuses it too).
		if command != nil {
			return fmt.Errorf("fixcheck runs the finding's own command, so -command can't carry the fix: fix it in the checkout and run fplus dst fixcheck %s -build, or fplus dst image push -build, then fplus dst fixcheck %s IMAGE", rest[0], rest[0])
		}
		// FINDING IMAGE, or FINDING -build: the fix built here, pushed, and checked.
		if len(rest) != 2-map[bool]int{true: 1}[*build] {
			return errors.New("usage: fplus dst fixcheck FINDING IMAGE | fplus dst fixcheck FINDING -build [-proof [-cause TEXT] [-patch FILE]]")
		}
		var fixDiff string
		var err error
		harness := false // the checkout changed the test's harness (.fplus/)
		if *upPatch != "" {
			b, err := os.ReadFile(*upPatch)
			if err != nil {
				return err
			}
			fixDiff = string(b)
		} else {
			var base string
			var files, skipped []string
			fixDiff, base, files, skipped, err = workingDiff(ctx, func() string { return findingCommit(call, rest[0], *control) })
			harness = slices.ContainsFunc(skipped, func(f string) bool { return strings.HasPrefix(f, ".fplus/") })
			// What goes to f+, before it is sent: the files in the diff, and what was left out.
			if err == nil && !*asJSON {
				against := "HEAD"
				if base != "" {
					against = base[:min(12, len(base))] + " (the commit the finding's image was built from)"
					if *control != "" {
						against = base[:min(12, len(base))] + " (the commit " + *control + "'s image was built from)"
					}
				}
				_, _ = fmt.Fprintf(out, "The fix's diff, against %s: %s\n", against, cmp.Or(strings.Join(files, ", "), "no files"))
				if len(skipped) > 0 {
					_, _ = fmt.Fprintf(out, "Left out (the recipe, build output): %s\n", strings.Join(skipped, ", "))
				}
				if harness && fixDiff != "" {
					_, _ = fmt.Fprintf(out, "Not verified: %s\n", harnessNote)
				}
			}
			if err != nil {
				return fmt.Errorf("dst fixcheck %s: no diff of the fix: this folder is not a git checkout, so f+ DST cannot review the fix and it could at best read \"Fixed, not verified\". Give the diff with -patch FILE (for example: git diff BASE > fix.diff in the fix's checkout), or run this in the fix's checkout", rest[0])
			}
		}
		// No diff, no review: refused now, not a "Fixed, not verified" 15-60 min later.
		if fixDiff == "" && harness {
			return fmt.Errorf("dst fixcheck %s: the only change is under .fplus/, and %s", rest[0], harnessNote)
		}
		if fixDiff == "" {
			return fmt.Errorf("dst fixcheck %s: no diff of the fix: nothing changed in this checkout since the commit the finding was found on. Give it with -patch FILE (for example: git diff BASE > fix.diff, BASE being the commit the finding was found on)", rest[0])
		}
		img := ""
		if *build {
			if *label == "" {
				*label = "fix of " + rest[0]
			}
			raw, size, _, _, err := pushImage("", true, "")
			if err != nil {
				return err
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			img, _ = m["image"].(string)
			if !*asJSON {
				_, _ = fmt.Fprintf(out, "Pushed the fix as %s (%d MB).\n", img, size>>20)
			}
		} else {
			img = rest[1]
		}
		in := map[string]any{"kind": "fixcheck", "finding": rest[0], "image": img}
		// Above f+'s 256 KB the diff is not sent (the check then can't read "Fix verified") rather than refusing a fix
		// check whose image is already pushed.
		if len(fixDiff) > 256<<10 {
			_, _ = fmt.Fprintf(out, "The fix's diff is %d KB, over the 256 KB f+ takes: sent without it, so the check can't read \"Fix verified\" (give a smaller one with -patch FILE).\n", len(fixDiff)>>10)
			fixDiff = ""
		}
		if fixDiff != "" {
			in["patch"] = fixDiff
		}
		if *control != "" {
			in["job"] = *control
		}
		if *budget > 0 {
			in["budget_min"] = int(budget.Minutes())
		}
		if err := startJob(in); err != nil || !*proof {
			return err
		}
		id, _ := started["job"].(string)
		raw, err := call(http.MethodPost, "/findings/"+url.PathEscape(rest[0])+"/report", map[string]any{"job": id, "cause": *cause, "patch": fixDiff})
		if err != nil {
			return fmt.Errorf("the fix check %s is running, but its proof link wasn't made: %w (fplus dst share %s -job %s, once you can)", id, err, rest[0], id)
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "Proof: %v\n  fills in when the fix check ends (%s status %s -wait); paste it in the pull request. Revoke: fplus dst share -revoke %v\n", m["url"], dstCmdPrefix(*teamFlag), id, m["report"])
			if *cause == "" {
				_, _ = fmt.Fprintln(out, "  It says no cause: add one with fplus dst share "+rest[0]+" -job "+id+" -cause \"…\" (a new link).")
			}
		})
	case "debug":
		script := shellJoin(debugCmd)
		hasMoments := *at != "" || strings.TrimSpace(script) != ""
		hasProbes := len(debugProbes) > 0
		if !hasMoments && !hasProbes {
			return errors.New("debug needs -at MOMENTS and a command (fplus dst debug FINDING -at 45.9s -- ps -T), or -probe 'FILE:LINE EXPR...'")
		}
		if hasMoments && (*at == "" || strings.TrimSpace(script) == "") {
			return errors.New("debug needs -at MOMENTS and a command: fplus dst debug FINDING -at 45.9s -- ps -T")
		}
		if *probeBin != "" && !hasProbes {
			return errors.New("debug: -probe-bin requires -probe")
		}
		req := map[string]any{"kind": "debug", "finding": rest[0]}
		if hasMoments {
			req["at"] = strings.Split(*at, ",")
			req["script"] = script
		}
		if hasProbes {
			req["probes"] = []string(debugProbes)
		}
		if *probeBin != "" {
			req["probe_bin"] = *probeBin
		}
		if *in != "" {
			req["in"] = *in
		}
		if len(debugFiles) > 0 {
			req["files"] = []string(debugFiles)
		}
		if *control != "" {
			req["job"] = *control
		}
		if *tier != "" {
			req["tier"] = *tier
		}
		if *tokenName != "" {
			req["name"] = *tokenName
		}
		raw, err := call(http.MethodPost, "/jobs", req)
		if err != nil {
			return err
		}
		var j map[string]any
		_ = json.Unmarshal(raw, &j)
		id, _ := j["job"].(string)
		if !*asJSON {
			job(j)
		}
		// a debug job is short: wait for it, then its moments
		for failed := 0; ; {
			raw, err = client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(id)+"?wait=20", nil)
			var se *api.StatusError
			if err != nil && failed < 5 && (!errors.As(err, &se) || se.Status >= 500) {
				failed++
				time.Sleep(5 * time.Second)
				continue
			}
			if err != nil {
				return err
			}
			failed = 0
			_ = json.Unmarshal(raw, &j)
			if j["state"] == "done" {
				break
			}
		}
		res, err := call(http.MethodGet, "/jobs/"+url.PathEscape(id)+"/result", nil)
		if err != nil {
			return err
		}
		var r map[string]any
		_ = json.Unmarshal(res, &r)
		if r["files_in_logs"] == true {
			if gz, err := client.DstLogs(ctx, id); err == nil {
				to := cmp.Or(*logsTo, id+"-files.tar.gz")
				if err := os.WriteFile(to, gz, 0o644); err == nil && !*asJSON {
					_, _ = fmt.Fprintf(out, "files: %s (under job-*/files/<n>-<moment>/)\n", to)
				}
			}
		}
		if *asJSON {
			_, err = fmt.Fprintln(out, string(res))
			if err != nil {
				return err
			}
			if r["outcome"] == "perturbed" {
				why, _ := r["reason"].(string)
				return fmt.Errorf("perturbed: %s", sanitizeTerm(cmp.Or(why, "probe run perturbed execution")))
			}
			return nil
		}
		return debugOut(r, out)
	case "triage":
		if *triageOn && *triageOff {
			return errors.New("triage: -on or -off, not both")
		}
		var raw json.RawMessage
		var err error
		if *triageOn || *triageOff {
			raw, err = call(http.MethodPost, "/triage", map[string]any{"on": *triageOn})
		} else {
			raw, err = call(http.MethodGet, "/triage", nil)
		}
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			state := "off: new findings come without a triage"
			if m["triage"] == true {
				state = "on: each new finding is replayed once more for its triage (processes, threads, kernel stacks, sockets, log tails, .fplus/triage/*.sh), attached to the finding"
			}
			_, _ = fmt.Fprintf(out, "triage for team %v is %s\n", m["team"], state)
		})
	case "causality":
		in := map[string]any{"kind": "causality", "finding": rest[0]}
		if *control != "" {
			in["job"] = *control
		}
		if *points != 0 {
			in["points"] = *points
		}
		if *runs != 0 {
			in["runs"] = *runs
		}
		if *simHours != 0 {
			in["budget_simulation_hours"] = *simHours
		}
		return startJob(in)
	case "status":
		// -wait/-watch follows the job over the team's live events until it ends,
		// then shows it as a status does. Where those can't be had, it polls:
		// each poll held by the server up to 20 s (under the client's own
		// timeout), and a poll that fails (a timeout, a deploy's restart)
		// tried again, up to 5 in a row.
		if *md && *asJSON {
			return errors.New("status: -md or -json, not both")
		}
		waiting := *wait || *watch
		quiet := *asJSON || *md // nothing on stdout but the answer
		wp := newWaitPrinter(out)
		// The live events say when the job ends; the poll below still confirms it from the job itself before it returns
		// (-wait returned while the job still ran, on the events' word alone).
		followed := waiting && followJob(ctx, client, rest[0], func(m map[string]any) {
			if !quiet {
				wp.update(m)
			}
		}) == nil
		failed := 0
		for {
			path := "/jobs/" + url.PathEscape(rest[0])
			// Once the events said it ended, the first read is plain; held reads only if it hasn't yet.
			if waiting && !followed {
				path += "?wait=20"
			}
			followed = false
			retrying = waiting && failed < 5
			raw, err := call(http.MethodGet, path, nil)
			retrying = false
			var se *api.StatusError
			if err != nil && waiting && failed < 5 && (!errors.As(err, &se) || se.Status >= 500) {
				failed++
				time.Sleep(5 * time.Second)
				continue
			}
			if err != nil {
				wp.finish()
				return err
			}
			failed = 0
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			if !waiting || m["state"] == "done" {
				wp.finish()
				if *md {
					return statusMD(ctx, client, m, out)
				}
				// -json once done: the job with its result (result-v1, as
				// f+'s machines gave it) in it.
				if *asJSON && m["state"] == "done" {
					if res, err := client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(rest[0])+"/result", nil); err == nil {
						m["result"] = res
						raw, _ = json.Marshal(m)
					}
				}
				if err := show(raw, job); err != nil || *asJSON || m["state"] != "done" {
					return err
				}
				if m["kind"] == "check" || m["kind"] == "hunt" || m["kind"] == "fixcheck" {
					// Its properties, from its result (none: nothing to add).
					var r map[string]any
					if res, err := client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(rest[0])+"/result", nil); err == nil && json.Unmarshal(res, &r) == nil {
						propertiesOut(r, fmt.Sprint(m["job"]), out)
					}
					doctorHint(m, r, out)
					return nil
				}
				if m["kind"] != "causality" {
					doctorHint(m, nil, out)
					return nil
				}
				// A causality that ended: its curve and jumps, in words.
				res, err := call(http.MethodGet, "/jobs/"+url.PathEscape(rest[0])+"/result", nil)
				if err != nil {
					return err
				}
				var r map[string]any
				_ = json.Unmarshal(res, &r)
				for _, l := range causalityInWords(r) {
					_, _ = fmt.Fprintln(out, l)
				}
				return nil
			}
			if !quiet {
				wp.update(m)
			}
		}
	case "logs":
		gz, err := client.DstLogs(ctx, rest[0])
		if err != nil {
			return err
		}
		if *logsTo != "" {
			to := *logsTo
			if err := os.WriteFile(to, gz, 0o644); err != nil {
				return err
			}
			// The whole path: the file lands in this folder, which may not be the one the caller thinks.
			if abs, err := filepath.Abs(to); err == nil {
				to = abs
			}
			_, err = fmt.Fprintf(out, "Wrote %s (%d bytes, gzipped tar; -o FILE to choose). Open with: tar -xzf %s\n", to, len(gz), shellJoin([]string{to}))
			return err
		}
		return printLogsFromTarGz(gz, *logsAll, out)
	case "stop":
		if *ciTest == "" && len(rest) != 1 || *ciTest != "" && len(rest) != 0 {
			return errors.New("usage: fplus dst stop JOB, or fplus dst stop -test TEST [-yes] (every open job of a test, by its full ID)")
		}
		if *ciTest == "" {
			// A running hunt that has seen failures keeps none when stopped (its findings come from the shrink at
			// its budget's end): say so before it is lost, unless -yes.
			if raw, err := call(http.MethodGet, "/jobs/"+url.PathEscape(rest[0]), nil); err == nil && !*yes {
				var j map[string]any
				_ = json.Unmarshal(raw, &j)
				p, _ := j["progress"].(map[string]any)
				if j["kind"] == "hunt" && j["state"] != "done" && num(p["failures"]) > 0 {
					return fmt.Errorf("nothing stopped: %v has seen %.0f failing schedule(s), and a stopped hunt files no finding (they come from its shrink when the budget ends); let it end, or stop it anyway with -yes", rest[0], num(p["failures"]))
				}
			}
			raw, err := call(http.MethodPost, "/jobs/"+url.PathEscape(rest[0])+"/stop", map[string]any{})
			if err != nil {
				return err
			}
			return show(raw, func(m map[string]any) {
				name, _ := m["name"].(string)
				_, _ = fmt.Fprintf(out, "Stopped %s (%v).\n", cmp.Or(name, rest[0]), cmp.Or(m["job"], any(rest[0])))
			})
		}
		// Every open job of the test, by its exact full ID: shown first, and
		// stopped at once only when it is one job of this caller's own.
		raw, err := call(http.MethodGet, "/jobs?since=30d", nil)
		if err != nil {
			return err
		}
		var m struct {
			Jobs []map[string]any `json:"jobs"`
		}
		_ = json.Unmarshal(raw, &m)
		var match []map[string]any
		others := 0
		for _, j := range m.Jobs {
			if j["state"] != "done" && j["test"] == *ciTest {
				match = append(match, j)
				if j["mine"] != true {
					others++
				}
			}
		}
		if len(match) == 0 {
			_, _ = fmt.Fprintf(out, "No waiting or running job of %s (give its full test ID, as fplus dst jobs shows it).\n", *ciTest)
			return nil
		}
		_, _ = fmt.Fprintf(out, "%d waiting or running job(s) of %s:\n", len(match), *ciTest)
		for _, j := range match {
			by := ""
			if j["mine"] != true {
				by = fmt.Sprintf("  (not yours: %v)", j["login"])
			}
			_, _ = fmt.Fprintf(out, "  %v (%v)  %v%s\n", j["name"], j["job"], j["state"], by)
		}
		if (len(match) > 1 || others > 0) && !*yes {
			return fmt.Errorf("nothing stopped: %d job(s), %d not made with your token; stop one with fplus dst stop JOB, or all of these with -yes", len(match), others)
		}
		for _, j := range match {
			if _, err := call(http.MethodPost, "/jobs/"+url.PathEscape(fmt.Sprint(j["job"]))+"/stop", map[string]any{}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Stopped %v (%v).\n", j["name"], j["job"])
		}
		return nil
	case "jobs":
		raw, err := call(http.MethodGet, q("/jobs"), nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			list := asList(m["jobs"])
			if len(list) == 0 {
				_, _ = fmt.Fprintln(out, "No jobs yet.")
				return
			}
			for _, j := range list {
				job(j)
			}
		})
	case "findings":
		raw, err := call(http.MethodGet, q("/findings"), nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			list := asList(m["findings"])
			if len(list) == 0 {
				_, _ = fmt.Fprintln(out, "No findings yet.")
				return
			}
			// Closed findings are dealt with: listed only with -all, and counted.
			closed := 0
			if !*logsAll {
				open := list[:0]
				for _, f := range list {
					if f["status"] == "closed" {
						closed++
					} else {
						open = append(open, f)
					}
				}
				list = open
			}
			if len(list) == 0 {
				_, _ = fmt.Fprintln(out, "No open findings.")
			}
			defer func() {
				if closed > 0 {
					_, _ = fmt.Fprintf(out, "%d closed, not listed (fplus dst findings -all lists them).\n", closed)
				}
			}()
			for _, f := range list {
				finding(f)
				if v, ok := f["minimal_schedule"].(string); ok && v != "" {
					_, _ = fmt.Fprintf(out, "  minimal_schedule: %s\n", v)
				}
				explain(f)
			}
		})
	case "finding delete":
		raw, err := call(http.MethodDelete, "/findings/"+url.PathEscape(rest[0]), nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "Deleted %v: %v.\n", m["deleted"], m["evidence"])
		})
	case "brief":
		raw, err := call(http.MethodGet, "/findings/"+url.PathEscape(rest[0])+"/brief", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "%v (%v)  %v\n", m["name"], m["finding"], m["test"])
			if f, ok := m["failure"].(map[string]any); ok {
				_, _ = fmt.Fprintf(out, "Failure: %v", f["error"])
				if f["location"] != nil {
					_, _ = fmt.Fprintf(out, "  at %v", f["location"])
				}
				_, _ = fmt.Fprintln(out)
			}
			if m["schedule"] != nil {
				_, _ = fmt.Fprintf(out, "Schedule: %v\n", m["schedule"])
			}
			fs, _ := m["faults"].([]any)
			for _, x := range fs {
				if f, ok := x.(map[string]any); ok {
					_, _ = fmt.Fprintf(out, "  fault: %v\n", f["text"])
				}
			}
			if d, ok := m["decisive"].(map[string]any); ok {
				_, _ = fmt.Fprintf(out, "Decisive moment (causality %v): %v\n", d["job"], d["text"])
			}
			if m["mechanism"] != nil {
				_, _ = fmt.Fprintln(out, "Mechanism: see -json (the triage's explanation)")
			}
			_, _ = fmt.Fprintln(out, "Next:")
			steps, _ := m["next"].([]any)
			for i, x := range steps {
				_, _ = fmt.Fprintf(out, "  %d. %v\n", i+1, x)
			}
		})
	case "finding", "close", "finding reopen":
		method, path, in := http.MethodGet, "/findings/"+url.PathEscape(rest[0]), any(nil)
		if cmd == "close" {
			method, path, in = http.MethodPost, path+"/close", map[string]any{"why": strings.TrimSpace(*note)}
		}
		if cmd == "finding reopen" {
			if strings.TrimSpace(*note) == "" {
				return errors.New(`finding reopen FINDING -note "why": the note says why it is open again, on its page`)
			}
			method, path, in = http.MethodPost, path+"/reopen", map[string]any{"note": *note}
		}
		raw, err := call(method, path, in)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			if cmd == "finding reopen" {
				_, _ = fmt.Fprintf(out, "Reopened %v: receipt job %v.\n", m["finding"], m["reopen_job"])
			}
			finding(m)
			if cmd == "finding" {
				if loc := findingLocation(m); loc != "" {
					_, _ = fmt.Fprintf(out, "  Location: %s\n", loc)
				}
			}
			for _, k := range []string{"hint", "schedule", "minimal_schedule"} {
				if v, ok := m[k]; ok {
					_, _ = fmt.Fprintf(out, "  %s: %v\n", k, v)
				}
			}
			for _, line := range findingTimeline(m) {
				_, _ = fmt.Fprintf(out, "    %s\n", line)
			}
			for _, j := range asList(m["jobs"]) {
				_, _ = fmt.Fprintf(out, "  %v  %v  %v\n", j["job"], j["how"], j["outcome"])
			}
			if cmd == "finding" {
				findingFooter(m, out)
			}
		})
	case "upstream draft", "upstream show", "upstream edit", "upstream sent":
		path := "/findings/" + url.PathEscape(rest[0]) + "/upstream"
		method, in := http.MethodGet, map[string]any{}
		switch cmd {
		case "upstream draft":
			method, in["kind"], in["fixcheck"], in["ci"] = http.MethodPost, *fbKind, *upFixcheck, *upCI
			if *upPatch != "" {
				b, err := os.ReadFile(*upPatch)
				if err != nil {
					return err
				}
				in["patch"] = string(b)
			}
		case "upstream edit":
			method = http.MethodPatch
			for _, kv := range upSet {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || !slices.Contains([]string{"title", "body", "kind", "patch"}, k) {
					return fmt.Errorf("-set is FIELD=TEXT or FIELD=@FILE, for title, body, kind or patch: %q", kv)
				}
				if f, isFile := strings.CutPrefix(v, "@"); isFile {
					b, err := os.ReadFile(f)
					if err != nil {
						return err
					}
					v = string(b)
				}
				in[k] = v
			}
			if *upEdit {
				title, body, err := editDraft(ctx, call, path)
				if err != nil {
					return err
				}
				in["title"], in["body"] = title, body
			}
			if len(in) == 0 {
				return errors.New("upstream edit FINDING -edit, or -set FIELD=TEXT|@FILE (title, body, kind, patch)")
			}
		case "upstream sent":
			if *upURL == "" {
				return errors.New("upstream sent FINDING -url URL: the GitHub pull request, issue or comment it went to")
			}
			method, path, in["url"] = http.MethodPost, path+"/sent", *upURL
		}
		var body any = in
		if method == http.MethodGet {
			body = nil
		}
		raw, err := call(method, path, body)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "%v %v, %v", m["finding"], m["kind"], m["state"])
			if u, ok := m["url"]; ok {
				_, _ = fmt.Fprintf(out, ": %v (comments %v, review comments %v, checked %v)", u, m["comments"], m["review_comments"], m["checked_at"])
			}
			if f, ok := m["fixcheck"]; ok {
				_, _ = fmt.Fprintf(out, "; cites fixcheck %v", f)
			}
			_, _ = fmt.Fprintf(out, "\n\n%v\n\n%v\n", m["title"], m["body"])
			if p, ok := m["patch"].(string); ok {
				_, _ = fmt.Fprintf(out, "\n(patch: %d lines; -json shows it)\n", strings.Count(p, "\n"))
			}
			if m["state"] == "draft" {
				_, _ = fmt.Fprintf(out, "\nEdit: fplus dst upstream edit %v -edit. Once it is sent: fplus dst upstream sent %v -url URL\n", m["finding"], m["finding"])
			}
		})
	case "coverage":
		raw, err := call(http.MethodGet, "/coverage", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			for _, x := range asList(m["tests"]) {
				line := fmt.Sprintf("%-14v %v  %v  last %v", x["state"], x["test"], x["image"], x["at"])
				if x["finding"] != nil {
					line += fmt.Sprintf("  %v", x["finding"])
				}
				if x["state"] == "searched" {
					line += fmt.Sprintf("  %v simulation-hours, no find", x["searched_simulation_hours"])
					if x["void_simulation_hours"] != nil {
						line += fmt.Sprintf(" (+%v void: faults never reached the test)", x["void_simulation_hours"])
					}
				}
				if fc, ok := x["fixcheck"].(map[string]any); ok && fc["outcome"] == "not-reproduced" {
					line += "  fix not yet verified"
				}
				_, _ = fmt.Fprintln(out, line)
			}
		})
	case "topup":
		// A page for a person to pay on: a DST token alone can buy credit (no browser sign-in), and the credit lands
		// once Stripe confirms the payment.
		usd, err := strconv.Atoi(strings.TrimPrefix(rest[0], "$"))
		if err != nil || usd < 5 || usd > 500 {
			return fmt.Errorf("topup buys whole dollars between 5 and 500, not %q: fplus dst topup USD", rest[0])
		}
		raw, err := call(http.MethodPost, "/credits/checkout", map[string]any{"usd": usd})
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "Pay $%d of credit for team %v here (open it in a browser, or give it to your person):\n\n  %v\n\nThe credit is added once Stripe confirms the payment; fplus dst payments lists it", usd, m["team"], m["url"])
			if ref, _ := m["reference"].(string); ref != "" {
				_, _ = fmt.Fprintf(out, " as %s", ref)
			}
			_, _ = fmt.Fprintln(out, ", and fplus dst credits shows the balance.")
		})
	case "payments":
		raw, err := call(http.MethodGet, "/credits/payments", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			list := asList(m["payments"])
			if len(list) == 0 {
				_, _ = fmt.Fprintf(out, "No payments for team %v yet: fplus dst topup USD makes a page to pay on (a payment shows here once Stripe confirms it).\n", m["team"])
				return
			}
			_, _ = fmt.Fprintf(out, "Payments for team %v, newest first:\n", m["team"])
			for _, p := range list {
				ref, _ := p["reference"].(string)
				_, _ = fmt.Fprintf(out, "  %v  %-8v %8s  %s  team credit after: %s\n", p["at"], p["kind"], money(num(p["usd"])), cmp.Or(ref, "-"), money(num(p["team_credit_after_usd"])))
			}
		})
	case "credits":
		raw, err := call(http.MethodGet, "/credits", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			// An internal team holds and pays nothing: its metered use, no balance to speak of.
			// An agent team (agent-*) too: its billing says none, and a balance or grant line would read "$<nil>" or
			// "grant used up" (sims #2).
			if b, _ := m["billing"].(string); m["internal"] == true || strings.HasPrefix(b, "none") {
				who := "Internal team"
				if m["internal"] != true {
					who = "An f+ agent team"
				}
				_, _ = fmt.Fprintf(out, "%s: not billed; metered %s today, %s in 30 days.\n", who, money(num(m["metered_today_usd"])), money(num(m["metered_usd"])))
				return
			}
			// Held first: a hold is the most an open job may use, and what it
			// doesn't use comes back when it ends, so it isn't spent.
			_, _ = fmt.Fprintf(out, "%s of credit: %s held by %v open jobs (comes back as they end), %s free to start one.\n",
				money(num(m["balance_usd"])), money(num(m["held_usd"])), m["open_jobs"], money(num(m["available_usd"])))
			_, _ = fmt.Fprintln(out, creditsInWords(m))
			if g, ok := m["grant_low"].(string); ok {
				_, _ = fmt.Fprintf(out, "Low: %s\n", g)
			}
			if _, ok := m["team_spent_usd"]; ok {
				_, _ = fmt.Fprintf(out, "This team spent %s today, %s in 30 days.\n", money(num(m["team_spent_today_usd"])), money(num(m["team_spent_usd"])))
			}
			if _, ok := m["metered_usd"]; ok {
				_, _ = fmt.Fprintf(out, "Its use, metered but not charged: %s today, %s in 30 days.\n", money(num(m["metered_today_usd"])), money(num(m["metered_usd"])))
			}
			if b, ok := m["billing"].(string); ok {
				_, _ = fmt.Fprintf(out, "Billing: %s.\n", b)
			}
		})
	case "ci-workflow":
		team := client.Tenant()
		if team == "" || team == "none" {
			return errors.New("ci-workflow needs a team: run fplus login or pass -team TEAM")
		}
		_, err := fmt.Fprint(out, ciWorkflow(cmp.Or(*tokenName, "dst"), cmp.Or(*ciTest, "TEST"), team, defaultBranch(ctx)))
		return err
	case "team list":
		raw, err := client.ListDstTeams(ctx)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			for _, t := range m["teams"].([]any) {
				line := fmt.Sprint(t)
				if cfg != nil && cfg.DstTeam == line {
					line += " (default for fplus dst)"
				}
				_, _ = fmt.Fprintln(out, line)
			}
		})
	case "team use":
		if cfg == nil || cfg.Path == "" {
			return errors.New("team use needs this sign-in's fplus.yaml; unset EXFUN_DST_TOKEN to use fplus login")
		}
		team := rest[0]
		if team != "-none" {
			raw, err := client.ListDstTeams(ctx)
			if err != nil {
				return err
			}
			var theirs struct {
				Teams []string `json:"teams"`
			}
			if err := json.Unmarshal(raw, &theirs); err != nil {
				return err
			}
			if !slices.Contains(theirs.Teams, team) {
				return fmt.Errorf("%q is not one of your teams (your teams: %s)", team, cmp.Or(strings.Join(theirs.Teams, ", "), "none"))
			}
		}
		var value any = team
		if team == "-none" {
			value = nil
		}
		if err := fplusconfig.Set(cfg.Path, "dst_team", value, nil); err != nil {
			return err
		}
		cfg.DstTeam = ""
		if team == "-none" {
			_, _ = fmt.Fprintln(out, "Default DST team cleared.")
		} else {
			cfg.DstTeam = team
			_, _ = fmt.Fprintf(out, "Default DST team: %s\n", team)
		}
		return nil
	case "team close":
		// Require the team's exact name before sending any closure request.
		team := client.Tenant()
		if os.Getenv("EXFUN_DST_TOKEN") != "" { // (the server refuses a token: say so before the steps)
			return fmt.Errorf("closing a team requires a signed-in person (fplus login), not a DST token: ask your person to run fplus dst team close -confirm %s", team)
		}
		if *closeConfirm != team {
			_, _ = fmt.Fprintf(out, "Closing team %s refuses its new jobs at once. By default, its live DST data (jobs, findings, images, logs, reports, tokens) is deleted after 30 days; until then it stays readable to export, and fplus dst team reopen undoes the closure.\nTo close it: fplus dst team close -confirm %s\nTo delete immediately, with no grace period (the team's admin, signed in with fplus login; not a DST token): fplus dst team close -confirm %s -delete-now\nRemains after deletion: team account and membership, closure and deletion records, its payments (top-ups, refunds, welcome grants) and credit holds, a usage ledger (job id, team and core-hours: billing, no content), 30-day database recovery points, 35-day encrypted database backups, and copies on our machines and in the archive until the separately queued purge completes (subject to legal holds). See exfun.app/privacy.\n", team, team, team)
			return nil
		}
		in := map[string]any{"confirm": team}
		if *closeNow {
			in["now"] = true
		}
		raw, err := call(http.MethodPost, "/close", in)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			if at, _ := m["purged_at"].(string); at != "" {
				_, _ = fmt.Fprintf(out, "Team %v's live DST data was deleted at %s. Host/S3 purge is queued separately.\n", m["team"], at)
			} else {
				_, _ = fmt.Fprintf(out, "Team %v is closed. Its live DST data is scheduled for deletion at %v; until then: fplus dst team reopen.\n", m["team"], m["purge_at"])
			}
			if remains, _ := m["remains"].(string); remains != "" {
				_, _ = fmt.Fprintf(out, "Remains after live deletion: %s\n", remains)
			}
		})
	case "team reopen":
		raw, err := call(http.MethodPost, "/reopen", nil)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "Team %v is open again; nothing will be deleted.\n", m["team"])
		})
	case "team create":
		raw, err := client.CreateDstTeam(ctx, rest[0], *ownOnly)
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "Team %v is yours (admin). Give a CI bot or an agent its own token: fplus dst token -team %v -name NAME\n", m["team"], m["team"])
		})
	case "scan":
		// main runs scan before a DST client is made (dstScan): it reads GitHub, not DST.
		return errors.New("fplus dst scan reads GitHub as you: run it as fplus dst scan OWNER/REPO")
	case "token":
		svc := client
		switch {
		case *tokenList:
			raw, err := svc.Dst(ctx, http.MethodGet, "/tokens", nil)
			if err != nil {
				return err
			}
			return show(raw, func(m map[string]any) {
				for _, t := range asList(m["tokens"]) {
					_, _ = fmt.Fprintf(out, "%v  made by %v  expires %v\n", t["name"], t["login"], t["expires_at"])
				}
			})
		case *revoke != "":
			if _, err := svc.Dst(ctx, http.MethodDelete, "/tokens/"+url.PathEscape(*revoke), nil); err != nil {
				return err
			}
			_, err := fmt.Fprintf(out, "Revoked %s.\n", *revoke)
			return err
		}
		raw, err := svc.Dst(ctx, http.MethodPost, "/tokens", map[string]any{"name": cmp.Or(*tokenName, "ci"), "days": *tokenDays})
		if err != nil {
			return err
		}
		return show(raw, func(m map[string]any) {
			_, _ = fmt.Fprintf(out, "%v\nStore it as a CI secret named EXFUN_DST_TOKEN now: it is not shown again. It calls as you, in team %s, until %v (fplus dst token -revoke %v).\n", m["token"], client.Tenant(), m["expires_at"], m["name"])
		})
	case "report":
		if *since == "" {
			*since = "7d"
		}
		raw, err := call(http.MethodGet, q("/jobs"), nil)
		if err != nil {
			return err
		}
		return dstReport(raw, *format, *since, out)
	}
	return errors.New(dstUsage)
}

// ciWorkflow is a GitHub Actions workflow that, on each push to the
// default branch, builds the image, pushes it, checks TEST on it and hunts
// it, as team, with the DST token in the secret EXFUN_DST_TOKEN.
func ciWorkflow(name, test, team, branch string) string {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) } // a YAML string
	return fmt.Sprintf(`# f+ DST (fplus dst ci-workflow). Needs the secret EXFUN_DST_TOKEN: fplus dst token.
name: %s
on:
  push:
    branches: [%s]
  workflow_dispatch:
jobs:
  dst:
    runs-on: ubuntu-latest # x86-64, as f+'s machines run it
    defaults:
      run:
        shell: bash # -eo pipefail: a failed push stops the job
    env:
      EXFUN_DST_TOKEN: ${{ secrets.EXFUN_DST_TOKEN }}
      EXFUN_TEAM: %s
      TEST: %s # one test, as verify.sh takes it
    steps:
      - name: Check EXFUN_DST_TOKEN
        run: |
          if [ -z "$EXFUN_DST_TOKEN" ]; then
            echo "::error::EXFUN_DST_TOKEN secret is not set. Create one with 'fplus dst token' and add it under repository Settings -> Secrets and variables -> Actions."
            exit 1
          fi
      - uses: actions/checkout@v4
      # fplus, in ~/.local/bin.
      - run: |
          curl -fsSL https://exfun.app/dst.sh | sh
          echo "$HOME/.local/bin" >> "$GITHUB_PATH"
      # The image: tests built in, run offline by .fplus/environment/verify.sh.
      - run: docker build --platform linux/amd64 -f %s -t dst-image .
      # Push it (layers over 100 MB are fine: fplus sends it in 16 MB parts), keeping its ID.
      - run: |
          IMAGE=$(fplus dst image push -from docker:dst-image -commit ${{ github.sha }} -json | jq -re .image)
          echo "IMAGE=$IMAGE" >> "$GITHUB_ENV"
      # A check: TEST once, with no faults; then a 60-minute hunt for its failures under faults. The hunt runs on f+'s
      # machines after this job ends: the run's summary says where its result appears.
      - run: fplus dst check "$IMAGE" "$TEST" -tier batch -json
      - run: |
          HUNT=$(fplus dst hunt "$IMAGE" "$TEST" -budget 60m -tier batch -json | jq -re .job)
          {
            echo "### f+ DST: hunt $HUNT of $TEST is queued"
            echo "It runs on f+'s machines after this job ends. Its result: https://exfun.app/account?team=$EXFUN_TEAM (or run: fplus dst status $HUNT -md)."
          } >> "$GITHUB_STEP_SUMMARY"
`, q(name), q(branch), q(team), q(test), q(".fplus/environment/Dockerfile"))
}

// defaultBranch is origin's default branch here, the current branch, or main.
func defaultBranch(ctx context.Context) string {
	if b, ok := strings.CutPrefix(gitOut(ctx, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"), "origin/"); ok && b != "" {
		return b
	}
	return cmp.Or(gitOut(ctx, "symbolic-ref", "--short", "HEAD"), "main")
}

// checkLocally runs one test in a built image under f+'s limits
// (linux/amd64, no network, 2 CPUs, 8 GB, as root), as its check would, for
// free. It refuses the push only when the test did not run; a test that ran
// and failed is pushed with a warning (localCheckOutcome).
func checkLocally(ctx context.Context, tag, test string) (string, error) {
	fmt.Fprintf(os.Stderr, "Running %s in %s here: linux/amd64, no network, 2 CPUs, 8 GB...\n", test, tag)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--platform", "linux/amd64", "--network", "none", "--cpus", "2", "--memory", "8g", "--user", "0", "--entrypoint", "bash", tag, ".fplus/environment/verify.sh", test)
	var seen tailBuffer
	cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stderr, &seen), io.MultiWriter(os.Stderr, &seen)
	code := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			return "", fmt.Errorf("%s could not run here: %w", test, err)
		}
		code = ee.ExitCode()
	}
	return localCheckOutcome(test, code, seen.String())
}

// localCheckOutcome is what a local run of TEST says about the push: a refusal when the test did not run (no
// verify.sh or a command not installed: 126/127; a name that matched no test), else a warning when it ran and failed.
// A failing test is never a reason to keep an image from f+: the failure may be the bug (a race, a flake), and f+'s
// check files it as a "fails without faults" finding with its receipt (scoreboard #6, F096).
func localCheckOutcome(test string, code int, out string) (string, error) {
	switch {
	case code == 127 || code == 126:
		return "", fmt.Errorf("%s did not run here (exit %d, not found or not executable): either the image has no .fplus/environment/verify.sh in its final WORKDIR (the repository, with the recipe copied in), or a command verify.sh runs isn't installed in it", test, code)
	case noTestsRan(out):
		return "", fmt.Errorf("%s matched no test here (the runner said so above): a check that runs nothing passes on f+'s machines too, so TEST must be a name your test runner gives to a test that exists", test)
	case code != 0:
		return fmt.Sprintf("%s failed here without faults (exit %d), under f+'s limits: pushing it anyway. If it fails on f+ too, its check files a \"fails without faults\" finding to replay and fixcheck; if the output above shows the recipe itself failing (a missing tool, a build error), fix the recipe and push again (an arm64 machine runs the image emulated, which can fail on its own)", test, code), nil
	}
	return "", nil
}

// noTestsRanRE is what common runners print when the pattern matched nothing (go test -run, pytest -k, unittest,
// jest, mocha, gradle): their exit code is 0, so a check would pass vacuously.
// Rust's `running 0 tests` and Go's `no tests to run` are checked separately because multi-crate workspaces, doc-tests,
// and multi-package `go test ./...` runs emit those lines for sibling targets even when the selected test ran.
var (
	noTestsRanRE    = regexp.MustCompile(`(?im)no tests ran|no tests found|collected 0 items|^Ran 0 tests|tests: +0 total|0 passing`)
	goZeroTestsRE   = regexp.MustCompile(`(?im)no tests to run`)
	rustZeroTestsRE = regexp.MustCompile(`(?im)running 0 tests`)
	rustRanTestsRE  = regexp.MustCompile(`(?im)running [1-9]\d* tests?\b`)
)

func noTestsRan(out string) bool {
	if noTestsRanRE.MatchString(out) {
		return true
	}
	if goZeroTestsRE.MatchString(out) && !strings.Contains(out, "=== RUN ") {
		return true
	}
	return rustZeroTestsRE.MatchString(out) && !rustRanTestsRE.MatchString(out)
}

// tailBuffer keeps the last max bytes written to it (64 KB when 0).
type tailBuffer struct {
	b   []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	limit := cmp.Or(t.max, 64<<10)
	t.b = append(t.b, p...)
	if len(t.b) > limit {
		t.b = append([]byte(nil), t.b[len(t.b)-limit:]...)
	}
	return len(p), nil
}
func (t *tailBuffer) String() string { return string(t.b) }

// asList is a JSON list of objects; none if v is not a list.
func asList(v any) []map[string]any {
	var out []map[string]any
	l, _ := v.([]any)
	for _, x := range l {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// dstReport is the team's jobs as a report: md (a page), csv or json, one
// row each: outcome, test, image, cost, findings.
func dstReport(raw json.RawMessage, format, since string, out io.Writer) error {
	var m struct {
		Jobs []struct {
			Name     string   `json:"name"`
			Job      string   `json:"job"`
			Kind     string   `json:"kind"`
			State    string   `json:"state"`
			Test     string   `json:"test"`
			Image    string   `json:"image"`
			Outcome  string   `json:"outcome"`
			CostUSD  float64  `json:"cost_usd"`
			Metered  *float64 `json:"metered_usd"`
			Tier     string   `json:"tier"`
			Price    *float64 `json:"price_usd_per_simulation_hour"`
			Findings []string `json:"findings"`
			Meter    *struct {
				SimulationHours float64 `json:"simulation_hours"`
			} `json:"meter"`
			QueuedAt string `json:"queued_at"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	// A row's keys are the API's own.
	type row struct {
		Name            string   `json:"name"`
		Job             string   `json:"job"`
		Kind            string   `json:"kind"`
		State           string   `json:"state"`
		Outcome         string   `json:"outcome"`
		Test            string   `json:"test"`
		Image           string   `json:"image"`
		QueuedAt        string   `json:"queued_at"`
		Tier            string   `json:"tier,omitempty"`
		Price           *float64 `json:"price_usd_per_simulation_hour,omitempty"`
		SimulationHours float64  `json:"simulation_hours"`
		CostUSD         float64  `json:"cost_usd"`
		MeteredUSD      *float64 `json:"metered_usd,omitempty"`
		Findings        []string `json:"findings"`
	}
	rows := make([]row, 0, len(m.Jobs))
	var hours, cost float64
	// An unbilled team's jobs (internal, agent-*) carry metered_usd: what they would have cost, never charged.
	metered := false
	outcomes := map[string]int{}
	// found counts distinct findings: a hunt, its replay and its fixchecks
	// all name the one they hit.
	seen := map[string]bool{}
	for _, j := range m.Jobs {
		r := row{Name: j.Name, Job: j.Job, Kind: j.Kind, State: j.State, Outcome: j.Outcome, Test: j.Test, Image: j.Image, QueuedAt: j.QueuedAt, CostUSD: j.CostUSD, Tier: j.Tier, Price: j.Price, Findings: append([]string{}, j.Findings...)}
		if j.Meter != nil {
			r.SimulationHours = j.Meter.SimulationHours
		}
		hours += r.SimulationHours
		if j.Metered != nil {
			r.MeteredUSD, metered = j.Metered, true
			r.CostUSD = *j.Metered
		}
		cost += r.CostUSD
		if r.Outcome != "" {
			outcomes[r.Kind+": "+r.Outcome]++
		}
		for _, f := range r.Findings {
			seen[f] = true
		}
		rows = append(rows, r)
	}
	found := len(seen)
	switch format {
	case "json":
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"since": since, "jobs": rows, "simulation_hours": hours, "cost_usd": cost, "findings": found})
	case "csv":
		w := csv.NewWriter(out)
		_ = w.Write([]string{"name", "job", "kind", "state", "outcome", "test", "image", "tier", "price_usd_per_simulation_hour", "simulation_hours", "cost_usd", "findings", "queued_at"})
		for _, r := range rows {
			price := ""
			if r.Price != nil {
				price = fmt.Sprint(*r.Price)
			}
			_ = w.Write([]string{r.Name, r.Job, r.Kind, r.State, r.Outcome, r.Test, r.Image, r.Tier, price, fmt.Sprint(r.SimulationHours), fmt.Sprint(r.CostUSD), strings.Join(r.Findings, " "), r.QueuedAt})
		}
		w.Flush()
		return w.Error()
	case "md":
		_, _ = fmt.Fprintf(out, "# DST report, since %s (%s)\n\n", since, time.Now().UTC().Format("2006-01-02 15:04 UTC"))
		plural := func(n int, one, many string) string {
			if n == 1 {
				return "1 " + one
			}
			return fmt.Sprintf("%d %s", n, many)
		}
		spent := money(cost)
		if metered {
			spent = fmt.Sprintf("metered %s, not charged", money(cost))
		}
		_, _ = fmt.Fprintf(out, "%s, %s, %.2f simulation-hours, %s.\n\n", plural(len(rows), "job", "jobs"), plural(found, "finding", "findings"), hours, spent)
		if len(outcomes) > 0 {
			_, _ = fmt.Fprintln(out, "| Outcome | Jobs |\n|---|---|")
			for k, n := range outcomes {
				_, _ = fmt.Fprintf(out, "| %s | %d |\n", k, n)
			}
			_, _ = fmt.Fprintln(out)
		}
		_, _ = fmt.Fprintln(out, "| Name | Job | Kind | Outcome | Test | Image | Tier | Per sim-hour | Simulation-hours | Cost | Findings |\n|---|---|---|---|---|---|---|---|---|---|---|")
		for _, r := range rows {
			outcome := r.Outcome
			if outcome == "" {
				outcome = r.State
			}
			price := ""
			if r.Price != nil {
				price = money(*r.Price)
			}
			_, _ = fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s | %.3f | %s | %s |\n", r.Name, r.Job, r.Kind, outcome, strings.ReplaceAll(r.Test, "|", "\\|"), r.Image, r.Tier, price, r.SimulationHours, money(r.CostUSD), strings.Join(r.Findings, " "))
		}
		return nil
	}
	return fmt.Errorf("-format is md, csv or json, not %s", format)
}

// faultsInWords is a finding's explanation as lines: each fault of its
// smallest schedule in words ("CPU steal of 182.351 ms at … guest time
// 7.079 s"), leaving out the kinds it had none of.
func faultsInWords(explanation any) []string {
	e, _ := explanation.(map[string]any)
	var lines []string
	for _, m := range asList(e["faults"]) {
		text, _ := m["text"].(string)
		if tok, _ := m["token"].(string); text == "" || text == "not described" || strings.HasSuffix(tok, "=none") {
			continue
		}
		lines = append(lines, text)
	}
	return lines
}

// causalityInWords is a causality's result for people: P(failure) at each
// point of guest time, then each jump with the faults the finding's run
// applied in its window and the log lines it printed there.
func causalityInWords(r map[string]any) []string {
	c, _ := r["causality"].(map[string]any)
	if c == nil {
		return nil
	}
	lines := []string{"P(failure) against guest time (seconds since boot; failures/probes):"}
	for _, p := range asList(c["points"]) {
		lines = append(lines, fmt.Sprintf("  %12v s  %v/%v", p["t"], p["failures"], p["runs"]))
	}
	jumps := asList(c["jumps"])
	if len(jumps) == 0 {
		lines = append(lines, "No jump of 0.3 or more: no one moment decides the failure at this resolution.")
	}
	for _, j := range jumps {
		d, _ := j["delta"].(float64)
		lines = append(lines, fmt.Sprintf("Jump %+.2f between %v s and %v s (guest branches %s to %s):", d, j["from_t"], j["to_t"], whole(j["from_b"]), whole(j["to_b"])))
		fs := asList(j["faults"])
		if len(fs) == 0 {
			lines = append(lines, "  no fault in this window: the failure is decided here, by the run itself")
		}
		for _, f := range fs {
			lines = append(lines, fmt.Sprintf("  fault: %v", f["text"]))
		}
		if l, _ := j["log_excerpt"].(string); l != "" {
			// A workload's history records (FPLUS-DST-HIST, for check:) say nothing a person reads: the other lines do.
			for _, x := range strings.Split(l, "\n") {
				if !strings.Contains(x, "FPLUS-DST-HIST") {
					lines = append(lines, "  | "+x)
				}
			}
		} else if n, _ := j["log_note"].(string); n != "" {
			lines = append(lines, "  log: "+n)
		}
	}
	if cost, ok := c["cost"].(map[string]any); ok {
		// fsvc counts core-hours, 2 vCPUs a simulation: shown as simulation-hours.
		lines = append(lines, fmt.Sprintf("%v probes, %v simulation-hours of a %v budget.", cost["probes"], short2(num(cost["core_hours"])/2), short2(num(cost["budget_core_hours"])/2)))
	}
	return lines
}

// whole is a JSON number as an integer: guest branches run to billions,
// which %v of a float64 prints as 7.734523e+06.
func whole(v any) string {
	if f, ok := v.(float64); ok {
		return fmt.Sprintf("%.0f", f)
	}
	return fmt.Sprint(v)
}

// creditsInWords says where a team's credit comes from: its own, and the
// signed-in person's grant, which is theirs across all their teams (so
// their other teams' jobs may have used it up).
func creditsInWords(m map[string]any) string {
	team := "team credit " + money(num(m["team_usd"]))
	if m["own_credit_only"] == true {
		return team + " (team credit only: this team never spends a person's grant)."
	}
	if w, _ := m["welcome_usd"].(float64); w <= 0 {
		return fmt.Sprintf("%s; your grant (%s) is used up: it is yours across all your teams, so jobs in your other teams spend it too.", team, money(num(m["grant_usd"])))
	}
	return fmt.Sprintf("%s, plus %s left of your grant (spent first; it is yours across all your teams).", team, money(num(m["welcome_usd"])))
}

// shellJoin is words as one shell command line, each quoted when it needs it.
func shellJoin(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,+@%") == "" {
			q[i] = w
		} else {
			q[i] = shellSingleQuote(w)
		}
	}
	return strings.Join(q, " ")
}

// sanitizeTerm escapes C0, DEL and C1 control runes (including ANSI ESC/CSI/OSC
// bytes, CR, LF and NUL) so untrusted guest probe output cannot inject terminal
// escape sequences or forge lines.
func sanitizeTerm(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			fmt.Fprintf(&b, "\\x%02x", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// debugOut prints a debug job's result: probes (failing non-zero with zero hits
// on perturbed runs), and each moment with where it landed and what the command
// printed there.
func debugOut(r map[string]any, out io.Writer) error {
	if r["outcome"] == "perturbed" {
		why, _ := r["reason"].(string)
		if why == "" {
			why = "probe run perturbed execution; probe output discarded"
		}
		cleanWhy := sanitizeTerm(why)
		_, _ = fmt.Fprintf(out, "perturbed: %s\n", cleanWhy)
		return fmt.Errorf("perturbed: %s", cleanWhy)
	}
	_, _ = fmt.Fprintf(out, "%v", r["outcome"])
	if why, ok := r["reason"].(string); ok && why != "" {
		_, _ = fmt.Fprintf(out, ": %s", sanitizeTerm(why))
	}
	_, _ = fmt.Fprintln(out)
	if _, hasProbes := r["probes"]; hasProbes && r["outcome"] == "debugged" {
		fp, _ := r["probe_fp"].(string)
		_, _ = fmt.Fprintf(out, "probes (fp=%s, unperturbed):\n", sanitizeTerm(fp))
		for _, h := range asList(r["probes"]) {
			sec := num(h["vtime_ns"]) / 1e9
			file, _ := h["file"].(string)
			line := h["line"]
			var vals []string
			if vm, ok := h["values"].(map[string]any); ok {
				keys := make([]string, 0, len(vm))
				for k := range vm {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					vals = append(vals, fmt.Sprintf("%s=%s", sanitizeTerm(k), sanitizeTerm(fmt.Sprint(vm[k]))))
				}
			}
			_, _ = fmt.Fprintf(out, "  %.6fs  %s:%s  %s\n", sec, sanitizeTerm(file), sanitizeTerm(fmt.Sprint(line)), strings.Join(vals, " "))
		}
		if r["probes_truncated"] == true {
			_, _ = fmt.Fprintln(out, "  (probe output truncated)")
		}
	}
	for _, m := range asList(r["moments"]) {
		landed, _ := m["landed"].(map[string]any)
		_, _ = fmt.Fprintf(out, "== at %v", m["at"])
		if landed != nil {
			_, _ = fmt.Fprintf(out, " (stop %v", landed["point"])
			if ns, ok := landed["ns"].(float64); ok {
				_, _ = fmt.Fprintf(out, ", guest %.3f s", ns/1e9)
			}
			_, _ = fmt.Fprintf(out, ", %v)", m["state"])
		}
		if e, ok := m["error"].(map[string]any); ok {
			_, _ = fmt.Fprintf(out, "\nerror: %v\n", e["message"])
			continue
		}
		_, _ = fmt.Fprintf(out, "  exit %v  state_fp %v\n", m["status"], m["state_fp"])
		_, _ = fmt.Fprint(out, m["stdout"])
		if e, _ := m["stderr"].(string); e != "" {
			_, _ = fmt.Fprintf(out, "-- stderr\n%s", e)
		}
		for _, f := range asList(m["files"]) {
			_, _ = fmt.Fprintf(out, "file %v (%v bytes)\n", f["path"], f["bytes"])
		}
		if miss, ok := m["files_missing"].([]any); ok && len(miss) > 0 {
			_, _ = fmt.Fprintf(out, "not there: %v\n", miss)
		}
	}
	return nil
}

// num is a JSON number as a float64 (0 if it is not one).
func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

// servicesLine is a services.yaml job's services in words: the faults that
// landed on each, an invalid file's error, and the services clock steps
// can't reach; "" for a job without services.
func servicesLine(m map[string]any) string {
	line := ""
	if e, ok := m["services_error"].(string); ok && e != "" {
		line += "  SERVICES: " + e
	}
	if names, ok := m["services"].([]any); ok && len(names) > 0 {
		landed, _ := m["services_landed"].(map[string]any)
		var parts []string
		for _, n := range names {
			l, _ := landed[fmt.Sprint(n)].(map[string]any)
			var got []string
			for _, k := range []string{"kills", "restarts", "partitions", "loss", "clock_steps", "power_losses"} {
				if v := num(l[k]); v > 0 {
					got = append(got, fmt.Sprintf("%g %s", v, strings.ReplaceAll(k, "_", " ")))
				}
			}
			if len(got) == 0 {
				got = []string{"no faults"}
			}
			parts = append(parts, fmt.Sprintf("%v (%s)", n, strings.Join(got, ", ")))
		}
		line += "  services: " + strings.Join(parts, "; ")
	}
	if cu, ok := m["clock_unavailable"].([]any); ok && len(cu) > 0 {
		// fsvc says why for each service when it knows (a Go binary, static foo, no probe line); else the usual reasons.
		why, _ := m["clock_unavailable_why"].(map[string]any)
		var each []string
		for _, n := range cu {
			if w, _ := why[fmt.Sprint(n)].(string); w != "" {
				each = append(each, fmt.Sprintf("%v (%s)", n, w))
			}
		}
		if len(each) == len(cu) {
			line += "  no clock steps for " + strings.Join(each, ", ")
		} else {
			line += fmt.Sprintf("  no clock steps for %v (Go or static binaries)", cu)
		}
	}
	return line
}

// exercisedLine is how much a search exercised its test, in words. The
// receipt, rather than these counts, supplies the verdict.
func exercisedLine(m map[string]any) string {
	x, ok := m["exercised"].(map[string]any)
	if !ok || x["schedules"] == nil {
		return ""
	}
	line := fmt.Sprintf("  exercised: %v schedules", x["schedules"])
	if x["faults_drawn"] != nil {
		line += fmt.Sprintf(", %v of %v faults landed in the test", x["faults_landed"], x["faults_drawn"])
	}
	if x["distinct_fingerprints_min"] != nil {
		line += fmt.Sprintf(", at least %v distinct outcomes", x["distinct_fingerprints_min"])
	}
	if x["failures"] != nil {
		line += fmt.Sprintf(", %v failed", x["failures"])
	}
	if num(x["failed_blind"]) > 0 {
		line += fmt.Sprintf(", %v failed from timing alone", x["failed_blind"])
	}
	switch x["failed_natively"] {
	case true:
		line += "; it also fails with no fault"
	case false:
		line += "; never failed with no fault"
	}
	return line
}

// codemodeCall calls one of code mode's MCP tools at mcpURL with the
// Authorization header given (its
// server is stateless: a tools/call needs no session) and returns the
// text it answered, or its error.
func codemodeCall(ctx context.Context, mcpURL, authorization, tool string, args map[string]any) (string, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("authorization", authorization)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	res, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var r struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", fmt.Errorf("code mode answered %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	if r.Error != nil {
		return "", fmt.Errorf("code mode: %s", r.Error.Message)
	}
	if r.Result == nil || len(r.Result.Content) == 0 {
		return "", fmt.Errorf("code mode answered %d with nothing: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	if r.Result.IsError {
		return "", fmt.Errorf("code mode %s: %s", tool, r.Result.Content[0].Text)
	}
	return r.Result.Content[0].Text, nil
}

// short2 is a number to at most 2 decimal places, trailing zeros dropped (2.3333333333333335 → 2.33, 4 → 4).
func short2(v float64) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(v, 'f', 2, 64), "0"), ".")
}

// flagFor is whether a flag whose help is usage applies to cmd: its help
// names cmd among the commands before a colon ("check, hunt: …", "debug: …;
// feedback: …"; "a submit" is any of check, hunt, replay, fixcheck), or
// names no command at all.
func flagFor(usage, cmd string) bool {
	named := false
	for _, part := range strings.Split(usage, "; ") {
		head, _, ok := strings.Cut(part, ": ")
		if !ok || !regexp.MustCompile(`^[a-z][a-z -]*(, [a-z][a-z -]*)*$`).MatchString(head) {
			continue
		}
		named = true
		for _, c := range strings.Split(head, ", ") {
			base, _, _ := strings.Cut(c, " -")
			if base == cmd || base == "a submit" && slices.Contains([]string{"check", "hunt", "replay", "fixcheck"}, cmd) || base == "jobs" && cmd == "findings" {
				return true
			}
		}
	}
	return !named
}

// printShares prints what apps.share, apps.shares or apps.unshare answered
// (code mode's execute: the value, or {error}).
func printShares(out io.Writer, text string) error {
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		_, err := fmt.Fprintln(out, text)
		return err
	}
	if m, ok := v.(map[string]any); ok && m["result"] != nil {
		v = m["result"]
	}
	if m, ok := v.(map[string]any); ok {
		if e, ok := m["error"].(string); ok && e != "" {
			return errors.New(e)
		}
		if m["revoked"] == true {
			_, err := fmt.Fprintf(out, "Revoked %v of app %v: its link stops working now.\n", m["share"], m["app"])
			return err
		}
		if u, ok := m["url"].(string); ok {
			_, err := fmt.Fprintf(out, "share link (read-only, app %v, until %v): %s\nIt works for anyone who has it until then: revoke it with fplus dst codemode -share %v -unshare %v\n", m["app"], m["expires_at"], u, m["app"], m["share"])
			return err
		}
	}
	list, _ := v.([]any)
	if len(list) == 0 {
		_, err := fmt.Fprintln(out, "No live share links.")
		return err
	}
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			_, _ = fmt.Fprintf(out, "%v  until %v  by %v  %v\n", m["share"], m["expires_at"], m["created_by"], cmp.Or(m["label"], any("")))
		}
	}
	return nil
}

// codemodeLinks sets the team's handle, an app's slug or a viewer, or lists them, then prints the team's links.
func codemodeLinks(call func(method, path string, in any) (json.RawMessage, error), show func(json.RawMessage, func(map[string]any)) error, out io.Writer, handle, slug string, private bool, viewer string, list bool, rest []string) error {
	var raw json.RawMessage
	var err error
	// appSlug is the slug of APP, given as an app's id or its slug.
	appSlug := func(app string) (string, error) {
		r, err := call(http.MethodGet, "/links", nil)
		if err != nil {
			return "", err
		}
		var l struct {
			Apps []struct{ Slug, App string } `json:"apps"`
		}
		_ = json.Unmarshal(r, &l)
		for _, a := range l.Apps {
			if a.Slug == app || a.App == app {
				return a.Slug, nil
			}
		}
		return "", fmt.Errorf("app %s has no stable link yet: fplus dst codemode -slug %s NAME", app, app)
	}
	switch {
	case handle != "":
		raw, err = call(http.MethodPut, "/links/handle", map[string]any{"handle": handle})
	case slug != "":
		if len(rest) != 1 {
			return errors.New("usage: fplus dst codemode -slug APP NAME [-private]")
		}
		raw, err = call(http.MethodPut, "/links/apps/"+url.PathEscape(rest[0]), map[string]any{"app": slug, "private": private})
	case viewer != "":
		s, serr := appSlug(viewer)
		if serr != nil {
			return serr
		}
		switch {
		case len(rest) == 2 && rest[0] == "add":
			raw, err = call(http.MethodPost, "/links/apps/"+url.PathEscape(s)+"/viewers", map[string]any{"login": rest[1]})
		case len(rest) == 2 && (rest[0] == "rm" || rest[0] == "remove"):
			raw, err = call(http.MethodDelete, "/links/apps/"+url.PathEscape(s)+"/viewers/"+url.PathEscape(rest[1]), nil)
		case len(rest) == 1 && rest[0] == "list" || len(rest) == 0:
			raw, err = call(http.MethodGet, "/links", nil)
		default:
			return errors.New("usage: fplus dst codemode -viewer APP add|rm LOGIN, or -viewer APP list")
		}
	default:
		raw, err = call(http.MethodGet, "/links", nil)
	}
	if err != nil {
		return err
	}
	return show(raw, func(m map[string]any) {
		h, _ := m["handle"].(string)
		if h == "" {
			_, _ = fmt.Fprintln(out, "No handle yet: fplus dst codemode -handle NAME sets the team's, the first part of its apps' links.")
		} else {
			_, _ = fmt.Fprintf(out, "handle: %s\n", h)
		}
		apps := asList(m["apps"])
		if len(apps) == 0 {
			_, _ = fmt.Fprintln(out, "No app links yet: fplus dst codemode -slug APP NAME gives an app one.")
		}
		for _, a := range apps {
			who := "team members"
			if a["private"] == true {
				who = "team members only (private)"
			} else if vs, _ := a["viewers"].([]any); len(vs) > 0 {
				var names []string
				for _, v := range vs {
					names = append(names, fmt.Sprint(v))
				}
				who = "team members and " + strings.Join(names, ", ")
			}
			link := fmt.Sprint(a["url"])
			if a["url"] == nil {
				link = "(set a handle for its link)"
			}
			_, _ = fmt.Fprintf(out, "%v  %s  app %v  · %s\n", a["slug"], link, a["app"], who)
		}
	})
}

// editDraft opens the draft's title and body in $EDITOR (title on the first
// line, a blank line, then the body) and returns them as saved.
func editDraft(ctx context.Context, call func(string, string, any) (json.RawMessage, error), path string) (string, string, error) {
	raw, err := call(http.MethodGet, path, nil)
	if err != nil {
		return "", "", err
	}
	var d struct{ Title, Body string }
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", "", err
	}
	f, err := os.CreateTemp("", "upstream-*.md")
	if err != nil {
		return "", "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(d.Title + "\n\n" + d.Body + "\n"); err != nil {
		return "", "", err
	}
	_ = f.Close()
	editor := cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR"), "vi")
	c := exec.CommandContext(ctx, "sh", "-c", editor+` "$1"`, "sh", f.Name())
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return "", "", err
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		return "", "", err
	}
	title, body, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(title), strings.TrimSpace(body), nil
}

// capValue is a cap flag's dollars for the API: 0 is no cap (null).
func capValue(v float64) any {
	if v <= 0 {
		return nil
	}
	return v
}

// capsLine is the team's spend caps in a line, as each submit shows them: what is spent or held today against the
// daily cap, and the per-job cap; "" with none.
func capsLine(v any) string {
	m, _ := v.(map[string]any)
	if m == nil {
		return ""
	}
	var parts []string
	if d, ok := m["daily_usd"].(float64); ok {
		parts = append(parts, fmt.Sprintf("$%.2f of the team's $%.2f daily cap spent or held today", num(m["today_usd"]), d))
	}
	if j, ok := m["job_usd"].(float64); ok {
		parts = append(parts, fmt.Sprintf("$%.2f per job", j))
	}
	if len(parts) == 0 {
		return "Spend caps: none (fplus dst caps -daily N -per-job N sets them)."
	}
	return "Spend caps: " + strings.Join(parts, "; ") + "."
}

// planUsedLine is the fault plan the machines applied (fault_plan_used), in brief: how many schedules, and the window.
func planUsedLine(m map[string]any) string {
	u, ok := m["fault_plan_used"].(map[string]any)
	if !ok {
		return ""
	}
	out := "  fault plan applied:"
	if s, ok := u["schedules"].([]any); ok {
		out += fmt.Sprintf(" %d schedule(s)", len(s))
	}
	if w, ok := u["window"].(map[string]any); ok {
		if how, _ := w["how"].(string); how != "" {
			out += " " + how
		} else if w["from_ms"] != nil {
			out += fmt.Sprintf(" in %v-%v ms", w["from_ms"], w["to_ms"])
		}
	} else if p, ok := u["phase"].(string); ok && p != "" {
		out += " in phase " + p
	}
	if out == "  fault plan applied:" {
		out += " yes"
	}
	return out
}

// partitionsLanded is whether a services hunt's services_landed counts a partition on any service.
func partitionsLanded(v any) bool {
	m, _ := v.(map[string]any)
	for _, x := range m {
		if s, ok := x.(map[string]any); ok && num(s["partitions"]) > 0 {
			return true
		}
	}
	return false
}

// firstFailureLine is a running hunt's first failure, as its machine saw it: a provisional finding (filed, shrunk
// and replayed when the hunt ends, or at once with -stop-at-first), with its test and error when the arm kept them.
func firstFailureLine(m map[string]any) string {
	p, _ := m["progress"].(map[string]any)
	ff, _ := p["first_failure"].(map[string]any)
	if ff == nil {
		return ""
	}
	line := "  FIRST FAILURE (provisional"
	if id, _ := ff["provisional_id"].(string); id != "" {
		line += " " + id
	}
	if at := num(ff["seen_at"]); at > 0 {
		line += ", seen " + time.Unix(int64(at), 0).UTC().Format("15:04") + " UTC"
	}
	if arm, _ := ff["arm"].(string); arm != "" {
		line += ", arm " + arm
	}
	line += ")"
	if t, _ := ff["test"].(string); t != "" {
		line += ": " + t
	}
	if e, _ := ff["error"].(string); e != "" {
		line += ": " + oneLine(joinTestifyError(e, ""), 200)
	}
	if s, _ := ff["schedule"].(string); s != "" {
		line += "  schedule: " + oneLine(s, 160)
	}
	return line + " (filed as a finding, shrunk and replayed when the hunt ends; a hunt with -stop-at-first ends here)"
}

func dstCmdPrefix(team string) string {
	if team != "" {
		return "fplus dst -team " + shellJoin([]string{team})
	}
	return "fplus dst"
}

func tierPricePerSimHour(m map[string]any) float64 {
	if p := num(m["price_usd_per_simulation_hour"]); p > 0 {
		return p
	}
	switch fmt.Sprint(m["tier"]) {
	case "batch", "spot":
		return 0.25
	case "live":
		return 0.30
	case "on-demand":
		return 0.60
	default:
		return 0
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

type waitPrinter struct {
	out              io.Writer
	tty              bool
	lastLine         string
	lastState        string
	lastPhase        string
	lastSched        int64
	lastFail         int64
	hasLast          bool
	activeTTYLine    bool
	seenFirstFailure bool
}

func newWaitPrinter(out io.Writer) *waitPrinter {
	return &waitPrinter{out: out, tty: isTerminal(out)}
}

func formatProgressLine(m map[string]any) string {
	state, _ := m["state"].(string)
	p, _ := m["progress"].(map[string]any)
	phase, _ := p["phase"].(string)
	live, _ := m["live"].(string)

	parts := []string{state}
	if p != nil && (p["schedules"] != nil || phase != "" || p["failures"] != nil) {
		if phase != "" && phase != state {
			parts = append(parts, phase)
		}
		if p["schedules"] != nil {
			s := fmt.Sprintf("%.0f sched", num(p["schedules"]))
			if rpm := num(p["runs_per_min"]); rpm > 0 {
				s += fmt.Sprintf(" (%.1f/min)", rpm)
			}
			parts = append(parts, s)
		} else if live != "" && live != state {
			parts = append(parts, live)
		}
		if f := num(p["failures"]); f > 0 {
			parts = append(parts, fmt.Sprintf("%.0f fail", f))
		}
	} else if live != "" && live != state {
		parts = append(parts, live)
	}
	return strings.Join(parts, " · ")
}

func formatFirstFailureWatch(ff map[string]any) string {
	test, _ := ff["test"].(string)
	errStr, _ := ff["error"].(string)
	errStr = oneLine(joinTestifyError(errStr, ""), 200)
	switch {
	case test != "" && errStr != "":
		return fmt.Sprintf("FIRST FAILURE: %s: %s", test, errStr)
	case errStr != "":
		return "FIRST FAILURE: " + errStr
	case test != "":
		return "FIRST FAILURE: " + test
	default:
		return ""
	}
}

func (w *waitPrinter) update(m map[string]any) {
	line := formatProgressLine(m)
	state, _ := m["state"].(string)
	p, _ := m["progress"].(map[string]any)
	phase, _ := p["phase"].(string)
	hasSched := p != nil && p["schedules"] != nil
	sched := int64(num(p["schedules"]))
	fail := int64(num(p["failures"]))
	ff, _ := p["first_failure"].(map[string]any)

	if ff != nil && !w.seenFirstFailure {
		w.seenFirstFailure = true
		if msg := formatFirstFailureWatch(ff); msg != "" {
			if w.tty && w.activeTTYLine {
				_, _ = fmt.Fprint(w.out, "\r\x1b[K")
				w.activeTTYLine = false
			}
			_, _ = fmt.Fprintln(w.out, msg)
		}
	}

	if w.hasLast && line == w.lastLine {
		return
	}
	transition := w.hasLast && (state != w.lastState || phase != w.lastPhase)
	if w.tty {
		if transition && w.activeTTYLine {
			_, _ = fmt.Fprintln(w.out)
			w.activeTTYLine = false
		}
		_, _ = fmt.Fprintf(w.out, "\r\x1b[K%s", line)
		w.activeTTYLine = true
	} else {
		if w.hasLast && !transition && fail == w.lastFail && hasSched && sched == w.lastSched {
			return
		}
		_, _ = fmt.Fprintln(w.out, line)
	}
	w.lastLine, w.lastState, w.lastPhase, w.lastSched, w.lastFail, w.hasLast = line, state, phase, sched, fail, true
}

func (w *waitPrinter) finish() {
	if w.tty && w.activeTTYLine {
		_, _ = fmt.Fprintln(w.out)
		w.activeTTYLine = false
	}
}

var logFailureLineRE = regexp.MustCompile(`(?m)(?:--- FAIL:|panic:|VIOLATION\b|AssertionError|AssertionFailedError|Received unexpected error:|cold-test: end rc=(?:[1-9]\d*|cut)\b)`)

func scoreLogEntry(name, content string) int {
	lower := strings.ToLower(name)
	base := strings.ToLower(filepath.Base(name))
	score := 1
	switch {
	case strings.Contains(lower, "fail") && (strings.HasSuffix(base, ".log") || strings.HasSuffix(base, ".txt")):
		score = 6
	case base == "one.log" || strings.Contains(lower, "cold-test"):
		score = 5
	case strings.HasSuffix(base, ".log") && base != "engine.log":
		score = 4
	case strings.HasSuffix(base, ".txt"):
		score = 3
	case base == "engine.log":
		score = 2
	}
	if score >= 3 && logFailureLineRE.MatchString(content) {
		score += 4
	}
	return score
}

// printLogsFromTarGz extracts the most relevant console log from a job's
// .tar.gz archive in memory and prints its tail (last 200 lines, or full when
// all is true) to out.
func printLogsFromTarGz(gz []byte, all bool, out io.Writer) error {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return fmt.Errorf("read logs archive: %w", err)
	}
	defer func() { _ = zr.Close() }()

	tr := tar.NewReader(zr)
	type candidate struct {
		name    string
		content string
		score   int
	}
	var best *candidate
	consoles := map[string]string{} // each run's service consoles (<run>/logs/<svc>.log), by path
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read logs archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, 16<<20))
		if err != nil {
			return fmt.Errorf("read %s from logs archive: %w", hdr.Name, err)
		}
		if len(bytes.TrimSpace(b)) == 0 || bytes.IndexByte(b[:min(len(b), 8<<10)], 0) >= 0 {
			continue
		}
		content := string(b)
		if path.Base(path.Dir(hdr.Name)) == "logs" && strings.HasSuffix(hdr.Name, ".log") {
			consoles[hdr.Name] = content
		}
		score := scoreLogEntry(hdr.Name, content)
		if best == nil || score > best.score || (score == best.score && (len(content) > len(best.content) || (len(content) == len(best.content) && hdr.Name < best.name))) {
			best = &candidate{name: hdr.Name, content: content, score: score}
		}
	}
	if best == nil {
		_, err = fmt.Fprintln(out, "(no console logs in archive)\nSaved? Pass -o logs.tar.gz to download the full archive.")
		return err
	}
	_, _ = fmt.Fprintf(out, "== %s ==\n", best.name)
	text := strings.TrimRight(best.content, "\n")
	if !all {
		var cut int
		text, cut = tailLines(text, 200)
		if cut > 0 {
			_, _ = fmt.Fprintf(out, "… %d earlier lines omitted (pass -all for full log)\n", cut)
		}
	}
	_, _ = fmt.Fprintln(out, text)
	// The same run's service consoles, each one's tail: a services job's failure is often in a service's own log.
	run := path.Dir(best.name)
	if path.Base(run) == "logs" {
		run = path.Dir(run)
	}
	var names []string
	for n := range consoles {
		if path.Dir(n) == run+"/logs" && n != best.name {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		t := strings.TrimRight(consoles[n], "\n")
		if !all {
			t, _ = tailLines(t, 20)
		}
		_, _ = fmt.Fprintf(out, "== %s ==\n%s\n", n, t)
	}
	_, err = fmt.Fprintln(out, "Saved? Pass -o logs.tar.gz to download the full archive.")
	return err
}

// workingDiff is the fix as it stands in this checkout, for f+ to judge its edits to tests and the harness: the
// checkout against base (the commit the hunted image was built from; HEAD when unknown), plus each untracked file as
// a new one, except gitignored files, the recipe's own folder (.fplus/: in the hunted image already, and a
// change to a tracked recipe file still shows), and build output (a binary file, or one over 256 KB):
// else a 1.3 KB fix goes as 458 KB with the recipe and a build attached, and is judged "changes the harness".
// files lists what is in it; skipped what was left out. Outside a git checkout it errors.
func workingDiff(ctx context.Context, baseOf func() string) (diff string, base string, files, skipped []string, err error) {
	inside, err := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree").Output()
	if err != nil || strings.TrimSpace(string(inside)) != "true" {
		return "", "", nil, nil, errors.New("not a git checkout")
	}
	base = baseOf()
	known := base
	if base == "" || exec.CommandContext(ctx, "git", "cat-file", "-e", base+"^{commit}").Run() != nil {
		base = "HEAD"
	}
	if base == "HEAD" {
		known = ""
	}
	b, err := exec.CommandContext(ctx, "git", "diff", base).Output()
	if err != nil {
		return "", known, nil, nil, nil
	}
	diff = string(b)
	if names, err := exec.CommandContext(ctx, "git", "diff", "--name-only", base).Output(); err == nil {
		files = strings.Fields(string(names))
	}
	if list, err := exec.CommandContext(ctx, "git", "ls-files", "--others", "--exclude-standard", "-z").Output(); err == nil {
		for _, f := range strings.Split(string(list), "\x00") {
			if f == "" {
				continue
			}
			if strings.HasPrefix(f, ".fplus/") || buildOutput(f) {
				skipped = append(skipped, f)
				continue
			}
			// --no-index exits 1 when the files differ: its output is the diff all the same.
			d, _ := exec.CommandContext(ctx, "git", "diff", "--no-index", "--", "/dev/null", f).Output()
			diff += string(d)
			files = append(files, f)
		}
	}
	return diff, known, files, skipped, nil
}

// buildOutput says whether an untracked file looks like a build's output, not a source change: over 256 KB, or
// binary (a NUL in its first 8 KB).
func buildOutput(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.Size() > 256<<10 {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 8<<10)
	n, _ := f.Read(head)
	return bytes.IndexByte(head[:n], 0) >= 0
}

// findingCommit is the commit the finding's image was built from, or with job (-job: the find it runs as) that find's
// image ("" when f+ doesn't know it): the fix's diff is against the code the failure was found on.
func findingCommit(call func(method, path string, in any) (json.RawMessage, error), finding, job string) string {
	path := "/findings/" + url.PathEscape(finding)
	if job != "" {
		path = "/jobs/" + url.PathEscape(job)
	}
	raw, err := call(http.MethodGet, path, nil)
	if err != nil {
		return ""
	}
	var f struct {
		Image string `json:"image"`
	}
	if json.Unmarshal(raw, &f) != nil || f.Image == "" {
		return ""
	}
	raw, err = call(http.MethodGet, "/images/"+url.PathEscape(f.Image), nil)
	if err != nil {
		return ""
	}
	var im struct {
		Commit string `json:"commit"`
	}
	_ = json.Unmarshal(raw, &im)
	return im.Commit
}

// quietFix is quiet_dropped's fix, when it gives one, as a sentence after the warning.
func quietFix(q map[string]any) string {
	if f, _ := q["fix"].(string); f != "" {
		return " Fix: " + f
	}
	return ""
}

// money is dollars as people read them: cents, except an amount under a cent that isn't zero, which keeps its first
// significant digits ($0.004, not $0.00: else a short check reads as free).
func money(usd float64) string {
	if usd != 0 && usd > -0.01 && usd < 0.01 {
		return "$" + strconv.FormatFloat(usd, 'g', 2, 64)
	}
	return fmt.Sprintf("$%.2f", usd)
}

// dstArgs is each fplus dst command's count of arguments (image push, stop and share check their own).
var dstArgs = map[string]int{"debug": 1, "triage": 0, "check": 2, "hunt": 2, "replay": 1, "fixcheck": 2, "causality": 1, "brief": 1, "status": 1, "logs": 1, "jobs": 0, "caps": 0, "coverage": 0, "credits": 0, "payments": 0, "topup": 1, "report": 0, "token": 0, "team create": 1, "team close": 0, "team reopen": 0, "team list": 0, "team use": 1, "ci-workflow": 0, "findings": 0, "finding": 1, "finding reopen": 1, "finding delete": 1, "close": 1, "ask": 1, "agents": 0, "agents forget": 1, "image rm": 1, "image pull": 1, "skills install": 0, "sample": 0, "scan": 1, "feedback": 1, "feedback list": 0, "upstream draft": 1, "upstream show": 1, "upstream edit": 1, "upstream sent": 1}

var dstCmdHints = map[string]string{
	"balance": "credits",
	"buy":     "topup",
	"cancel":  "stop",
	"kill":    "stop",
	"abort":   "stop",
	"ls":      "jobs",
	"list":    "jobs",
	"images":  "image",
	"teams":   "team",
	"run":     "hunt",
	"test":    "check",
}

func dstUnknownCmd(cmd string) error {
	if hint, ok := dstCmdHints[cmd]; ok {
		return fmt.Errorf("unknown command %q (try %q)\n%s", cmd, hint, dstUsage)
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, dstUsage)
}

var dstArgSpec = map[string]string{
	"check":          "IMAGE TEST",
	"hunt":           "IMAGE TEST",
	"fixcheck":       "FINDING IMAGE|-build",
	"status":         "JOB",
	"logs":           "JOB",
	"finding":        "FINDING",
	"finding reopen": `FINDING -note "why"`,
	"finding delete": "FINDING",
	"close":          "FINDING",
	"replay":         "FINDING",
	"debug":          "FINDING",
	"causality":      "FINDING",
	"brief":          "FINDING",
	"topup":          "USD",
	"team create":    "NAME",
	"team use":       "NAME | -none",
	"image rm":       "IMAGE",
	"image pull":     "IMAGE|FINDING",
	"ask":            `"QUESTION"`,
	"agents forget":  "NAME",
	"feedback":       `"TEXT"`,
	"scan":           "OWNER/REPO",
	"upstream draft": "FINDING",
	"upstream show":  "FINDING",
	"upstream edit":  "FINDING",
	"upstream sent":  "FINDING",
	"stop":           "JOB",
	"share":          "FINDING",
}

func dstArgError(cmd string) error {
	if cmd == "token" {
		return fmt.Errorf("token takes no arguments\n%s", tokenUsage)
	}
	if spec, ok := dstArgSpec[cmd]; ok {
		return fmt.Errorf("%s takes %s\nusage: fplus dst %s %s", cmd, spec, cmd, spec)
	}
	return fmt.Errorf("%s takes no arguments\nusage: fplus dst %s", cmd, cmd)
}

// imageIDRe is an image's ID as f+ names it.
var imageIDRe = regexp.MustCompile(`^img_[0-9a-f]{12}$`)

// harnessNote: why a fix in .fplus/ (verify.sh, the recipe) is never verified by a fix check.
const harnessNote = "a change under .fplus/ is the test's harness, not the code's fix: a fix check runs the finding's own harness, " +
	"so a fix image whose harness differs reads at best \"Test fix\" (INCONCLUSIVE with -proof). If the harness itself was " +
	"the bug (verify.sh hung, say), push the image and hunt it again: a fix check can't prove that fix"

// firstHunt says whether the team hunted image in the last 7 days (GET jobs); false when f+ can't say.
func firstHunt(call func(method, path string, in any) (json.RawMessage, error), image string) bool {
	raw, err := call(http.MethodGet, "/jobs", nil)
	if err != nil {
		return false
	}
	var r struct {
		Jobs []struct{ Kind, Image string }
	}
	if json.Unmarshal(raw, &r) != nil {
		return false
	}
	for _, j := range r.Jobs { // an image as img_ID, a prefix of it, or a public reference
		if j.Kind == "hunt" && j.Image != "" && (strings.HasPrefix(j.Image, image) || strings.HasPrefix(image, j.Image)) {
			return false
		}
	}
	return true
}
