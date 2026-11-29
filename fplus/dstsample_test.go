package fplus

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fplus dst sample reads the sample flake with no sign-in and prints it: the failure, how often, the smallest
// schedule in words, where it is decided, the fix check and the cost.
func TestDstSample(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/dst/sample" || r.Header.Get("authorization") != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"repo":"thanos-io/thanos","test":"pkg/reloader TestX","source":"https://s","fix":"https://f","fix_kind":"test","failure":"exp: 2 got: 3","cause":"a stall","minimal_schedule":"disk=none dseed=0 | run P=workload/reloader.test@0~1251:5","faults":[{"text":"pause the test's reloader.test threads for 5 ms at 1.251 s"}],"replays":2,"rate_before_pct":4,"nearby_pass":75,"verdict":"fixed","cost_usd":1.09,"causality":{"points":[{"t":1.2,"p":0,"runs":6,"failures":0},{"t":1.3,"p":1,"runs":6,"failures":6}]}}`))
	}))
	defer srv.Close()
	t.Setenv("EXFUN_SERVER", srv.URL)
	var out bytes.Buffer
	if err := dstSample(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"thanos-io/thanos  pkg/reloader TestX", "failed in 4 % of the hunt's schedules", "pause the test's reloader.test threads for 5 ms at 1.251 s", "t=  1.300 s  P=1.00  (6 of 6)", "Test fix (the change is to the test, not the code)", "the failing schedule and 75 nearby schedules pass with it", "does not call a test fix verified", "source https://s", "$1.09"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
}

// A sample whose fix check did not verify says what it showed, never a bare "withdrawn" (blank-slate sims 2026-11-27).
func TestDstSampleNotVerifiedSaysWhy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"repo":"r","test":"T","verdict":"withdrawn","verdict_reason":"not verified: 75 nearby schedules passed, about 91 % confidence at the find's rate (a fix needs 95 %)"}`))
	}))
	defer srv.Close()
	t.Setenv("EXFUN_SERVER", srv.URL)
	var out bytes.Buffer
	if err := dstSample(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Fix check:           not verified: 75 nearby schedules passed") || strings.Contains(out.String(), "withdrawn") {
		t.Fatalf("got:\n%s", out.String())
	}
}

// How often, said as the finding's proof page says it when the server sends it (claims audit 2026-11-28).
func TestDstSampleSaysHowOftenAsItsProofPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"repo":"r","test":"T","failure":"f","rate_before_pct":16,"how_often":"at least 12 kept failures in 1725 schedules","replays":1}`))
	}))
	defer srv.Close()
	t.Setenv("EXFUN_SERVER", srv.URL)
	var out bytes.Buffer
	if err := dstSample(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "How often:           at least 12 kept failures in 1725 schedules (a hunt keeps only some") || strings.Contains(got, "16 %") {
		t.Fatalf("%s", got)
	}
}
