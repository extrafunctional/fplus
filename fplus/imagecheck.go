package fplus

import (
	"archive/tar"
	"bufio"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// checkRecipeImage refuses, before anything is sent, an image tar (docker
// save's, or crane's -o) that f+'s machines would refuse only after
// converting it, which takes 10 to 30 minutes: one with no WORKDIR, with
// no executable .fplus/environment/verify.sh under it (unless it carries a
// services.yaml, whose workload or composer replaces verify.sh), or with an
// invalid services.yaml beside it. A tar it can't read as an image is left to
// the server to judge. services says whether it has a (valid) services.yaml:
// such an image takes kills, power cuts and clock steps in a fault plan.
func checkRecipeImage(file string) (bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	// First pass: manifest.json, then the config it names.
	var manifest []struct {
		Config string
		Layers []string
	}
	blobs := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, nil // not a tar we can read: the server judges it
		}
		name := strings.TrimPrefix(h.Name, "./")
		// manifest.json, and the config it names: <id>.json from docker save, a bare sha256:<hex> from crane's tarball
		// (else such an image reads as having no services.yaml, its config never found).
		if name == "manifest.json" || (strings.HasSuffix(name, ".json") && h.Size < 1<<20) || (strings.HasPrefix(name, "sha256:") && h.Size < 1<<20) {
			b, _ := io.ReadAll(tr)
			blobs[name] = b
		} else if strings.HasPrefix(name, "blobs/sha256/") && h.Size < 1<<20 {
			// An OCI layout's config is a small blob: kept in case the manifest names it.
			b, _ := io.ReadAll(tr)
			blobs[name] = b
		}
	}
	if json.Unmarshal(blobs["manifest.json"], &manifest) != nil || len(manifest) != 1 {
		return false, nil
	}
	var config struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Config       struct {
			WorkingDir string
		} `json:"config"`
	}
	if json.Unmarshal(blobs[strings.TrimPrefix(manifest[0].Config, "./")], &config) != nil {
		return false, nil
	}
	if (config.OS != "" && config.OS != "linux") || (config.Architecture != "" && config.Architecture != "amd64") {
		return false, fmt.Errorf("the image is %s/%s, not linux/amd64: rebuild with --platform linux/amd64", cmp.Or(config.OS, "unknown"), cmp.Or(config.Architecture, "unknown"))
	}
	wd := config.Config.WorkingDir
	if wd == "" {
		return false, errors.New("the image sets no WORKDIR: f+ DST runs .fplus/environment/verify.sh from the image's WORKDIR, so set one (WORKDIR /work in the Dockerfile, or crane mutate --workdir /work) with .fplus/environment/verify.sh under it")
	}
	want := strings.TrimPrefix(path.Join(wd, ".fplus/environment/verify.sh"), "/")
	svc := strings.TrimPrefix(path.Join(wd, servicesFile), "/")
	// Second pass: the layers, in the manifest's order (a later layer wins).
	order := map[string]int{}
	for i, l := range manifest[0].Layers {
		order[strings.TrimPrefix(l, "./")] = i
	}
	type seen = layerScan
	found := make([]seen, len(manifest[0].Layers))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, nil
	}
	tr = tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, nil
		}
		i, ok := order[strings.TrimPrefix(h.Name, "./")]
		if !ok {
			continue
		}
		s, err := scanLayer(tr, want, svc)
		if err != nil {
			return false, nil // a layer we can't read (zstd, say): the server judges it
		}
		found[i] = s
	}
	var last seen
	var services []byte
	// imageMiB is the image's tree as du counts it (each file's bytes in 4 KiB blocks), as its layers leave it: a
	// later layer's file wins, a whiteout removes a file or a directory's files, an opaque directory its earlier ones.
	imageMiB := func() int64 {
		files := map[string]int64{}
		for _, s := range found {
			if len(s.whiteouts) > 0 {
				gone := map[string]bool{}
				for _, w := range s.whiteouts {
					gone[strings.TrimSuffix(w, "/")] = true
				}
				for p := range files {
					for d := p; d != "." && d != "/" && d != ""; d = path.Dir(d) {
						if gone[d] {
							delete(files, p)
							break
						}
					}
				}
			}
			for p, sz := range s.sizes {
				files[p] = (sz + 4095) / 4096 * 4096
			}
		}
		var b int64
		for _, sz := range files {
			b += sz
		}
		return (b + 1<<20 - 1) >> 20
	}
	for _, s := range found {
		if s.ok || s.notExec || s.gone {
			last.ok, last.notExec, last.gone = s.ok, s.notExec, s.gone
		}
		if s.dotted {
			last.dotted = true
		}
		if s.services != nil {
			services = s.services // a later layer's wins
			last.dottedSvc = false
		} else if s.dottedSvc {
			last.dottedSvc = true
		}
		if s.bash {
			last.bash = true
		}
	}
	// f+'s machines run verify.sh and a services workload with /bin/bash: without it the test "does not exist".
	if (last.ok || services != nil) && !last.bash {
		return false, errors.New("the image has no /bin/bash: f+ DST runs .fplus/environment/verify.sh (and a services workload) with bash; install it (apk add bash on alpine) or build FROM an image that has it (debian:bookworm-slim)")
	}
	switch {
	case last.dottedSvc:
		return false, fmt.Errorf("the image has ./%s, which f+'s converter doesn't read: write the layer's entries without ./ (tar -C DIR work, not tar -C DIR .)", svc)
	case services != nil:
		if err := validateServices(services); err != nil {
			return true, err
		}
		return true, servicesFit(services, imageMiB())
	case last.ok:
		return false, nil
	case last.notExec:
		return false, fmt.Errorf("/%s is in the image but not executable: chmod +x it before it goes in the image", want)
	case last.dotted:
		return false, fmt.Errorf("the image has ./%s, which f+'s converter doesn't read: write the layer's entries without ./ (tar -C DIR work, not tar -C DIR .)", want)
	default:
		return false, fmt.Errorf("the image has no /%s or /%s: f+ DST runs .fplus/environment/verify.sh, or the services of .fplus/environment/services.yaml, from the image's WORKDIR (%s); copy it there (COPY . . after WORKDIR, or put it under %s/ in the layer)", want, svc, wd, strings.TrimSuffix(wd, "/"))
	}
}

// layerScan is what one layer holds of verify.sh (ok, dotted: under ./,
// notExec, gone: whited out) and services.yaml's text, if it has one.
type layerScan struct {
	ok, dotted, dottedSvc, notExec, gone bool
	bash                                 bool // /bin/bash or /usr/bin/bash is in this layer
	services                             []byte
	sizes                                map[string]int64 // each regular file's size, by its path without a leading /
	whiteouts                            []string         // paths this layer deletes (.wh.NAME), and dirs it makes opaque (DIR/)
}

// scanLayer reads one layer (plain or gzipped tar) for want and svc.
func scanLayer(r io.Reader, want, svc string) (s layerScan, err error) {
	br := bufio.NewReader(r)
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return s, err
		}
		defer func() { _ = gz.Close() }()
		return scanEntries(tar.NewReader(gz), want, svc)
	}
	return scanEntries(tar.NewReader(br), want, svc)
}

func scanEntries(tr *tar.Reader, want, svc string) (s layerScan, err error) {
	dir, base := path.Split(want)
	s.sizes = map[string]int64{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return s, nil
		}
		if err != nil {
			return s, err
		}
		name := strings.TrimPrefix(h.Name, "/")
		if clean := strings.TrimPrefix(name, "./"); h.Typeflag == tar.TypeReg {
			s.sizes[clean] = h.Size
		} else if d, b := path.Split(clean); b == ".wh..wh..opq" {
			s.whiteouts = append(s.whiteouts, d)
		} else if strings.HasPrefix(b, ".wh.") {
			s.whiteouts = append(s.whiteouts, d+strings.TrimPrefix(b, ".wh."))
		}
		switch name {
		case want:
			if h.Typeflag == tar.TypeSymlink || h.Mode&0o111 != 0 {
				s.ok, s.notExec, s.gone = true, false, false
			} else {
				s.ok, s.notExec, s.gone = false, true, false
			}
		case "./" + want:
			s.dotted = true
		case dir + ".wh." + base:
			s.ok, s.notExec, s.gone = false, false, true
		case "bin/bash", "usr/bin/bash":
			s.bash = true
		case svc:
			if s.services, err = io.ReadAll(io.LimitReader(tr, 1<<20)); err != nil {
				return s, err
			}
			s.dottedSvc = false
		case "./" + svc:
			s.dotted = true
			s.dottedSvc = true
		}
	}
}

// servicesDiskMiB is the data disk a services run gets at most (fsvc's clamp),
// and servicesDataKeepMiB what the test's own data keeps of it at least.
const (
	servicesDiskMiB     = 4096
	servicesDataKeepMiB = 1024
)

// servicesFit refuses a services image whose data: services' own file
// systems can't fit beside the test's data: fsvc clamps a services image's
// data disk to max(1024, min(data - S, 4096 - S)), S being the data:
// services' shares (each an equal share of 1024 MiB, 16 to 512). The
// services share one read-only root of the image (each with a small
// overlay), so the image's size and the number of services don't count
// against the disk; only 1024 + S > 4096 can't fit, which takes dozens of
// data: services.
func servicesFit(yml []byte, imageMiB int64) error {
	var f struct {
		Services []struct {
			Name string `yaml:"name"`
			Data string `yaml:"data"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal(yml, &f) != nil {
		return nil
	}
	n := int64(0)
	for _, s := range f.Services {
		if s.Data != "" {
			n++
		}
	}
	if n == 0 {
		return nil // no service has its own file system: the engine's limit isn't checked (fsvc services.disk_mib)
	}
	share := max(16, min(512, 1024/n))
	if S := n * share; servicesDataKeepMiB+S > servicesDiskMiB {
		return fmt.Errorf("%s won't fit the %d MiB data disk a run gets: its %d data: services take %d MiB each (%d MiB), beside the test's own %d MiB; give data: to fewer services", servicesFile, servicesDiskMiB, n, share, S, servicesDataKeepMiB)
	}
	// The engine's disk-size rule (fsvc services.DISK_FORMULA, fplus-dst-build x86.rs and image.rs), with
	// a services image's inputs: its tree is the root and the one tree the services share; the test's data keeps
	// its own; each data: service has its file system. Past the disk an engine maps, the build failed minutes in on
	// f+'s machines, so push refuses it first.
	root := max(64, ceil64(imageMiB*13/10))
	shared := min(256, ceil64(imageMiB*3/10))
	total := 1 + root + servicesDataKeepMiB + shared + n*(1+share)
	if total > servicesDiskMiB {
		return fmt.Errorf("%s won't fit the %d MiB disk an engine maps: a %d MiB image with %d data: service(s) needs %d MiB (root %d = 1.3 × the image, the test's data %d, the services' shared tree %d, %d × %d MiB of their own file systems, as f+'s machines size it); make the image smaller (a multi-stage build that ships only the binaries: about %d MiB fits) or give data: to fewer services", servicesFile, servicesDiskMiB, imageMiB, n, total, root, servicesDataKeepMiB, shared, n, 1+share, fitMiB(n, share))
	}
	return nil
}

// ceil64 is fsvc's rounding of a size up to 64 MiB.
func ceil64(x int64) int64 { return (x + 63) / 64 * 64 }

// fitMiB is about the largest image (MiB) that fits with n data: services of share MiB each.
func fitMiB(n, share int64) int64 {
	for m := int64(4096); m > 0; m -= 64 {
		if 1+max(64, ceil64(m*13/10))+servicesDataKeepMiB+min(256, ceil64(m*3/10))+n*(1+share) <= servicesDiskMiB {
			return m
		}
	}
	return 0
}
