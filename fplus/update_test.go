package fplus

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fplus names a newer release, or the server's need for one, at most once a day, from what the background check saw:
// the notice itself never waits on the network.
func TestUpdateNoticeNamesANewerReleaseOnceADay(t *testing.T) {
	file := filepath.Join(t.TempDir(), "update.json")
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	newest, floor, fetched := "v0.2.0", 0, 0
	fetch := func(context.Context, string) (string, int) { fetched++; return newest, floor }
	say := func(current string, at time.Duration) string {
		line, refresh := updateNotice(context.Background(), "https://s", file, current, t0.Add(at), fetch)
		if refresh != nil {
			refresh()
		}
		return line
	}
	if l := say("v0.1.0", 0); l != "" || fetched != 1 {
		t.Fatalf("first run says nothing and checks: %q, %d checks", l, fetched)
	}
	if l := say("v0.1.0", time.Minute); l != "fplus: a newer fplus (v0.2.0) is available: fplus update" {
		t.Fatalf("next run: %q", l)
	}
	if l := say("v0.1.0", time.Hour); l != "" || fetched != 1 {
		t.Fatalf("again the same day, no new check: %q, %d checks", l, fetched)
	}
	if l := say("v0.1.0", 25*time.Hour); l == "" || fetched != 2 {
		t.Fatalf("a day later: once more, and a new check: %q, %d", l, fetched)
	}
	if l := say("v0.2.0", 50*time.Hour); l != "" {
		t.Fatalf("up to date: %q", l)
	}
	floor = fplusCompat + 1
	file = filepath.Join(t.TempDir(), "update.json")
	say("v0.2.0", 0)
	if l := say("v0.2.0", time.Minute); !strings.Contains(l, "the server needs a newer fplus") {
		t.Fatalf("below the floor: %q", l)
	}
}

// The receipt supplies verdicts; exercisedLine only supplies counts.
func TestExercisedLineZeroSchedules(t *testing.T) {
	for _, outcome := range []string{"still-fails", "nothing-found", "fixed"} {
		if l := exercisedLine(map[string]any{"outcome": outcome, "exercised": map[string]any{"schedules": 0.0}}); l != "  exercised: 0 schedules" {
			t.Fatal(l)
		}
	}
}
