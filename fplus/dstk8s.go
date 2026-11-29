package fplus

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kubernetes manifests, a Helm chart or a Kustomize folder -> the compose-shaped document composeRecipe writes
// services.yaml from (as the simulator's own Kubernetes importer maps them, as far as services.yaml can say it):
// each workload one pod (a StatefulSet one per replica, and a group of them), its first container a service from its
// own image; probes are ready:, Services and pods' DNS names are names:, claims data:, ConfigMap values env:. A
// Secret's value is never written. What it can't model is one note each.

type k8sContainer struct {
	Name, Image   string
	WorkingDir    string `yaml:"workingDir"`
	Command, Args []string
	Env           []struct {
		Name, Value string
		ValueFrom   *struct {
			FieldRef *struct {
				FieldPath string `yaml:"fieldPath"`
			} `yaml:"fieldRef"`
			ConfigMapKeyRef *struct{ Name, Key string } `yaml:"configMapKeyRef"`
			SecretKeyRef    *struct{ Name, Key string } `yaml:"secretKeyRef"`
		} `yaml:"valueFrom"`
	}
	EnvFrom []struct {
		Prefix       string
		ConfigMapRef *struct{ Name string } `yaml:"configMapRef"`
		SecretRef    *struct{ Name string } `yaml:"secretRef"`
	} `yaml:"envFrom"`
	Ports []struct {
		ContainerPort int `yaml:"containerPort"`
		Name          string
	}
	ReadinessProbe *k8sProbe `yaml:"readinessProbe"`
	StartupProbe   *k8sProbe `yaml:"startupProbe"`
	VolumeMounts   []struct {
		Name    string
		Path    string `yaml:"mountPath"`
		SubPath string `yaml:"subPath"`
	} `yaml:"volumeMounts"`
}

type k8sProbe struct {
	Exec    *struct{ Command []string }
	HTTPGet *struct {
		Path, Scheme string
		Port         yaml.Node
	} `yaml:"httpGet"`
	TimeoutSeconds int `yaml:"timeoutSeconds"`
}

type k8sPod struct {
	Hostname       string
	Containers     []yaml.Node
	InitContainers []yaml.Node `yaml:"initContainers"`
	Volumes        []struct {
		Name string
		PVC  *struct {
			ClaimName string `yaml:"claimName"`
		} `yaml:"persistentVolumeClaim"`
		EmptyDir  *yaml.Node             `yaml:"emptyDir"`
		ConfigMap *struct{ Name string } `yaml:"configMap"`
		Secret    *struct {
			SecretName string `yaml:"secretName"`
		}
	}
}

type k8sMeta struct {
	Name, Namespace string
	Labels          map[string]string
	Annotations     map[string]string
}

type k8sObj struct {
	Kind     string
	Metadata k8sMeta
	Data     map[string]string // a ConfigMap's
	Items    []yaml.Node       // a List's
	Spec     struct {
		Replicas    *int
		ServiceName string `yaml:"serviceName"`
		PodPolicy   string `yaml:"podManagementPolicy"`
		Selector    yaml.Node
		Template    struct {
			Metadata k8sMeta
			Spec     k8sPod
		}
		VolumeClaimTemplates []struct{ Metadata k8sMeta } `yaml:"volumeClaimTemplates"`
		k8sPod               `yaml:",inline"`
		Type                 string
		ClusterIP            string `yaml:"clusterIP"`
		Ports                []struct {
			Port       int
			TargetPort yaml.Node `yaml:"targetPort"`
		}
	}
}

// k8sObjects reads every object of a manifest file, a folder of them, a Helm chart (helm template) or a Kustomize
// folder (kubectl kustomize, else kustomize build).
func k8sObjects(path string) ([]k8sObj, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var texts [][]byte
	render := func(tries ...[]string) error {
		for _, c := range tries {
			if _, err := exec.LookPath(c[0]); err != nil {
				continue
			}
			out, err := exec.Command(c[0], c[1:]...).Output()
			if err != nil {
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					return fmt.Errorf("%s failed: %s", strings.Join(c, " "), bytes.TrimSpace(ee.Stderr))
				}
				return err
			}
			texts = append(texts, out)
			return nil
		}
		return fmt.Errorf("%s needs %s here (or render it yourself into a file and pass -k8s FILE)", path, tries[0][0])
	}
	switch {
	case !st.IsDir():
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		texts = append(texts, b)
	case isFile(filepath.Join(path, "Chart.yaml")):
		err = render([]string{"helm", "template", filepath.Base(filepath.Clean(path)), path})
	case isFile(filepath.Join(path, "kustomization.yaml")) || isFile(filepath.Join(path, "kustomization.yml")):
		err = render([]string{"kubectl", "kustomize", path}, []string{"kustomize", "build", path})
	default:
		err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !slices.Contains([]string{".yaml", ".yml", ".json"}, filepath.Ext(p)) {
				return err
			}
			b, err := os.ReadFile(p)
			texts = append(texts, b)
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	var objs []k8sObj
	var add func(n *yaml.Node) error
	add = func(n *yaml.Node) error {
		var o k8sObj
		if err := n.Decode(&o); err != nil {
			return err
		}
		if o.Kind == "List" || strings.HasSuffix(o.Kind, "List") && o.Items != nil {
			for i := range o.Items {
				if err := add(&o.Items[i]); err != nil {
					return err
				}
			}
		} else if o.Kind != "" {
			objs = append(objs, o)
		}
		return nil
	}
	for _, t := range texts {
		d := yaml.NewDecoder(bytes.NewReader(t))
		for {
			var n yaml.Node
			if err := d.Decode(&n); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, err
			}
			if err := add(&n); err != nil {
				return nil, err
			}
		}
	}
	if len(objs) == 0 {
		return nil, fmt.Errorf("%s: no Kubernetes objects", path)
	}
	return objs, nil
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }

var k8sMetaRef = regexp.MustCompile(`^metadata\.(labels|annotations)\['([^']+)'\]$`)

var k8sVar = regexp.MustCompile(`\$\$?\(([A-Za-z_][A-Za-z0-9_]*)\)`)

// k8sCompose: the objects as a compose document (x-fplus-names, x-fplus-run, x-fplus-groups for what compose has no
// key for), what it left out, and how many of the workloads' and containers' keys it translated.
func k8sCompose(objs []k8sObj) (doc []byte, notes []string, handled, total int, err error) {
	note := func(f string, a ...any) { notes = append(notes, fmt.Sprintf(f, a...)) }
	ns := func(o k8sObj) string { return cmp.Or(o.Metadata.Namespace, "default") }
	configMaps := map[string]map[string]string{}
	var services []k8sObj
	skipped := map[string]int{}
	type pod struct {
		name, svc, host string
		workload        string // its workload's name (a StatefulSet's pods' notes are said once, by it)
		labels, annots  map[string]string
		ns              string
		spec            *k8sPod
		claims          map[string]string // volume -> claim name
		sts             *k8sObj
		first           bool // its workload's first: its keys are counted
		startedIsReady  bool // a Parallel StatefulSet's pod but its last: its peers start without waiting for it
	}
	var pods []*pod
	groups := map[string][]string{}
	var groupOrder []string
	for i := range objs {
		o := &objs[i]
		if o.Metadata.Annotations["helm.sh/hook"] != "" {
			note("%s %s: a Helm hook (%s): left out", o.Kind, o.Metadata.Name, o.Metadata.Annotations["helm.sh/hook"])
			continue
		}
		switch o.Kind {
		case "ConfigMap":
			configMaps[ns(*o)+"/"+o.Metadata.Name] = o.Data
		case "Service":
			services = append(services, *o)
		case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "ReplicationController", "Pod":
			total++
			handled++
			spec, meta := &o.Spec.Template.Spec, o.Spec.Template.Metadata
			if o.Kind == "Pod" {
				spec, meta = &o.Spec.k8sPod, o.Metadata
			}
			n := 1
			if o.Spec.Replicas != nil {
				n = *o.Spec.Replicas
			}
			if o.Kind != "StatefulSet" && n > 1 {
				note("%s %s: replicas %d: one pod (they are alike; a Service name reaches one address)", o.Kind, o.Metadata.Name, n)
			}
			if o.Kind != "StatefulSet" || n < 1 {
				n = 1
			}
			for r := range n {
				p := &pod{name: o.Metadata.Name, workload: o.Metadata.Name, labels: meta.Labels, annots: meta.Annotations, ns: ns(*o), spec: spec, claims: map[string]string{}, first: r == 0,
					startedIsReady: o.Spec.PodPolicy == "Parallel" && r < n-1}
				if o.Kind == "StatefulSet" {
					p.name, p.sts = fmt.Sprintf("%s-%d", o.Metadata.Name, r), o
					for _, t := range o.Spec.VolumeClaimTemplates {
						p.claims[t.Metadata.Name] = t.Metadata.Name + "-" + p.name
					}
				}
				p.host = cmp.Or(spec.Hostname, p.name)
				p.svc = svcNameOf(p.name)
				pods = append(pods, p)
				if o.Kind == "StatefulSet" && n > 1 {
					g := svcNameOf(o.Metadata.Name)
					if len(groups[g]) == 0 {
						groupOrder = append(groupOrder, g)
					}
					groups[g] = append(groups[g], p.svc)
				}
			}
			if o.Kind == "StatefulSet" {
				note("StatefulSet %s: each pod's $HOSTNAME is its name; the hostname command prints the guest's", o.Metadata.Name)
			}
			if o.Spec.PodPolicy == "Parallel" && n > 1 {
				// services start in order, each once the one before is ready; Parallel pods wait for each other (a quorum)
				note("StatefulSet %s: podManagementPolicy Parallel: its pods but the last are ready once started; the last keeps the probe", o.Metadata.Name)
			}
		case "Job", "CronJob":
			note("%s %s: left out (services.yaml has no one-shot job: run its command from the workload)", o.Kind, o.Metadata.Name)
		case "PersistentVolumeClaim", "Secret", "Namespace":
		default:
			skipped[o.Kind]++
		}
	}
	if len(pods) == 0 {
		return nil, nil, 0, 0, errors.New("no Deployment, StatefulSet, DaemonSet or Pod in the manifests")
	}
	for k, n := range skipped {
		note("%d %s: not modelled (no cluster runs in the simulation)", n, k)
	}
	// names: a Service names its first selected pod; a StatefulSet's headless Service names each pod
	names := map[*pod][]string{}
	forms := func(base, ns string) []string {
		return []string{base, base + "." + ns, base + "." + ns + ".svc", base + "." + ns + ".svc.cluster.local"}
	}
	front := map[*pod]bool{}
	for _, s := range services {
		var sel map[string]string
		_ = s.Spec.Selector.Decode(&sel)
		var hit []*pod
		for _, p := range pods {
			if len(sel) > 0 && p.ns == ns(s) && labelsMatch(sel, p.labels) {
				hit = append(hit, p)
			}
		}
		total++
		if len(hit) == 0 {
			note("Service %s: selects no pod here (ExternalName, or no selector): its name does not resolve", s.Metadata.Name)
			continue
		}
		handled++
		names[hit[0]] = append(names[hit[0]], forms(s.Metadata.Name, ns(s))...)
		for _, p := range hit {
			if p.sts != nil && p.sts.Spec.ServiceName == s.Metadata.Name {
				names[p] = append(names[p], forms(p.host+"."+s.Metadata.Name, ns(s))...)
			}
			if s.Spec.Type == "NodePort" || s.Spec.Type == "LoadBalancer" {
				front[p] = true
			}
		}
		for _, sp := range s.Spec.Ports {
			if sp.TargetPort.Value != "" && sp.TargetPort.Value != strconv.Itoa(sp.Port) {
				note("Service %s: port %d sends to %s: no proxy between them here, a client uses %s", s.Metadata.Name, sp.Port, sp.TargetPort.Value, sp.TargetPort.Value)
			}
		}
	}
	if len(front) == 0 {
		for p := range names {
			front[p] = true
		}
	}
	used := map[string]bool{}
	var svcs yaml.Node
	svcs.Kind = yaml.MappingNode
	for _, p := range pods {
		if len(p.spec.Containers) == 0 {
			continue
		}
		pnote := func(f string, a ...any) { // once a workload, by its name
			if p.first {
				note(f, append([]any{p.workload}, a...)...)
			}
		}
		var c k8sContainer
		if err := p.spec.Containers[0].Decode(&c); err != nil {
			return nil, nil, 0, 0, fmt.Errorf("pod %s: %v", p.name, err)
		}
		for _, x := range p.spec.Containers[1:] {
			pnote("%s: container %s left out (a pod's first container is its service; a sidecar shares localhost in Kubernetes)", cmp.Or(get(&x, "name"), &yaml.Node{}).Value)
		}
		for _, x := range p.spec.InitContainers {
			pnote("%s: init container %s left out: do its work in the image or the service's run:", cmp.Or(get(&x, "name"), &yaml.Node{}).Value)
		}
		var s yaml.Node
		s.Kind = yaml.MappingNode
		put := func(k string, v any) {
			var n yaml.Node
			_ = n.Encode(v)
			s.Content = append(s.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: k}, &n)
		}
		put("image", c.Image)
		env := map[string]string{}
		var order []string
		set := func(k, v string) {
			if _, ok := env[k]; !ok {
				order = append(order, k)
			}
			env[k] = v
		}
		set("HOSTNAME", p.host)
		expand := func(v string) string {
			return k8sVar.ReplaceAllStringFunc(v, func(m string) string {
				if strings.HasPrefix(m, "$$") {
					return m[1:]
				}
				if x, ok := env[m[2:len(m)-1]]; ok {
					return x
				}
				return m
			})
		}
		count := func(n int) {
			if p.first {
				handled += n
			}
		}
		for _, k := range keys(&p.spec.Containers[0]) {
			if p.first {
				total++
			}
			switch k {
			case "name", "imagePullPolicy", "terminationMessagePath", "terminationMessagePolicy", "resources", "stdin", "tty", "image":
			case "env":
				for _, e := range c.Env {
					switch v := e.ValueFrom; {
					case v == nil:
						set(e.Name, expand(e.Value))
					case v.FieldRef != nil:
						switch v.FieldRef.FieldPath {
						case "metadata.name":
							set(e.Name, p.name)
						case "metadata.namespace":
							set(e.Name, p.ns)
						case "status.podIP":
							set(e.Name, "{addr:"+p.svc+"}")
						case "spec.nodeName":
							set(e.Name, "fplus-dst")
						default:
							if m := k8sMetaRef.FindStringSubmatch(v.FieldRef.FieldPath); m != nil {
								set(e.Name, map[string]map[string]string{"labels": p.labels, "annotations": p.annots}[m[1]][m[2]])
								break
							}
							pnote("%s: env %s: fieldRef %s not modelled", e.Name, v.FieldRef.FieldPath)
						}
					case v.ConfigMapKeyRef != nil:
						if x, ok := configMaps[p.ns+"/"+v.ConfigMapKeyRef.Name][v.ConfigMapKeyRef.Key]; ok {
							set(e.Name, x)
						} else {
							pnote("%s: env %s: ConfigMap %s has no %s here", e.Name, v.ConfigMapKeyRef.Name, v.ConfigMapKeyRef.Key)
						}
					case v.SecretKeyRef != nil:
						pnote("%s: env %s: from Secret %s: not written into services.yaml: give it a test value under env:", e.Name, v.SecretKeyRef.Name)
					default:
						pnote("%s: env %s: not modelled", e.Name)
					}
				}
			case "envFrom":
				var envNames []string
				for _, x := range c.Env {
					envNames = append(envNames, x.Name)
				}
				for _, e := range c.EnvFrom {
					if e.ConfigMapRef != nil {
						cm := configMaps[p.ns+"/"+e.ConfigMapRef.Name]
						for _, k := range slices.Sorted(maps.Keys(cm)) {
							if !slices.ContainsFunc(envNames, func(n string) bool { return n == e.Prefix+k }) {
								set(e.Prefix+k, cm[k])
							}
						}
					} else if e.SecretRef != nil {
						pnote("%s: envFrom Secret %s: not written into services.yaml: give its values under env:", e.SecretRef.Name)
					}
				}
			case "command":
				var words []string
				for _, w := range append(slices.Clone(c.Command), c.Args...) {
					words = append(words, k8sArg(w))
				}
				run := "exec " + strings.Join(words, " ")
				if c.WorkingDir != "" {
					run = "cd " + shellJoin([]string{c.WorkingDir}) + " && " + run
				}
				put("x-fplus-run", run)
			case "args":
				if c.Command == nil {
					pnote("%s: args without command: the image's entrypoint is not known here: write run: (the whole command line)")
					count(-1)
				}
			case "workingDir":
				if c.Command == nil {
					pnote("%s: workingDir %s: kept only with command:", c.WorkingDir)
					count(-1)
				}
			case "ports":
				var ps []string
				for _, pt := range c.Ports {
					ps = append(ps, fmt.Sprintf("%d:%d", pt.ContainerPort, pt.ContainerPort))
				}
				if front[p] {
					put("ports", ps)
				} else {
					put("expose", ps)
				}
			case "livenessProbe":
				pnote("%s: livenessProbe: not modelled (a failing probe restarts nothing here)")
				continue
			case "readinessProbe", "startupProbe":
				if p.startedIsReady {
					if k == "readinessProbe" || c.ReadinessProbe == nil {
						put("healthcheck", map[string]any{"test": []string{"CMD-SHELL", "true"}})
					}
					break
				}
				pr := c.ReadinessProbe
				if k == "startupProbe" {
					if pr != nil {
						break // the readiness probe says it
					}
					pr = c.StartupProbe
				}
				switch {
				case pr.Exec != nil:
					put("healthcheck", map[string]any{"test": append([]string{"CMD"}, pr.Exec.Command...)})
				case pr.HTTPGet != nil && !strings.EqualFold(pr.HTTPGet.Scheme, "https"):
					port := pr.HTTPGet.Port.Value
					for _, pt := range c.Ports {
						if pt.Name == port {
							port = strconv.Itoa(pt.ContainerPort)
						}
					}
					put("healthcheck", map[string]any{"test": []string{"CMD-SHELL", fmt.Sprintf("/.hydo/busybox wget -q -T %d -O /dev/null http://127.0.0.1:%s%s", max(1, pr.TimeoutSeconds), port, cmp.Or(pr.HTTPGet.Path, "/"))}})
				}
				// tcpSocket, grpc, https: listening on TCP, ready's default
			case "volumeMounts":
				var vols []string
				for _, m := range c.VolumeMounts {
					claim := p.claims[m.Name]
					for _, v := range p.spec.Volumes {
						switch {
						case v.Name != m.Name:
						case v.PVC != nil:
							claim = v.PVC.ClaimName
						case v.ConfigMap != nil:
							pnote("%s: %s: ConfigMap %s's files not copied: put them in the image", m.Path, v.ConfigMap.Name)
						case v.Secret != nil:
							pnote("%s: %s: Secret %s's files not copied: put test ones in the image", m.Path, v.Secret.SecretName)
						case v.EmptyDir != nil:
						default:
							pnote("%s: %s: volume %s: not modelled (the service's own root)", m.Path, m.Name)
						}
					}
					if why := dataDirProblem(m.Path); claim != "" && why != "" {
						pnote("%s: %s: claim %s stays in the service's own root (data: is never under /data, /tmp, /proc, /sys or /dev; /data itself may be)", m.Path, claim)
					} else if claim != "" {
						vols = append(vols, claim+":"+m.Path)
					}
				}
				if len(vols) > 0 {
					put("volumes", vols)
				}
			default:
				pnote("%s: %s: not translated", k)
				continue
			}
			count(1)
		}
		if len(order) > 0 {
			e := map[string]string{}
			for _, k := range order {
				e[k] = env[k]
			}
			put("environment", e)
		}
		var all []string // a name is one service's, and never a service's own name (services.yaml refuses both)
		for _, n := range append([]string{p.host}, names[p]...) {
			if !used[n] && !slices.ContainsFunc(pods, func(o *pod) bool { return o.svc == n }) && dnsName.MatchString(n) {
				used[n] = true
				all = append(all, n)
			}
		}
		if len(all) > 0 {
			if len(all) > 32 {
				pnote("%s: %d host names: the first 32 kept", len(all))
				all = all[:32]
			}
			put("x-fplus-names", all)
		}
		svcs.Content = append(svcs.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: p.svc}, &s)
	}
	top := map[string]any{"services": &svcs}
	if len(groupOrder) > 0 {
		var g yaml.Node
		g.Kind = yaml.MappingNode
		for _, n := range groupOrder {
			var l yaml.Node
			_ = l.Encode(groups[n])
			l.Style = yaml.FlowStyle
			g.Content = append(g.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: n}, &l)
		}
		top["x-fplus-groups"] = &g
	}
	doc, err = yaml.Marshal(top)
	return doc, notes, handled, total, err
}

func svcNameOf(k8sName string) string {
	s := strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(k8sName))
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "s_" + s
	}
	return s[:min(len(s), 32)]
}

func labelsMatch(sel, labels map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// k8sArg: one word of a container's command for sh: quoted, $(VAR) its environment's value, $$(VAR) a literal $(VAR).
func k8sArg(w string) string {
	q := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", "$", `\$`).Replace
	var b strings.Builder
	last := 0
	for _, m := range k8sVar.FindAllStringSubmatchIndex(w, -1) {
		b.WriteString(q(w[last:m[0]]))
		if strings.HasPrefix(w[m[0]:], "$$") {
			b.WriteString(q(w[m[0]+1 : m[1]]))
		} else {
			b.WriteString("${" + w[m[2]:m[3]] + "}")
		}
		last = m[1]
	}
	return `"` + b.String() + q(w[last:]) + `"`
}
