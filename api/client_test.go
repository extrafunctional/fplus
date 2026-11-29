package api

import (
	"testing"
	"time"
)

// WithTimeout gives one client's calls a longer limit, leaving the
// original's as it was.
func TestWithTimeoutLeavesTheOriginal(t *testing.T) {
	c, err := NewClient("https://example.com", "acme", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	long := c.WithTimeout(150 * time.Second)
	if long.http.Timeout != 150*time.Second || c.http.Timeout != 30*time.Second {
		t.Fatalf("long %v, original %v", long.http.Timeout, c.http.Timeout)
	}
}
