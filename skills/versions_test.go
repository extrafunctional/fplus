package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"testing"
)

var update = flag.Bool("update", false, "rewrite versions.json from the skills as they are")

type recorded struct {
	Version int    `json:"version"`
	SHA256  string `json:"sha256"`
}

// A skill whose text changed must say a higher version: customers' installed
// copies are told they are out of date by it. versions.json is what each
// version's text was; go test ./skills -update rewrites it once bumped.
func TestASkillThatChangedSaysANewVersion(t *testing.T) {
	now := map[string]recorded{}
	for _, name := range Versioned {
		b, err := FS.ReadFile(name + "/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		// The whole skill: SKILL.md and any files beside it (its pages and recipes).
		h := sha256.New()
		files, err := Files(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			c, _ := FS.ReadFile(name + "/" + f)
			h.Write([]byte(f + "\x00"))
			h.Write(c)
		}
		now[name] = recorded{Version(string(b)), hex.EncodeToString(h.Sum(nil))}
		if now[name].Version < 1 {
			t.Errorf("%s/SKILL.md says no version: add version: N to its front matter", name)
		}
	}
	if *update {
		b, _ := json.MarshalIndent(now, "", "  ")
		if err := os.WriteFile("versions.json", append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	b, err := os.ReadFile("versions.json")
	if err != nil {
		t.Fatalf("no versions.json: go test ./skills -update (%v)", err)
	}
	var was map[string]recorded
	if err := json.Unmarshal(b, &was); err != nil {
		t.Fatal(err)
	}
	for name, n := range now {
		w, ok := was[name]
		switch {
		case !ok:
			t.Errorf("%s is new: go test ./skills -update", name)
		case n.SHA256 != w.SHA256 && n.Version <= w.Version:
			t.Errorf("%s changed but its SKILL.md still says version %d: bump it to %d, then go test ./skills -update", name, n.Version, w.Version+1)
		case n.SHA256 != w.SHA256 || n.Version != w.Version:
			t.Errorf("%s is version %d now: go test ./skills -update", name, n.Version)
		}
	}
}
