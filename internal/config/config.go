package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// Duration aliases protocol.Duration so configs and wire types share one format.
type Duration = protocol.Duration

// AuthConfig controls how incoming HTTP requests are authenticated.
// Mode: "tailscale" (default), "token", or "none".
type AuthConfig struct {
	Mode                string   `toml:"mode" json:"mode"`
	AllowedTags         []string `toml:"allowed_tags" json:"allowed_tags"`
	AllowedUsers        []string `toml:"allowed_users" json:"allowed_users"`
	AllowedNodes        []string `toml:"allowed_nodes" json:"allowed_nodes"`
	ReadAllowedTags     []string `toml:"read_allowed_tags" json:"read_allowed_tags"`
	ReadAllowedUsers    []string `toml:"read_allowed_users" json:"read_allowed_users"`
	ReadAllowedNodes    []string `toml:"read_allowed_nodes" json:"read_allowed_nodes"`
	AllowAllTailnetRead bool     `toml:"allow_all_tailnet_read" json:"allow_all_tailnet_read"`
	Token               string   `toml:"token" json:"token"`
	TokenFile           string   `toml:"token_file" json:"token_file"`
	ReadToken           string   `toml:"read_token" json:"read_token"`
	ReadTokenFile       string   `toml:"read_token_file" json:"read_token_file"`
}

func (a *AuthConfig) Normalize() error {
	if a.Mode == "" {
		a.Mode = "tailscale"
	}
	switch a.Mode {
	case "tailscale", "token", "none":
	default:
		return fmt.Errorf("unsupported auth.mode %q (expected tailscale, token, or none)", a.Mode)
	}
	var err error
	if a.Token, err = ResolveToken("auth.token_file", a.Token, a.TokenFile); err != nil {
		return err
	}
	if a.ReadToken, err = ResolveToken("auth.read_token_file", a.ReadToken, a.ReadTokenFile); err != nil {
		return err
	}
	if a.Mode == "token" && a.Token == "" {
		return fmt.Errorf("auth.mode = \"token\" requires auth.token or auth.token_file")
	}
	return nil
}

// ResolveToken returns val if set, otherwise reads and trims file (rejecting empty files).
func ResolveToken(label, val, file string) (string, error) {
	if v := strings.TrimSpace(val); v != "" {
		return v, nil
	}
	file = strings.TrimSpace(file)
	if file == "" {
		return "", nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read %s %q: %w", label, file, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("%s %q is empty", label, file)
	}
	return tok, nil
}

func validatePort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("listen_port %d out of valid range 1..65535", port)
	}
	return nil
}

// NodeConfig describes one managed NixOS or nix-darwin host.
type NodeConfig struct {
	Name               string   `toml:"-" json:"name,omitempty"`
	Address            string   `toml:"address" json:"address"`
	Scheme             string   `toml:"scheme" json:"scheme,omitempty"`
	System             string   `toml:"system" json:"system"`
	Platform           string   `toml:"platform" json:"platform"`
	FlakeAttr          string   `toml:"flake_attr" json:"flake_attr"`
	Role               string   `toml:"role" json:"role"`
	ExtraSystems       []string `toml:"extra_systems" json:"extra_systems,omitempty"`
	BuilderFallback    string   `toml:"builder_fallback" json:"builder_fallback,omitempty"`
	AllowLocalFallback *bool    `toml:"allow_local_fallback" json:"allow_local_fallback,omitempty"`
	LightDrvBudget     *int     `toml:"light_drv_budget" json:"light_drv_budget,omitempty"`
	ConfirmTimeout     Duration `toml:"confirm_timeout" json:"confirm_timeout,omitzero"`
	BuildTimeout       Duration `toml:"build_timeout" json:"build_timeout,omitzero"`
	TwoStage           *bool    `toml:"two_stage" json:"two_stage,omitempty"`
	HealthCheckURL     string   `toml:"health_check_url" json:"health_check_url,omitempty"`
	AgentToken         string   `toml:"agent_token" json:"agent_token,omitempty"`
	AgentTokenFile     string   `toml:"agent_token_file" json:"agent_token_file,omitempty"`
}

func (n *NodeConfig) Normalize(name string) error {
	if n.Name == "" {
		n.Name = name
	}
	if n.Address == "" {
		return fmt.Errorf("node %q: address is required", name)
	}
	if n.Scheme == "" {
		n.Scheme = "http"
	}
	switch n.Scheme {
	case "http", "https":
	default:
		return fmt.Errorf("node %q: unsupported scheme %q (expected http or https)", name, n.Scheme)
	}
	if err := n.normalizeTarget(name); err != nil {
		return err
	}
	if n.Role == "" {
		n.Role = "builder"
	}
	switch n.Role {
	case "builder", "light":
	default:
		return fmt.Errorf("node %q: unsupported role %q (expected builder or light)", name, n.Role)
	}
	if n.LightDrvBudget != nil && *n.LightDrvBudget < 0 {
		return fmt.Errorf("node %q: light_drv_budget must be >= 0", name)
	}
	if n.BuildTimeout.Duration < 0 {
		return fmt.Errorf("node %q: build_timeout must be >= 0", name)
	}
	var err error
	if n.AgentToken, err = ResolveToken("node "+name+" agent_token_file", n.AgentToken, n.AgentTokenFile); err != nil {
		return err
	}
	return nil
}

// normalizeTarget fills in and checks what a node evaluates.
func (n *NodeConfig) normalizeTarget(name string) error {
	if n.Platform == "" {
		if strings.HasSuffix(n.System, "-darwin") {
			n.Platform = "darwin"
		} else {
			n.Platform = "nixos"
		}
	}
	switch n.Platform {
	case "nixos", "darwin":
	default:
		return fmt.Errorf("node %q: unsupported platform %q (expected nixos or darwin)", name, n.Platform)
	}
	if n.FlakeAttr == "" {
		if n.Platform == "darwin" {
			n.FlakeAttr = "darwinConfigurations." + name
		} else {
			n.FlakeAttr = "nixosConfigurations." + name
		}
	}
	return nil
}

func (n *NodeConfig) BaseURL() string {
	if strings.HasPrefix(n.Address, "http://") || strings.HasPrefix(n.Address, "https://") {
		return strings.TrimRight(n.Address, "/")
	}
	return fmt.Sprintf("%s://%s", n.Scheme, strings.TrimRight(n.Address, "/"))
}

func (n *NodeConfig) SupportsSystem(sys string) bool {
	return n.System == sys || slices.Contains(n.ExtraSystems, sys)
}

func (n *NodeConfig) LocalFallbackAllowed() bool {
	if n.AllowLocalFallback == nil {
		return true
	}
	return *n.AllowLocalFallback
}

// Budget returns the light derivation budget (default 25 when unset; 0 means always offload).
func (n *NodeConfig) Budget() int {
	if n.LightDrvBudget == nil {
		return 25
	}
	return *n.LightDrvBudget
}

// BuildLimit returns how long a build on this node may run (default 90m when unset).
func (n *NodeConfig) BuildLimit() time.Duration {
	return cmp.Or(n.BuildTimeout.Duration, 90*time.Minute)
}

// CoordinatorConfig is loaded from /etc/stoker/coordinator.toml (or --config).
type CoordinatorConfig struct {
	ListenAddr            string                `toml:"listen_addr"`
	ListenPort            int                   `toml:"listen_port"`
	RepoURL               string                `toml:"repo_url"`
	DefaultBranch         string                `toml:"default_branch"`
	AllowedBranches       []string              `toml:"allowed_branches"`
	DiffBranches          []string              `toml:"diff_branches"`
	AllowUncommittedDiff  bool                  `toml:"allow_uncommitted_diff"`
	Workdir               string                `toml:"workdir"`
	StateDir              string                `toml:"state_dir"`
	PushCacheOnLocalBuild bool                  `toml:"push_cache_on_local_build"`
	EvalConcurrency       int                   `toml:"eval_concurrency"`
	DeployConcurrency     int                   `toml:"deploy_concurrency"`
	HistoryLimit          int                   `toml:"history_limit"`
	NodesFile             string                `toml:"nodes_file"`
	AgentToken            string                `toml:"agent_token"`
	AgentTokenFile        string                `toml:"agent_token_file"`
	Auth                  AuthConfig            `toml:"auth"`
	Nodes                 map[string]NodeConfig `toml:"nodes"`
}

func LoadCoordinatorConfig(path string) (*CoordinatorConfig, error) {
	var cfg CoordinatorConfig
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("decode coordinator config %q: %w", path, err)
	}
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *CoordinatorConfig) Normalize() error {
	if c.ListenPort == 0 {
		c.ListenPort = 7420
	}
	if err := validatePort(c.ListenPort); err != nil {
		return err
	}
	if c.DefaultBranch == "" {
		c.DefaultBranch = "main"
	}
	if c.StateDir == "" {
		c.StateDir = "/var/lib/stoker"
	}
	if c.Workdir == "" {
		c.Workdir = filepath.Join(c.StateDir, "repo")
	}
	if c.EvalConcurrency <= 0 {
		c.EvalConcurrency = 4
	}
	if c.DeployConcurrency <= 0 {
		c.DeployConcurrency = 4
	}
	if c.HistoryLimit <= 0 {
		c.HistoryLimit = 50
	}
	var err error
	if c.AgentToken, err = ResolveToken("agent_token_file", c.AgentToken, c.AgentTokenFile); err != nil {
		return err
	}
	if c.NodesFile != "" && !filepath.IsAbs(c.NodesFile) && c.RepoURL == "" {
		return fmt.Errorf("repo-relative nodes_file %q requires repo_url", c.NodesFile)
	}
	if c.AllowUncommittedDiff && c.RepoURL == "" {
		return errors.New("allow_uncommitted_diff requires repo_url")
	}
	if err := c.Auth.Normalize(); err != nil {
		return err
	}
	if c.Nodes == nil {
		c.Nodes = make(map[string]NodeConfig)
	}
	for name, node := range c.Nodes {
		if err := node.Normalize(name); err != nil {
			return err
		}
		if node.AgentToken == "" && c.AgentToken != "" {
			node.AgentToken = c.AgentToken
		}
		c.Nodes[name] = node
	}
	return nil
}

// LoadNodesFile reads and parses a JSON or TOML nodes file from disk.
func LoadNodesFile(path string) (map[string]NodeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseNodesBytes(data, filepath.Ext(path), path)
}

// ParseNodesBytes parses JSON or TOML node definitions without double-parsing.
func ParseNodesBytes(data []byte, ext, label string) (map[string]NodeConfig, error) {
	nodes, err := decodeNodes(data, ext, label)
	if err != nil {
		return nil, err
	}
	for name, node := range nodes {
		if err := node.Normalize(name); err != nil {
			return nil, err
		}
		nodes[name] = node
	}
	return nodes, nil
}

// ParseNodeTargets reads only what each node evaluates (system, platform,
// flake attr) from definitions that are not trusted to say how to reach it.
func ParseNodeTargets(data []byte, ext, label string) (map[string]NodeConfig, error) {
	nodes, err := decodeNodes(data, ext, label)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]NodeConfig, len(nodes))
	for name, node := range nodes {
		t := NodeConfig{Name: name, System: node.System, Platform: node.Platform, FlakeAttr: node.FlakeAttr}
		if err := t.normalizeTarget(name); err != nil {
			return nil, err
		}
		targets[name] = t
	}
	return targets, nil
}

func decodeNodes(data []byte, ext, label string) (map[string]NodeConfig, error) {
	nodes := make(map[string]NodeConfig)
	if strings.EqualFold(ext, ".toml") {
		var raw map[string]toml.Primitive
		md, err := toml.Decode(string(data), &raw)
		if err != nil {
			return nil, fmt.Errorf("decode nodes toml %q: %w", label, err)
		}
		if p, ok := raw["nodes"]; ok && len(raw) == 1 {
			if err := md.PrimitiveDecode(p, &nodes); err != nil {
				return nil, fmt.Errorf("decode nodes toml %q: %w", label, err)
			}
		} else {
			for name, p := range raw {
				var n NodeConfig
				if err := md.PrimitiveDecode(p, &n); err != nil {
					return nil, fmt.Errorf("decode node %q in %q: %w", name, label, err)
				}
				nodes[name] = n
			}
		}
	} else {
		trimmed := strings.TrimSpace(string(data))
		if strings.HasPrefix(trimmed, "[") {
			var list []NodeConfig
			if err := json.Unmarshal(data, &list); err != nil {
				return nil, fmt.Errorf("decode nodes json array %q: %w", label, err)
			}
			for _, n := range list {
				if n.Name == "" {
					return nil, fmt.Errorf("nodes file %q: array entry missing name", label)
				}
				nodes[n.Name] = n
			}
		} else {
			var top map[string]json.RawMessage
			if err := json.Unmarshal(data, &top); err != nil {
				return nil, fmt.Errorf("decode nodes json %q: %w", label, err)
			}
			if rawNodes, ok := top["nodes"]; ok && len(top) == 1 {
				if err := json.Unmarshal(rawNodes, &nodes); err != nil {
					return nil, fmt.Errorf("decode nodes json %q: %w", label, err)
				}
			} else {
				if err := json.Unmarshal(data, &nodes); err != nil {
					return nil, fmt.Errorf("decode nodes json %q: %w", label, err)
				}
			}
		}
	}

	return nodes, nil
}

// AgentConfig is loaded from /etc/stoker/agent.toml (or --config).
type AgentConfig struct {
	ListenAddr        string     `toml:"listen_addr"`
	ListenPort        int        `toml:"listen_port"`
	Platform          string     `toml:"platform"`
	System            string     `toml:"system"`
	StateDir          string     `toml:"state_dir"`
	PersistDir        string     `toml:"persist_dir"`
	RepoDir           string     `toml:"repo_dir"`
	ConfirmTimeout    Duration   `toml:"confirm_timeout"`
	ActivationTimeout Duration   `toml:"activation_timeout"`
	TwoStage          *bool      `toml:"two_stage"`
	CachePushCmd      []string   `toml:"cache_push_cmd"`
	BinaryPath        string     `toml:"binary_path"`
	Auth              AuthConfig `toml:"auth"`
}

func LoadAgentConfig(path string) (*AgentConfig, error) {
	var cfg AgentConfig
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("decode agent config %q: %w", path, err)
	}
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (a *AgentConfig) Normalize() error {
	if a.ListenPort == 0 {
		a.ListenPort = 7421
	}
	if err := validatePort(a.ListenPort); err != nil {
		return err
	}
	if a.Platform == "" {
		if runtime.GOOS == "darwin" {
			a.Platform = "darwin"
		} else {
			a.Platform = "nixos"
		}
	}
	switch a.Platform {
	case "nixos", "darwin":
	default:
		return fmt.Errorf("unsupported platform %q (expected nixos or darwin)", a.Platform)
	}
	if a.System == "" {
		a.System = DetectNixSystem()
	}
	if a.StateDir == "" {
		if a.Platform == "darwin" {
			a.StateDir = "/var/run/stoker"
		} else {
			a.StateDir = "/run/stoker"
		}
	}
	if a.PersistDir == "" {
		a.PersistDir = "/var/lib/stoker"
	}
	if a.RepoDir == "" {
		a.RepoDir = filepath.Join(a.PersistDir, "repo")
	}
	if a.ConfirmTimeout.Duration == 0 {
		a.ConfirmTimeout.Duration = 60 * time.Second
	}
	if a.ActivationTimeout.Duration == 0 {
		a.ActivationTimeout.Duration = 240 * time.Second
	}
	if err := a.Auth.Normalize(); err != nil {
		return err
	}
	return nil
}

func (a *AgentConfig) UseTwoStage() bool {
	if a.Platform != "nixos" {
		return false
	}
	if a.TwoStage == nil {
		return true
	}
	return *a.TwoStage
}

// DetectNixSystem maps Go's GOOS/GOARCH to a Nix system tuple.
func DetectNixSystem() string {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	return arch + "-" + runtime.GOOS
}
