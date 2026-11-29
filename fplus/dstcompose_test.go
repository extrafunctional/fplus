package fplus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const votingCompose = `services:
  vote:
    image: dockersamples/examplevotingapp_vote
    depends_on: {redis: {condition: service_healthy}}
    ports: ["8080:80"]
    networks: [front-tier, back-tier]
  worker:
    build: ./worker
    volumes: ["work:/var/work"]
  result:
    image: acme/result:dev
    build: {context: result, dockerfile: Dockerfile.dev}
    ports: ["5001:80"]
  outside:
    build: ../elsewhere
  redis:
    image: redis:alpine
    volumes: ["./healthchecks:/healthchecks"]
    healthcheck: {test: /healthchecks/redis.sh, interval: "5s"}
  db:
    image: postgres:15-alpine
    environment: {POSTGRES_USER: postgres, POSTGRES_PASSWORD: postgres, FROM_SHELL: null}
    volumes: ["db-data:/var/lib/postgresql/data", "./healthchecks:/healthchecks"]
    healthcheck: {test: ["CMD", "pg_isready", "-U", "postgres"]}
    deploy: {replicas: 1}
  cache:
    image: ghcr.io/acme/cache:1.2@sha256:` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `
    environment: ["MODE=fast", "TOKEN=${TOKEN}"]
    healthcheck: {test: "CMD-SHELL wget -qO- localhost:9000/health"}
  ghost:
    image: acme/ghost
  my-cache:
    image: acme/ghost
    ports: ["7000:7000"]
  seed:
    build: ./seed
    profiles: [seed]
networks: {front-tier: {}, back-tier: {}}
volumes: {db-data: {}, work: {}}
`

func pinFake(ref string) (string, error) {
	r, repo, _ := splitRef(ref)
	if d := digestRE.FindString(ref); d != "" {
		return r + "/" + repo + d, nil
	}
	return r + "/" + repo + "@sha256:" + strings.Repeat("0", 64), nil
}

// Each compose mapping, as init writes it (https://exfun.app/dst-services.md, From docker-compose).
func TestComposeRecipeMappings(t *testing.T) {
	files, notes, handled, total, err := composeRecipe([]byte(votingCompose), ".", pinFake)
	if err != nil {
		t.Fatal(err)
	}
	y := files["services.yaml"]
	note := strings.Join(notes, "\n")
	for _, want := range []string{
		// image: pinned by digest, the compose reference beside it
		"  - name: vote\n    image: docker.io/dockersamples/examplevotingapp_vote@sha256:" + strings.Repeat("0", 64) + "   # dockersamples/examplevotingapp_vote\n",
		"image: docker.io/library/redis@sha256:",
		"image: ghcr.io/acme/cache@sha256:" + strings.Repeat("a", 64), // already pinned: kept
		// healthcheck: CMD as shell words, CMD-SHELL as is
		`ready: "pg_isready -U postgres"`, `ready: "wget -qO- localhost:9000/health"`,
		// a named volume is data:, and postgres keeps its cluster below the mount point (lost+found)
		"data: /var/lib/postgresql/data\n", `PGDATA: "/var/lib/postgresql/data/pgdata"`,
		// environment, mapping or KEY=VALUE
		`POSTGRES_USER: "postgres"`, `MODE: "fast"`,
		// a service compose gives no port or healthcheck (a queue worker) is ready once started
		"  - name: ghost\n    image: docker.io/acme/ghost@sha256:" + strings.Repeat("0", 64) + "   # acme/ghost\n    ready: \"true\"",
		// a build: service: its folder, built into the pushed image (a string or a mapping's context; compose's image:
		// is then only the tag it builds); a folder outside the repository is a TODO
		"  - name: worker\n    build: worker\n    ready: \"true\"   # no port", "    data: /var/work\n",
		"  - name: result\n    build: result\n",
		// a name a service can't have keeps resolving: its peers' /etc/hosts lists it
		"  - name: my_cache\n    image: docker.io/acme/ghost@sha256:" + strings.Repeat("0", 64) + "   # acme/ghost\n    names: [my-cache]",
		"  - name: outside\n    run: \"false\"   # TODO",
	} {
		if !strings.Contains(y, want) {
			t.Errorf("services.yaml lacks %q:\n%s", want, y)
		}
	}
	for _, gone := range []string{"name: seed", "8080", "depends_on", "replicas", "front-tier", "/healthchecks/redis.sh", "FROM_SHELL"} {
		if strings.Contains(y, gone) {
			t.Errorf("services.yaml has %q:\n%s", gone, y)
		}
	}
	for _, want := range []string{
		"vote: networks: not translated", "db: deploy: not translated", "networks: not translated (a compose file's own networks)",
		"redis: volumes: bind mount ./healthchecks -> /healthchecks not copied",
		`redis: healthcheck: "/healthchecks/redis.sh" reads a bind mount`,
		"db: environment: FROM_SHELL takes its value from your shell", "cache: environment: TOKEN=${TOKEN}: variables are not substituted",
		"result: build: dockerfile: not translated", "seed: left out (profiles:", "outside: build: ../elsewhere is not a folder of this repository",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("notes lack %q:\n%s", want, note)
		}
	}
	// the workload stub drives the front service (the first that publishes a port) at its container port
	if !strings.Contains(files["workload.sh"], `"http://$SVC_VOTE_ADDR:80/"`) {
		t.Errorf("workload.sh:\n%s", files["workload.sh"])
	}
	if !strings.Contains(files["Dockerfile"], "FROM docker.io/library/alpine@sha256:") || files["Dockerfile.dockerignore"] != "*\n!.fplus\n" {
		t.Errorf("Dockerfile:\n%s", files["Dockerfile"])
	}
	// keys: vote 4 (image, depends_on, ports handled; networks not), worker 2, result 3, outside 1 (build not), redis 3,
	// db 5 (deploy not), cache 3, ghost 1, my-cache 2
	if handled != 21 || total != 24 {
		t.Errorf("handled %d of %d", handled, total)
	}
	// what init writes, services.yaml included, passes push's own check
	if err := validateServices([]byte(strings.Replace(y, "run: \"false\"", "run: ./outside", 1))); err != nil {
		t.Errorf("validateServices: %v\n%s", err, y)
	}
}

// A tag is pinned from the registry's answer, with the anonymous token it asks for.
func TestRegistryDigestPinsATag(t *testing.T) {
	dig := "sha256:" + strings.Repeat("b", 64)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			_, _ = w.Write([]byte(`{"token":"t1","access_token":"t1"}`)) // as Docker Hub answers: both
		case r.Header.Get("Authorization") != "Bearer t1":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:team/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodHead && r.URL.Path == "/v2/team/app/manifests/1.0":
			w.Header().Set("Docker-Content-Digest", dig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	got, err := registryDigest(context.Background(), srv.Client(), host+"/team/app:1.0")
	if err != nil || got != host+"/team/app@"+dig {
		t.Fatal(got, err)
	}
	if _, err := registryDigest(context.Background(), srv.Client(), host+"/team/app:missing"); err == nil {
		t.Fatal("a tag the registry does not know was pinned")
	}
	for ref, want := range map[string][3]string{
		"redis:7":                    {"docker.io", "library/redis", "7"},
		"dockersamples/vote":         {"docker.io", "dockersamples/vote", "latest"},
		"ghcr.io/o/x:1.2":            {"ghcr.io", "o/x", "1.2"},
		"localhost:5000/x":           {"localhost:5000", "x", "latest"},
		"quay.io/o/x@sha256:" + "ab": {"quay.io", "o/x", "latest"},
	} {
		if r, repo, tag := splitRef(ref); [3]string{r, repo, tag} != want {
			t.Errorf("%s: %s %s %s", ref, r, repo, tag)
		}
	}
}
