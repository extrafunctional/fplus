// Package login signs a person in to a fplus server through GitHub's device
// flow and keeps the resulting token for later commands. The flow needs only
// the GitHub App's client ID, which is public, so nothing secret is built
// into the CLI or configured by hand.
package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultGitHub is the web root the device flow talks to.
const DefaultGitHub = "https://github.com"

// renewBefore is how close to lapsing a token is renewed.
const renewBefore = 5 * time.Minute

// Token is a GitHub user access token and what is needed to renew it.
type Token struct {
	Access  string `json:"access"`
	Refresh string `json:"refresh,omitempty"`
	// Expires is when Access lapses; zero means it does not.
	Expires time.Time `json:"expires,omitzero"`
	// Home is the machine and file a file store saved it in. GitHub's
	// refresh token is single-use, so a copy of the file elsewhere (another
	// machine, a copied home) must not renew it: the first copy to renew
	// would end the login of all the others.
	Home string `json:"home,omitempty"`
	// copied is set on loading a token whose Home is another.
	copied bool
}

// Flow talks to GitHub on behalf of one GitHub App.
type Flow struct {
	ClientID string
	GitHub   string // web root; defaults to DefaultGitHub
	// Server is fplusd's root: a token is renewed there, as GitHub wants the
	// App's secret for it, which only fplusd has.
	Server string
	HTTP   *http.Client // optional

	// pause waits between polls, reporting false if ctx ended first. Tests
	// replace it so they need not wait.
	pause func(ctx context.Context, d time.Duration) bool
}

// Device signs a person in. It asks GitHub for a one-time code, hands the
// code and the page to enter it on to show, and waits until the person has
// entered it, declined, or let it lapse.
func (f Flow) Device(ctx context.Context, show func(page, code string)) (Token, error) {
	p, err := f.Begin(ctx)
	if err != nil {
		return Token{}, err
	}
	show(p.Page, p.UserCode)
	return f.Finish(ctx, p)
}

// Pending is a device sign-in begun: the code its person enters on the
// page, and what polling for its token needs. Short-lived (Expires); kept
// only by whoever began it, for as long as it waits.
type Pending struct {
	DeviceCode string    `json:"device_code"`
	UserCode   string    `json:"user_code"`
	Page       string    `json:"verification_uri"`
	Interval   int       `json:"interval"`
	Expires    time.Time `json:"expires"`
}

// Begin starts a device sign-in: show its person Page and UserCode, then
// Finish it, in this process or a later one.
func (f Flow) Begin(ctx context.Context) (Pending, error) {
	var start struct {
		Pending
		ExpiresIn int `json:"expires_in"`
		reply
	}
	if err := f.post(ctx, "/login/device/code", url.Values{"client_id": {f.ClientID}}, &start); err != nil {
		return Pending{}, err
	}
	if err := start.failure(); err != nil {
		return Pending{}, err
	}
	p := start.Pending
	p.Expires = time.Now().Add(time.Duration(start.ExpiresIn) * time.Second)
	return p, nil
}

// Finish waits for its person to enter a pending sign-in's code, and
// returns the token; until ctx ends.
func (f Flow) Finish(ctx context.Context, p Pending) (Token, error) {
	interval := time.Duration(p.Interval) * time.Second
	ask := url.Values{
		"client_id":   {f.ClientID},
		"device_code": {p.DeviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	for {
		if !f.wait(ctx, interval) {
			return Token{}, ctx.Err()
		}
		var granted grant
		if err := f.post(ctx, "/login/oauth/access_token", ask, &granted); err != nil {
			return Token{}, err
		}
		switch granted.Error {
		case "":
			return granted.token(), nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second // as GitHub asks of a client polling too fast
		default:
			return Token{}, granted.failure()
		}
	}
}

// Renew trades a token's refresh token for a new token, through fplusd.
func (f Flow) Renew(ctx context.Context, t Token) (Token, error) {
	if t.Refresh == "" {
		return Token{}, errors.New("the login cannot be renewed")
	}
	var granted grant
	err := f.postTo(ctx, strings.TrimRight(f.Server, "/")+"/v1/login/renew", url.Values{"refresh_token": {t.Refresh}}, &granted)
	if err != nil {
		return Token{}, err
	}
	if err := granted.failure(); err != nil {
		return Token{}, err
	}
	return granted.token(), nil
}

// reply is the part of every GitHub answer that says it failed.
type reply struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

func (r reply) failure() error {
	switch {
	case r.Error == "":
		return nil
	case r.Description != "":
		return fmt.Errorf("GitHub: %s", r.Description)
	}
	return fmt.Errorf("GitHub: %s", strings.ReplaceAll(r.Error, "_", " "))
}

type grant struct {
	Access         string `json:"access_token"`
	Refresh        string `json:"refresh_token"`
	ExpiresSeconds int    `json:"expires_in"`
	reply
}

func (g grant) token() Token {
	t := Token{Access: g.Access, Refresh: g.Refresh}
	if g.ExpiresSeconds > 0 {
		t.Expires = time.Now().Add(time.Duration(g.ExpiresSeconds) * time.Second)
	}
	return t
}

// post sends a form to GitHub and decodes its JSON answer into out. GitHub
// reports most failures of this flow in the body of a 200, so only the
// transport and the decoding can fail here.
func (f Flow) post(ctx context.Context, path string, form url.Values, out any) error {
	root := f.GitHub
	if root == "" {
		root = DefaultGitHub
	}
	return f.postTo(ctx, strings.TrimRight(root, "/")+path, form, out)
}

func (f Flow) postTo(ctx context.Context, url string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	client := f.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("GitHub answered %s with something that is not JSON", resp.Status)
	}
	return nil
}

func (f Flow) wait(ctx context.Context, d time.Duration) bool {
	if f.pause != nil {
		return f.pause(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Credentials returns a function producing the Authorization header for a
// server from the login kept in store. A token about to lapse is renewed
// first, with the Flow that flow provides, and the renewed token is kept.
// GitHub's refresh token is single-use, so renewals are taken in turn under
// the store's lock: one that waited reads the store again and uses the
// token the first renewed, and a renewal that lost a race it could not see
// (a copy of the store elsewhere) uses whatever token is kept by then.
func Credentials(store Store, server string, flow func(context.Context) (Flow, error)) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		t, err := store.Load(server)
		if err != nil {
			return "", err
		}
		if !lapsing(t) {
			return "Bearer " + t.Access, nil
		}
		if l, ok := store.(locker); ok {
			unlock, err := l.lock()
			if err != nil {
				return "", err
			}
			defer unlock()
			if t, err = store.Load(server); err != nil {
				return "", err
			}
			if !lapsing(t) {
				return "Bearer " + t.Access, nil
			}
		}
		// Bounded: a renewal that hangs would hold every other fplus at the lock.
		rctx, cancel := context.WithTimeout(ctx, RenewWait)
		defer cancel()
		if t.copied {
			return "", ErrCopied
		}
		f, err := flow(rctx)
		if err != nil {
			return "", fmt.Errorf("%w (renewing it failed: %v)", ErrLapsed, err)
		}
		renewed, err := f.Renew(rctx, t)
		if err != nil {
			if now, lerr := store.Load(server); lerr == nil && now.Refresh != t.Refresh && !lapsing(now) {
				return "Bearer " + now.Access, nil
			}
			return "", fmt.Errorf("%w (renewing it failed: %v)", ErrLapsed, err)
		}
		if err := store.Save(server, renewed); err != nil {
			return "", err
		}
		return "Bearer " + renewed.Access, nil
	}
}

// ErrLapsed is a login that lapsed and could not be renewed: only the
// person can sign in again, so a command fails at once and says how.
var ErrLapsed = errors.New("the GitHub sign-in has lapsed: run fplus login")

// ErrCopied is a login copied from another machine or home, about to lapse:
// renewing it here would end it there.
var ErrCopied = errors.New("this GitHub sign-in was copied from another machine or home, and only that one can renew it: run fplus login here")

// RenewWait bounds a renewal, and the wait for another process's.
var RenewWait = 30 * time.Second

func lapsing(t Token) bool { return !t.Expires.IsZero() && time.Until(t.Expires) < renewBefore }
