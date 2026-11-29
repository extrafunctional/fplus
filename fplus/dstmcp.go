package fplus

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"exfun.app/fplus/api"
)

const dstMCPUsage = `usage: fplus mcp [-team TEAM] [-tenant TENANT]

Serve f+ DST tools over stdio using the Model Context Protocol (JSON-RPC 2.0).

Setup:
  claude mcp add fplus -- fplus mcp

Flags:
  -team TEAM      DST team to target (default: config team or EXFUN_TEAM)
  -tenant TENANT  fplus config tenant when this machine has several

Tools:
  dst_init, dst_check, dst_hunt, dst_status, dst_finding, dst_brief, dst_fixcheck, dst_logs, dst_credits`

const (
	dstMCPMaxWaitSec       = 25
	dstMCPDefaultTailLines = 120
	dstMCPMaxLogsBytes     = 64 << 10
	dstMCPMaxEntryRead     = 4 << 20
)

var dstInitMu sync.Mutex

// dstMCPRun parses flags for `fplus mcp` and serves DST MCP tools on stdio.
func dstMCPRun(ctx context.Context, args []string, tenant string) error {
	for _, a := range args {
		if a == "--" {
			break
		}
		if isHelpArg(a) {
			fmt.Println(dstMCPUsage)
			return nil
		}
	}
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	team := fs.String("team", "", "DST team")
	fs.Usage = func() { _, _ = fmt.Fprintln(fs.Output(), dstMCPUsage) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(dstMCPUsage)
	}
	return dstMCPServeWith(ctx, func() (*api.Client, error) {
		return dstMCPClient(tenant, strings.TrimSpace(*team))
	}, os.Stdin, os.Stdout)
}

func dstMCPClient(tenant, team string) (*api.Client, error) {
	if os.Getenv("EXFUN_DST_TOKEN") != "" {
		client, err := dstEnvClient(team)
		if err != nil {
			return nil, err
		}
		if team != "" {
			client = client.ForTeam(team)
		}
		return client, nil
	}
	cfg, _, err := LoadConfig(tenant)
	if err != nil {
		return nil, err
	}
	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	if t := cmp.Or(team, cfg.DstTeam); t != "" {
		client = client.ForTeam(t)
	}
	return client, nil
}

func mcpProp(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

var dstMCPTools = []map[string]any{
	{
		"name":        "dst_init",
		"description": "Scaffold .fplus/environment/{Dockerfile,verify.sh} in a repository directory (offline, no login required).",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"dir":   mcpProp("string", "Repository root directory (default: current directory)."),
			"lang":  mcpProp("string", "Language override: go, rust, python, node, jvm, or cpp."),
			"cmd":   mcpProp("string", `Any test command instead of a language, with the test's name as "$1" (e.g. tools/test.sh "$1"): a plain Debian Dockerfile to add its toolchain to.`),
			"force": mcpProp("boolean", "Overwrite existing .fplus/environment files."),
		}},
	},
	{
		"name":        "dst_check",
		"description": "Queue a fault-free DST check job (POST /jobs, kind=check) to verify an image and test pass deterministically.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"image", "test"}, "properties": map[string]any{
			"image":           mcpProp("string", "Pushed image ID (img_...): public images are not run yet (push them)."),
			"test":            mcpProp("string", "Test name or filter passed to verify.sh."),
			"memory_mib":      mcpProp("integer", "VM RAM in MiB (2048..32768, steps of 512)."),
			"vcpus":           mcpProp("integer", "VM vCPUs: 1, 2, or 4."),
			"command":         mcpProp("object", "Optional command override {argv?, script?, env?, cwd?}."),
			"group":           mcpProp("boolean", "Treat test as a group/suite filter."),
			"tier":            mcpProp("string", "Pricing tier: live, batch, or on-demand."),
			"idempotency_key": mcpProp("string", "Optional: set the same key when you retry this call after a timeout or an error, so it answers the job the first call queued instead of queueing a second (and charging twice)."),
		}},
	},
	{
		"name":        "dst_hunt",
		"description": "Queue a DST hunt job (POST /jobs, kind=hunt) to search for deterministic bug reproductions under faults.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"image", "test"}, "properties": map[string]any{
			"image":           mcpProp("string", "Pushed image ID (img_...): public images are not run yet (push them)."),
			"test":            mcpProp("string", "Test name or filter passed to verify.sh."),
			"budget_min":      mcpProp("integer", "Search budget in minutes (5..240)."),
			"faults":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Extra fault kinds (e.g. disk, network, process, clock)."},
			"stop_at_first":   mcpProp("boolean", "Stop searching after the first confirmed failing schedule."),
			"tier":            mcpProp("string", "Pricing tier: live, batch, or on-demand."),
			"group":           mcpProp("boolean", "Treat test as a group/suite filter."),
			"fault_plan":      mcpProp("object", "Targeted fault plan ({schedules?, window?, phase?})."),
			"command":         mcpProp("object", "Optional command override {argv?, script?, env?, cwd?}."),
			"memory_mib":      mcpProp("integer", "VM RAM in MiB (2048..32768, steps of 512): the same as its check's, or another check runs at this size."),
			"vcpus":           mcpProp("integer", "VM vCPUs: 1, 2, or 4."),
			"idempotency_key": mcpProp("string", "Optional: set the same key when you retry this call after a timeout or an error, so it answers the job the first call queued instead of queueing a second (and charging twice)."),
		}},
	},
	{
		"name":        "dst_status",
		"description": "Get DST job status (GET /jobs/:id), optionally waiting up to 25s, merging result when done and attaching doctor_hints on harness/fails-without-faults failures.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"job"}, "properties": map[string]any{
			"job":      mcpProp("string", "Job ID or name."),
			"wait_sec": mcpProp("integer", "Optional long-poll wait in seconds (clamped to 1..25)."),
		}},
	},
	{
		"name":        "dst_finding",
		"description": "Get DST finding details (GET /findings/:id) with computed source location, plain-English fault timeline, and fixcheck command.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"finding"}, "properties": map[string]any{
			"finding": mcpProp("string", "Finding ID or name."),
		}},
	},
	{
		"name":        "dst_brief",
		"description": "Get a finding's bug brief (GET /findings/:id/brief): the failure and its location, the faults, the decisive moment (from a causality job, or how to run one), and the steps to write a test aimed at the mechanism that fails on the unfixed code under DST and passes on the fix. Use it before checking whether a fix holds.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"finding"}, "properties": map[string]any{
			"finding": mcpProp("string", "Finding ID or name."),
		}},
	},
	{
		"name":        "dst_fixcheck",
		"description": "Queue a DST fixcheck job (POST /jobs, kind=fixcheck) to verify a fix against a finding, optionally creating a proof report.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"finding", "image"}, "properties": map[string]any{
			"finding":         mcpProp("string", "Finding ID or name."),
			"image":           mcpProp("string", "Image ID containing the fix."),
			"patch":           mcpProp("string", "Unified diff of the fix for verification review."),
			"budget_min":      mcpProp("integer", "Optional nearby-search budget in minutes."),
			"proof":           mcpProp("boolean", "Create a shareable proof link (POST /findings/:id/report)."),
			"cause":           mcpProp("string", "Optional root-cause summary included in the proof report."),
			"memory_mib":      mcpProp("integer", "VM RAM in MiB (default: the finding's)."),
			"vcpus":           mcpProp("integer", "VM vCPUs: 1, 2, or 4 (default: the finding's)."),
			"tier":            mcpProp("string", "Pricing tier: live, batch, or on-demand."),
			"idempotency_key": mcpProp("string", "Optional: set the same key when you retry this call after a timeout or an error, so it answers the job the first call queued instead of queueing a second (and charging twice)."),
		}},
	},
	{
		"name":        "dst_logs",
		"description": "Fetch and extract a DST job's .tar.gz logs in memory (zero disk writes), returning tail lines per file capped at 64 KB total.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"job"}, "properties": map[string]any{
			"job":        mcpProp("string", "Job ID or name."),
			"tail_lines": mcpProp("integer", "Trailing lines per file (default: 120)."),
		}},
	},
	{
		"name":        "dst_credits",
		"description": "Get team DST credit balance, pricing, storage usage, and spend caps (merged GET /credits + GET /caps).",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
}

// mcpKnownArgs refuses an argument that tool name's inputSchema does not list.
func mcpKnownArgs(name string, args json.RawMessage) error {
	var got map[string]json.RawMessage
	if json.Unmarshal(args, &got) != nil {
		return nil
	}
	for _, t := range dstMCPTools {
		if t["name"] != name {
			continue
		}
		props := t["inputSchema"].(map[string]any)["properties"].(map[string]any)
		var bad []string
		for k := range got {
			if _, ok := props[k]; !ok {
				bad = append(bad, k)
			}
		}
		if len(bad) == 0 {
			return nil
		}
		slices.Sort(bad)
		takes := slices.Sorted(maps.Keys(props))
		return fmt.Errorf("%s takes no %s (nothing was sent); it takes: %s", name, strings.Join(bad, ", "), strings.Join(takes, ", "))
	}
	return nil
}

// dstMCPServe serves the DST MCP tools over stdio JSON-RPC 2.0 using client.
func dstMCPServe(ctx context.Context, client *api.Client, in io.Reader, out io.Writer) error {
	return dstMCPServeWith(ctx, func() (*api.Client, error) {
		if client == nil {
			return nil, errors.New("not set up on this machine yet: run fplus login, or set EXFUN_DST_TOKEN and EXFUN_TEAM")
		}
		return client, nil
	}, in, out)
}

func dstMCPServeWith(ctx context.Context, clientFn func() (*api.Client, error), in io.Reader, out io.Writer) error {
	enc := json.NewEncoder(out)
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 1<<20), 16<<20)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &req); err != nil || len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			reply["result"] = map[string]any{
				"protocolVersion": cmp.Or(p.ProtocolVersion, "2025-06-18"),
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "fplus", "version": cmp.Or(ThisSHA(), "dev")},
			}
		case "ping":
			reply["result"] = map[string]any{}
		case "tools/list":
			reply["result"] = map[string]any{"tools": dstMCPTools}
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			text, err := dstMCPCall(ctx, clientFn, p.Name, p.Arguments)
			if err != nil {
				text = err.Error()
			}
			reply["result"] = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": err != nil}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "no method " + req.Method}
		}
		if err := enc.Encode(reply); err != nil {
			return err
		}
	}
	return scan.Err()
}

func dstMCPCall(ctx context.Context, clientFn func() (*api.Client, error), name string, args json.RawMessage) (string, error) {
	var in struct {
		Dir         string          `json:"dir"`
		Lang        string          `json:"lang"`
		Cmd         string          `json:"cmd"`
		Force       bool            `json:"force"`
		Image       string          `json:"image"`
		Test        string          `json:"test"`
		MemoryMiB   int             `json:"memory_mib"`
		VCPUs       int             `json:"vcpus"`
		Command     json.RawMessage `json:"command"`
		Group       bool            `json:"group"`
		Tier        string          `json:"tier"`
		BudgetMin   int             `json:"budget_min"`
		Faults      []string        `json:"faults"`
		StopAtFirst bool            `json:"stop_at_first"`
		FaultPlan   json.RawMessage `json:"fault_plan"`
		Job         string          `json:"job"`
		WaitSec     int             `json:"wait_sec"`
		Finding     string          `json:"finding"`
		Patch       string          `json:"patch"`
		Proof       bool            `json:"proof"`
		Cause       string          `json:"cause"`
		TailLines   int             `json:"tail_lines"`
		Idem        string          `json:"idempotency_key"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("arguments: %w", err)
		}
		// An argument the tool does not take is refused, naming the ones it does: dropped, the call ran other than
		// asked (dst_hunt dropped memory_mib, so a hunt ran at 4 GiB after an 8 GiB check).
		if err := mcpKnownArgs(name, args); err != nil {
			return "", err
		}
	}
	if name == "dst_init" {
		out, err := dstMCPInit(in.Dir, in.Lang, in.Cmd, in.Force)
		if err != nil {
			return "", err
		}
		b, err := json.MarshalIndent(out, "", "  ")
		return string(b), err
	}
	client, err := clientFn()
	if err != nil {
		return "", err
	}
	var out any
	switch name {
	case "dst_check", "dst_hunt":
		if strings.TrimSpace(in.Image) == "" || (strings.TrimSpace(in.Test) == "" && !hasJSONObject(in.Command)) {
			return "", errors.New("image and test (or command) are required")
		}
		body := map[string]any{"kind": strings.TrimPrefix(name, "dst_"), "image": in.Image}
		if in.Idem != "" {
			body["idempotency_key"] = in.Idem
		}
		if in.Test != "" {
			body["test"] = in.Test
		}
		if in.Group {
			body["group"] = true
		}
		if in.Tier != "" {
			body["tier"] = in.Tier
		}
		if hasJSONObject(in.Command) {
			body["command"] = in.Command
		}
		if in.MemoryMiB > 0 {
			body["memory_mib"] = in.MemoryMiB
		}
		if in.VCPUs > 0 {
			body["vcpus"] = in.VCPUs
		}
		if name == "dst_hunt" {
			if in.BudgetMin > 0 {
				body["budget_min"] = in.BudgetMin
			}
			if len(in.Faults) > 0 {
				body["faults"] = in.Faults
			}
			if in.StopAtFirst {
				body["stop_at_first"] = true
			}
			if hasJSONObject(in.FaultPlan) {
				body["fault_plan"] = in.FaultPlan
			}
		}
		out, err = dstJSONCall(ctx, client, http.MethodPost, "/jobs", body)
	case "dst_status":
		job := strings.TrimSpace(in.Job)
		if job == "" {
			return "", errors.New("job is required")
		}
		path, reqClient := "/jobs/"+url.PathEscape(job), client
		if in.WaitSec > 0 {
			w := min(in.WaitSec, dstMCPMaxWaitSec)
			path += fmt.Sprintf("?wait=%d", w)
			reqClient = client.WithTimeout(time.Duration(w+10) * time.Second)
		}
		var m map[string]any
		m, err = dstJSONCall(ctx, reqClient, http.MethodGet, path, nil)
		if err == nil && m["state"] == "done" {
			var r map[string]any
			if res, rerr := client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(job)+"/result", nil); rerr == nil && json.Unmarshal(res, &r) == nil {
				m["result"] = r
			}
			if hints := mcpDoctorHints(m, r); len(hints) > 0 {
				m["doctor_hints"] = hints
			}
		}
		out = m
	case "dst_brief":
		id := strings.TrimSpace(in.Finding)
		if id == "" {
			return "", errors.New("finding is required")
		}
		out, err = dstJSONCall(ctx, client, http.MethodGet, "/findings/"+url.PathEscape(id)+"/brief", nil)
	case "dst_finding":
		id := strings.TrimSpace(in.Finding)
		if id == "" {
			return "", errors.New("finding is required")
		}
		var m map[string]any
		m, err = dstJSONCall(ctx, client, http.MethodGet, "/findings/"+url.PathEscape(id), nil)
		if err == nil {
			m["location"] = findingLocation(m)
			timeline := findingTimeline(m)
			if timeline == nil {
				timeline = []string{}
			}
			m["faults_in_words"] = timeline
			fid, _ := m["finding"].(string)
			m["fixcheck_cmd"] = fmt.Sprintf("fplus dst fixcheck %s -build -proof", cmp.Or(fid, id))
		}
		out = m
	case "dst_fixcheck":
		finding, image := strings.TrimSpace(in.Finding), strings.TrimSpace(in.Image)
		if finding == "" || image == "" {
			return "", errors.New("finding and image are required")
		}
		body := map[string]any{"kind": "fixcheck", "finding": finding, "image": image}
		if in.Idem != "" {
			body["idempotency_key"] = in.Idem
		}
		if in.Patch != "" {
			body["patch"] = in.Patch
		}
		if in.BudgetMin > 0 {
			body["budget_min"] = in.BudgetMin
		}
		if in.MemoryMiB > 0 {
			body["memory_mib"] = in.MemoryMiB
		}
		if in.VCPUs > 0 {
			body["vcpus"] = in.VCPUs
		}
		if in.Tier != "" {
			body["tier"] = in.Tier
		}
		var m map[string]any
		m, err = dstJSONCall(ctx, client, http.MethodPost, "/jobs", body)
		if err == nil && in.Proof {
			jobID, _ := m["job"].(string)
			rep, rerr := dstJSONCall(ctx, client, http.MethodPost, "/findings/"+url.PathEscape(finding)+"/report", map[string]any{"job": jobID, "cause": in.Cause, "patch": in.Patch})
			if rerr == nil {
				m["proof"] = rep
			} else {
				m["proof_error"] = rerr.Error()
			}
		}
		out = m
	case "dst_logs":
		out, err = dstMCPLogs(ctx, client, in.Job, in.TailLines)
	case "dst_credits":
		var m map[string]any
		m, err = dstJSONCall(ctx, client, http.MethodGet, "/credits", nil)
		if err == nil {
			if caps, cerr := dstJSONCall(ctx, client, http.MethodGet, "/caps", nil); cerr == nil {
				m["caps"] = caps
			} else {
				m["caps_error"] = cerr.Error()
			}
		}
		out = m
	default:
		return "", fmt.Errorf("no tool %s", name)
	}
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	return string(b), err
}

func dstMCPInit(dir, lang, cmd string, force bool) (map[string]any, error) {
	absDir, err := filepath.Abs(cmp.Or(strings.TrimSpace(dir), "."))
	if err != nil {
		return nil, err
	}
	// Only inside the directory fplus mcp runs in, its links followed: an agent's call never writes a verify.sh
	// anywhere else this user can write.
	if err := insideWorkdir(absDir); err != nil {
		return nil, err
	}
	var cliArgs []string
	if l := strings.TrimSpace(lang); l != "" {
		cliArgs = append(cliArgs, "-lang", l)
	}
	if c := strings.TrimSpace(cmd); c != "" {
		cliArgs = append(cliArgs, "-cmd", c)
	}
	if force {
		cliArgs = append(cliArgs, "-force")
	}
	var buf bytes.Buffer
	dstInitMu.Lock()
	orig, wdErr := os.Getwd()
	if wdErr != nil {
		err = wdErr
	} else if err = os.Chdir(absDir); err == nil {
		err = dstInit(&buf, cliArgs)
		_ = os.Chdir(orig)
	}
	dstInitMu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"dir": absDir,
		"files": []string{
			filepath.Join(absDir, ".fplus", "environment", "Dockerfile"),
			filepath.Join(absDir, ".fplus", "environment", "Dockerfile.dockerignore"),
			filepath.Join(absDir, ".fplus", "environment", "verify.sh"),
		},
		"output": buf.String(),
		"next_steps": []string{
			"Review .fplus/environment/Dockerfile and .fplus/environment/verify.sh",
			"Run: fplus dst image push -build -check <TEST_NAME>",
			"Call dst_hunt with the pushed image ID and test name",
		},
	}, nil
}

func mcpDoctorHints(m, r map[string]any) []map[string]string {
	var buf bytes.Buffer
	doctorHint(m, r, &buf)
	if buf.Len() == 0 {
		return nil
	}
	var cause, fix string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if s, ok := strings.CutPrefix(line, "Likely cause: "); ok {
			cause = s
		} else if s, ok := strings.CutPrefix(line, "Fix: "); ok {
			fix = s
		}
	}
	if cause == "" && fix == "" {
		return nil
	}
	return []map[string]string{{"cause": cause, "fix": fix}}
}

type mcpLogFile struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	Tail  string `json:"tail"`
}

func dstMCPLogs(ctx context.Context, client *api.Client, job string, lines int) (map[string]any, error) {
	job = strings.TrimSpace(job)
	if job == "" {
		return nil, errors.New("job is required")
	}
	if lines <= 0 {
		lines = dstMCPDefaultTailLines
	}
	gz, err := client.DstLogs(ctx, job)
	if err != nil {
		return nil, err
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("logs gzip: %w", err)
	}
	defer func() { _ = gr.Close() }()

	tr := tar.NewReader(gr)
	files := []mcpLogFile{}
	used, truncated := 0, false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("logs tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		b, err := readTailBytes(tr, dstMCPMaxEntryRead)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", hdr.Name, err)
		}
		tail, _ := tailLines(string(b), lines)
		if tail != "" && bytes.HasSuffix(b, []byte("\n")) {
			tail += "\n"
		}
		rem := dstMCPMaxLogsBytes - used
		if rem <= 0 {
			tail, truncated = "", true
		} else if len(tail) > rem {
			tail = tailUTF8Bytes(tail, rem)
			used += len(tail)
			truncated = true
		} else {
			used += len(tail)
		}
		files = append(files, mcpLogFile{Name: hdr.Name, Bytes: hdr.Size, Tail: tail})
	}
	return map[string]any{"job": job, "tail_lines": lines, "truncated": truncated, "files": files}, nil
}

func dstJSONCall(ctx context.Context, client *api.Client, method, path string, body any) (map[string]any, error) {
	raw, err := client.Dst(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return m, nil
}

func hasJSONObject(raw json.RawMessage) bool {
	s := bytes.TrimSpace(raw)
	return len(s) > 0 && !bytes.Equal(s, []byte("null"))
}

func tailUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := s[len(s)-maxBytes:]
	for len(cut) > 0 && !utf8.ValidString(cut) && (cut[0]&0xc0) == 0x80 {
		cut = cut[1:]
	}
	return cut
}

// readTailBytes streams r to EOF and returns at most the final maxBytes bytes
// using a bounded circular buffer so large log entries still return their EOF tail.
func readTailBytes(r io.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		_, err := io.Copy(io.Discard, r)
		return nil, err
	}
	t := &tailBuffer{max: maxBytes}
	if _, err := io.Copy(t, r); err != nil {
		return nil, err
	}
	return t.b, nil
}

// insideWorkdir refuses dir unless it is the working directory or under it, both with their symlinks resolved.
func insideWorkdir(dir string) error {
	wd, err := os.Getwd()
	if err == nil {
		wd, err = filepath.EvalSymlinks(wd)
	}
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(wd, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("dst_init: %s is outside %s, the directory fplus mcp runs in", dir, wd)
	}
	return nil
}
