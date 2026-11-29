package fplus

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"exfun.app/fplus/api"
)

// codemode -publish calls code mode's publish tool as one stateless
// tools/call, with the team's token, and hands back the tool's text; a
// tool error is an error.
func TestCodemodeCallIsOneToolsCall(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("authorization") != "Bearer dstt_x" {
			t.Errorf("auth %q", r.Header.Get("authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		if strings.Contains(string(b), `"nope"`) {
			_, _ = io.WriteString(w, `{"result":{"isError":true,"content":[{"type":"text","text":"no app nope"}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"result":{"content":[{"type":"text","text":"{\"app\":\"a1\"}"}]}}`)
	}))
	defer srv.Close()
	text, err := codemodeCall(context.Background(), srv.URL, "Bearer dstt_x", "publish", map[string]any{"template": "dst-dashboard"})
	if err != nil || text != `{"app":"a1"}` || got["method"] != "tools/call" || got["params"].(map[string]any)["name"] != "publish" {
		t.Fatalf("publish: %q %v %v", text, err, got)
	}
	if _, err := codemodeCall(context.Background(), srv.URL, "Bearer dstt_x", "link", map[string]any{"app": "nope"}); err == nil || !strings.Contains(err.Error(), "no app nope") {
		t.Fatalf("tool error: %v", err)
	}
}

// A second run of codemode makes a token of another name (a fixed name would
// be refused as taken), and -publish and -link make none: they call code
// mode as this machine's DST token or sign-in.
func TestCodemodeTokensRunTwiceAndPublishMakesNone(t *testing.T) {
	var names []string
	var mcpAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/dst/teams/acme/tokens":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			for _, n := range names {
				if n == m["name"] {
					http.Error(w, `{"error":"a token named that exists"}`, http.StatusConflict)
					return
				}
			}
			names = append(names, m["name"].(string))
			_, _ = io.WriteString(w, `{"token":"dstt_fresh","expires_at":"2026-12-25T00:00:00Z"}`)
		case r.URL.Path == "/mcp/acme":
			mcpAuth = append(mcpAuth, r.Header.Get("authorization"))
			_, _ = io.WriteString(w, `{"result":{"content":[{"type":"text","text":"{\"app\":\"a1\",\"origin\":\"https://a1.example\",\"login\":{\"url\":\"https://a1.example/__login?t=x\",\"expires_at\":\"soon\"}}"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho_me"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EXFUN_DST_TOKEN", "")
	t.Setenv("EXFUN_CODEMODE_URL", srv.URL)
	var out bytes.Buffer
	if err := dstCmd(context.Background(), client, []string{"codemode"}, &out); err != nil || len(names) != 0 {
		t.Fatalf("bare codemode makes no token: %v %v", err, names)
	}
	if err := dstCmd(context.Background(), client, []string{"codemode", "-new-token"}, &out); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // names are made of seconds
	if err := dstCmd(context.Background(), client, []string{"codemode", "-new-token"}, &out); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(names) != 2 || !strings.HasPrefix(names[0], "codemode-") || !strings.Contains(out.String(), "claude mcp add --transport http fplus-dst ") {
		t.Fatalf("names %v:\n%s", names, out.String())
	}
	out.Reset()
	for _, args := range [][]string{{"codemode", "-publish", "dst-dashboard"}, {"codemode", "-link", "a1"}} {
		if err := dstCmd(context.Background(), client, args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(names) != 2 || len(mcpAuth) != 2 || mcpAuth[0] != "Bearer gho_me" || !strings.Contains(out.String(), "login link: https://a1.example/__login?t=x") {
		t.Fatalf("names %v auth %v:\n%s", names, mcpAuth, out.String())
	}
}

// codemode -share, -shares and -unshare run code mode's apps.share, shares and
// unshare through its execute tool, and say what came of it.
func TestCodemodeShareLinks(t *testing.T) {
	var codes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		if m.Params.Name != "execute" {
			t.Errorf("tool %q", m.Params.Name)
		}
		code, _ := m.Params.Arguments["code"].(string)
		codes = append(codes, code)
		answer := `[{"share":"shr_1","expires_at":"2026-12-02","created_by":"ana","label":"for bo"}]`
		switch {
		case strings.Contains(code, "apps.share("):
			answer = `{"share":"shr_1","app":"a1","expires_at":"2026-12-02","url":"https://a1.example/__share?t=x"}`
		case strings.Contains(code, "apps.unshare("):
			answer = `{"app":"a1","share":"shr_1","revoked":true}`
		}
		b, _ := json.Marshal(answer)
		_, _ = io.WriteString(w, `{"result":{"content":[{"type":"text","text":`+string(b)+`}]}}`)
	}))
	defer srv.Close()
	client, err := api.NewClient(srv.URL, "acme", api.Token("gho_me"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EXFUN_DST_TOKEN", "dstt_x")
	t.Setenv("EXFUN_CODEMODE_URL", srv.URL)
	run := func(args ...string) string {
		var out bytes.Buffer
		if err := dstCmd(context.Background(), client, append([]string{"codemode"}, args...), &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	if out := run("-share", "a1", "-label", "for bo"); !strings.Contains(out, "share link (read-only, app a1, until 2026-12-02): https://a1.example/__share?t=x") || codes[0] != `return await apps.share({"app":"a1","days":7,"label":"for bo"});` {
		t.Fatalf("%q %q", out, codes)
	}
	if run("-share", "a1", "-days", "30"); codes[1] != `return await apps.share({"app":"a1","days":30});` {
		t.Fatal(codes[1])
	}
	if out := run("-shares", "a1"); !strings.Contains(out, "shr_1  until 2026-12-02  by ana  for bo") {
		t.Fatal(out)
	}
	if out := run("-share", "a1", "-unshare", "shr_1"); !strings.Contains(out, "Revoked shr_1 of app a1") || codes[3] != `return await apps.unshare({"app":"a1","share":"shr_1"});` {
		t.Fatalf("%q %q", out, codes[3])
	}
}
