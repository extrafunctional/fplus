package fplus

import (
	"strings"
	"testing"
)

// What a DST customer reads from fplus never says worker: fplus by itself,
// and fplus dst's help, common and advanced.
func TestDSTUsageNeverSaysWorker(t *testing.T) {
	if n := strings.Count(dstUsage, "\n") + 1; n > 15 {
		t.Errorf("fplus dst's help is %d lines; the common path fits in 15", n)
	}
	for name, text := range map[string]string{"fplus": Usage, "fplus dst": dstUsage, "fplus dst help advanced": dstAdvancedUsage} {
		if strings.Contains(strings.ToLower(text), "worker") {
			t.Errorf("%s's usage says worker:\n%s", name, text)
		}
	}
}
