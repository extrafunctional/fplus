package fplus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateServices(t *testing.T) {
	good := `services:
  - name: n1
    run: "./kv --listen {addr:n1}:7000 --peer {addr:n2}:7000"
  - name: n2
    run: ./kv
    addr: 10.89.0.20
    ready: "nc -z {addr:n2} 7000"
groups:
  nodes: [n1, n2]
workload:
  run: "./client --to {addr:n1}:7000"
`
	if err := validateServices([]byte(good)); err != nil {
		t.Fatal(err)
	}
	// A recorded history, its check, a read-back, and a workload that varies by its seed.
	full := "services: [{name: n1, run: x, data: /var/lib/kv}]\nworkload: {run: t, history: /out/history, seeds: true}\ncheck: {type: list-append, consistency: snapshot-isolation}\nfinal: {run: ./client --read-all}\n"
	if err := validateServices([]byte(full)); err != nil {
		t.Fatal(err)
	}
	if err := validateServices([]byte("services: [{name: n1, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: linearizable, model: cas, initial: any}\n")); err != nil {
		t.Fatal(err)
	}
	// the messages check (fplus-dst guide messages): what fsvc's services.yaml door takes since c6ed3978d
	if err := validateServices([]byte("services: [{name: n1, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: messages, msg: m, claims: {acked_outcome: {client_errors: [refused], effect: recorded}}}\nfinal: {run: ./client readback}\n")); err != nil {
		t.Fatal(err)
	}
	// exec in the workload's run: replaces f+'s wrapper (no exit status, every check fails); services' run: keeps it.
	if err := validateServices([]byte("services: [{name: n1, run: exec ./kv}]\nworkload: {run: \"exec ./client\"}\n")); err == nil || !strings.Contains(err.Error(), "drop the exec") {
		t.Fatalf("exec workload: %v", err)
	}
	// The image's Antithesis-compatible test templates as the test (fsvc composer:), with env:.
	for _, y := range []string{
		"services: [{name: n1, run: x}]\ncomposer: true\n",
		"services: [{name: n1, run: x}, {name: n2, run: y}]\ngroups: {nodes: [n1, n2]}\nworkload: {run: t}\nevents:\n  - {name: leader_elected, class: election, match: 'became leader', group: nodes, why: raft log}\n  - {name: snap_done, class: snapshot, match: 'snapshot installed', services: [n1]}\n",
		"services: [{name: n1, run: x}]\ncomposer: {dir: /srv/tests, service: n1, template: main}\nfinal: {run: ./readall}\nenv: {TOYKV_BUGS: lost_ack, ANTITHESIS_SETUP_TIMEOUT: 0}\n",
		// Per-service env: and groups map form {services: [...], primary: "..."} (https://exfun.app/dst-services.md).
		"services:\n  - name: n1\n    run: ./kv\n    env: {NODE_ID: 1, LOG_LEVEL: debug}\n  - name: n2\n    run: ./kv\n    env: {NODE_ID: 2}\ngroups:\n  nodes:\n    services: [n1, n2]\n    primary: \"wget -qO- http://{addr:n1}:8222/jsz\"\nworkload: {run: ./client}\nevents:\n  - {name: elected, class: election, match: leader, group: nodes}\n",
		"services: [{name: n1, run: x}]\ncomposer: {dir: /procedures}\n",
		"services: [{name: n1, run: x}]\ncomposer: {dir: /system}\n",
		"services: [{name: n1, run: x}]\ncomposer: {dir: /devices}\n",
		"services: [{name: n1, run: x}, {name: n2, run: y}]\ngroups: {nodes: {services: [n1, n2]}}\nworkload: {run: t}\n",
	} {
		if err := validateServices([]byte(y)); err != nil {
			t.Errorf("%q: %v", y, err)
		}
	}
	for _, d := range []string{"/var/lib/kv", "/srv/data"} {
		if err := validateServices([]byte("services: [{name: n1, run: x, data: " + d + "}]\nworkload: {run: t}")); err != nil {
			t.Errorf("data: %s: %v", d, err)
		}
	}
	for _, c := range []struct{ yaml, want string }{
		{"services: [{name: N1, run: x}]\nworkload: {run: t}", "name is a lower-case letter"},
		{"services: [{name: kv-1, run: x}]\nworkload: {run: t}", "name is a lower-case letter"},
		{"services: [{name: t, run: x}]\nworkload: {run: t}", "the name is reserved"},
		{"services: [{name: a, run: x, date: /var/lib/a}]\nworkload: {run: t}", "unknown key date"},
		{"services: [{name: n1, run: x, data: /data/n1}]\nworkload: {run: t}", "data: /data/n1 is reserved"}, // /data itself is the store of one node
		{"services: [{name: n1, run: x, data: /tmp/kv}]\nworkload: {run: t}", "data: /tmp/kv is reserved"},
		{"services: [{name: n1, run: x, data: /dev/shm/kv}]\nworkload: {run: t}", "is reserved"},
		{"services: [{name: n1, run: x, data: var/lib/kv}]\nworkload: {run: t}", "not an absolute path"},
		{"services: [{name: a, run: x}, {name: a, run: y}]\nworkload: {run: t}", "a: named twice"},
		{"services: [{name: a}]\nworkload: {run: t}", "a: no run"},
		{"services: [{name: a, run: x, ready: ''}]\nworkload: {run: t}", "a: ready: must be a non-empty command"},
		{"services: [{name: a, run: x, ready: '   '}]\nworkload: {run: t}", "a: ready: must be a non-empty command"},
		{"services: [{name: a, run: x, addr: 127.0.0.11}]\nworkload: {run: t}", "not a 10.89.x.y address"},
		{"services: [{name: a, run: x, addr: 10.89.0.0}]\nworkload: {run: t}", "network/broadcast"},
		{"services: [{name: a, run: x, addr: 10.89.255.255}]\nworkload: {run: t}", "network/broadcast"},
		{"services: [{name: a, run: x, addr: 10.89.0.10}]\nworkload: {run: t}", "reserved"},
		{"services: [{name: a, run: x, addr: 10.89.0.20}, {name: b, run: y, addr: 10.89.0.20}]\nworkload: {run: t}", "is a's too"},
		{"services: [{name: a, run: x}]\ngroups: {g: [a, b]}\nworkload: {run: t}", "group g: b is not a service"},
		{"services: [{name: a, run: \"x {addr:c}\"}]\nworkload: {run: t}", "{addr:c} names no service"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nfinal: {run: \"check {addr:ghost}\"}", "final: {addr:ghost} names no service"},
		{"services: [{name: a, run: x}]\nworkload: {run: \"FOO=1 exec ./client\"}", "drop the exec"},
		{"services: [{name: a, run: x}]\nworkload: {run: \"cd /src && exec ./client\"}", "drop the exec"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nfinal: \"./client\"", "final: has only run:"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\ncheck: linearizable", "check: must be a mapping"},
		{"services: [{name: a, run: x}]\nworkload: \"./client\"", "workload: must be a mapping"},
		{"services: \"./kv\"\nworkload: {run: t}", "services: must be a list"},
		{"services: [{name: a, run: x, bogus: 1}]\nworkload: {run: t}\nfinal: \"./client\"", "unknown key bogus"},
		{"services: [{name: a, run: x}]", "workload: no run"},
		{"services: [", "not YAML"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nchecks: {}", "unknown key checks"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, seed: true}", "workload: unknown key seed"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: {name: e}", "events: a list of"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: Bad, class: election, match: m}]", "events[0]: name: lowercase"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: fplus_dst.x, class: election, match: m}]", "built-in events"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: nope, match: m}]", "class: one of election"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: election}]", "match: a regular expression"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: election, match: '[unclosed'}]", "invalid regular expression"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: election, match: m, probe: p}]", "unknown key probe"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: election, match: m, services: [zz]}]", "services: a list of this file's services"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: election, match: m, group: g}]", "group: one of this file's groups"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nevents: [{name: e, class: election, match: m}, {name: e, class: commit, match: n}]", "declared twice"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, seeds: 3}", "seeds: true or false"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\ncheck: {type: list-append}", "check: needs workload.history"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: jepsen}", "check: type: list-append, linearizable or messages"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: messages}", "check (messages): claims: a mapping"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: messages, claims: {no_loss: {}}, final: x}", "check (messages): unknown key final"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: list-append, consistency: eventual}", "consistency: one of"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: linearizable, model: queue}", "model: register or cas"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /h}\ncheck: {type: list-append, model: cas}", "check (list-append): unknown key model"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nfinal: {cmd: x}", "final: has only run:"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /proc/h}", "workload: history: /proc/h"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /data}", "workload: history: /data"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /proc}", "workload: history: /proc"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /sys}", "workload: history: /sys"},
		{"services: [{name: a, run: x}]\nworkload: {run: t, history: /dev}", "workload: history: /dev"},
		{"services: [{name: a, run: x}]\ncomposer: true\nworkload: {run: t}", "exclude each other"},
		{"services: [{name: a, run: x}]\ncomposer: true\ncheck: {type: list-append}", "composer: does not take yet"},
		{"services: [{name: a, run: x}]\ncomposer: [a]", "composer: true, or a mapping"},
		{"services: [{name: a, run: x}]\ncomposer: {templates: x}", "composer: unknown key templates"},
		{"services: [{name: a, run: x}]\ncomposer: {service: b}", "composer: service: t"},
		{"services: [{name: a, run: x}]\ncomposer: {dir: tests}", "composer: dir: an absolute directory"},
		{"services: [{name: a, run: x}]\ncomposer: {dir: /proc}", "composer: dir: an absolute directory"},
		{"services: [{name: a, run: x}]\ncomposer: {template: a/b}", "composer: template:"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nenv: {1X: y}", "env: 1X"},
		{"services: [{name: a, run: x}]\nworkload: {run: t}\nenv: [a]", "env: a mapping"},
		{"services: [{name: a, run: x, env: {1X: y}}]\nworkload: {run: t}", "service a: env: 1X"},
		{"services: [{name: a, run: x, env: [a]}]\nworkload: {run: t}", "service a: env: a mapping"},
		{"services: [{name: a, run: x}]\ngroups: {g: {services: [a], extra: 1}}\nworkload: {run: t}", "group g: unknown key extra"},
		{"services: [{name: a, run: x}]\ngroups: {g: {services: [a], primary: 'echo a # c'}}\nworkload: {run: t}", "group g: primary:"},
		{"services: [{name: a, run: x}]\ngroups: {g: {services: [a], primary: 'echo {addr:z}'}}\nworkload: {run: t}", "group g: primary: {addr:z} names no service"},
		{"services: [{name: a, run: x}]\ngroups: {g: {services: []}}\nworkload: {run: t}", "group g: a non-empty list"},
		{"services: [{name: a, run: x}]\ngroups: {g: [a, a]}\nworkload: {run: t}", "group g: a is listed twice"},
		{"services: [{name: a, run: x}]\ngroups: {a: [a]}\nworkload: {run: t}", "group name a must match"},
	} {
		err := validateServices([]byte(c.yaml))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.yaml, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "docs/dst-services.md") {
			t.Errorf("%q: error still references local docs/dst-services.md: %v", c.yaml, err)
		}
	}
	if err := validateServices([]byte("services: [{name: N1, run: x}]\nworkload: {run: t}")); err == nil || !strings.Contains(err.Error(), "https://exfun.app/dst-services.md") {
		t.Fatalf("expected https://exfun.app/dst-services.md in error, got: %v", err)
	}
}

// With -build, the repository's services.yaml is checked before anything
// is built or uploaded; without one, nothing is.
func TestCheckServicesFromTheRepository(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := checkServices(t.Context(), true, ""); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Dir(servicesFile), 0o755)
	_ = os.WriteFile(servicesFile, []byte("services: [{name: a}]\nworkload: {run: t}\n"), 0o644)
	if err := checkServices(t.Context(), true, ""); err == nil || !strings.Contains(err.Error(), "a: no run") {
		t.Fatal(err)
	}
}

// A service's own image (image:, pinned by digest) starts with its own entrypoint unless run: says otherwise; a tag,
// or an empty run:, is refused before anything is pushed.
func TestServiceImagesArePinned(t *testing.T) {
	redis := "docker.io/library/redis@sha256:" + strings.Repeat("a", 64)
	for _, y := range []string{
		"services: [{name: redis, image: " + redis + "}]\nworkload: {run: t}\n",
		"services: [{name: redis, image: " + redis + ", run: exec redis-server}]\nworkload: {run: t}\n",
		"services: [{name: vote, build: apps/vote/}]\nworkload: {run: t}\n", // built into the pushed image by -build
		"services: [{name: my_db, image: " + redis + ", names: [my-db, db.default.svc.cluster.local]}]\nworkload: {run: t}\n",
	} {
		if err := validateServices([]byte(y)); err != nil {
			t.Errorf("%q: %v", y, err)
		}
	}
	for y, want := range map[string]string{
		"services: [{name: redis, image: redis:7}]\nworkload: {run: t}\n":                                                            "pinned by digest",
		"services: [{name: redis, image: '169.254.169.254/x@sha256:" + strings.Repeat("a", 64) + "'}]\nworkload: {run: t}\n":         "pinned by digest",
		"services: [{name: redis, image: 'localhost:5000/x@sha256:" + strings.Repeat("a", 64) + "'}]\nworkload: {run: t}\n":          "pinned by digest",
		"services: [{name: redis, image: 'registry/x@sha256:" + strings.Repeat("a", 64) + "'}]\nworkload: {run: t}\n":                "pinned by digest",
		"services: [{name: redis, image: " + redis + ", run: ''}]\nworkload: {run: t}\n":                                             "no run",
		"services: [{name: redis}]\nworkload: {run: t}\n":                                                                            "no run",
		"services: [{name: vote, build: ../vote}]\nworkload: {run: t}\n":                                                             "build: a folder of the repository",
		"services: [{name: vote, build: /vote}]\nworkload: {run: t}\n":                                                               "build: a folder of the repository",
		"services: [{name: vote, build: a/./b}]\nworkload: {run: t}\n":                                                               "build: a folder of the repository",
		"services: [{name: app, run: x, names: [app-1]}]\nworkload: {run: t}\n":                                                      "only for a service with image: or build:",
		"services: [{name: a, image: " + redis + ", names: [Bad_Name]}]\nworkload: {run: t}\n":                                       "lower-case DNS names",
		"services: [{name: a, image: " + redis + ", names: [localhost.localdomain]}]\nworkload: {run: t}\n":                          "not localhost",
		"services: [{name: a, image: " + redis + ", names: [x]}, {name: b, image: " + redis + ", names: [x]}]\nworkload: {run: t}\n": "x already names a",
		"services: [{name: a, image: " + redis + ", names: [b]}, {name: b, image: " + redis + "}]\nworkload: {run: t}\n":             "b is a service's own name",
		"services: [{name: vote, image: " + redis + ", build: vote}]\nworkload: {run: t}\n":                                          "not with image:",
	} {
		if err := validateServices([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", y, err, want)
		}
	}
}
