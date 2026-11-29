package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Client calls fplusd's API for one tenant as one person.
type Client struct {
	server   string // scheme://host
	base     string // ends in /v1/tenants/{tenant}
	tenant   string
	dst      string // the dst service's DST API: /v1/dst/teams/{tenant}
	auth     Auth
	http     *http.Client
	instance string
}

// SetInstance names the process calling, sent with each call as
// X-Fplus-Instance: fplusd tells a worker restarted (its old sessions died)
// from another process running under the same name (they did not). Set it
// once, before the first call.
func (c *Client) SetInstance(id string) { c.instance = id }

// NewInstance is a random id for a process starting.
func NewInstance() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Auth returns the Authorization header to send, such as "Bearer <token>",
// renewing the token first if needed. It may be nil to send none.
type Auth func(context.Context) (string, error)

// Token is an Auth that sends the same bearer token every time.
func Token(token string) Auth {
	return func(context.Context) (string, error) { return "Bearer " + token, nil }
}

// Authorization is the Authorization header this client sends (renewed
// first if needed), for a call to a service beside fplusd that takes the
// same sign-in, such as code mode.
func (c *Client) Authorization(ctx context.Context) (string, error) {
	if c.auth == nil {
		return "", errors.New("api: no sign-in")
	}
	return c.auth(ctx)
}

// NewClient returns a client for tenant on the server at serverURL, such as
// "https://fplus.example.com", signed in with auth. httpClient may be nil.
func NewClient(serverURL, tenant string, auth Auth, httpClient *http.Client) (*Client, error) {
	u, err := url.Parse(serverURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("api: server URL %q must be http(s)://host", serverURL)
	}
	if tenant == "" {
		return nil, errors.New("api: no tenant")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	server := strings.TrimRight(u.String(), "/")
	return &Client{
		server: server,
		base:   server + "/v1/tenants/" + url.PathEscape(tenant),
		tenant: tenant,
		dst:    server + "/v1/dst/teams/" + url.PathEscape(tenant),
		auth:   auth,
		http:   httpClient,
	}, nil
}

// GetLoginInfo fetches how to sign in. It needs no token.
func GetLoginInfo(ctx context.Context, serverURL string, httpClient *http.Client) (LoginInfo, error) {
	c, err := NewClient(serverURL, "-", nil, httpClient)
	if err != nil {
		return LoginInfo{}, err
	}
	var out LoginInfo
	err = c.call(ctx, http.MethodGet, c.server+"/v1/login-info", nil, &out)
	return out, err
}

// Teams lists the tenants the signed-in GitHub login is in, whatever the
// client's own tenant.
func (c *Client) Teams(ctx context.Context) ([]string, error) {
	var out []string
	err := c.call(ctx, http.MethodGet, c.server+"/v1/teams", nil, &out)
	return out, err
}

// StartTeam makes a team (a tenant) of the signed-in person's own, named
// after their GitHub login, and returns its name.
func (c *Client) StartTeam(ctx context.Context) (string, error) {
	var out struct {
		Team string `json:"team"`
	}
	err := c.call(ctx, http.MethodPost, c.server+"/v1/teams", nil, &out)
	return out.Team, err
}

// ErrNoContent is a call answered 204, where the caller wanted a body.
var ErrNoContent = errors.New("api: no content")

// RawBody marks a request body that is sent as is, not as JSON.
type RawBody []byte

// Upload is a request body streamed from a reader, of a known size and
// type.
type Upload struct {
	R           io.Reader
	Size        int64
	ContentType string
}

// Socket opens the tenant's WebSocket, signed in as the client is. Sent
// {"t":"sub","feed":-1}, it follows the tenant's feed from now: each write's
// changes come as one Feed.
func (c *Client) Socket(ctx context.Context) (*websocket.Conn, error) {
	h := http.Header{}
	if c.auth != nil {
		header, err := c.auth(ctx)
		if err != nil {
			return nil, err
		}
		h.Set("Authorization", header)
	}
	// The handshake's time is ctx's: the API's client times out each
	// request, which a socket must outlive.
	conn, _, err := websocket.Dial(ctx, c.base+"/ws", &websocket.DialOptions{HTTPHeader: h, HTTPClient: &http.Client{Transport: c.http.Transport}})
	return conn, err
}

// DstEvents opens the team's live events (docs/api.md "Live events"): a
// hello, what came after since, then each event as it happens, one JSON
// object a message.
func (c *Client) DstEvents(ctx context.Context, since int64) (*websocket.Conn, error) {
	h := http.Header{}
	if c.auth != nil {
		header, err := c.auth(ctx)
		if err != nil {
			return nil, err
		}
		h.Set("Authorization", header)
	}
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("%s/events?since=%d", c.dst, since), &websocket.DialOptions{HTTPHeader: h, HTTPClient: &http.Client{Transport: c.http.Transport}})
	if err == nil {
		conn.SetReadLimit(4 << 20)
	}
	return conn, err
}

// Call makes one request of the tenant's API: method on path, under
// /v1/tenants/{tenant}, sending in as JSON (nil: no body) and decoding the
// answer into out (a *[]byte takes it as it came; nil: none). fplus's
// commands call fplusd with it; what the worker calls has methods of its
// own, the contract it depends on.
func (c *Client) Call(ctx context.Context, method, path string, in, out any) error {
	return c.call(ctx, method, c.base+path, in, out)
}

// call makes one request, and makes it once more, about 2 s later, if
// fplusd answers 5xx: a release rolling out restarts a team's object, and
// the next request finds it up. An upload, read as it is sent, is not.
func (c *Client) call(ctx context.Context, method, url string, in, out any) error {
	// A job submitted, whatever its body's type, carries a key of its own, so
	// the retry below (its job may have been queued) answers that job, never a second.
	if method == http.MethodPost && c.dst != "" && url == c.dst+"/jobs" {
		in = withIdempotencyKey(in)
	}
	err := c.call1(ctx, method, url, in, out)
	var se *StatusError
	if _, streamed := in.(Upload); streamed || !errors.As(err, &se) || se.Status < 500 {
		return err
	}
	select {
	case <-ctx.Done():
		return err
	case <-time.After(RetryAfter):
	}
	return c.call1(ctx, method, url, in, out)
}

// withIdempotencyKey is a JSON body as an object with an idempotency_key (a
// new one, unless it has one); a body that is not an object, as it is.
func withIdempotencyKey(in any) any {
	b, err := json.Marshal(in)
	var m map[string]any
	if err != nil || json.Unmarshal(b, &m) != nil || m == nil {
		return in
	}
	if m["idempotency_key"] == nil {
		m["idempotency_key"] = NewInstance()
	}
	return m
}

// RetryAfter is how long call waits before its one retry; tests shorten it.
var RetryAfter = 2 * time.Second

func (c *Client) call1(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	contentType := ""
	switch v := in.(type) {
	case nil:
	case RawBody:
		body, contentType = bytes.NewReader(v), "application/jsonl"
	case Upload:
		body, contentType = v.R, v.ContentType
	default:
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(b), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if u, ok := in.(Upload); ok {
		req.ContentLength = u.Size
	}
	if c.instance != "" {
		req.Header.Set("X-Fplus-Instance", c.instance)
	}
	if c.auth != nil {
		header, err := c.auth(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", header)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		var e Error
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return &StatusError{Status: resp.StatusCode, Message: e.Message}
	}
	if out == nil {
		return nil
	}
	if resp.StatusCode == http.StatusNoContent {
		return ErrNoContent
	}
	if b, ok := out.(*[]byte); ok {
		*b, err = io.ReadAll(resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Tenant is the team the client calls for.
func (c *Client) Tenant() string { return c.tenant }

// Server is the server's base URL (scheme://host).
func (c *Client) Server() string { return c.server }

// Dst calls the DST API (docs/api.md), the dst service's
// /v1/dst/teams/{team}, at path, and returns its answer as
// it came (nothing, for 204).
func (c *Client) Dst(ctx context.Context, method, path string, in any) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, method, c.dst+path, in, &out)
	if errors.Is(err, ErrNoContent) {
		return nil, nil
	}
	return out, err
}

// WithTimeout is the same client with calls that may take d, for the few
// that answer slowly (an agent's ask).
func (c *Client) WithTimeout(d time.Duration) *Client {
	h := *c.http
	h.Timeout = d
	cc := *c
	cc.http = &h
	return &cc
}

// ForTeam is the same client, calling the DST API of another team: one its
// person just made, which no config on this machine names yet.
func (c *Client) ForTeam(team string) *Client {
	d := *c
	d.tenant, d.base, d.dst = team, c.server+"/v1/tenants/"+url.PathEscape(team), c.server+"/v1/dst/teams/"+url.PathEscape(team)
	return &d
}

// CreateDstTeam makes a team of which the caller, signed in, is admin;
// ownCreditOnly has its jobs spend only its own credit, never anyone's
// welcome credit.
func (c *Client) CreateDstTeam(ctx context.Context, name string, ownCreditOnly bool) (json.RawMessage, error) {
	var out json.RawMessage
	body := map[string]any{"name": name}
	if ownCreditOnly {
		body["own_credit_only"] = true
	}
	err := c.call(ctx, http.MethodPost, c.server+"/v1/dst/teams", body, &out)
	return out, err
}

// ListDstTeams is the teams the signed-in person is in.
func (c *Client) ListDstTeams(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, http.MethodGet, c.server+"/v1/dst/teams", nil, &out)
	return out, err
}

// DstFindingTeam is the team a finding is in, found by its ID alone (GET /v1/dst/findings/{id}), for a caller who may
// read that team.
func (c *Client) DstFindingTeam(ctx context.Context, id string) (string, error) {
	var out struct {
		Team string `json:"team"`
	}
	err := c.call(ctx, http.MethodGet, c.server+"/v1/dst/findings/"+url.PathEscape(id), nil, &out)
	return out.Team, err
}

// PutDstImagePart sends part n of a DST API image.
func (c *Client) PutDstImagePart(ctx context.Context, sha string, n int, part []byte) error {
	// A 16 MB part on a slow link outlasts the usual 30 s: no timeout.
	return c.WithTimeout(0).call(ctx, http.MethodPut, fmt.Sprintf("%s/images/%s/parts/%d", c.dst, sha, n), RawBody(part), nil)
}

// DstLogs is a DST job's logs, gzipped, as its host uploaded them.
func (c *Client) DstLogs(ctx context.Context, job string) ([]byte, error) {
	var b []byte
	// Up to 20 MB on a slow link outlasts the usual 30 s: no timeout.
	err := c.WithTimeout(0).call(ctx, http.MethodGet, c.dst+"/jobs/"+url.PathEscape(job)+"/logs", nil, &b)
	return b, err
}

// DstImagePart is one part of a pushed image, as it was sent: a slice of its tar (fplus dst image pull).
func (c *Client) DstImagePart(ctx context.Context, image string, n int) ([]byte, error) {
	var b []byte
	err := c.WithTimeout(0).call(ctx, http.MethodGet, c.dst+"/images/"+url.PathEscape(image)+"/parts/"+strconv.Itoa(n), nil, &b)
	return b, err
}

// DstImageParts says which parts of an image being pushed are up already.
func (c *Client) DstImageParts(ctx context.Context, sha string) ([]int, error) {
	var out struct {
		Parts []int `json:"parts"`
	}
	err := c.call(ctx, http.MethodGet, c.dst+"/images/"+url.PathEscape(sha)+"/parts", nil, &out)
	return out.Parts, err
}
