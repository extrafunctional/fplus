package fplus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFplusUpdateInstallsOnlyANewerReleaseMatchingItsSHA256SUMS(t *testing.T) {
	file := "fplus-" + runtime.GOOS + "-" + runtime.GOARCH
	bin := []byte("new fplus")
	sum := sha256.Sum256(bin)
	served := bin
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			http.Redirect(w, r, "/tag/v1.2.0", http.StatusFound)
		case "/tag/v1.2.0":
		case "/download/v1.2.0/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%x  fplus-other-os\n%s  %s\n", sha256.Sum256(nil), hex.EncodeToString(sum[:]), file)
		case "/download/v1.2.0/" + file:
			_, _ = w.Write(served)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	exe := filepath.Join(t.TempDir(), "fplus")
	update := func(current string) (string, error) {
		_ = os.WriteFile(exe, []byte("old fplus"), 0o755)
		return fplusUpdate(context.Background(), srv.URL, exe, current)
	}

	served = []byte("tampered")
	if _, err := update("v1.1.0"); err == nil || !strings.Contains(err.Error(), "not its SHA256SUMS") {
		t.Fatalf("a tampered binary: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old fplus" {
		t.Fatal("a tampered binary replaced fplus")
	}
	served = bin
	if v, err := update("v1.2.0"); err != nil || v != "" {
		t.Fatalf("the same version is up to date: %q %v", v, err)
	}
	if v, err := update("v1.10.0"); err != nil || v != "" {
		t.Fatalf("an older release is never installed: %q %v", v, err)
	}
	if v, err := update("v1.1.0"); err != nil || v != "v1.2.0" {
		t.Fatalf("a newer release installs: %q %v", v, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new fplus" {
		t.Fatalf("binary: %q", b)
	}
}

// A release build says its version, which fplus update compares; anything not vX.Y.Z is a development build.
func TestTheReleaseBuildSaysItsVersion(t *testing.T) {
	if newer("v1.2.0+dirty", "v1.1.0") || !newer("v1.10.0", "v1.9.9") || newer("v1.2.0", "v1.2.0") || !newer("v1.0.0", "") {
		t.Fatal("newer")
	}
	bin := filepath.Join(t.TempDir(), "fplus")
	if out, err := exec.Command("go", "build", "-ldflags=-X exfun.app/fplus/fplus.version=v1.2.3", "-o", bin, "../cmd/fplus").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	out, err := exec.Command(bin, "version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "fplus v1.2.3 (sha256 ") {
		t.Fatalf("fplus version: %v %s", err, out)
	}
}
