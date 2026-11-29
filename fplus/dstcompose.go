package fplus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// composeRecipe is fplus dst init in a docker-compose repository: each compose service becomes a services.yaml
// service from its own image, pinned by digest (pin), with what compose says of it: environment as env:, a
// healthcheck as ready:, a named volume as data:. The test's own image is a pinned alpine with bash carrying services.yaml
// and a workload stub that asks the front service (the first that publishes a port). -> the files to write, and
// what it did not translate (each "service: key: why"), with the share of compose keys it did.
func composeRecipe(text []byte, dir string, pin func(string) (string, error)) (files map[string]string, notes []string, handled, total int, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return nil, nil, 0, 0, fmt.Errorf("the compose file does not parse: %v", err)
	}
	top := mapping(&doc)
	svcs := mapping(get(top, "services"))
	if svcs == nil || len(svcs.Content) == 0 {
		return nil, nil, 0, 0, errors.New("the compose file has no services (its services: key is missing or empty)")
	}
	for _, k := range keys(top) {
		if k != "services" && k != "volumes" && k != "version" && k != "name" && k != "x-fplus-groups" {
			notes = append(notes, fmt.Sprintf("%s: not translated (a compose file's own %s)", k, k))
		}
	}
	var b strings.Builder
	b.WriteString("# Written by fplus dst init from the compose file: each service runs from its own image, pinned by digest or\n# built from its folder (build:) into the pushed image by fplus dst image push -build.\n" +
		"# https://exfun.app/dst-services.md (A service's own image, From docker-compose)\nservices:\n")
	front, frontPort := "", ""
	for i := 0; i+1 < len(svcs.Content); i += 2 {
		name, s := svcs.Content[i].Value, mapping(svcs.Content[i+1])
		svcName := strings.ReplaceAll(strings.ToLower(name), "-", "_")
		if get(s, "profiles") != nil {
			notes = append(notes, fmt.Sprintf("%s: left out (profiles: compose starts it only when asked)", name))
			continue
		}
		fmt.Fprintf(&b, "  - name: %s\n", svcName)
		binds := map[string]bool{}
		var env [][2]string
		data, built := "", false
		var aliases []string
		if (get(s, "image") != nil || get(s, "build") != nil) && name != svcName && dnsName.MatchString(strings.ToLower(name)) {
			aliases = append(aliases, strings.ToLower(name)) // compose's own name keeps resolving
		}
		for _, k := range keys(s) {
			total++
			v := get(s, k)
			switch k {
			case "image":
				if get(s, "build") != nil {
					break // the name compose tags its build with: the build: folder is the image
				}
				p, err := pin(v.Value)
				if err != nil {
					return nil, nil, 0, 0, fmt.Errorf("service %s: image %s: %v", name, v.Value, err)
				}
				fmt.Fprintf(&b, "    image: %s   # %s\n", p, v.Value)
			case "build":
				// its folder (compose's context, from the compose file's folder) is built into the pushed image
				ctx := v.Value
				if m := mapping(v); m != nil {
					ctx = cmp.Or(get(m, "context"), &yaml.Node{Value: "."}).Value
					for _, bk := range keys(m) {
						if bk != "context" {
							notes = append(notes, fmt.Sprintf("%s: build: %s: not translated (image push -build builds the folder's Dockerfile)", name, bk))
						}
					}
				}
				if p := path.Join(dir, ctx); buildDir(p) {
					fmt.Fprintf(&b, "    build: %s\n", p)
					built = true
				} else {
					notes = append(notes, fmt.Sprintf("%s: build: %s is not a folder of this repository", name, ctx))
					continue
				}
			case "environment":
				for _, kv := range envOf(v) {
					if kv[1] == "\x00" {
						notes = append(notes, fmt.Sprintf("%s: environment: %s takes its value from your shell: give it one", name, kv[0]))
						continue
					}
					if strings.Contains(kv[1], "${") {
						notes = append(notes, fmt.Sprintf("%s: environment: %s=%s: variables are not substituted", name, kv[0], kv[1]))
					}
					env = append(env, kv)
				}
			case "volumes":
				for _, vol := range v.Content {
					src, dst := volumeOf(vol)
					switch {
					case src == "" || dst == "":
						notes = append(notes, fmt.Sprintf("%s: volumes: an anonymous volume is the service's own root here", name))
					case strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "~"):
						binds[dst] = true
						notes = append(notes, fmt.Sprintf("%s: volumes: bind mount %s -> %s not copied: put those files in an image", name, src, dst))
					case data == "":
						data = dst
					default:
						notes = append(notes, fmt.Sprintf("%s: volumes: %s -> %s: one data: directory per service; this one is the service's own root", name, src, dst))
					}
				}
			case "healthcheck":
				if r := readyOf(v); r == "" {
					notes = append(notes, fmt.Sprintf("%s: healthcheck: disabled or not a command; ready is its listening on TCP", name))
				} else if usesBind(r, binds) {
					notes = append(notes, fmt.Sprintf("%s: healthcheck: %q reads a bind mount; ready is its listening on TCP", name, r))
				} else {
					fmt.Fprintf(&b, "    ready: %s\n", yamlString(r))
				}
			case "ports":
				if front == "" && len(v.Content) > 0 {
					front, frontPort = svcName, containerPort(v.Content[0])
				}
			case "x-fplus-names": // from k8sCompose: the pod's and its Services' DNS names
				for _, n := range v.Content {
					aliases = append(aliases, n.Value)
				}
			case "x-fplus-run": // from k8sCompose: the container's command, for sh
				fmt.Fprintf(&b, "    run: %s\n", yamlString(v.Value))
			case "depends_on", "restart", "container_name", "expose", "labels", "logging", "hostname", "stop_grace_period":
				// services reach each other directly at their own addresses and start together, each ready by its ready:;
				// kills and restarts are the hunt's
			default:
				notes = append(notes, fmt.Sprintf("%s: %s: not translated", name, k))
				continue
			}
			handled++
		}
		if get(s, "ports") == nil && get(s, "expose") == nil && get(s, "healthcheck") == nil && (get(s, "image") != nil || built) {
			// nothing says it listens (a queue worker): started is ready, as compose has it
			b.WriteString("    ready: \"true\"   # no port or healthcheck: started counts as ready\n")
		}
		// the healthcheck and volumes keys may refer to each other: data and env are written once both are read
		if data != "" {
			fmt.Fprintf(&b, "    data: %s\n", data)
			if strings.Contains(cmp.Or(get(s, "image"), &yaml.Node{}).Value, "postgres") && !hasKey(env, "PGDATA") {
				// its own file system holds lost+found, and initdb refuses a mount point that is not empty
				env = append(env, [2]string{"PGDATA", data + "/pgdata"})
			}
		}
		if get(s, "image") == nil && !built {
			notes = append(notes, fmt.Sprintf("%s: no image: and no build: folder here: name its image, or give run: from the pushed image", name))
			b.WriteString("    run: \"false\"   # TODO: name its image, or the command that starts it\n")
		}
		if len(aliases) > 0 {
			fmt.Fprintf(&b, "    names: [%s]\n", strings.Join(aliases, ", "))
		}
		if len(env) > 0 {
			b.WriteString("    env:\n")
			for _, kv := range env {
				fmt.Fprintf(&b, "      %s: %s\n", kv[0], yamlString(kv[1]))
			}
		}
	}
	if g := mapping(get(top, "x-fplus-groups")); g != nil {
		b.WriteString("groups:\n")
		for _, k := range keys(g) {
			var mem []string
			for _, n := range get(g, k).Content {
				mem = append(mem, n.Value)
			}
			fmt.Fprintf(&b, "  %s: [%s]\n", k, strings.Join(mem, ", "))
		}
	}
	alpine, err := pin("alpine:3.20")
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("the test's image (alpine): %v", err)
	}
	b.WriteString("workload:   # the test: TODO what it does and checks (https://exfun.app/dst-services.md)\n  run: sh /app/.fplus/environment/workload.sh\n")
	workload := "#!/bin/sh\n# TODO: the test. This stub only asks the front service and fails if it never answers. Write what it does to\n" +
		"# your services and what it checks: an agent follows the fplus-dst skill (fplus dst skills install), section 3\n" +
		"# \"Several processes\" and recipes/liveness-and-caps.md (the five generic checks: read back every acknowledged\n" +
		"# write, say); https://exfun.app/dst-services.md\n"
	if front == "" {
		notes = append(notes, "workload: no service publishes a port: write workload.sh's requests yourself")
		workload += "echo \"TODO: drive your services (\\$SVC_<NAME>_ADDR)\"; exit 1\n"
	} else {
		addr := "$SVC_" + strings.ToUpper(front) + "_ADDR"
		// any HTTP answer counts (a 404 at / is an answer): busybox wget -S prints the status line
		workload += fmt.Sprintf("ok=0; i=0\nwhile [ $i -lt 20 ]; do\n  wget -S -T 5 -O /dev/null \"http://%s:%s/\" 2>&1 | grep -q 'HTTP/' && ok=$((ok + 1))\n  i=$((i + 1))\ndone\n"+
			"[ $ok -gt 0 ] || { echo \"%s never answered\"; exit 1; }\necho \"%s answered $ok of 20 requests\"\n", addr, frontPort, front, front)
	}
	files = map[string]string{
		"services.yaml": b.String(),
		"workload.sh":   workload,
		"Dockerfile": "# The test's own image: services.yaml and the workload (bash runs it; busybox's wget is its client)\nFROM " + alpine +
			"\nRUN apk add --no-cache bash\nWORKDIR /app\nCOPY .fplus /app/.fplus\n",
		"Dockerfile.dockerignore": "*\n!.fplus\n",
	}
	return files, notes, handled, total, nil
}

func mapping(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	return n
}

func get(m *yaml.Node, k string) *yaml.Node {
	if m == nil {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == k {
			return m.Content[i+1]
		}
	}
	return nil
}

func keys(m *yaml.Node) []string {
	var out []string
	if m != nil {
		for i := 0; i+1 < len(m.Content); i += 2 {
			out = append(out, m.Content[i].Value)
		}
	}
	return out
}

// envOf is compose's environment (a mapping, or KEY=VALUE items); a KEY alone (from the shell) has the value "\x00".
func envOf(v *yaml.Node) [][2]string {
	var out [][2]string
	if v.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(v.Content); i += 2 {
			val := v.Content[i+1].Value
			if v.Content[i+1].Tag == "!!null" {
				val = "\x00"
			}
			out = append(out, [2]string{v.Content[i].Value, val})
		}
		return out
	}
	for _, it := range v.Content {
		k, val, ok := strings.Cut(it.Value, "=")
		if !ok {
			val = "\x00"
		}
		out = append(out, [2]string{k, val})
	}
	return out
}

// volumeOf is a volume's source and target ("src:dst[:mode]", or the long form {source, target}).
func volumeOf(v *yaml.Node) (string, string) {
	if v.Kind == yaml.MappingNode {
		return get(v, "source").Value, get(v, "target").Value
	}
	parts := strings.Split(v.Value, ":")
	if len(parts) < 2 {
		return "", parts[0]
	}
	return parts[0], parts[1]
}

// readyOf is a healthcheck's test as one shell command ("" when disabled or none).
func readyOf(v *yaml.Node) string {
	t := get(v, "test")
	if (get(v, "disable") != nil && get(v, "disable").Value == "true") || t == nil {
		return ""
	}
	if t.Kind == yaml.ScalarNode {
		return strings.TrimSpace(strings.TrimPrefix(t.Value, "CMD-SHELL"))
	}
	var words []string
	for _, w := range t.Content {
		words = append(words, w.Value)
	}
	switch {
	case len(words) == 0 || words[0] == "NONE":
		return ""
	case words[0] == "CMD-SHELL":
		return strings.Join(words[1:], " ")
	case words[0] == "CMD":
		words = words[1:]
	}
	return shellJoin(words)
}

func usesBind(cmd string, binds map[string]bool) bool {
	for d := range binds {
		if strings.Contains(cmd, d) {
			return true
		}
	}
	return false
}

// containerPort is a published port's container side ("8080:80/tcp" -> 80; {target: 80}).
func containerPort(v *yaml.Node) string {
	if v.Kind == yaml.MappingNode {
		return get(v, "target").Value
	}
	p := v.Value
	if i := strings.LastIndex(p, ":"); i >= 0 {
		p = p[i+1:]
	}
	p, _, _ = strings.Cut(p, "/")
	if a, _, ok := strings.Cut(p, "-"); ok {
		p = a
	}
	return p
}

func hasKey(env [][2]string, k string) bool {
	for _, kv := range env {
		if kv[0] == k {
			return true
		}
	}
	return false
}

// yamlString quotes s for a YAML value when it needs it.
func yamlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

var (
	digestRE = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	bearerRE = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

// registryDigest pins a compose image reference: registry/repo@sha256:<digest of what its tag names now> (an index,
// for a multi-platform tag; f+ runs its linux/amd64 image), read from the registry's HTTP API with an anonymous token
// where it asks for one. A reference already pinned stays as it is, with its registry spelled out.
func registryDigest(ctx context.Context, hc *http.Client, ref string) (string, error) {
	registry, repo, tag := splitRef(ref)
	if d := digestRE.FindString(ref); d != "" {
		return registry + "/" + repo + d, nil
	}
	base := "https://" + registry
	if registry == "docker.io" {
		base = "https://registry-1.docker.io"
	}
	url := base + "/v2/" + repo + "/manifests/" + tag
	head := func(auth string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, "+
			"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return hc.Do(req)
	}
	res, err := head("")
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		p := map[string]string{}
		for _, m := range bearerRE.FindAllStringSubmatch(res.Header.Get("Www-Authenticate"), -1) {
			p[m[1]] = m[2]
		}
		if p["realm"] == "" {
			return "", fmt.Errorf("%s asks for a sign-in f+ cannot give: only public images", registry)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p["realm"]+"?service="+p["service"]+"&scope="+p["scope"], nil)
		tr, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		var tok struct {
			Token       string `json:"token"`
			AccessToken string `json:"access_token"`
		}
		err = json.NewDecoder(tr.Body).Decode(&tok)
		_ = tr.Body.Close()
		if err != nil {
			return "", fmt.Errorf("%s's token: %v", registry, err)
		}
		if res, err = head("Bearer " + cmp.Or(tok.Token, tok.AccessToken)); err != nil {
			return "", err
		}
		_ = res.Body.Close()
	}
	d := res.Header.Get("Docker-Content-Digest")
	if res.StatusCode != http.StatusOK || !digestRE.MatchString("@"+d) {
		return "", fmt.Errorf("%s answered %s with no digest (a private image? f+ pulls public images only)", registry, res.Status)
	}
	return registry + "/" + repo + "@" + d, nil
}

// splitRef is an image reference's registry, repository and tag ("redis:7" -> docker.io, library/redis, 7).
func splitRef(ref string) (registry, repo, tag string) {
	ref, _, _ = strings.Cut(ref, "@")
	registry, repo = "docker.io", ref
	if first, rest, ok := strings.Cut(ref, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		registry, repo = first, rest
	}
	tag = "latest"
	if i := strings.LastIndex(repo, ":"); i >= 0 {
		repo, tag = repo[:i], repo[i+1:]
	}
	if registry == "docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	return registry, repo, tag
}

// composeShare says what share of the compose file's service keys init translated.
func composeShare(handled, total int, what string, notes []string) string {
	sort.Strings(notes)
	s := fmt.Sprintf("Translated %d of %d %s (%d%%).", handled, total, what, 100*handled/max(1, total))
	if len(notes) > 0 {
		s += " Not translated (search services.yaml and workload.sh for TODO):\n  " + strings.Join(notes, "\n  ")
	}
	return s
}

var pinTimeout = 20 * time.Second

// composeInit writes .fplus/environment/{services.yaml,workload.sh,Dockerfile} from the compose file, through a root at
// the repository (a link it holds is never followed out of it).
func composeInit(out io.Writer, file string, force bool) error {
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	hc := &http.Client{Timeout: pinTimeout}
	files, notes, handled, total, err := composeRecipe(text, filepath.Dir(file), func(ref string) (string, error) {
		return registryDigest(context.Background(), hc, ref)
	})
	if err != nil {
		return fmt.Errorf("%s: %v", file, err)
	}
	return writeInit(out, file, files, notes, handled, total, "compose service keys", force)
}

// k8sInit is composeInit for Kubernetes manifests, a Helm chart or a Kustomize folder.
func k8sInit(out io.Writer, path string, force bool) error {
	objs, err := k8sObjects(path)
	if err != nil {
		return err
	}
	doc, notes, handled, total, err := k8sCompose(objs)
	if err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	hc := &http.Client{Timeout: pinTimeout}
	files, more, _, _, err := composeRecipe(doc, ".", func(ref string) (string, error) {
		return registryDigest(context.Background(), hc, ref)
	})
	if err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	files["services.yaml"] = strings.NewReplacer("from the compose file", "from the Kubernetes manifests", "From docker-compose", "From Kubernetes").Replace(files["services.yaml"])
	return writeInit(out, path, files, append(notes, more...), handled, total, "Kubernetes workload and container keys", force)
}

func writeInit(out io.Writer, from string, files map[string]string, notes []string, handled, total int, what string, force bool) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	envDir := filepath.Join(".fplus", "environment")
	names := []string{"services.yaml", "workload.sh", "Dockerfile", "Dockerfile.dockerignore"}
	for _, n := range names {
		if _, err := root.Lstat(filepath.Join(envDir, n)); err == nil && !force {
			return fmt.Errorf("%s already exists (pass -force to overwrite)", filepath.Join(envDir, n))
		}
	}
	if err := root.MkdirAll(envDir, 0o755); err != nil {
		return err
	}
	for _, n := range names {
		if err := root.WriteFile(filepath.Join(envDir, n), []byte(files[n]), 0o644); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "Wrote %s\n", filepath.Join(envDir, n))
	}
	_, _ = fmt.Fprintf(out, "\nFrom %s: every service runs from its own image, pinned by digest. %s\n\nNext:\n"+
		"  1. Write the test in .fplus/environment/workload.sh (what it does to your services, and what it checks; an agent:\n"+
		"     the fplus-dst skill, section 3 and recipes/liveness-and-caps.md)\n"+
		"  2. fplus dst image push -build\n  3. fplus dst check <IMG> cluster, then fplus dst hunt <IMG> cluster -budget 60m\n",
		from, composeShare(handled, total, what, notes))
	return nil
}
