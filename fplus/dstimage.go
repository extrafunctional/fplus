package fplus

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"exfun.app/fplus/api"
	"gopkg.in/yaml.v3"
)

// The image fplus dst image push sends: built here from .fplus/environment/
// (-build), or a tar someone built, sent in parts.

// pushImage pushes a prebuilt linux/amd64 image (a tar, or a local docker
// image saved as one) as the project's: its hunts run it, at commit,
// instead of building the recipe.
// buildRecipe builds the recipe here as f+'s machines would: from
// the repository's tracked files, its submodules' included (no .git), and
// .fplus/environment/, for linux/amd64. It returns the image's tag.
func buildRecipe(ctx context.Context) (string, error) {
	head, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	if err != nil {
		return "", errors.New("image push -build runs in the repository's folder (git rev-parse HEAD failed)")
	}
	if err := checkRecipeFiles(); err != nil {
		return "", err
	}
	// No docker CLI (a podman-only machine): -build is docker's; podman builds it, and -from podman: pushes it.
	if _, err := exec.LookPath("docker"); err != nil {
		if _, perr := exec.LookPath("podman"); perr == nil {
			return "", errors.New("-build needs docker, and this machine has podman: build it with podman build --platform linux/amd64 -f .fplus/environment/Dockerfile -t dst-image . and push it with fplus dst image push -from podman:dst-image")
		}
		return "", errors.New("-build needs docker, and neither docker nor podman is installed here")
	}
	// Docker itself down is not the recipe's fault: say so first, not "fix the Dockerfile" after.
	if exec.CommandContext(ctx, "docker", "info").Run() != nil {
		return "", errors.New("docker isn't running (docker info failed): start Docker Desktop or the docker service, then push again (or build/push a tar from another machine: https://exfun.app/dst.md)")
	}
	// Without buildx, docker's legacy builder builds for this machine's platform and fails as if the recipe were wrong.
	if v, _ := exec.CommandContext(ctx, "docker", "--version").Output(); !strings.Contains(strings.ToLower(string(v)), "podman") && exec.CommandContext(ctx, "docker", "buildx", "version").Run() != nil {
		return "", errors.New("docker buildx is missing (docker buildx version failed), and docker's legacy builder can't build the linux/amd64 recipe: install docker buildx (Docker Desktop includes it; brew install docker-buildx, or apt install docker-buildx-plugin), then push again")
	}
	files, err := buildFiles(ctx)
	if err != nil {
		return "", err
	}
	tag := "fplus-dst-build:" + strings.TrimSpace(string(head))[:12]
	cmd := exec.CommandContext(ctx, "docker", "build", "--platform", "linux/amd64", "-f", ".fplus/environment/Dockerfile", "-t", tag, "-")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.Env = append(os.Environ(), podmanShortNames(ctx)...)
	pr, pw := io.Pipe()
	cmd.Stdin = pr
	go func() { _ = pw.CloseWithError(tarFiles(pw, files)) }()
	fmt.Fprintf(os.Stderr, "Building the recipe for linux/amd64 as %s...\n", tag)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker build of the recipe failed (%w): fix .fplus/environment/Dockerfile and run fplus dst image push -build again (or build it yourself and push it: fplus dst image push -from docker:TAG)", err)
	}
	return tag, embedBuilt(ctx, tag)
}

// embedBuilt builds each build: service of services.yaml from its folder and adds its saved image to tag at
// /fplus-images/<name>.tar, where fsvc takes it from (one push carries every image of the job).
func embedBuilt(ctx context.Context, tag string) error {
	var y struct {
		Services []struct{ Name, Build string }
	}
	if b, err := os.ReadFile(servicesFile); err != nil || yaml.Unmarshal(b, &y) != nil {
		return nil // none, or checkServices already said what is wrong
	}
	dir, err := os.MkdirTemp("", "fplus-built-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	docker := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		return cmd.Run()
	}
	n := 0
	for _, s := range y.Services {
		if s.Build == "" {
			continue
		}
		n++
		t := "fplus-dst-svc-" + s.Name + ":" + strings.TrimPrefix(tag, "fplus-dst-build:")
		fmt.Fprintf(os.Stderr, "Building service %s from %s...\n", s.Name, s.Build)
		if err := docker("build", "--platform", "linux/amd64", "-t", t, s.Build); err != nil {
			return fmt.Errorf("docker build of service %s (build: %s) failed (%w): fix its Dockerfile and push again", s.Name, s.Build, err)
		}
		if err := docker("save", "-o", filepath.Join(dir, s.Name+".tar"), t); err != nil {
			return fmt.Errorf("docker save of service %s failed (%w)", s.Name, err)
		}
	}
	if n == 0 {
		return nil
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM "+tag+"\nCOPY *.tar /fplus-images/\n"), 0o644); err != nil {
		return err
	}
	if err := docker("build", "--platform", "linux/amd64", "-t", tag, dir); err != nil {
		return fmt.Errorf("adding the services' images to %s failed (%w)", tag, err)
	}
	return nil
}

// checkRecipeFiles verifies before running docker or fetching submodules that
// the repository has the recipe files -build needs: .fplus/environment/Dockerfile,
// and (unless .fplus/environment/services.yaml is present) an executable
// .fplus/environment/verify.sh.
func checkRecipeFiles() error {
	if fi, err := os.Stat(".fplus/environment/Dockerfile"); err != nil || fi.IsDir() {
		return errors.New("missing .fplus/environment/Dockerfile: create a DST recipe first (see https://exfun.app/dst.md)")
	}
	if fi, err := os.Stat(servicesFile); err == nil && !fi.IsDir() {
		return nil
	}
	fi, err := os.Stat(".fplus/environment/verify.sh")
	if err != nil || fi.IsDir() {
		return errors.New("missing .fplus/environment/verify.sh: create an executable verify.sh or add .fplus/environment/services.yaml (see https://exfun.app/dst.md)")
	}
	if fi.Mode()&0o111 == 0 {
		return errors.New(".fplus/environment/verify.sh is not executable: run 'chmod +x .fplus/environment/verify.sh'")
	}
	return nil
}

// warnUntrackedFiles warns on w when git reports untracked files outside .fplus/
// that -build omits from the build context.
func warnUntrackedFiles(ctx context.Context, w io.Writer) {
	out, err := exec.CommandContext(ctx, "git", "ls-files", "-z", "--others", "--exclude-standard").Output()
	if err != nil || len(out) == 0 {
		return
	}
	var untracked []string
	for _, p := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		slash := filepath.ToSlash(p)
		if p == "" || slash == ".fplus" || strings.HasPrefix(slash, ".fplus/") {
			continue
		}
		untracked = append(untracked, p)
	}
	if len(untracked) == 0 {
		return
	}
	shown := untracked
	suffix := ""
	if len(shown) > 5 {
		shown = shown[:5]
		suffix = ", ..."
	}
	_, _ = fmt.Fprintf(w, "warning: %d untracked file(s) are NOT included in -build (e.g. %s%s); run 'git add' to include them\n",
		len(untracked), strings.Join(shown, ", "), suffix)
}

// buildFiles is the build context's files: the tracked ones, with every
// submodule's (initialized first when it is not: a recipe that builds a
// repository with submodules needs their sources), and .fplus/environment/.
func buildFiles(ctx context.Context) ([]string, error) {
	if _, err := os.Stat(".gitmodules"); err == nil {
		st, err := exec.CommandContext(ctx, "git", "submodule", "status", "--recursive").Output()
		if err != nil {
			return nil, fmt.Errorf("git submodule status: %w", err)
		}
		if strings.HasPrefix(string(st), "-") || strings.Contains(string(st), "\n-") {
			fmt.Fprintln(os.Stderr, "Fetching the repository's submodules for the build (git submodule update --init --recursive)...")
			cmd := exec.CommandContext(ctx, "git", "submodule", "update", "--init", "--recursive")
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			if err := cmd.Run(); err != nil {
				return nil, fmt.Errorf("the build needs the repository's submodules, and git submodule update --init --recursive failed: %w", err)
			}
		}
	}
	listed, err := exec.CommandContext(ctx, "git", "ls-files", "-z", "--recurse-submodules").Output()
	if err != nil {
		return nil, err
	}
	warnUntrackedFiles(ctx, os.Stderr)
	files := strings.Split(strings.TrimRight(string(listed), "\x00"), "\x00")
	_ = filepath.WalkDir(".fplus/environment", func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	return files, nil
}

// tarFiles writes files (paths in this folder) to w as a tar: a build context.
func tarFiles(w io.Writer, files []string) error {
	tw := tar.NewWriter(w)
	for _, p := range files {
		fi, err := os.Lstat(p)
		if err != nil || (!fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0) {
			continue // deleted in the working tree
		}
		link := ""
		if fi.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(p)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			_ = f.Close()
			if err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// uploadConcurrency is the maximum number of image parts uploaded in parallel.
const uploadConcurrency = 6

// sendImage sends an image (a docker save tar, or docker:TAG saved to one)
// in parts with put, and says its sha256, size, parts and commit (resolved
// first: imageCommit). have, if not nil, says which parts the server has
// already, so a push run again sends only the rest. Progress goes to
// stderr: redrawn on a terminal, else a line each tenth or 30 s.
func sendImage(ctx context.Context, file, from, commit string, recipe bool, have func(sha string) ([]int, error), put func(ctx context.Context, sha string, n int, part []byte) error) (string, int64, int, string, bool, error) {
	fail := func(err error) (string, int64, int, string, bool, error) { return "", 0, 0, "", false, err }
	services := false
	commit, err := imageCommit(ctx, commit)
	if err != nil {
		return fail(err)
	}
	if from != "" {
		engine, tag, ok := strings.Cut(from, ":")
		if !ok || (engine != "docker" && engine != "podman") || tag == "" {
			return fail(errors.New("-from is docker:TAG or podman:TAG"))
		}
		engine, err := containerCLI(engine)
		if err != nil {
			return fail(err)
		}
		out, err := exec.CommandContext(ctx, engine, "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", tag).Output()
		if err != nil {
			return fail(fmt.Errorf("%s image inspect %s: %w", engine, tag, err))
		}
		if p := strings.TrimSpace(string(out)); p != "linux/amd64" {
			return fail(fmt.Errorf("%s is %s: f+'s machines run linux/amd64 (build it with --platform linux/amd64)", tag, p))
		}
		tmp, err := os.CreateTemp("", "fplus-image-*.tar")
		if err != nil {
			return fail(err)
		}
		_ = tmp.Close()
		defer func() { _ = os.Remove(tmp.Name()) }()
		// The archive comes on the engine's stdout and this writes it: once save ends, every byte is in the file.
		// (podman save -o on a Mac, through its machine, returned before the file was whole: a push hashed the first
		// 83 MB of a 123 MB tar and sent more, so the image never matched its sha256.)
		save := []string{"save", tag}
		if engine == "podman" {
			save = []string{"save", "--format", "docker-archive", tag}
		}
		w, err := os.OpenFile(tmp.Name(), os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fail(err)
		}
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, engine, save...)
		cmd.Stdout, cmd.Stderr = w, &stderr
		err = cmd.Run()
		if serr := w.Sync(); err == nil {
			err = serr
		}
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fail(fmt.Errorf("%s save %s: %v: %s", engine, tag, err, stderr.Bytes()))
		}
		file = tmp.Name()
	}
	// A DST image is checked here first: the server refuses a bad layout only
	// after converting it (10 to 30 min).
	if recipe {
		var err error
		if services, err = checkRecipeImage(file); err != nil {
			return fail(fmt.Errorf("not sent: %w", err))
		}
	}
	f, err := os.Open(file)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = f.Close() }()
	// Hash the whole image and each part in one streaming pass: each worker later
	// verifies its part's sha256 against partSums[n], so a file modified while it
	// is sent is refused even when parts upload concurrently and out of order.
	h := sha256.New()
	var partSums [][sha256.Size]byte
	var size int64
	chunk := make([]byte, 128<<10)
	for {
		ph := sha256.New()
		n, err := io.CopyBuffer(io.MultiWriter(h, ph), io.LimitReader(f, api.ImagePart), chunk)
		if err != nil {
			return fail(err)
		}
		if n == 0 {
			break
		}
		size += n
		if size > 8<<30 {
			return fail(fmt.Errorf("%s is %d bytes: an image is at most 8 GB", file, size))
		}
		var ps [sha256.Size]byte
		ph.Sum(ps[:0])
		partSums = append(partSums, ps)
	}
	if size == 0 {
		return fail(fmt.Errorf("%s is %d bytes: an image is at most 8 GB", file, size))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	parts := len(partSums)
	up := map[int]bool{}
	if have != nil {
		got, err := have(sum)
		if err != nil {
			return fail(fmt.Errorf("ask which parts are up: %w", err))
		}
		for _, n := range got {
			if n >= 0 && n < parts {
				up[n] = true
			}
		}
	}
	fi, _ := os.Stderr.Stat()
	tty := fi != nil && fi.Mode()&os.ModeCharDevice != 0
	var (
		progressMu sync.Mutex
		doneParts  int
		doneBytes  int64
		said       int
		saidAt     = time.Now()
		wroteTTY   bool
	)
	printProgressLocked := func() {
		line := fmt.Sprintf("sent %d of %d parts (%d of %d MB)", doneParts, parts, doneBytes>>20, size>>20)
		if len(up) > 0 {
			line += fmt.Sprintf(", %d already up", len(up))
		}
		switch {
		case tty:
			fmt.Fprintf(os.Stderr, "\r%s", line)
			wroteTTY = true
		case doneParts == parts || doneParts*10/parts > said*10/parts || time.Since(saidAt) >= 30*time.Second:
			fmt.Fprintln(os.Stderr, line)
			said, saidAt = doneParts, time.Now()
		}
	}
	reportProgress := func(partBytes int64) {
		progressMu.Lock()
		defer progressMu.Unlock()
		doneParts++
		doneBytes += partBytes
		printProgressLocked()
	}

	todo := make([]int, 0, parts-len(up))
	for n := range parts {
		want := min(int64(api.ImagePart), size-int64(n)*api.ImagePart)
		if up[n] {
			doneParts++
			doneBytes += want
			continue
		}
		todo = append(todo, n)
	}

	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		cancel()
	}

	if len(todo) == 0 {
		progressMu.Lock()
		printProgressLocked()
		progressMu.Unlock()
	} else {
		workers := min(uploadConcurrency, len(todo))
		jobs := make(chan int, len(todo))
		for _, n := range todo {
			jobs <- n
		}
		close(jobs)

		maxPart := min(int64(api.ImagePart), size)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, maxPart)
				for n := range jobs {
					if uploadCtx.Err() != nil {
						return
					}
					off := int64(n) * api.ImagePart
					want := min(int64(api.ImagePart), size-off)
					k, err := io.ReadFull(io.NewSectionReader(f, off, want), buf[:want])
					if err != nil {
						if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
							recordErr(fmt.Errorf("%s changed while it was sent (part %d is %d bytes, not %d): push it again once it is written", file, n+1, k, want))
						} else {
							recordErr(err)
						}
						return
					}
					if sha256.Sum256(buf[:k]) != partSums[n] {
						recordErr(fmt.Errorf("%s changed while it was sent (part %d sha256 changed): push it again once it is written", file, n+1))
						return
					}
					if err := put(uploadCtx, sum, n, buf[:k]); err != nil {
						recordErr(fmt.Errorf("send part %d of %d: %w; run this again (it sends only the parts not yet up)", n+1, parts, err))
						return
					}
					if uploadCtx.Err() == nil {
						reportProgress(want)
					}
				}
			}()
		}
		wg.Wait()
	}
	if wroteTTY {
		fmt.Fprintln(os.Stderr)
	}
	if firstErr != nil {
		return fail(firstErr)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if st, err := f.Stat(); err == nil && st.Size() != size {
		return fail(fmt.Errorf("%s changed while it was sent (%d bytes, then %d): push it again once it is written", file, size, st.Size()))
	}
	return sum, size, parts, commit, services, nil
}

// imageCommit is the whole commit ID an image was built from: "-" for
// none, "" for this folder's HEAD, a whole ID as given, and a short one
// resolved by git here. It is checked before anything is sent.
func imageCommit(ctx context.Context, commit string) (string, error) {
	isHex := strings.Trim(strings.ToLower(commit), "0123456789abcdef") == ""
	switch {
	case commit == "-":
		return "", nil
	case len(commit) == 40 && isHex:
		return strings.ToLower(commit), nil
	}
	ref := cmp.Or(commit, "HEAD")
	if full := gitOut(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); len(full) == 40 {
		return full, nil
	}
	if commit == "" {
		return "", errors.New("say the commit the image was built from: -commit, its whole ID (40 hex digits), or -commit - if unknown")
	}
	return "", fmt.Errorf("-commit %s: give the whole commit ID (40 hex digits), or run this in a checkout that has %s", commit, commit)
}

// containerCLI is the container CLI that -from's engine names, or the other when it isn't installed (docker: on a
// podman-only machine reads podman's images); neither, an error saying so.
func containerCLI(want string) (string, error) {
	other := map[string]string{"docker": "podman", "podman": "docker"}[want]
	if _, err := exec.LookPath(want); err == nil {
		return want, nil
	}
	if _, err := exec.LookPath(other); err == nil {
		fmt.Fprintf(os.Stderr, "fplus: no %s here; reading the image from %s\n", want, other)
		return other, nil
	}
	return "", fmt.Errorf("-from %s:TAG needs docker or podman, and neither is installed here (or push a saved tar: fplus dst image push IMAGE.tar)", want)
}

// podmanShortNames is the environment a build needs when docker is podman: a short image name (FROM golang:1.25, as
// Docker reads it) resolves on Docker Hub, as Docker resolves it, instead of failing with "short-name … did not
// resolve to an alias and no unqualified-search registries are defined". Nothing for Docker itself, or when the
// person set their own registries.
func podmanShortNames(ctx context.Context) []string {
	if os.Getenv("CONTAINERS_REGISTRIES_CONF") != "" {
		return nil
	}
	if v, err := exec.CommandContext(ctx, "docker", "--version").Output(); err != nil || !strings.Contains(strings.ToLower(string(v)), "podman") {
		return nil
	}
	conf := filepath.Join(os.TempDir(), fmt.Sprintf("fplus-registries-%d.conf", os.Getuid()))
	if err := os.WriteFile(conf, []byte("unqualified-search-registries = [\"docker.io\"]\nshort-name-mode = \"permissive\"\n"), 0o644); err != nil {
		return nil
	}
	return []string{"CONTAINERS_REGISTRIES_CONF=" + conf}
}

// imageRevision is the commit an image says it was built from (its org.opencontainers.image.revision label, a whole
// commit ID), read with docker or podman for -from ENGINE:TAG; "" when it names none or it isn't such an image.
func imageRevision(ctx context.Context, from string) string {
	engine, tag, ok := strings.Cut(from, ":")
	if !ok || (engine != "docker" && engine != "podman") || tag == "" {
		return ""
	}
	cli, err := containerCLI(engine)
	if err != nil {
		return ""
	}
	out, err := exec.CommandContext(ctx, cli, "image", "inspect", "--format", `{{index .Config.Labels "org.opencontainers.image.revision"}}`, tag).Output()
	rev := strings.ToLower(strings.TrimSpace(string(out)))
	if err != nil || len(rev) != 40 || strings.Trim(rev, "0123456789abcdef") != "" {
		return ""
	}
	return rev
}

// resolveImagePushInput validates image push sources and, for zero-Docker -go / -bin
// pushes, packs a temporary linux/amd64 docker-save .tar and resolves its commit.
func resolveImagePushInput(ctx context.Context, rest []string, from string, build bool, goPkg, binPath, checkTest, commit string) (file, commitOut string, cleanup func(), err error) {
	noop := func() {}
	if len(rest) == 1 {
		file = rest[0]
	}
	if goPkg == "" && binPath == "" {
		if file == "" && from == "" && !build {
			return "", "", noop, errors.New("image push takes IMAGE.tar, -from docker|podman:TAG, -build, -go PKG, or -bin PATH\nusage: fplus dst image push [-build [-check TEST] | -go PKG | -bin PATH | -from docker|podman:TAG | IMAGE.tar]")
		}
		return file, commit, noop, nil
	}
	if file != "" || from != "" || build || (goPkg != "" && binPath != "") || len(rest) > 0 {
		return "", "", noop, errors.New("image push: choose only one of IMAGE.tar, -from, -build, -go, or -bin")
	}
	if checkTest != "" {
		return "", "", noop, errors.New("-check runs with -build")
	}
	rev := ""
	switch commit {
	case "":
		if full := gitOut(ctx, "rev-parse", "HEAD"); len(full) == 40 {
			rev, commit = full, full
		} else {
			commit = "-"
		}
	case "-":
	default:
		full, cerr := imageCommit(ctx, commit)
		if cerr != nil {
			return "", "", noop, cerr
		}
		rev, commit = full, full
	}
	var tarPath string
	if goPkg != "" {
		tarPath, err = packGoImage(ctx, goPkg, rev, defaultPackOpts())
	} else {
		tarPath, err = packBinImage(ctx, binPath, rev, defaultPackOpts())
	}
	if err != nil {
		return "", "", noop, err
	}
	return tarPath, commit, func() { _ = os.Remove(tarPath) }, nil
}
