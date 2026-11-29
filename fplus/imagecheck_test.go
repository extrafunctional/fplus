package fplus

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// imageTarConfig is the config's name in imageTar's tar: docker save's, or crane's bare digest.
var imageTarConfig = "config.json"

// imageTarPlatform overrides os/architecture in imageTar's config.json for tests.
var (
	imageTarOS   = "linux"
	imageTarArch = "amd64"
)

// imageTar writes an image tar as docker save and crane -o write it: a
// manifest.json naming a config and its layers. Each layer is entries to
// modes (a gzipped one when gz).
func imageTar(t *testing.T, workdir string, gz bool, layers ...map[string]int64) string {
	t.Helper()
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	add := func(name string, b []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(b)
	}
	cfg := map[string]any{"architecture": imageTarArch, "os": imageTarOS, "config": map[string]any{"WorkingDir": workdir}}
	cb, _ := json.Marshal(cfg)
	add(imageTarConfig, cb)
	var names []string
	for i, l := range layers {
		var lb bytes.Buffer
		var w = tar.NewWriter(&lb)
		for name, mode := range l {
			body := []byte("#!/bin/sh\n")
			if strings.HasSuffix(name, "services.yaml") && mode == 0o600 { // a valid one
				body = []byte("services: [{name: n1, run: ./kv}]\nworkload: {run: ./client}\n")
			}
			_ = w.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg})
			_, _ = w.Write(body)
		}
		_ = w.Close()
		b := lb.Bytes()
		if gz {
			var z bytes.Buffer
			zw := gzip.NewWriter(&z)
			_, _ = zw.Write(b)
			_ = zw.Close()
			b = z.Bytes()
		}
		name := filepath.Join("layers", string(rune('a'+i))+".tar")
		add(name, b)
		names = append(names, name)
	}
	mb, _ := json.Marshal([]map[string]any{{"Config": imageTarConfig, "Layers": names}})
	add("manifest.json", mb)
	_ = tw.Close()
	file := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(file, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// fplus dst image push refuses, before sending anything, an image whose
// layout f+ would refuse only after converting it.
func TestImagePushChecksTheRecipeLayoutFirst(t *testing.T) {
	for _, c := range []struct {
		name, workdir string
		gz            bool
		layers        []map[string]int64
		want          string // "" is accepted
	}{
		{"set and there", "/work", true, []map[string]int64{{"bin/bash": 0o755}, {"work/.fplus/environment/verify.sh": 0o755}}, ""},
		{"no bash", "/work", true, []map[string]int64{{"bin/sh": 0o755, "work/.fplus/environment/verify.sh": 0o755}}, "has no /bin/bash"},
		{"a later layer adds it", "/src", false, []map[string]int64{{"usr/bin/bash": 0o755, "src/main.go": 0o644}, {"src/.fplus/environment/verify.sh": 0o755}}, ""},
		{"no WORKDIR", "", true, []map[string]int64{{".fplus/environment/verify.sh": 0o755}}, "sets no WORKDIR"},
		{"not under WORKDIR", "/work", true, []map[string]int64{{"app/.fplus/environment/verify.sh": 0o755}}, "has no /work/.fplus/environment/verify.sh or /work/.fplus/environment/services.yaml"},
		{"not executable", "/work", false, []map[string]int64{{"work/.fplus/environment/verify.sh": 0o644}}, "not executable"},
		{"written as ./", "/", true, []map[string]int64{{"./.fplus/environment/verify.sh": 0o755}}, "without ./"},
		{"dotted services.yaml alone", "/work", true, []map[string]int64{{"bin/bash": 0o755, "./work/.fplus/environment/services.yaml": 0o600}}, "without ./"},
		{"dotted services.yaml beside valid verify.sh", "/work", true, []map[string]int64{{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o755, "./work/.fplus/environment/services.yaml": 0o600}}, "without ./"},
		{"its services.yaml is checked", "/work", true, []map[string]int64{{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o755, "work/.fplus/environment/services.yaml": 0o644}}, "services.yaml is invalid"},
		{"services.yaml without verify.sh", "/work", true, []map[string]int64{{"bin/bash": 0o755, "work/.fplus/environment/services.yaml": 0o600}}, ""},
		{"services.yaml with non-exec verify.sh", "/work", true, []map[string]int64{{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o644, "work/.fplus/environment/services.yaml": 0o600}}, ""},
		{"services.yaml without bash", "/work", true, []map[string]int64{{"bin/sh": 0o755, "work/.fplus/environment/services.yaml": 0o600}}, "has no /bin/bash"},
		{"invalid services.yaml without verify.sh", "/work", true, []map[string]int64{{"bin/bash": 0o755, "work/.fplus/environment/services.yaml": 0o644}}, "services.yaml is invalid"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := checkRecipeImage(imageTar(t, c.workdir, c.gz, c.layers...))
			if c.want == "" && err != nil {
				t.Fatal(err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
	// Something that isn't an image tar is the server's to judge.
	junk := filepath.Join(t.TempDir(), "x.tar")
	_ = os.WriteFile(junk, []byte("not a tar"), 0o644)
	if _, err := checkRecipeImage(junk); err != nil {
		t.Fatal(err)
	}
	// It says whether the image has services, for the fault plans the server lets it take.
	if has, err := checkRecipeImage(imageTar(t, "/work", true, map[string]int64{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o755, "work/.fplus/environment/services.yaml": 0o600})); err != nil || !has {
		t.Fatal(has, err)
	}
	if has, err := checkRecipeImage(imageTar(t, "/work", true, map[string]int64{"bin/bash": 0o755, "work/.fplus/environment/services.yaml": 0o600})); err != nil || !has {
		t.Fatal("services.yaml image without verify.sh should succeed with services=true:", has, err)
	}
	if has, err := checkRecipeImage(imageTar(t, "/work", true, map[string]int64{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o755})); err != nil || has {
		t.Fatal(has, err)
	}
}

// A services image is refused at push only when its data: services' own
// file systems can't fit beside the test's data (fsvc's clamp); the image's
// size and its number of services don't count, as they share one root.
func TestServicesFitTheDisk(t *testing.T) {
	five := []byte("services: [{name: a, run: x}, {name: b, run: x}, {name: c, run: x}, {name: d, run: x, data: /var/lib/d}, {name: e, run: x}]\nworkload: {run: t}\n")
	if err := servicesFit(five, 100); err != nil {
		t.Fatal("five services, one with data:, fit whatever the image's size:", err)
	}
	var many strings.Builder
	many.WriteString("services:\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&many, "  - {name: s%d, run: x, data: /var/lib/s}\n", i)
	}
	many.WriteString("workload: {run: t}\n")
	if err := servicesFit([]byte(many.String()), 100); err == nil || !strings.Contains(err.Error(), "its 200 data: services take 16 MiB each (3200 MiB)") {
		t.Fatal(err)
	}
}

// The engine's disk rule (fsvc services.disk_mib): a multi-node image, a 2.4 GB tree with five data:
// services, is refused at push with what it needs; a small one fits; with no data: service nothing is checked.
func TestServicesFitTheEnginesDiskRule(t *testing.T) {
	five := []byte("services: [{name: n1, run: x, data: /a}, {name: n2, run: x, data: /a}, {name: n3, run: x, data: /a}, {name: n4, run: x, data: /a}, {name: n5, run: x, data: /a}]\nworkload: {run: t}\n")
	err := servicesFit(five, 2400)
	// 1 + ceil64(3120)=3136 + 1024 + min(256, ceil64(720)) + 5 × (1 + 204)
	if err == nil || !strings.Contains(err.Error(), "a 2400 MiB image with 5 data: service(s) needs 5442 MiB") {
		t.Fatal(err)
	}
	if err := servicesFit(five, 1000); err != nil {
		t.Fatal("a 1 GB image fits:", err)
	}
	if err := servicesFit([]byte("services: [{name: n1, run: x}]\nworkload: {run: t}\n"), 9000); err != nil {
		t.Fatal("no data: service, no engine check:", err)
	}
}

// crane's tarball names its config by its bare digest (sha256:<hex>), with no .json: its services.yaml is still found
// and checked (else such an image reads "No services.yaml in it", and an exec workload goes unrefused).
func TestCraneTarballConfigIsRead(t *testing.T) {
	imageTarConfig = "sha256:" + strings.Repeat("d", 64)
	defer func() { imageTarConfig = "config.json" }()
	file := imageTar(t, "/work", true, map[string]int64{"work/.fplus/environment/verify.sh": 0o755, "work/.fplus/environment/services.yaml": 0o600, "bin/bash": 0o755})
	has, err := checkRecipeImage(file)
	if err != nil || !has {
		t.Fatalf("services %v, err %v", has, err)
	}
}

func TestImageCheckRejectsNonLinuxAmd64(t *testing.T) {
	defer func() { imageTarOS, imageTarArch = "linux", "amd64" }()
	imageTarOS, imageTarArch = "linux", "arm64"
	file := imageTar(t, "/work", true, map[string]int64{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o755})
	_, err := checkRecipeImage(file)
	want := "the image is linux/arm64, not linux/amd64: rebuild with --platform linux/amd64"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	imageTarOS, imageTarArch = "", ""
	file2 := imageTar(t, "/work", true, map[string]int64{"bin/bash": 0o755, "work/.fplus/environment/verify.sh": 0o755})
	if _, err := checkRecipeImage(file2); err != nil {
		t.Fatalf("empty os/arch should pass: %v", err)
	}
}
