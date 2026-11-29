package fplus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"exfun.app/fplus/api"
)

const codemodeUsage = `usage: fplus dst codemode [-team T] [-new-token]        connect your agent to code mode (exfun.app/codemode.md)
  codemode -publish TEMPLATE | -link APP             publish a template or get a fresh login link, with no MCP server
  codemode -share APP [-days 7] [-label L] | -shares APP | -share APP -unshare SHARE   read-only, revocable links
  codemode -handle H | -slug APP NAME [-private] | -slug-rm NAME | -viewer APP add|rm|list [LOGIN] | -links   stable links`

// dstCodemodeCmd is fplus dst codemode (beta): its flags are its own, apart from dstCmd's.
func dstCodemodeCmd(ctx context.Context, client *api.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("dst codemode", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the API's answer as it came")
	team := fs.String("team", "", "a team of yours other than this machine's")
	days := fs.Int("days", 7, "-share: days the link lasts, at most 30")
	label := fs.String("label", "", "-share: a note on the share")
	cmPublish := fs.String("publish", "", "publish this template (dst-dashboard, dst-finding, dst-coverage) here, with no MCP server, and print its login link")
	cmLink := fs.String("link", "", "a fresh login link for this app of yours")
	cmHandle := fs.String("handle", "", "set the team's handle, the first part of its apps' stable links (exfun.app/HANDLE/SLUG)")
	cmSlug := fs.String("slug", "", "-slug APP NAME gives the app a stable link, exfun.app/HANDLE/NAME (-private: team members only, no viewers)")
	cmSlugRm := fs.String("slug-rm", "", "-slug-rm NAME removes the stable link NAME (and its viewers)")
	cmPrivate := fs.Bool("private", false, "-slug: team members only (no viewer list)")
	cmViewer := fs.String("viewer", "", "-viewer APP add|rm LOGIN, or -viewer APP list: who outside the team may view the app's stable link")
	cmLinks := fs.Bool("links", false, "the team's handle and its apps' stable links")
	cmShare := fs.String("share", "", "a read-only share link to this app of yours, for someone away (-days, -label)")
	cmShares := fs.String("shares", "", "this app's live share links")
	cmUnshare := fs.String("unshare", "", "revoke this share (shr_…) of the app given by -share")
	cmNewToken := fs.Bool("new-token", false, "make a 30-day DST token for the MCP server and print it (once); without it, the command uses EXFUN_DST_TOKEN")
	rest, err := ParseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 && rest[0] == "help" {
		return errors.New(codemodeUsage)
	}
	if *team != "" {
		client = client.ForTeam(*team)
	}
	call := func(method, path string, in any) (json.RawMessage, error) { return client.Dst(ctx, method, path, in) }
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
	// Stable links: the team's handle, an app's slug, its viewers, and the list.
	if *cmSlugRm != "" {
		raw, err := call(http.MethodDelete, "/links/apps/"+url.PathEscape(*cmSlugRm), nil)
		if err != nil {
			return err
		}
		return show(raw, func(map[string]any) { _, _ = fmt.Fprintf(out, "Removed the stable link %s.\n", *cmSlugRm) })
	}
	if *cmHandle != "" || *cmSlug != "" || *cmViewer != "" || *cmLinks {
		return codemodeLinks(call, show, out, *cmHandle, *cmSlug, *cmPrivate, *cmViewer, *cmLinks, rest)
	}
	if len(rest) != 0 {
		return errors.New(codemodeUsage)
	}
	mcpURL := strings.TrimSuffix(cmp.Or(os.Getenv("EXFUN_CODEMODE_URL"), "https://mcp.agentic.gdn"), "/") + "/mcp/" + client.Tenant()
	// -publish and -link call code mode's tool here, for an agent that
	// can't add an MCP server to itself mid-session, as this machine's
	// DST token or sign-in: no token is made. (With a sign-in, code mode
	// keeps a token of its own for the team's apps.)
	if *cmPublish != "" || *cmLink != "" || *cmShare != "" || *cmShares != "" {
		authz := ""
		if tok := os.Getenv("EXFUN_DST_TOKEN"); tok != "" {
			authz = "Bearer " + tok
		} else if a, err := client.Authorization(ctx); err == nil {
			authz = a
		} else {
			return err
		}
		tool, arg := "publish", map[string]any{"template": *cmPublish}
		if *cmLink != "" {
			tool, arg = "link", map[string]any{"app": *cmLink}
		}
		// Share links are code mode's apps.share, apps.shares and apps.unshare, run through its execute tool.
		if *cmShare != "" || *cmShares != "" {
			call := map[string]any{"app": cmp.Or(*cmShare, *cmShares)}
			method := "shares"
			switch {
			case *cmUnshare != "":
				method, call["share"] = "unshare", *cmUnshare
			case *cmShare != "":
				method = "share"
				call["days"] = *days
				if *label != "" {
					call["label"] = *label
				}
			}
			b, _ := json.Marshal(call)
			tool, arg = "execute", map[string]any{"code": "return await apps." + method + "(" + string(b) + ");"}
		}
		text, err := codemodeCall(ctx, mcpURL, authz, tool, arg)
		if err != nil {
			return err
		}
		if *asJSON {
			_, err = fmt.Fprintln(out, text)
			return err
		}
		if tool == "execute" {
			return printShares(out, text)
		}
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil || m == nil {
			_, err = fmt.Fprintln(out, text)
			return err
		}
		_, _ = fmt.Fprintf(out, "app: %v\norigin: %v\n", m["app"], m["origin"])
		if l, ok := m["login"].(map[string]any); ok {
			_, _ = fmt.Fprintf(out, "login link: %v (until %v)\n", l["url"], l["expires_at"])
		}
		_, err = fmt.Fprintf(out, "The login link works once, soon: for a fresh one later, fplus dst codemode -link %v\n", cmp.Or(m["app"], any("APP")))
		return err
	}
	// The MCP server for the person's agent: the command that adds it,
	// with the environment's token, or a fresh one only when asked for
	// (-new-token: each run would otherwise leave another live token).
	tok := os.Getenv("EXFUN_DST_TOKEN")
	if tok == "" && !*cmNewToken {
		_, err := fmt.Fprintf(out, "Add code mode to Claude Code with a DST token of team %[1]s:\n\n  claude mcp add --transport http fplus-dst %[2]s --header \"Authorization: Bearer $EXFUN_DST_TOKEN\"\n\nNo token in EXFUN_DST_TOKEN here: fplus dst codemode -new-token makes one (30 days, shown once) and prints the command with it.\nOr, with no MCP server: fplus dst codemode -publish dst-dashboard (prints the app and its login link).\nDocs: exfun.app/codemode.md\n", client.Tenant(), mcpURL)
		return err
	}
	if tok == "" {
		raw, err := client.Dst(ctx, http.MethodPost, "/tokens", map[string]any{"name": "codemode-" + strconv.FormatInt(time.Now().Unix(), 36), "days": 30})
		if err != nil {
			return err
		}
		var m struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &m); err != nil || m.Token == "" {
			return fmt.Errorf("no token in the answer to POST tokens: %s", raw)
		}
		tok = m.Token
	}
	_, err = fmt.Fprintf(out, "Add code mode to Claude Code (the token is shown once; it calls as you, in team %[1]s, for 30 days):\n\n  claude mcp add --transport http fplus-dst %[2]s --header \"Authorization: Bearer %[3]s\"\n\nThen ask your agent to call publish with a template, and open the login link it returns:\n  {\"template\": \"dst-dashboard\"}  team %[1]s at a glance, live: findings, jobs, spend, coverage\n  {\"template\": \"dst-finding\"}    one finding: failure, verdict, replay command, causality curve\n  {\"template\": \"dst-coverage\"}   each test's coverage state and the core-hours behind it\nOr, with no MCP server: fplus dst codemode -publish dst-dashboard (prints the app and its login link).\nDocs: exfun.app/codemode.md\n", client.Tenant(), mcpURL, tok)
	return err
}
