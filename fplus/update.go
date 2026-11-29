package fplus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"
)

// Variant is this build of fplus, as its downloads name it: "" for the
// release; another build sets its own.
var Variant = ""

// ThisSHA is the sha256 of this fplus binary, "" if it cannot tell: what
// exfun.app publishes beside each download.
var ThisSHA = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	f, err := os.Open(exe)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
})

// fplusCompat is what this fplus speaks of the server's API. The server announces the lowest it still serves fully
// (GET /v1/fplus/compat); raise both together only when an older fplus would
// break against the server, never for a new command alone.
const fplusCompat = 1

// updateState is what the notice remembers on this machine: the newest release and the server's floor, when it last
// looked, and when it last said so.
type updateState struct {
	Checked time.Time `json:"checked"`
	Newest  string    `json:"newest"`
	Floor   int       `json:"floor"`
	Warned  time.Time `json:"warned"`
}

// fetchUpdate reads the newest release's version (where releases/latest redirects) and the server's compatibility
// floor, a few seconds at most each.
func fetchUpdate(ctx context.Context, server string) (newest string, floor int) {
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if req, err := http.NewRequestWithContext(c, http.MethodHead, releases+"/latest", nil); err == nil {
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = res.Body.Close()
			if v := path.Base(res.Request.URL.Path); semver(v) != nil {
				newest = v
			}
		}
	}
	var f struct {
		Floor int `json:"floor"`
	}
	if req, err := http.NewRequestWithContext(c, http.MethodGet, server+"/v1/fplus/compat", nil); err == nil {
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = json.NewDecoder(io.LimitReader(res.Body, 256)).Decode(&f)
			_ = res.Body.Close()
		}
	}
	return newest, f.Floor
}

// updateNotice is the line to print, or none, from what the last check saw, so it never waits: when the server needs a
// newer fplus than this (its floor is above fplusCompat), or a newer release than current exists; at most once a day.
// refresh, when the last check is a day old, checks again and saves it (run it in the background).
func updateNotice(ctx context.Context, server, file, current string, now time.Time, fetch func(context.Context, string) (string, int)) (line string, refresh func()) {
	var st updateState
	if b, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	save := func(st updateState) {
		if b, err := json.Marshal(st); err == nil {
			_ = os.MkdirAll(filepath.Dir(file), 0o700)
			_ = os.WriteFile(file, b, 0o600)
		}
	}
	if now.Sub(st.Warned) >= 24*time.Hour {
		switch {
		case st.Floor > fplusCompat:
			line = "fplus: the server needs a newer fplus: fplus update"
		case st.Newest != "" && newer(st.Newest, current):
			line = fmt.Sprintf("fplus: a newer fplus (%s) is available: fplus update", st.Newest)
		}
		if line != "" {
			st.Warned = now
			save(st)
		}
	}
	if now.Sub(st.Checked) >= 24*time.Hour {
		refresh = func() {
			newest, floor := fetch(ctx, server)
			st.Checked, st.Newest, st.Floor = now, newest, floor
			save(st)
		}
	}
	return line, refresh
}
