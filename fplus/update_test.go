package fplus

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fplus says nothing for an hourly release; it says so once a day when it is a day behind, or at once when the
// server's floor is above it.
func TestUpdateNoticeIsQuiet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	t0 := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	floor := 0
	fetch := func(context.Context, string) (string, int) { return "newer", floor }
	say := func(at time.Duration) string {
		return updateNotice(context.Background(), "https://s", path, t0.Add(at), fetch)
	}
	if l := say(0); l != "" {
		t.Fatalf("an hour behind: %q", l)
	}
	if l := say(23 * time.Hour); l != "" {
		t.Fatalf("23 h behind: %q", l)
	}
	if l := say(25 * time.Hour); !strings.Contains(l, "over a day behind") {
		t.Fatalf("25 h behind: %q", l)
	}
	if l := say(30 * time.Hour); l != "" {
		t.Fatalf("again the same day: %q", l)
	}
	if l := say(50 * time.Hour); l == "" {
		t.Fatal("a day later, once more")
	}
	floor = fplusCompat + 1
	path = filepath.Join(t.TempDir(), "update.json")
	if l := say(0); !strings.Contains(l, "the server needs a newer fplus") {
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
