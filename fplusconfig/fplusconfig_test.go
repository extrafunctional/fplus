package fplusconfig

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each tenant this machine works for has its own fplus.yaml; with no tenant
// named, fplus uses the only one, and asks which when there are several.
func TestPathPerTenant(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("FPLUS_CONFIG", "")
	write := func(tenant string) string {
		p, err := Path(tenant)
		if err != nil {
			t.Fatal(err)
		}
		if err := Save(p, ""); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := Path(""); err == nil {
		t.Error("no tenant set up, yet a fplus.yaml")
	}
	acme := write("acme")
	if p, err := Path(""); err != nil || p != acme {
		t.Errorf("the only tenant: %q, %v", p, err)
	}
	write("beta")
	if _, err := Path(""); err == nil || !strings.Contains(err.Error(), "acme, beta") {
		t.Errorf("two tenants and none named: %v", err)
	}
	if p, _ := Path("beta"); filepath.Base(filepath.Dir(p)) != "beta" {
		t.Errorf("beta's: %q", p)
	}
	if _, err := Path("../x"); err == nil {
		t.Error("a tenant name that leaves the folder")
	}
	t.Setenv("FPLUS_CONFIG", "/elsewhere/fplus.yaml")
	if p, _ := Path("beta"); p != "/elsewhere/fplus.yaml" {
		t.Errorf("FPLUS_CONFIG names it: %q", p)
	}
}

// Set changes one setting in place, keeping comments, and refuses what
// check refuses; Save and Secret write files only this machine's person
// reads, and Load reads them back, leaving the worker's keys to it.
func TestSetSaveSecretLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team", "fplus.yaml")
	if err := Save(path, "server: https://fplus.example\ntenant: acme   # the team\n\nworker:\n  sandbox: docker\n"); err != nil {
		t.Fatal(err)
	}
	if err := Set(path, "dst_team", "qa", nil); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	no := func(string) error { return errors.New("no") }
	if err := Set(path, "dst_team", "other", no); err == nil || !strings.HasPrefix(err.Error(), "not changed: ") {
		t.Errorf("a refused change: %v", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) || !strings.Contains(string(after), "# the team") {
		t.Errorf("after a refused change:\n%s", after)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg != (Config{Server: "https://fplus.example", Tenant: "acme", DstTeam: "qa", Path: path}) {
		t.Errorf("loaded %+v", cfg)
	}
	file, err := Secret(path, "proxy-token", "  tok \n")
	if err != nil || file != filepath.Join(filepath.Dir(path), "proxy-token") {
		t.Fatal(file, err)
	}
	for f, want := range map[string]string{path: "", file: "tok\n"} {
		fi, err := os.Stat(f)
		b, _ := os.ReadFile(f)
		if err != nil || fi.Mode().Perm() != 0o600 || (want != "" && string(b) != want) {
			t.Errorf("%s: %v %v %q", f, fi.Mode(), err, b)
		}
	}
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("its folder: %v %v", fi.Mode(), err)
	}
}

// Save leaves fplus.yaml readable by this machine's person alone, even over a
// file that was readable by others: it may hold a token.
func TestSaveIsPrivateOverAnOpenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fplus.yaml")
	if err := os.WriteFile(path, []byte("server: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, "server: https://exfun.app\ntoken: \"secret\"\n"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", st.Mode().Perm())
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "secret") {
		t.Fatalf("content %q", b)
	}
}
