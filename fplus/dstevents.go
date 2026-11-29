package fplus

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"exfun.app/fplus/api"
	"github.com/coder/websocket/wsjson"
)

// event is one of a team's live events (docs/api.md "Live events"): its
// number, its type, and the row it carries.
type event struct {
	Seq        int64          `json:"seq"`
	Type       string         `json:"type"`
	Job        map[string]any `json:"job"`
	Hypothesis map[string]any `json:"hypothesis"`
}

// eventSeq is the team's last event number: what to subscribe since, read
// before what it then fetches.
func eventSeq(ctx context.Context, client *api.Client) (int64, error) {
	raw, err := client.Dst(ctx, http.MethodGet, "/events/seq", nil)
	if err != nil {
		return 0, err
	}
	var s struct{ Seq int64 }
	err = json.Unmarshal(raw, &s)
	return s.Seq, err
}

// followJob follows job ref over the team's live events until it ends,
// showing each change; an error when the events can't be had, and the
// caller polls instead.
func followJob(ctx context.Context, client *api.Client, ref string, show func(map[string]any)) error {
	seq, err := eventSeq(ctx, client)
	if err != nil {
		return err
	}
	get := func() (map[string]any, error) {
		raw, err := client.Dst(ctx, http.MethodGet, "/jobs/"+url.PathEscape(ref), nil)
		var m map[string]any
		if err == nil {
			err = json.Unmarshal(raw, &m)
		}
		return m, err
	}
	m, err := get()
	if err != nil || m["state"] == "done" {
		return err
	}
	show(m)
	conn, err := client.DstEvents(ctx, seq)
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	for {
		var e event
		if err := wsjson.Read(ctx, conn, &e); err != nil {
			return err
		}
		switch {
		case e.Type == "reset":
			if m, err = get(); err != nil || m["state"] == "done" {
				return err
			}
			show(m)
		case e.Type == "job" && e.Job["job"] == m["job"]:
			if e.Job["state"] == "done" {
				return nil
			}
			show(e.Job)
		}
	}
}

// awaitEvent waits, over the team's live events since seq, for one of
// type kind (or a reset), or for most to pass: nil either way; an error
// when the events can't be had.
func awaitEvent(ctx context.Context, client *api.Client, seq int64, kind string, most time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	conn, err := client.DstEvents(ctx, seq)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil
		}
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	for {
		var e event
		if err := wsjson.Read(ctx, conn, &e); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil
			}
			return err
		}
		if e.Type == kind || e.Type == "reset" {
			return nil
		}
	}
}
