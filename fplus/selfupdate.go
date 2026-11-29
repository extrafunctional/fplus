package fplus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
)

// releases is where fplus's source and its releases are: each release has the binaries and their SHA256SUMS, and
// attests their provenance, which fplus update does not check (gh attestation verify does, by hand). fplus update
// trusts the GitHub release: SHA256SUMS proves the download intact, not who made it. go install, through the Go
// checksum database, is the stronger path (docs/design/update-attestation.md: checking the attestation here).
const releases = "https://github.com/extrafunctional/fplus/releases"

// fplusUpdate replaces the binary at exe with the newest release from base, over HTTPS, only if it is a newer
// vX.Y.Z than current ("" for a development build) and the binary matches its release's SHA256SUMS (integrity, not
// authorship: whoever can publish a release there can publish both). It returns the
// version it installed, or "" when exe is up to date.
func fplusUpdate(ctx context.Context, base, exe, current string) (string, error) {
	// /releases/latest redirects to /releases/tag/vX.Y.Z: the newest release's version, with no API call.
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, base+"/latest", nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	v := path.Base(res.Request.URL.Path)
	if semver(v) == nil {
		return "", fmt.Errorf("no release at %s", base)
	}
	if current != "" && !newer(v, current) {
		return "", nil
	}
	file := "fplus-" + runtime.GOOS + "-" + runtime.GOARCH
	sums, err := fetchRelease(ctx, base+"/download/"+v+"/SHA256SUMS", 1<<16)
	if err != nil {
		return "", err
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == file {
			want = f[0]
		}
	}
	if want == "" {
		return "", fmt.Errorf("release %s has no %s", v, file)
	}
	bin, err := fetchRelease(ctx, base+"/download/"+v+"/"+file, 1<<28)
	if err != nil {
		return "", err
	}
	if got := sha256.Sum256(bin); hex.EncodeToString(got[:]) != want {
		return "", fmt.Errorf("%s %s is not its SHA256SUMS: not updated", file, v)
	}
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".fplus-update-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(bin); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return "", err
	}
	return v, os.Rename(tmp.Name(), exe)
}

// version is the release this binary is, stamped by the release build (-ldflags -X exfun.app/fplus/fplus.version=vX.Y.Z); go install
// stamps it in the build info instead.
var version string

// buildVersion is the release this binary is, "" for a development build.
func buildVersion() string {
	v := version
	if bi, ok := debug.ReadBuildInfo(); ok && v == "" {
		v = bi.Main.Version
	}
	if semver(v) == nil {
		return ""
	}
	return v
}

// semver is vX.Y.Z's numbers, nil for anything else (a pseudo-version, "+dirty", "(devel)").
func semver(v string) []int {
	m := regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`).FindStringSubmatch(v)
	if m == nil {
		return nil
	}
	n := make([]int, 3)
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}
	return n
}

// newer reports whether release a is after b; never when a is not a release.
func newer(a, b string) bool {
	x, y := semver(a), semver(b)
	if x == nil || y == nil {
		return x != nil
	}
	return slices.Compare(x, y) > 0
}

func fetchRelease(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}
