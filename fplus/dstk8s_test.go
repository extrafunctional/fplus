package fplus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const k8sManifests = `apiVersion: v1
kind: ConfigMap
metadata: {name: kv-config}
data: {CLUSTER_SIZE: "3", LOG_LEVEL: info}
---
apiVersion: v1
kind: Service
metadata: {name: kv-headless}
spec: {clusterIP: None, selector: {app: kv}, ports: [{port: 2379}]}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: kv}
spec:
  replicas: 3
  serviceName: kv-headless
  podManagementPolicy: Parallel
  selector: {matchLabels: {app: kv}}
  template:
    metadata: {labels: {app: kv}}
    spec:
      initContainers: [{name: perms, image: busybox}]
      containers:
        - name: kv
          image: quay.io/acme/kv:1.0
          command: [kv, --name=$(POD_NAME), --peers=$(PEERS), --literal=$$(KEEP)]
          env:
            - {name: POD_NAME, valueFrom: {fieldRef: {fieldPath: metadata.name}}}
            - {name: POD_IP, valueFrom: {fieldRef: {fieldPath: status.podIP}}}
            - {name: PEERS, value: "kv-0.kv-headless:2380"}
            - {name: SIZE, valueFrom: {configMapKeyRef: {name: kv-config, key: CLUSTER_SIZE}}}
            - {name: PASSWORD, valueFrom: {secretKeyRef: {name: kv-secret, key: password}}}
          envFrom: [{configMapRef: {name: kv-config}, prefix: KV_}]
          ports: [{containerPort: 2379, name: client}]
          readinessProbe: {httpGet: {path: /health, port: client}, timeoutSeconds: 3}
          livenessProbe: {tcpSocket: {port: 2379}}
          volumeMounts: [{name: data, mountPath: /var/lib/kv}, {name: conf, mountPath: /etc/kv}]
        - {name: metrics, image: acme/exporter}
      volumes: [{name: conf, configMap: {name: kv-config}}]
  volumeClaimTemplates: [{metadata: {name: data}}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
        - name: web
          image: acme/web:2
          ports: [{containerPort: 8080}]
          readinessProbe: {exec: {command: [/bin/check, --ready]}}
---
apiVersion: v1
kind: Service
metadata: {name: web}
spec: {type: LoadBalancer, selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: kv-client}
spec: {selector: {app: kv}, ports: [{port: 2379}]}
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: web}
---
apiVersion: batch/v1
kind: Job
metadata: {name: migrate}
`

// Kubernetes manifests, as init writes them (https://exfun.app/dst-services.md, From Kubernetes).
func TestK8sMappings(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "all.yaml"), []byte(k8sManifests), 0o644); err != nil {
		t.Fatal(err)
	}
	objs, err := k8sObjects(dir)
	if err != nil {
		t.Fatal(err)
	}
	doc, notes, handled, total, err := k8sCompose(objs)
	if err != nil {
		t.Fatal(err)
	}
	files, more, _, _, err := composeRecipe(doc, ".", pinFake)
	if err != nil {
		t.Fatalf("%v\n%s", err, doc)
	}
	y, note := files["services.yaml"], strings.Join(append(notes, more...), "\n")
	for _, want := range []string{
		// a StatefulSet: a pod per replica, each by its own DNS names, and a group of them
		"  - name: kv_0\n    image: quay.io/acme/kv@sha256:",
		"names: [kv-0, kv-headless, kv-headless.default, kv-headless.default.svc, kv-headless.default.svc.cluster.local, kv-0.kv-headless,",
		"kv-client.default.svc.cluster.local]", "  - name: kv_2\n", "groups:\n  kv: [kv_0, kv_1, kv_2]\n",
		// its command for sh: $(VAR) from its environment, $$(VAR) literal
		`run: "exec \"kv\" \"--name=${POD_NAME}\" \"--peers=${PEERS}\" \"--literal=\\$(KEEP)\""`,
		// env: fieldRefs, ConfigMap values (one key, and envFrom with its prefix); the pod's address
		`POD_NAME: "kv-1"`, `POD_IP: "{addr:kv_1}"`, `SIZE: "3"`, `KV_LOG_LEVEL: "info"`, `HOSTNAME: "kv-2"`,
		// a claim template is data:; the readiness probe is ready:, its port by name
		// Parallel: kv-0 and kv-1 ready once started (a quorum waits for all), kv-2 by its probe
		"--literal=\\\\$(KEEP)\\\"\"\n    ready: \"true\"\n    data: /var/lib/kv\n    names: [kv-0,",
		"ready: \"/.hydo/busybox wget -q -T 3 -O /dev/null http://127.0.0.1:2379/health\"\n    data: /var/lib/kv\n    names: [kv-2,",
		"data: /var/lib/kv\n", `ready: "/.hydo/busybox wget -q -T 3 -O /dev/null http://127.0.0.1:2379/health"`,
		// a Deployment is one pod; exec probe; a LoadBalancer's pod is the front the workload stub asks
		"  - name: web\n", `ready: "/check --ready"`,
	} {
		if !strings.Contains(y, strings.Replace(want, "/check", "/bin/check", 1)) {
			t.Errorf("services.yaml lacks %q:\n%s", want, y)
		}
	}
	if strings.Contains(y, "PASSWORD") || strings.Contains(y, "migrate") || strings.Contains(y, "metrics") {
		t.Errorf("a Secret's variable, a Job or a sidecar was written:\n%s", y)
	}
	for _, want := range []string{
		"kv: env PASSWORD: from Secret kv-secret: not written", "kv: init container perms left out",
		"kv: container metrics left out", "kv: /etc/kv: ConfigMap kv-config's files not copied",
		"kv: livenessProbe: not modelled", "StatefulSet kv: podManagementPolicy Parallel", "Deployment web: replicas 2: one pod", "Service web: port 80 sends to 8080",
		"Job migrate: left out", "1 Ingress: not modelled", "StatefulSet kv: each pod's $HOSTNAME is its name",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("notes lack %q:\n%s", want, note)
		}
	}
	if n := strings.Count(note, "livenessProbe"); n != 1 {
		t.Errorf("a StatefulSet's note said %d times, not once:\n%s", n, note)
	}
	if !strings.Contains(files["workload.sh"], `"http://$SVC_WEB_ADDR:8080/"`) {
		t.Errorf("workload.sh:\n%s", files["workload.sh"])
	}
	// workloads 2 + Services 3; kv's container keys 9 (livenessProbe not), web's 4
	if handled != 17 || total != 18 {
		t.Errorf("handled %d of %d", handled, total)
	}
	if err := validateServices([]byte(y)); err != nil {
		t.Errorf("validateServices: %v\n%s", err, y)
	}
}

// A chart is rendered with helm template, a Kustomize folder with kubectl kustomize, each from this machine's PATH.
func TestK8sRendersChartsAndKustomize(t *testing.T) {
	bin := t.TempDir()
	for _, tool := range []string{"helm", "kubectl"} {
		script := "#!/bin/sh\necho \"# $*\"\necho 'kind: Pod'\necho 'metadata: {name: " + tool + "}'\necho 'spec: {containers: [{name: c, image: acme/x}]}'\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for file, want := range map[string]string{"Chart.yaml": "helm", "kustomization.yaml": "kubectl"} {
		dir := filepath.Join(t.TempDir(), "app")
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, file), []byte("name: app\n"), 0o644)
		objs, err := k8sObjects(dir)
		if err != nil || len(objs) != 1 || objs[0].Metadata.Name != want {
			t.Errorf("%s: %+v %v", file, objs, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("name: app\n"), 0o644)
	if _, err := k8sObjects(dir); err == nil || !strings.Contains(err.Error(), "needs helm here") {
		t.Errorf("no helm: %v", err)
	}
}
