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
	"path/filepath"
	"runtime"
	"strings"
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

// updateState is what the notice remembers on this machine: the newest release it saw and when, when this build
// first fell behind, and when it last said so.
type updateState struct {
	Checked     time.Time `json:"checked"`
	Newest      string    `json:"newest"`
	Floor       int       `json:"floor"`
	This        string    `json:"this"`
	BehindSince time.Time `json:"behind_since"`
	Warned      time.Time `json:"warned"`
}

// fetchUpdate reads the newest release's sha256 and the server's compatibility floor, a second at most each.
func fetchUpdate(ctx context.Context, server string) (newest string, floor int) {
	get := func(path string) []byte {
		c, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(c, http.MethodGet, server+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return nil
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 256))
		return b
	}
	if b := get("/dl/fplus-" + strings.TrimPrefix(Variant+"-", "-") + runtime.GOOS + "-" + runtime.GOARCH + ".sha256"); b != nil {
		newest = strings.Fields(string(b) + " ")[0]
	}
	var f struct {
		Floor int `json:"floor"`
	}
	_ = json.Unmarshal(get("/v1/fplus/compat"), &f)
	return newest, f.Floor
}

// updateNotice is the line to print, or none: when the server needs a newer fplus than this (its floor is above
// fplusCompat), or this build has been behind the release for over a day; at most once a day either way. Releases
// ship hourly: an hour behind is no news.
func updateNotice(ctx context.Context, server, path string, now time.Time, fetch func(context.Context, string) (string, int)) string {
	var st updateState
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	this := ThisSHA()
	if st.This != this {
		// Another build than last time (an update): nothing it knew holds.
		st = updateState{This: this}
	}
	if now.Sub(st.Checked) >= time.Hour {
		newest, floor := fetch(ctx, server)
		st.Checked = now
		if newest != "" {
			st.Newest = newest
		}
		st.Floor = floor
	}
	if st.Newest == "" || st.Newest == this {
		st.BehindSince = time.Time{}
	} else if st.BehindSince.IsZero() {
		st.BehindSince = now
	}
	line := ""
	needed := st.Floor > fplusCompat
	stale := !st.BehindSince.IsZero() && now.Sub(st.BehindSince) > 24*time.Hour
	if (needed || stale) && now.Sub(st.Warned) >= 24*time.Hour {
		st.Warned = now
		why := "it is over a day behind the release"
		if needed {
			why = "the server needs a newer fplus"
		}
		line = fmt.Sprintf("fplus: update fplus (%s): curl -fsSL %s/dst.sh | sh", why, server)
	}
	if b, err := json.Marshal(st); err == nil {
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		_ = os.WriteFile(path, b, 0o600)
	}
	return line
}
