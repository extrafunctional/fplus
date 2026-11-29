package fplus

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// servicesFile is where a recipe declares its services (https://exfun.app/dst-services.md),
// relative to the image's working directory or the repository.
const servicesFile = ".fplus/environment/services.yaml"

var (
	serviceName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	// a service's own image (image:): a public image pinned by digest, as f+ pulls it
	pinnedImage    = regexp.MustCompile(`^[a-z0-9.-]+(:\d+)?/[a-z0-9._/-]+@sha256:[0-9a-f]{64}$`)
	dnsName        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	dirPath        = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/?$`)
	addrRef        = regexp.MustCompile(`\{addr:([^}]*)\}`)
	envName        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	workloadExecRE = regexp.MustCompile(`(?:^|[;&\n])\s*(?:[A-Za-z_][A-Za-z0-9_]*=(?:'[^']*'|"[^"]*"|\S*)\s+)*exec(?:\s|$)`)
)

// isUnder reports whether clean (a path.Clean'd absolute path) is prefix or under prefix/.
func isUnder(clean, prefix string) bool {
	return clean == prefix || strings.HasPrefix(clean, prefix+"/")
}

// validateServices checks a services.yaml as fsvc will read it, so a bad
// one is refused here, before an upload and a conversion, not at the check.
func validateServices(b []byte) error {
	var top map[string]any
	if err := yaml.Unmarshal(b, &top); err != nil {
		return fmt.Errorf("%s: not YAML: %v", servicesFile, err)
	}
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }
	// Keys fsvc doesn't know are refused there, so here too: a typo (date:
	// for data:) would otherwise run without what it meant.
	for _, k := range slices.Sorted(maps.Keys(top)) {
		if !slices.Contains([]string{"services", "groups", "workload", "check", "final", "env", "composer", "events"}, k) {
			bad("unknown key %s (a services.yaml has services, groups, workload, check, final, env, composer and events)", k)
		}
	}
	// composer: the image's Antithesis-compatible test templates (/opt/antithesis/test/v1/<template>/...) are the
	// test instead of workload: (fsvc services.py composer_of). Whether the image has commands there is fsvc's
	// check at the build (it reads the image's layers); here only the file.
	composer := top["composer"] != nil && top["composer"] != false
	composerSvc := "" // composer: service:, checked once the services' names are known
	if composer {
		c, isMap := top["composer"].(map[string]any)
		if top["composer"] == true {
			c, isMap = map[string]any{}, true
		}
		if !isMap {
			bad("composer: true, or a mapping with dir, service and template (each optional)")
		}
		for _, k := range slices.Sorted(maps.Keys(c)) {
			if k != "dir" && k != "service" && k != "template" {
				bad("composer: unknown key %s (it has dir, service and template)", k)
			}
		}
		if d, ok := c["dir"]; ok {
			ds, _ := d.(string)
			cl := path.Clean(ds)
			if !dataPath.MatchString(ds) || cl == "/" || isUnder(cl, "/proc") || isUnder(cl, "/sys") || isUnder(cl, "/dev") {
				bad("composer: dir: an absolute directory of the image (default /opt/antithesis/test/v1)")
			}
		}
		if t, ok := c["template"]; ok {
			ts, _ := t.(string)
			if ts == "" || strings.Contains(ts, "/") || strings.HasPrefix(ts, ".") {
				bad("composer: template: a template's directory name under dir")
			}
		}
		if sv, ok := c["service"]; ok {
			composerSvc, _ = sv.(string)
			if composerSvc == "" {
				composerSvc = fmt.Sprint(sv)
			}
		}
		if top["workload"] != nil {
			bad("composer: and workload: exclude each other: the template's commands are the test (drop workload:)")
		}
		if top["check"] != nil {
			bad("check: needs workload.history, which composer: does not take yet (use final: or eventually_/finally_ commands)")
		}
	}
	checkEnv := func(where string, raw any) {
		if raw == nil {
			return
		}
		m, isMap := raw.(map[string]any)
		if !isMap {
			bad("%s: a mapping of variable names to strings", where)
			return
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			switch v := m[k].(type) {
			case string, int, float64:
				if !envName.MatchString(k) || len(fmt.Sprint(v)) > 4096 {
					bad("%s: %s: a variable name ([A-Za-z_][A-Za-z0-9_]*) and a string of at most 4096", where, k)
				}
			default:
				bad("%s: %s: a variable name ([A-Za-z_][A-Za-z0-9_]*) and a string of at most 4096", where, k)
			}
		}
	}
	if e, ok := top["env"]; ok && e != nil {
		checkEnv("env", e)
	}
	var workloadRun, workloadHistory string
	if wRaw, hasW := top["workload"]; hasW && wRaw != nil {
		wm, isMap := wRaw.(map[string]any)
		if !isMap {
			bad("workload: must be a mapping with run, history and seeds")
		} else {
			for _, k := range slices.Sorted(maps.Keys(wm)) {
				if k != "run" && k != "history" && k != "seeds" {
					bad("workload: unknown key %s (it has run, history and seeds)", k)
				}
			}
			if rv, ok := wm["run"]; ok && rv != nil {
				rs, isStr := rv.(string)
				if !isStr {
					bad("workload: run: must be a string command")
				} else {
					workloadRun = rs
					// The workload runs inside f+'s wrapper, which records its exit status: exec replaces the wrapper, and every
					// check then fails with no status (COLD-SUMMARY rc= ran=1 failed=1), though the test passed.
					if workloadExecRE.MatchString(rs) {
						bad("workload: run: drop the exec (services' run: takes it, the workload's must not): f+ wraps the workload to read its exit status, and exec replaces the wrapper, so every check fails with no status")
					}
				}
			}
			if v, ok := wm["seeds"]; ok {
				if _, isBool := v.(bool); !isBool {
					bad("workload: seeds: true or false (the test varies itself by $DST_SEED)")
				}
			}
			if hv, ok := wm["history"]; ok && hv != nil {
				hs, isStr := hv.(string)
				if !isStr {
					bad("workload: history: must be an absolute path string in the test's root")
				} else if hs != "" {
					workloadHistory = hs
					// fsvc's rule for the history file: an absolute path in the test's root, not / or under /proc, /sys, /dev
					// or /data.
					c := path.Clean(hs)
					if !dataPath.MatchString(hs) || c == "/" || isUnder(c, "/proc") || isUnder(c, "/sys") || isUnder(c, "/dev") || isUnder(c, "/data") {
						bad("workload: history: %s is not an absolute path in the test's root (letters, digits, ._@+=,:/-; not under /proc, /sys, /dev or /data)", hs)
					}
				}
			}
		}
	}
	if cRaw, hasC := top["check"]; hasC && cRaw != nil {
		cm, isMap := cRaw.(map[string]any)
		if !isMap {
			bad("check: must be a mapping with type (list-append, linearizable or messages)")
		} else {
			levels := []string{"strict-serializable", "strong-session-serializable", "serializable", "strong-snapshot-isolation", "strong-session-snapshot-isolation", "snapshot-isolation"}
			ty, _ := cm["type"].(string)
			allowed := map[string][]string{"list-append": {"type", "consistency"}, "linearizable": {"type", "model", "initial"},
				// fsvc's keys (jobs/services.py); the engine checks the claims themselves at build
				"messages": {"type", "acknowledgement", "retention_ms", "clock_steps", "claims", "measures", "msg"}}
			switch {
			case workloadHistory == "":
				bad("check: needs workload.history (the file the test appends its history records to)")
			case allowed[ty] == nil:
				bad("check: type: list-append, linearizable or messages")
			}
			if cl, ok := cm["claims"].(map[string]any); ty == "messages" && (!ok || len(cl) == 0) {
				bad("check (messages): claims: a mapping of at least one claim (fplus-dst guide messages)")
			}
			for _, k := range slices.Sorted(maps.Keys(cm)) {
				if allowed[ty] != nil && !slices.Contains(allowed[ty], k) {
					bad("check (%s): unknown key %s", ty, k)
				}
			}
			if c, ok := cm["consistency"]; ty == "list-append" && ok && !slices.Contains(levels, fmt.Sprint(c)) {
				bad("check: consistency: one of %s", strings.Join(levels, ", "))
			}
			if m, ok := cm["model"]; ty == "linearizable" && ok && m != "register" && m != "cas" {
				bad("check (linearizable): model: register or cas")
			}
			if i, ok := cm["initial"]; ty == "linearizable" && ok && i != "nil" && i != "any" {
				bad("check (linearizable): initial: nil or any")
			}
		}
	}
	var finalRun string
	if fRaw, hasF := top["final"]; hasF && fRaw != nil {
		fm, isMap := fRaw.(map[string]any)
		if !isMap {
			bad("final: has only run: (the read-back command, in the test's root)")
		} else {
			run, _ := fm["run"].(string)
			if len(fm) != 1 || strings.TrimSpace(run) == "" {
				bad("final: has only run: (the read-back command, in the test's root)")
			} else {
				finalRun = run
			}
		}
	}
	type svcEntry struct {
		name, run, addr, ready, data, image, build string
		names                                      []string
		hasRun                                     bool
	}
	var services []svcEntry
	if sRaw, hasS := top["services"]; !hasS || sRaw == nil {
		bad("no services: list them under services:, each with a name and a run")
	} else if sList, isList := sRaw.([]any); !isList {
		bad("services: must be a list of service mappings")
	} else if len(sList) == 0 {
		bad("no services: list them under services:, each with a name and a run")
	} else {
		for i, item := range sList {
			m, isMap := item.(map[string]any)
			if !isMap {
				bad("service %d: must be a mapping with name and run", i+1)
				continue
			}
			var extra []string
			for k := range m {
				if k != "name" && k != "run" && k != "addr" && k != "data" && k != "ready" && k != "env" && k != "image" && k != "build" && k != "names" {
					extra = append(extra, k)
				}
			}
			if len(extra) > 0 {
				sort.Strings(extra)
				bad("service %d: unknown key %s (a service has name, run, addr, data, ready, env, image, build and names)", i+1, strings.Join(extra, ", "))
			}
			who := fmt.Sprintf("service %d", i+1)
			var s svcEntry
			if v, ok := m["name"]; ok && v != nil {
				if str, isStr := v.(string); isStr {
					s.name = str
					if str != "" {
						who = str
					}
				} else {
					bad("%s: name must be a string", who)
				}
			}
			if e, ok := m["env"]; ok && e != nil {
				envWho := fmt.Sprintf("service %d", i+1)
				if s.name != "" {
					envWho = "service " + s.name
				}
				checkEnv(envWho+": env", e)
			}
			if v, ok := m["run"]; ok && v != nil {
				s.hasRun = true
				if str, isStr := v.(string); isStr {
					s.run = str
				} else {
					bad("%s: run must be a string", who)
				}
			}
			if v, ok := m["image"]; ok && v != nil {
				if str, isStr := v.(string); isStr && pinnedImage.MatchString(str) && publicRegistry(strings.SplitN(str, "/", 2)[0]) {
					s.image = str
				} else {
					bad("%s: image: a public image pinned by digest, registry/repo@sha256:<64 hex>, its registry a dotted name (docker buildx imagetools inspect IMAGE names the digest)", who)
				}
			}
			if v, ok := m["build"]; ok && v != nil {
				if str, isStr := v.(string); isStr && buildDir(str) && s.image == "" {
					s.build = str
				} else {
					bad("%s: build: a folder of the repository with its Dockerfile (image push -build builds it into the image), not with image:", who)
				}
			}
			if v, ok := m["names"]; ok && v != nil {
				l, isList := v.([]any)
				for _, x := range l {
					if str, isStr := x.(string); isStr && dnsName.MatchString(str) && len(str) <= 253 && !strings.HasPrefix(str, "localhost") {
						s.names = append(s.names, str)
					}
				}
				if !isList || len(s.names) != len(l) || len(l) > 32 {
					bad("%s: names: up to 32 more host names its peers reach it by (lower-case DNS names, not localhost: a k8s Service's, compose's own with a -)", who)
				}
			}
			if v, ok := m["addr"]; ok && v != nil {
				if str, isStr := v.(string); isStr {
					s.addr = str
				} else {
					bad("%s: addr must be a string", who)
				}
			}
			if v, ok := m["data"]; ok && v != nil {
				if str, isStr := v.(string); isStr {
					s.data = str
				} else {
					bad("%s: data must be a string", who)
				}
			}
			if rv, hasReady := m["ready"]; hasReady {
				rs, isStr := rv.(string)
				if !isStr || strings.TrimSpace(rs) == "" {
					bad("%s: ready: must be a non-empty command (or omit ready:)", who)
				} else {
					s.ready = rs
				}
			}
			services = append(services, s)
		}
	}
	names := map[string]bool{}
	addrs := map[string]string{}
	aliases := map[string]string{}
	for _, s := range services {
		for _, a := range s.names {
			if s.image == "" && s.build == "" {
				bad("%s: names: only for a service with image: or build: (their /etc/hosts lists them)", s.name)
				break
			}
			if slices.ContainsFunc(services, func(o svcEntry) bool { return o.name == a }) {
				bad("%s: names: %s is a service's own name", s.name, a)
			}
			if o, dup := aliases[a]; dup {
				bad("%s: names: %s already names %s", s.name, a, o)
			}
			aliases[a] = s.name
		}
	}
	for i, s := range services {
		who := fmt.Sprintf("service %d", i+1)
		if s.name != "" {
			who = s.name
		}
		switch {
		case !serviceName.MatchString(s.name):
			bad("%s: name is a lower-case letter, then lower-case letters, digits and _ (at most 32)", who)
		case s.name == "t" || s.name == "workload":
			bad("%s: the name is reserved (t and workload are the test's)", who)
		case names[s.name]:
			bad("%s: named twice", s.name)
		}
		names[s.name] = true
		if strings.TrimSpace(s.run) == "" && (s.image == "" && s.build == "" || s.hasRun) {
			bad("%s: no run (the command that starts it), or image: or build: (its own image's entrypoint)", who)
		}
		if s.data != "" {
			if why := dataDirProblem(s.data); why != "" {
				bad("%s: data: %s %s", who, s.data, why)
			}
		}
		if s.addr != "" {
			a, err := netip.ParseAddr(s.addr)
			switch {
			case err != nil || !netip.MustParsePrefix("10.89.0.0/16").Contains(a):
				bad("%s: addr %s is not a 10.89.x.y address (or leave it out: services get 10.89.0.11, .12, … in order)", who, s.addr)
			case a == netip.MustParseAddr("10.89.0.0") || a == netip.MustParseAddr("10.89.255.255"):
				bad("%s: addr %s is reserved (network/broadcast address of 10.89.0.0/16)", who, s.addr)
			case a == netip.MustParseAddr("10.89.0.1") || a == netip.MustParseAddr("10.89.0.10"):
				bad("%s: addr %s is reserved (.1 is the bridge, .10 the test)", who, s.addr)
			case addrs[a.String()] != "":
				bad("%s: addr %s is %s's too", who, s.addr, addrs[a.String()])
			}
			if err == nil {
				addrs[a.String()] = who
			}
		}
	}
	for i, s := range services {
		for _, field := range []string{s.run, s.ready} {
			for _, m := range addrRef.FindAllStringSubmatch(field, -1) {
				if !names[m[1]] {
					bad("service %d: {addr:%s} names no service", i+1, m[1])
				}
			}
		}
	}
	groups := map[string][]string{}
	if gRaw, ok := top["groups"]; ok && gRaw != nil {
		gm, isMap := gRaw.(map[string]any)
		if !isMap {
			bad("groups: must be a mapping of group names to service lists (or {services: [...], primary: ...})")
		}
		for _, g := range slices.Sorted(maps.Keys(gm)) {
			if !serviceName.MatchString(g) || names[g] || g == "t" || g == "workload" {
				bad("group name %s must match [a-z][a-z0-9_]* and not be a service's name", g)
			}
			mem := gm[g]
			var role string
			if mm, isMap := mem.(map[string]any); isMap {
				var extra []string
				for k := range mm {
					if k != "services" && k != "primary" {
						extra = append(extra, k)
					}
				}
				if len(extra) > 0 {
					sort.Strings(extra)
					bad("group %s: unknown key %s (it has services and primary)", g, strings.Join(extra, ", "))
				}
				if p, hasP := mm["primary"]; hasP && p != nil {
					ps, isStr := p.(string)
					if !isStr || strings.TrimSpace(ps) == "" || len(ps) > 1024 || strings.ContainsAny(ps, "#\\\n") {
						bad("group %s: primary: one shell line that prints the service holding the role now (busybox, at most 1024 characters, no # and no backslash)", g)
					} else {
						role = ps
					}
				}
				mem = mm["services"]
			}
			list, isList := mem.([]any)
			if !isList || len(list) == 0 {
				bad("group %s: a non-empty list of this file's services", g)
			} else {
				seen := map[string]bool{}
				members := make([]string, 0, len(list))
				for _, item := range list {
					m, isStr := item.(string)
					switch {
					case !isStr || !names[m]:
						bad("group %s: %v is not a service", g, item)
					case seen[m]:
						bad("group %s: %s is listed twice", g, m)
					default:
						seen[m] = true
						members = append(members, m)
					}
				}
				groups[g] = members
			}
			if role != "" {
				for _, m := range addrRef.FindAllStringSubmatch(role, -1) {
					if !names[m[1]] {
						bad("group %s: primary: {addr:%s} names no service", g, m[1])
					}
				}
			}
		}
	}
	if top["events"] != nil {
		eventsProblems(top["events"], names, groups, bad)
	}
	if composerSvc != "" && composerSvc != "t" && !names[composerSvc] {
		bad("composer: service: t (the test's root) or a service of this file, not %s", composerSvc)
	}
	for _, m := range addrRef.FindAllStringSubmatch(workloadRun, -1) {
		if !names[m[1]] {
			bad("workload: {addr:%s} names no service", m[1])
		}
	}
	for _, m := range addrRef.FindAllStringSubmatch(finalRun, -1) {
		if !names[m[1]] {
			bad("final: {addr:%s} names no service", m[1])
		}
	}
	if strings.TrimSpace(workloadRun) == "" && !composer {
		bad("workload: no run (the test, a client of the services), or give composer:")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s is invalid (https://exfun.app/dst-services.md):\n  %s", servicesFile, strings.Join(errs, "\n  "))
	}
	return nil
}

// dataPath is what a service's data: directory may be spelled with (fsvc's rule).
var dataPath = regexp.MustCompile(`^/[A-Za-z0-9._@+=,:/-]*$`)

// dataDirProblem says why dir can't be a service's data: directory (empty:
// it can), by fsvc's rule: an absolute path, never /, or /tmp, /proc, /sys,
// /dev or anything under them, or under /data, which f+'s machines keep for
// themselves (/data itself is the service's own store).
func dataDirProblem(dir string) string {
	if !dataPath.MatchString(dir) {
		return "is not an absolute path of letters, digits and ._@+=,:/-"
	}
	clean := path.Clean(dir)
	reserved := clean == "/" || strings.HasPrefix(clean, "/data/") // /data itself may be: one store per node
	for _, r := range []string{"/tmp", "/proc", "/sys", "/dev"} {
		reserved = reserved || isUnder(clean, r)
	}
	if reserved {
		return "is reserved by f+'s machines (/, /tmp, /proc, /sys, /dev and anything under them, and under /data): use a directory of the image's own, e.g. /var/lib/<service>, created in the Dockerfile and writable by the service"
	}
	return ""
}

// checkServices validates the services.yaml an image push carries, if
// any: the repository's own with -build, else the local docker image's
// (at its working directory). A tar file is not looked in.
func checkServices(ctx context.Context, built bool, from string) error {
	var b []byte
	if built {
		var err error
		if b, err = os.ReadFile(servicesFile); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	} else if tag, ok := strings.CutPrefix(from, "docker:"); ok {
		b = servicesInImage(ctx, tag)
	}
	if b == nil {
		return nil
	}
	return validateServices(b)
}

// servicesInImage is the services.yaml at a local docker image's working
// directory, read without running it; nil when it has none (or docker
// can't say).
func servicesInImage(ctx context.Context, tag string) []byte {
	wd, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f", "{{.Config.WorkingDir}}", tag).Output()
	if err != nil {
		return nil
	}
	id, err := exec.CommandContext(ctx, "docker", "create", tag).Output()
	if err != nil {
		return nil
	}
	cid := strings.TrimSpace(string(id))
	defer func() { _ = exec.Command("docker", "rm", cid).Run() }()
	dir := strings.TrimSpace(string(wd))
	if dir == "" {
		dir = "/"
	}
	out, err := exec.CommandContext(ctx, "docker", "cp", cid+":"+path.Join(dir, servicesFile), "-").Output()
	if err != nil {
		return nil
	}
	tr := tar.NewReader(bytes.NewReader(out))
	if _, err := tr.Next(); err != nil {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(tr, 1<<20))
	return b
}

// sortedKeys is m's keys in order, for messages that read the same each run.
var (
	eventName    = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)*$`)
	eventClasses = []string{"election", "recovery", "catchup", "startup", "checkpoint", "snapshot", "fork", "commit", "membership", "other"}
)

// eventsProblems checks events: as fsvc's services.py events_of does (log markers a reaction or `explore --strategy
// aimed` waits for; only match: events, a probe: event needs probes:, which this file has not).
func eventsProblems(ev any, names map[string]bool, groups map[string][]string, bad func(string, ...any)) {
	list, ok := ev.([]any)
	if !ok {
		bad("events: a list of {name:, class:, match:, services: | group:} entries")
		return
	}
	seen := map[string]bool{}
	for i, item := range list {
		wh := fmt.Sprintf("events[%d]", i)
		e, ok := item.(map[string]any)
		if !ok {
			bad("%s is not a mapping", wh)
			continue
		}
		for _, k := range slices.Sorted(maps.Keys(e)) {
			if !slices.Contains([]string{"name", "class", "match", "services", "group", "why"}, k) {
				bad("%s: unknown key %s (name, class, match, services or group, why; a probe: event needs probes:, which this file has not)", wh, k)
			}
		}
		n, _ := e["name"].(string)
		switch {
		case !eventName.MatchString(n):
			bad("%s: name: lowercase letters, digits, '_' and '.', starting with a letter: %v", wh, e["name"])
		case n == "fplus_dst" || strings.HasPrefix(n, "fplus_dst."):
			bad("%s (%s): names that start with fplus_dst. are fplus-dst's built-in events", wh, n)
		case seen[n]:
			bad("%s: the event %s is declared twice", wh, n)
		}
		seen[n] = true
		if c, _ := e["class"].(string); !slices.Contains(eventClasses, c) {
			bad("%s (%s): class: one of %s: %v", wh, n, strings.Join(eventClasses, ", "), e["class"])
		}
		if m, _ := e["match"].(string); m == "" {
			bad("%s (%s): match: a regular expression over one line of the service's log", wh, n)
		} else if _, err := regexp.Compile(m); err != nil {
			bad("%s (%s): match: invalid regular expression %q: %v", wh, n, m, err)
		}
		_, hasSvc := e["services"]
		_, hasGroup := e["group"]
		if hasSvc && hasGroup {
			bad("%s (%s): services: or group:, not both", wh, n)
		}
		if hasSvc {
			sv, _ := e["services"].([]any)
			good := len(sv) > 0
			for _, x := range sv {
				if xs, ok := x.(string); !ok || !names[xs] {
					good = false
				}
			}
			if !good {
				bad("%s (%s): services: a list of this file's services", wh, n)
			}
		}
		if hasGroup {
			if g, _ := e["group"].(string); groups[g] == nil {
				bad("%s (%s): group: one of this file's groups: %v", wh, n, e["group"])
			}
		}
		if w, has := e["why"]; has {
			if _, ok := w.(string); !ok {
				bad("%s (%s): why: a sentence (where the line comes from)", wh, n)
			}
		}
	}
}

// publicRegistry is whether f+'s machines may fetch from registry host h on a customer's word: a dotted name, not an
// address, localhost or a single label.
func publicRegistry(h string) bool {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.Contains(h, ".") && !strings.HasPrefix(h, "localhost") && net.ParseIP(strings.Trim(h, "[]")) == nil
}

// buildDir: a build: folder, relative and inside the repository (no . or .. part); fsvc checks the same.
func buildDir(s string) bool {
	return dirPath.MatchString(s) && !slices.ContainsFunc(strings.Split(s, "/"), func(p string) bool { return p == "." || p == ".." })
}
