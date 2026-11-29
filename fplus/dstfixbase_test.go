package fplus

import (
	"encoding/json"
	"errors"
	"testing"
)

// A fix check's diff is against the commit its failure was found on: the finding's image's, or with -job that
// find's image's (a later hunt on a newer commit found it again; against the first, the fix read as a test change).
func TestFindingCommitFollowsTheFind(t *testing.T) {
	answers := map[string]string{
		"/findings/fnd_1": `{"image": "img_old"}`, "/jobs/job_2": `{"image": "img_new"}`,
		"/images/img_old": `{"commit": "aaaa"}`, "/images/img_new": `{"commit": "bbbb"}`,
	}
	call := func(_, path string, _ any) (json.RawMessage, error) {
		if a, ok := answers[path]; ok {
			return json.RawMessage(a), nil
		}
		return nil, errors.New("404")
	}
	if got := findingCommit(call, "fnd_1", ""); got != "aaaa" {
		t.Errorf("the finding's own: %q", got)
	}
	if got := findingCommit(call, "fnd_1", "job_2"); got != "bbbb" {
		t.Errorf("with -job: %q", got)
	}
	if got := findingCommit(call, "fnd_1", "job_none"); got != "" {
		t.Errorf("an unknown job: %q", got)
	}
}
