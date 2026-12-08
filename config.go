package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Config is the content of the config file.
type Config struct {
	// RPS limits the request rate of one endpoint; 0 means no limit.
	RPS    int                     `yaml:"rps,omitempty"`
	Chains map[string]*ChainConfig `yaml:"chains,omitempty"`
}

// ChainConfig holds the endpoints of one chain.
type ChainConfig struct {
	// ID may be left out for a known chain name.
	ID uint64 `yaml:"id"`
	// RPS overrides the RPS of the config for this chain.
	RPS       int      `yaml:"rps,omitempty"`
	Endpoints []string `yaml:"endpoints"`
}

func (cfg *Config) rps(cc *ChainConfig) int {
	if cc.RPS > 0 {
		return cc.RPS
	}
	return cfg.RPS
}

// names returns the chain names in order.
func (cfg *Config) names() []string {
	return slices.Sorted(maps.Keys(cfg.Chains))
}

// resolve finds the configured chain that ref names: a name of the config, a
// known name or alias, or a chain id.
func (cfg *Config) resolve(ref string) (string, *ChainConfig, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if ref == "" {
		return "", nil, errorf(kindUsage, "no chain given")
	}
	if cc, ok := cfg.Chains[ref]; ok {
		return ref, cc, nil
	}
	id, ok := chainIDOf(ref)
	if !ok {
		return "", nil, errorf(kindUsage, "unknown chain %q: give a name that `evm-proxy chains` lists, or a chain id", ref)
	}
	if name, cc := cfg.byID(id); cc != nil {
		return name, cc, nil
	}
	return "", nil, errorf(kindNoEndpoints, "no endpoints for chain %s (id %d): the user can add them with `evm-proxy endpoints add`", ref, id)
}

func (cfg *Config) byID(id uint64) (string, *ChainConfig) {
	for name, cc := range cfg.Chains {
		if cc.ID == id {
			return name, cc
		}
	}
	return "", nil
}

// nameFor is the name to file a new endpoint of the chain under.
func (cfg *Config) nameFor(id uint64) string {
	if name, cc := cfg.byID(id); cc != nil {
		return name
	}
	if k, ok := knownByID(id); ok {
		return k.Name
	}
	return strconv.FormatUint(id, 10)
}

// addEndpoint files the endpoint under the chain; false if it is there already.
func (cfg *Config) addEndpoint(id uint64, endpoint string) bool {
	name := cfg.nameFor(id)
	if cfg.Chains == nil {
		cfg.Chains = map[string]*ChainConfig{}
	}
	cc := cfg.Chains[name]
	if cc == nil {
		cc = &ChainConfig{ID: id}
		cfg.Chains[name] = cc
	}
	if slices.Contains(cc.Endpoints, endpoint) {
		return false
	}
	cc.Endpoints = append(cc.Endpoints, endpoint)
	return true
}

// removeEndpoint deletes the endpoint wherever it is; a chain left without
// endpoints is deleted too.
func (cfg *Config) removeEndpoint(endpoint string) bool {
	removed := false
	for name, cc := range cfg.Chains {
		before := len(cc.Endpoints)
		cc.Endpoints = slices.DeleteFunc(cc.Endpoints, func(e string) bool { return e == endpoint })
		removed = removed || len(cc.Endpoints) < before
		if len(cc.Endpoints) == 0 {
			delete(cfg.Chains, name)
		}
	}
	return removed
}

// chainOf names the chain an endpoint is filed under.
func (cfg *Config) chainOf(endpoint string) (string, *ChainConfig) {
	for name, cc := range cfg.Chains {
		if slices.Contains(cc.Endpoints, endpoint) {
			return name, cc
		}
	}
	return "", nil
}

// defaultConfigPath is ~/.config/evm-proxy/config.yaml on every OS.
func defaultConfigPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(dir) { // the XDG spec says to ignore relative values
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "evm-proxy", "config.yaml"), nil
}

// loadConfig reads and checks the config; a missing file is an empty config.
func loadConfig(path string) (Config, error) {
	var cfg Config

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return cfg, err
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, errorf(kindUsage, "config %s: %s", path, err)
	}
	if err := cfg.check(); err != nil {
		return cfg, errorf(kindUsage, "config %s: %s", path, err)
	}
	return cfg, nil
}

func (cfg *Config) check() error {
	if cfg.RPS < 0 {
		return errors.New("rps must not be negative")
	}
	ids := map[uint64]string{}
	owner := map[string]string{}
	for _, name := range cfg.names() {
		cc := cfg.Chains[name]
		if cc == nil {
			return errorf(kindUsage, "chain %s has no endpoints", name)
		}
		if !validChainName(name) {
			return errorf(kindUsage, "chain name %q: use lower case letters, digits, - and _", name)
		}
		known, isKnown := knownByName(name)
		if id, isNumber := parseUint(name); isNumber && id != cc.ID && cc.ID != 0 {
			return errorf(kindUsage, "chain %s has id %d: a name that is a number must be the id", name, cc.ID)
		}
		switch {
		case cc.ID == 0 && isKnown:
			cc.ID = known.ID
		case cc.ID == 0:
			return errorf(kindUsage, "chain %s needs an id", name)
		case isKnown && cc.ID != known.ID:
			return errorf(kindUsage, "chain %s has id %d, but %s is chain %d", name, cc.ID, name, known.ID)
		}
		if other, ok := ids[cc.ID]; ok {
			return errorf(kindUsage, "chains %s and %s have the same id %d", other, name, cc.ID)
		}
		ids[cc.ID] = name
		if cc.RPS < 0 {
			return errorf(kindUsage, "chain %s: rps must not be negative", name)
		}

		var endpoints []string
		for _, e := range cc.Endpoints {
			e = strings.TrimSpace(e)
			if err := checkEndpoint(e); err != nil {
				return errorf(kindUsage, "chain %s: %s", name, err)
			}
			if other, ok := owner[e]; ok && other != name {
				return errorf(kindUsage, "endpoint %s is in both %s and %s", maskURL(e), other, name)
			}
			if !slices.Contains(endpoints, e) {
				endpoints = append(endpoints, e)
			}
			owner[e] = name
		}
		if len(endpoints) == 0 {
			return errorf(kindUsage, "chain %s has no endpoints", name)
		}
		cc.Endpoints = endpoints
	}
	return nil
}

// saveConfig replaces the file atomically, readable only by its owner.
func saveConfig(path string, cfg Config) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".config-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// backupConfig keeps the current file next to itself, as *.bak.
func backupConfig(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	backup := path + ".bak"
	if err := os.Remove(backup); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return backup, os.WriteFile(backup, data, 0o600)
}

// checkEndpoint accepts an http(s) URL. The message never shows the URL: it
// carries the key.
func checkEndpoint(raw string) error {
	if strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return errorf(kindUsage, "endpoint %s contains characters that a URL cannot have", maskURL(raw))
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Fragment != "" {
		return errorf(kindUsage, "endpoint %s is not an http(s) URL", maskURL(raw))
	}
	return nil
}

// maskURL keeps an endpoint recognizable by its host without revealing the key
// that providers put in its path, query or user info.
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || strings.ContainsAny(u.Host, "@/") {
		return "****"
	}
	out := u.Scheme + "://"
	if u.User != nil {
		out += "****@"
	}
	out += u.Host
	rest := strings.Trim(u.EscapedPath(), "/")
	if u.RawQuery != "" {
		rest += "?" + u.RawQuery
	}
	switch {
	case rest == "":
		return out
	case len(rest) < 20:
		return out + "/…"
	default:
		return out + "/…" + rest[len(rest)-4:]
	}
}

// secretsOf lists the parts of an endpoint that may be a key, longest first,
// to cut them out of what a node answers.
func secretsOf(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil {
		return []string{raw}
	}
	secrets := []string{raw}
	add := func(s string) {
		if len(s) >= 20 || len(s) >= 8 && strings.ContainsAny(s, "0123456789") {
			secrets = append(secrets, s)
		}
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		add(seg)
	}
	for _, values := range u.Query() {
		for _, v := range values {
			add(v)
		}
	}
	if u.User != nil {
		add(u.User.Username())
		if p, ok := u.User.Password(); ok {
			add(p)
		}
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(secrets)
}

// redact replaces the secrets in data.
func redact(data []byte, secrets []string) []byte {
	for _, s := range secrets {
		if bytes.Contains(data, []byte(s)) {
			data = bytes.ReplaceAll(data, []byte(s), []byte("****"))
		}
	}
	return data
}
