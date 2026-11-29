package fplus

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	packBaseRepo = "library/debian"
	packBaseTag  = "bookworm-slim"
	packCacheSub = "debian-bookworm-slim-amd64"
)

// packOpts configures zero-Docker image packing (injectable for offline tests).
type packOpts struct {
	cacheDir   string
	registries []string
	httpClient *http.Client
	workDir    string
	stderr     io.Writer
}

func defaultPackOpts() packOpts {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	return packOpts{
		registries: []string{"https://registry-1.docker.io", "https://mirror.gcr.io"},
		httpClient: &http.Client{Transport: tr},
		workDir:    ".",
		stderr:     os.Stderr,
	}
}

func (o *packOpts) normalize() error {
	if o.workDir == "" {
		o.workDir = "."
	}
	if o.stderr == nil {
		o.stderr = os.Stderr
	}
	if o.httpClient == nil {
		o.httpClient = defaultPackOpts().httpClient
	}
	if len(o.registries) == 0 {
		o.registries = defaultPackOpts().registries
	}
	if o.cacheDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("locate user cache dir: %w", err)
		}
		o.cacheDir = filepath.Join(base, "fplus", "base", packCacheSub)
	}
	return nil
}

type packEntry struct {
	name    string // slash path without leading / or ./
	srcPath string // host file path (mutually exclusive with data/link)
	data    []byte // inline bytes
	link    string // symlink target
	mode    int64
	isDir   bool
}

type goTestBin struct {
	relDir  string // relative package dir ("." for root)
	binName string // filename under /work/tests/, e.g. "pkg__raft.test"
}

// packGoImage cross-compiles Go test binaries for linux/amd64 (CGO_ENABLED=0)
// and packs them with debian:bookworm-slim into a docker-save .tar without Docker.
func packGoImage(ctx context.Context, pkg, revision string, opts packOpts) (string, error) {
	if err := opts.normalize(); err != nil {
		return "", err
	}
	absWork, err := filepath.Abs(opts.workDir)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(absWork); rerr == nil {
		absWork = resolved
	}
	goEnv := append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	listCmd := exec.CommandContext(ctx, "go", "list", "-f", "{{.ImportPath}}\t{{.Dir}}\t{{len .TestGoFiles}}\t{{len .XTestGoFiles}}\t{{with .Module}}{{.Dir}}{{end}}", "--", pkg)
	listCmd.Dir = absWork
	listCmd.Env = goEnv
	var listErr bytes.Buffer
	listCmd.Stderr = &listErr
	listed, err := listCmd.Output()
	if err != nil {
		return "", fmt.Errorf("go list %s: %w: %s", pkg, err, strings.TrimSpace(listErr.String()))
	}
	type pkgInfo struct {
		importPath, dir, relDir, san string
	}
	// The image is laid out from the module's root, whatever directory or
	// path spelling it was pushed from (-go ./x at the root, -go ./ in x):
	// one package, one verify.sh, or a fix check sees its harness change.
	resolve := func(dir string) string {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return r
		}
		return dir
	}
	var pkgs []pkgInfo
	var lines [][]string
	modules := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(listed)), "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != 5 || (parts[2] == "0" && parts[3] == "0") {
			continue
		}
		lines = append(lines, parts)
		modules[parts[4]] = true
	}
	if len(modules) == 1 && !modules[""] {
		for m := range modules {
			absWork = resolve(m)
		}
	}
	for _, parts := range lines {
		pkgDir := resolve(parts[1])
		rel, err := filepath.Rel(absWork, pkgDir)
		if err != nil || strings.HasPrefix(rel, "..") {
			rel = "."
		}
		rel = filepath.ToSlash(rel)
		san := sanitizeGoTestName(rel, parts[0])
		pkgs = append(pkgs, pkgInfo{importPath: parts[0], dir: pkgDir, relDir: rel, san: san})
	}
	if len(pkgs) == 0 {
		return "", fmt.Errorf("-go %s: no packages with tests found", pkg)
	}
	tmpDir, err := os.MkdirTemp("", "fplus-gotest-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	_, _ = fmt.Fprintf(opts.stderr, "Cross-compiling %d Go test package(s) for linux/amd64...\n", len(pkgs))
	var entries []packEntry
	var bins []goTestBin
	seenTestdata := map[string]bool{}
	for _, p := range pkgs {
		outBin := filepath.Join(tmpDir, p.san+".test")
		c := exec.CommandContext(ctx, "go", "test", "-c", "-trimpath", "-o", outBin, p.importPath)
		c.Dir = absWork
		c.Env = goEnv
		var cerr bytes.Buffer
		c.Stdout, c.Stderr = &cerr, &cerr
		if err := c.Run(); err != nil {
			return "", fmt.Errorf("go test -c %s: %w\n%s", p.importPath, err, strings.TrimSpace(cerr.String()))
		}
		if fi, err := os.Stat(outBin); err != nil || fi.Size() == 0 {
			continue
		}
		entries = append(entries, packEntry{name: "work/tests/" + p.san + ".test", srcPath: outBin, mode: 0o755})
		if p.relDir != "." {
			entries = append(entries, packEntry{name: "work/" + p.relDir, mode: 0o755, isDir: true})
		}
		bins = append(bins, goTestBin{relDir: p.relDir, binName: p.san + ".test"})
		td := filepath.Join(p.dir, "testdata")
		if !seenTestdata[td] {
			seenTestdata[td] = true
			dst := "work/testdata"
			if p.relDir != "." {
				dst = "work/" + p.relDir + "/testdata"
			}
			tdEntries, err := collectDirEntries(td, dst)
			if err != nil {
				return "", err
			}
			entries = append(entries, tdEntries...)
		}
	}
	if len(bins) == 0 {
		return "", fmt.Errorf("-go %s: go test -c produced no test binaries", pkg)
	}
	if rootTD := filepath.Join(absWork, "testdata"); !seenTestdata[rootTD] {
		tdEntries, err := collectDirEntries(rootTD, "work/testdata")
		if err != nil {
			return "", err
		}
		entries = append(entries, tdEntries...)
	}

	envEntries, customVerify, err := collectEnvEntries(absWork, true, opts.stderr)
	if err != nil {
		return "", err
	}
	entries = append(entries, envEntries...)
	if !customVerify {
		entries = append(entries, packEntry{
			name: "work/.fplus/environment/verify.sh",
			data: []byte(generateGoVerifyScript(bins)),
			mode: 0o755,
		})
	}
	baseLayer, baseCfg, err := ensureBaseLayer(ctx, opts)
	if err != nil {
		return "", err
	}
	return assembleDockerArchive(baseLayer, baseCfg, revision, entries)
}

// packBinImage validates a linux/amd64 ELF binary and packs it with
// debian:bookworm-slim into a docker-save .tar without Docker.
func packBinImage(ctx context.Context, binPath, revision string, opts packOpts) (string, error) {
	if err := opts.normalize(); err != nil {
		return "", err
	}
	if err := validateLinuxAMD64ELF(binPath); err != nil {
		return "", err
	}
	absWork, err := filepath.Abs(opts.workDir)
	if err != nil {
		return "", err
	}
	base := filepath.Base(binPath)
	entries := []packEntry{{name: "work/" + base, srcPath: binPath, mode: 0o755}}
	hasVerify, hasServices := false, false
	for _, rel := range []string{"verify.sh", "services.yaml"} {
		host := filepath.Join(absWork, ".fplus", "environment", rel)
		fi, err := os.Stat(host)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		mode := int64(fi.Mode().Perm())
		if rel == "verify.sh" {
			hasVerify = true
		} else {
			hasServices = true
		}
		entries = append(entries, packEntry{name: "work/.fplus/environment/" + rel, srcPath: host, mode: mode})
	}
	if !hasVerify && !hasServices {
		script := fmt.Sprintf("#!/bin/bash\nset -euo pipefail\nexec %s \"$1\"\n", shellSingleQuote("/work/"+base))
		entries = append(entries, packEntry{
			name: "work/.fplus/environment/verify.sh",
			data: []byte(script),
			mode: 0o755,
		})
	}
	baseLayer, baseCfg, err := ensureBaseLayer(ctx, opts)
	if err != nil {
		return "", err
	}
	return assembleDockerArchive(baseLayer, baseCfg, revision, entries)
}

// validateLinuxAMD64ELF fails fast if path is not a 64-bit little-endian x86_64 ELF binary.
func validateLinuxAMD64ELF(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("-bin %s: %w", p, err)
	}
	if fi.IsDir() {
		return fmt.Errorf("-bin %s is a directory, not a linux/amd64 ELF binary", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("-bin %s: %w", p, err)
	}
	defer func() { _ = f.Close() }()
	var hdr [20]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return fmt.Errorf("-bin %s: %w", p, err)
	}
	if n >= 4 {
		m := binary.BigEndian.Uint32(hdr[:4])
		if m == 0xfeedface || m == 0xcefaedfe || m == 0xfeedfacf || m == 0xcffaedfe || m == 0xcafebabe || m == 0xbebafeca {
			return fmt.Errorf("-bin %s is a macOS Mach-O binary, not a linux/amd64 ELF binary (cross-compile with GOOS=linux GOARCH=amd64)", p)
		}
	}
	if n < 20 || string(hdr[:4]) != "\x7fELF" {
		return fmt.Errorf("-bin %s is not an ELF binary (missing \\x7fELF magic); pass a linux/amd64 executable", p)
	}
	var machine uint16
	switch hdr[5] {
	case 1:
		machine = binary.LittleEndian.Uint16(hdr[18:20])
	case 2:
		machine = binary.BigEndian.Uint16(hdr[18:20])
	default:
		return fmt.Errorf("-bin %s has unsupported ELF data encoding %d (want little-endian x86_64)", p, hdr[5])
	}
	if machine == 0xb7 {
		return fmt.Errorf("-bin %s is a linux/arm64 ELF binary (e_machine=0xb7), not linux/amd64 (e_machine=0x3e): cross-compile for amd64", p)
	}
	if hdr[4] != 2 || hdr[5] != 1 || machine != 0x3e {
		return fmt.Errorf("-bin %s is not a 64-bit little-endian linux/amd64 ELF binary (class=%d data=%d e_machine=0x%x, want 0x3e)", p, hdr[4], hdr[5], machine)
	}
	return nil
}

func sanitizeGoTestName(relDir, importPath string) string {
	if relDir == "." || relDir == "" {
		return "root"
	}
	s := strings.ReplaceAll(strings.Trim(relDir, "/"), "/", "__")
	if s == "" {
		s = strings.ReplaceAll(importPath, "/", "__")
	}
	return s
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func collectDirEntries(srcDir, dstPrefix string) ([]packEntry, error) {
	if fi, err := os.Stat(srcDir); err != nil || !fi.IsDir() {
		return nil, nil
	}
	var out []packEntry
	err := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		name := dstPrefix
		if rel != "." {
			name = dstPrefix + "/" + filepath.ToSlash(rel)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			out = append(out, packEntry{name: name, mode: 0o755, isDir: true})
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out = append(out, packEntry{name: name, link: target, mode: 0o777})
		case fi.Mode().IsRegular():
			out = append(out, packEntry{name: name, srcPath: p, mode: int64(fi.Mode().Perm())})
		}
		return nil
	})
	return out, err
}

// collectEnvEntries gathers .fplus/environment/ files (excluding Dockerfile).
// In goMode, a source-based verify.sh (calling "go test" without "/work/tests")
// is replaced by the generated precompiled runner because debian:bookworm-slim has no go toolchain.
func collectEnvEntries(workDir string, goMode bool, stderr io.Writer) ([]packEntry, bool, error) {
	envDir := filepath.Join(workDir, ".fplus", "environment")
	if fi, err := os.Stat(envDir); err != nil || !fi.IsDir() {
		return nil, false, nil
	}
	var out []packEntry
	customVerify := false
	err := filepath.WalkDir(envDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(envDir, p)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if slash == "Dockerfile" {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return err
		}
		if slash == "verify.sh" {
			if goMode {
				b, rerr := os.ReadFile(p)
				if rerr != nil {
					return rerr
				}
				if bytes.Contains(b, []byte("go test")) && !bytes.Contains(b, []byte("/work/tests")) {
					_, _ = fmt.Fprintln(stderr, "fplus: replacing source-based .fplus/environment/verify.sh with precompiled test runner for -go")
					return nil
				}
			}
			customVerify = true
		}
		out = append(out, packEntry{name: "work/.fplus/environment/" + slash, srcPath: p, mode: int64(fi.Mode().Perm())})
		return nil
	})
	return out, customVerify, err
}

func generateGoVerifyScript(bins []goTestBin) string {
	var b strings.Builder
	b.WriteString(`#!/bin/bash
set -euo pipefail
if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: $0 <TEST_NAME>" >&2
  exit 2
fi
ROOT="${FPLUS_WORK:-/work}"
arg="$1"
ran=0
run_bin() {
  local dir="$1" bin="$2" t="$3"
  local out rc=0
  out=$(mktemp)
  (cd "$dir" && "$bin" -test.v -test.count=1 -test.run "^($t)\$") 2>&1 | tee "$out" || rc=$?
  if grep -q '^=== RUN ' "$out"; then
    ran=1
  fi
  rm -f "$out"
  return "$rc"
}
if [[ "$arg" == *::* ]]; then
  pkg="${arg%%::*}"
  t="${arg#*::}"
  pkg="${pkg#./}"
  pkg="${pkg%/}"
  case "$pkg" in
`)
	for _, bin := range bins {
		dirExpr := `"$ROOT"`
		pat := `""|"."|"root"`
		if bin.relDir != "." {
			dirExpr = `"$ROOT/` + bin.relDir + `"`
			san := strings.TrimSuffix(bin.binName, ".test")
			pat = shellSingleQuote(bin.relDir)
			if san != bin.relDir {
				pat += "|" + shellSingleQuote(san)
			}
		}
		fmt.Fprintf(&b, "    %s) run_bin %s \"$ROOT/tests/%s\" \"$t\" ;;\n", pat, dirExpr, bin.binName)
	}
	b.WriteString(`    *)
      echo "error: unknown package '$pkg'" >&2
      exit 2
      ;;
  esac
else
  t="$arg"
`)
	for _, bin := range bins {
		dirExpr := `"$ROOT"`
		if bin.relDir != "." {
			dirExpr = `"$ROOT/` + bin.relDir + `"`
		}
		fmt.Fprintf(&b, "  run_bin %s \"$ROOT/tests/%s\" \"$t\"\n", dirExpr, bin.binName)
	}
	b.WriteString(`fi
if [ "$ran" -eq 0 ]; then
  echo "error: no tests matched $arg" >&2
  exit 1
fi
`)
	return b.String()
}

// ensureBaseLayer returns the cached debian:bookworm-slim linux/amd64 layer path
// and config JSON, fetching and SHA-256 verifying from Registry v2 on first run.
func ensureBaseLayer(ctx context.Context, opts packOpts) (string, []byte, error) {
	layerPath := filepath.Join(opts.cacheDir, "layer.tar.gz")
	cfgPath := filepath.Join(opts.cacheDir, "config.json")
	if lfi, err := os.Stat(layerPath); err == nil && lfi.Size() > 0 {
		if cfg, err := os.ReadFile(cfgPath); err == nil && len(cfg) > 0 {
			return layerPath, cfg, nil
		}
	}
	if err := os.MkdirAll(opts.cacheDir, 0o755); err != nil {
		return "", nil, err
	}
	var errs []string
	for i, reg := range opts.registries {
		if i == 0 {
			_, _ = fmt.Fprintf(opts.stderr, "Fetching %s:%s (linux/amd64) base layer (cached for future pushes)...\n", packBaseRepo, packBaseTag)
		} else {
			_, _ = fmt.Fprintf(opts.stderr, "Retrying base layer from %s...\n", reg)
		}
		cfg, err := fetchBaseFromRegistry(ctx, opts.httpClient, strings.TrimRight(reg, "/"), layerPath, cfgPath)
		if err == nil {
			return layerPath, cfg, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", reg, err))
	}
	return "", nil, fmt.Errorf("fetch base image %s:%s: %s", packBaseRepo, packBaseTag, strings.Join(errs, "; "))
}

type regManifest struct {
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	} `json:"manifests"`
	Config struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		Digest string `json:"digest"`
	} `json:"layers"`
}

func fetchBaseFromRegistry(ctx context.Context, hc *http.Client, regURL, layerPath, cfgPath string) ([]byte, error) {
	const acceptIndex = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
	const acceptManifest = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
	var token string
	doGet := func(rawURL, accept string) (*http.Response, error) {
		for attempt := 0; attempt < 2; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
			if err != nil {
				return nil, err
			}
			if accept != "" {
				req.Header.Set("Accept", accept)
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			res, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
				chal := res.Header.Get("WWW-Authenticate")
				_ = res.Body.Close()
				tok, err := fetchBearerToken(ctx, hc, chal)
				if err != nil {
					return nil, err
				}
				token = tok
				continue
			}
			if res.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
				_ = res.Body.Close()
				return nil, fmt.Errorf("HTTP %d from %s: %s", res.StatusCode, rawURL, strings.TrimSpace(string(body)))
			}
			return res, nil
		}
		return nil, errors.New("registry auth failed after retry")
	}

	res, err := doGet(regURL+"/v2/"+packBaseRepo+"/manifests/"+packBaseTag, acceptIndex)
	if err != nil {
		return nil, err
	}
	var m regManifest
	err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&m)
	_ = res.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("decode manifest list: %w", err)
	}
	if len(m.Manifests) > 0 {
		var amd64Digest string
		for _, d := range m.Manifests {
			if d.Platform.OS == "linux" && d.Platform.Architecture == "amd64" {
				amd64Digest = d.Digest
				break
			}
		}
		if amd64Digest == "" {
			return nil, errors.New("manifest list has no linux/amd64 entry")
		}
		res, err = doGet(regURL+"/v2/"+packBaseRepo+"/manifests/"+amd64Digest, acceptManifest)
		if err != nil {
			return nil, err
		}
		m = regManifest{}
		err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&m)
		_ = res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode linux/amd64 manifest: %w", err)
		}
	}
	if m.Config.Digest == "" || len(m.Layers) != 1 {
		return nil, fmt.Errorf("unexpected base manifest (config=%q layers=%d)", m.Config.Digest, len(m.Layers))
	}

	cfgRes, err := doGet(regURL+"/v2/"+packBaseRepo+"/blobs/"+m.Config.Digest, "")
	if err != nil {
		return nil, err
	}
	cfgBytes, err := io.ReadAll(io.LimitReader(cfgRes.Body, 4<<20))
	_ = cfgRes.Body.Close()
	if err != nil {
		return nil, err
	}
	if err := verifyDigest(cfgBytes, m.Config.Digest); err != nil {
		return nil, fmt.Errorf("base config: %w", err)
	}

	layerRes, err := doGet(regURL+"/v2/"+packBaseRepo+"/blobs/"+m.Layers[0].Digest, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = layerRes.Body.Close() }()
	tmpLayer, err := os.CreateTemp(filepath.Dir(layerPath), "layer-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpLayerName := tmpLayer.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpLayerName)
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpLayer, h), layerRes.Body); err != nil {
		_ = tmpLayer.Close()
		return nil, err
	}
	if err := tmpLayer.Close(); err != nil {
		return nil, err
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != m.Layers[0].Digest {
		return nil, fmt.Errorf("base layer digest mismatch: got %s, want %s", got, m.Layers[0].Digest)
	}
	if err := os.Rename(tmpLayerName, layerPath); err != nil {
		return nil, err
	}
	keep = true
	tmpCfg := cfgPath + ".tmp"
	if err := os.WriteFile(tmpCfg, cfgBytes, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpCfg, cfgPath); err != nil {
		_ = os.Remove(tmpCfg)
		return nil, err
	}
	return cfgBytes, nil
}

var bearerParamRE = regexp.MustCompile(`(\w+)="([^"]*)"`)

func fetchBearerToken(ctx context.Context, hc *http.Client, challenge string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(challenge)), "bearer ") {
		return "", fmt.Errorf("unsupported WWW-Authenticate challenge: %q", challenge)
	}
	params := map[string]string{}
	for _, m := range bearerParamRE.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("WWW-Authenticate missing realm: %q", challenge)
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	if s := params["scope"]; s != "" {
		q.Set("scope", s)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint %s returned HTTP %d", u.Host, res.StatusCode)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&tok); err != nil {
		return "", err
	}
	t := cmp.Or(tok.Token, tok.AccessToken)
	if t == "" {
		return "", errors.New("token endpoint returned empty token")
	}
	return t, nil
}

func verifyDigest(b []byte, want string) error {
	sum := sha256.Sum256(b)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("digest mismatch: got %s, want %s", got, want)
	}
	return nil
}

// assembleDockerArchive writes a docker-save .tar combining baseLayerPath (gzipped)
// and an uncompressed app.tar built from entries, with updated config and manifest.json.
func assembleDockerArchive(baseLayerPath string, baseConfig []byte, revision string, entries []packEntry) (string, error) {
	appFile, err := os.CreateTemp("", "fplus-applayer-*.tar")
	if err != nil {
		return "", err
	}
	appPath := appFile.Name()
	defer func() { _ = os.Remove(appPath) }()

	appHash := sha256.New()
	if err := writeAppLayer(io.MultiWriter(appFile, appHash), entries); err != nil {
		_ = appFile.Close()
		return "", err
	}
	if err := appFile.Close(); err != nil {
		return "", err
	}
	appDiffID := "sha256:" + hex.EncodeToString(appHash.Sum(nil))

	cfg := map[string]any{}
	if err := json.Unmarshal(baseConfig, &cfg); err != nil {
		return "", fmt.Errorf("parse base config: %w", err)
	}
	cfg["os"] = "linux"
	cfg["architecture"] = "amd64"
	delete(cfg, "history")

	innerCfg, _ := cfg["config"].(map[string]any)
	if innerCfg == nil {
		innerCfg = map[string]any{}
	}
	innerCfg["WorkingDir"] = "/work"
	if revision != "" {
		labels, _ := innerCfg["Labels"].(map[string]any)
		if labels == nil {
			labels = map[string]any{}
		}
		labels["org.opencontainers.image.revision"] = revision
		innerCfg["Labels"] = labels
	}
	cfg["config"] = innerCfg

	rootfs, _ := cfg["rootfs"].(map[string]any)
	if rootfs == nil {
		rootfs = map[string]any{"type": "layers"}
	}
	var diffIDs []any
	if existing, ok := rootfs["diff_ids"].([]any); ok {
		diffIDs = append(diffIDs, existing...)
	}
	rootfs["type"] = "layers"
	rootfs["diff_ids"] = append(diffIDs, appDiffID)
	cfg["rootfs"] = rootfs

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	cfgSum := sha256.Sum256(cfgBytes)
	cfgName := hex.EncodeToString(cfgSum[:]) + ".json"

	manifestBytes, err := json.Marshal([]map[string]any{{
		"Config": cfgName,
		"Layers": []string{"base.tar.gz", "app.tar"},
	}})
	if err != nil {
		return "", err
	}

	outFile, err := os.CreateTemp("", "fplus-pack-*.tar")
	if err != nil {
		return "", err
	}
	outPath := outFile.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(outPath)
		}
	}()

	tw := tar.NewWriter(outFile)
	epoch := time.Unix(0, 0).UTC()
	addFile := func(tarName, hostPath string) error {
		fi, err := os.Stat(hostPath)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: tarName, Mode: 0o644, Size: fi.Size(), Typeflag: tar.TypeReg, ModTime: epoch}); err != nil {
			return err
		}
		f, err := os.Open(hostPath)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		_ = f.Close()
		return err
	}
	addBytes := func(tarName string, b []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: tarName, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg, ModTime: epoch}); err != nil {
			return err
		}
		_, err := tw.Write(b)
		return err
	}
	if err := addFile("base.tar.gz", baseLayerPath); err != nil {
		_ = outFile.Close()
		return "", err
	}
	if err := addFile("app.tar", appPath); err != nil {
		_ = outFile.Close()
		return "", err
	}
	if err := addBytes(cfgName, cfgBytes); err != nil {
		_ = outFile.Close()
		return "", err
	}
	if err := addBytes("manifest.json", manifestBytes); err != nil {
		_ = outFile.Close()
		return "", err
	}
	if err := tw.Close(); err != nil {
		_ = outFile.Close()
		return "", err
	}
	if err := outFile.Close(); err != nil {
		return "", err
	}
	ok = true
	return outPath, nil
}

func writeAppLayer(w io.Writer, entries []packEntry) error {
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b packEntry) int { return cmp.Compare(a.name, b.name) })
	tw := tar.NewWriter(w)
	epoch := time.Unix(0, 0).UTC()
	seenDirs := map[string]bool{}
	emitDirs := func(p string) error {
		var chain []string
		for d := path.Dir(p); d != "." && d != "/" && d != ""; d = path.Dir(d) {
			if seenDirs[d] {
				break
			}
			chain = append(chain, d)
		}
		for i := len(chain) - 1; i >= 0; i-- {
			d := chain[i]
			seenDirs[d] = true
			if err := tw.WriteHeader(&tar.Header{Name: d + "/", Mode: 0o755, Typeflag: tar.TypeDir, ModTime: epoch}); err != nil {
				return err
			}
		}
		return nil
	}
	for _, e := range sorted {
		name := strings.TrimPrefix(strings.TrimPrefix(path.Clean(e.name), "/"), "./")
		if name == "" || name == "." || strings.HasPrefix(name, "..") {
			continue
		}
		if err := emitDirs(name); err != nil {
			return err
		}
		switch {
		case e.isDir:
			if seenDirs[name] {
				continue
			}
			seenDirs[name] = true
			if err := tw.WriteHeader(&tar.Header{Name: name + "/", Mode: cmp.Or(e.mode, int64(0o755)), Typeflag: tar.TypeDir, ModTime: epoch}); err != nil {
				return err
			}
		case e.link != "":
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: e.link, ModTime: epoch}); err != nil {
				return err
			}
		case e.srcPath != "":
			fi, err := os.Stat(e.srcPath)
			if err != nil {
				return err
			}
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: cmp.Or(e.mode, int64(0o644)), Size: fi.Size(), Typeflag: tar.TypeReg, ModTime: epoch}); err != nil {
				return err
			}
			f, err := os.Open(e.srcPath)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			_ = f.Close()
			if err != nil {
				return err
			}
		default:
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: cmp.Or(e.mode, int64(0o644)), Size: int64(len(e.data)), Typeflag: tar.TypeReg, ModTime: epoch}); err != nil {
				return err
			}
			if _, err := tw.Write(e.data); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}
