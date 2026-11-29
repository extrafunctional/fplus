// Package fplusconfig is this machine's fplus.yaml, its settings for one team,
// and the files beside it: where it is, reading it, writing it, changing one
// of its settings in place, and keeping a secret beside it.
package fplusconfig

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is what fplus needs of fplus.yaml to call fplusd: which server and
// team, and how it signs in. Keys beside these are another program's
// (f+'s worker).
type Config struct {
	Server string `yaml:"server"`
	Tenant string `yaml:"tenant"`
	// DstTeam is the DST team this sign-in targets when -team is omitted.
	DstTeam string `yaml:"dst_team,omitempty"`
	// Token, if set, is what fplus signs in with instead of `fplus login`'s
	// login: a worker token (fpw_..., from the install command), or a dev token
	// ("dev:<github id>:<login>") for a server running with dev_logins.
	Token string `yaml:"token"`
	// Path is the fplus.yaml it was read from; "" (as in tests): none.
	Path string `yaml:"-"`
}

// Path is where fplus.yaml is: $FPLUS_CONFIG, else fplus/<tenant>/fplus.yaml in
// the user's configuration directory, one for each tenant this machine
// works for. With no tenant named, it is the only one there is.
func Path(tenant string) (string, error) {
	if p := os.Getenv("FPLUS_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "fplus")
	if tenant != "" {
		if tenant != filepath.Base(tenant) || strings.HasPrefix(tenant, ".") {
			return "", fmt.Errorf("%q is not a tenant's name", tenant)
		}
		return filepath.Join(dir, tenant, "fplus.yaml"), nil
	}
	found, _ := filepath.Glob(filepath.Join(dir, "*", "fplus.yaml"))
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no fplus.yaml in %s: %w", dir, fs.ErrNotExist)
	case 1:
		return found[0], nil
	}
	var tenants []string
	for _, f := range found {
		tenants = append(tenants, filepath.Base(filepath.Dir(f)))
	}
	return "", fmt.Errorf("this machine works for several tenants (%s): say which with fplus -tenant NAME (for fplus dst, the sign-in to call with: any of yours; -team names the team)", strings.Join(tenants, ", "))
}

// Load reads Config from fplus.yaml at path; keys it does not know are the
// worker's.
func Load(path string) (Config, error) {
	var cfg Config
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	cfg.Path = path
	return cfg, nil
}

// Save writes fplus.yaml at path afresh, as text, for this machine's person
// alone: a new file renamed over it, so one that was readable by others (a
// token may be in it) is not written into as it was.
func Save(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".fplus.yaml-*") // (0600)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(text); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Set changes one setting in fplus.yaml at path, keeping the file's
// comments, and writes it back only if check (Load when nil) reads it. key
// has dots for nested ones (worker.docker.cpus). A string value is written as it is given, for YAML to read as
// it would if typed there; nil removes the key; anything else is written as
// YAML.
func Set(path, key string, value any, check func(path string) error) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	parts := strings.Split(key, ".")
	m := doc.Content[0]
	for _, part := range parts[:len(parts)-1] {
		m = mapValue(m, part)
	}
	last := parts[len(parts)-1]
	switch v := value.(type) {
	case nil:
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == last {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				break
			}
		}
	case string:
		*mapValue(m, last) = yaml.Node{Kind: yaml.ScalarNode, Value: v}
	default:
		if err := mapValue(m, last).Encode(v); err != nil {
			return err
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, out.Bytes(), 0o600); err != nil {
		return err
	}
	if check == nil {
		check = func(p string) error { _, err := Load(p); return err }
	}
	if err := check(tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("not changed: %w", err)
	}
	return os.Rename(tmp, path)
}

// mapValue returns the value of key in mapping m, added if missing.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		*m = yaml.Node{Kind: yaml.MappingNode}
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	v := &yaml.Node{Kind: yaml.MappingNode}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, v)
	return v
}

// Secret keeps value, trimmed, in the file name beside fplus.yaml at path,
// which only this machine's person may read, and returns that file: an
// API key, a setup-token, a proxy's token. The worker reads it there.
func Secret(path, name, value string) (string, error) {
	file := filepath.Join(filepath.Dir(path), name)
	return file, os.WriteFile(file, []byte(strings.TrimSpace(value)+"\n"), 0o600)
}
