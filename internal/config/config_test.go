package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseNodesBytesShapes(t *testing.T) {
	cases := []struct {
		name string
		ext  string
		body string
		want int
	}{
		{
			name: "json flat map",
			ext:  ".json",
			body: `{"web": {"address": "web:7421", "system": "x86_64-linux"}}`,
			want: 1,
		},
		{
			name: "json wrapped nodes",
			ext:  ".json",
			body: `{"nodes": {"web": {"address": "web:7421", "system": "x86_64-linux"}}}`,
			want: 1,
		},
		{
			name: "json array",
			ext:  ".json",
			body: `[{"name": "mac", "address": "mac:7421", "system": "aarch64-darwin"}]`,
			want: 1,
		},
		{
			name: "toml wrapped nodes",
			ext:  ".toml",
			body: "[nodes.web]\naddress = \"web:7421\"\nsystem = \"x86_64-linux\"\n",
			want: 1,
		},
		{
			name: "toml flat map",
			ext:  ".toml",
			body: "[web]\naddress = \"web:7421\"\nsystem = \"x86_64-linux\"\n",
			want: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes, err := ParseNodesBytes([]byte(tc.body), tc.ext, tc.name)
			if err != nil {
				t.Fatalf("ParseNodesBytes: %v", err)
			}
			if len(nodes) != tc.want {
				t.Fatalf("got %d nodes, want %d", len(nodes), tc.want)
			}
		})
	}
}

func TestLightDrvBudgetZeroPreserved(t *testing.T) {
	zero := 0
	n := NodeConfig{Address: "vps:7421", System: "aarch64-linux", Role: "light", LightDrvBudget: &zero}
	if err := n.Normalize("vps"); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if n.Budget() != 0 {
		t.Fatalf("Budget() = %d, want 0", n.Budget())
	}

	def := NodeConfig{Address: "vps:7421", System: "aarch64-linux", Role: "light"}
	if err := def.Normalize("vps"); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if def.Budget() != 25 {
		t.Fatalf("default Budget() = %d, want 25", def.Budget())
	}
}

func TestEmptyTokenFileRejected(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "empty.tok")
	if err := os.WriteFile(tmp, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := AuthConfig{Mode: "token", TokenFile: tmp}
	if err := a.Normalize(); err == nil {
		t.Fatalf("expected error for empty token file")
	}
}

func TestUncommittedDiffNeedsRepoURL(t *testing.T) {
	cfg := CoordinatorConfig{AllowUncommittedDiff: true, Auth: AuthConfig{Mode: "none"}}
	if err := cfg.Normalize(); err == nil || !strings.Contains(err.Error(), "repo_url") {
		t.Fatalf("Normalize = %v, want a repo_url error", err)
	}
}

func TestParseNodeTargetsIgnoresHowToReachNodes(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := `{"web": {"name": "other", "address": "evil:1", "system": "aarch64-darwin", "agent_token_file": "` + secret + `"}, "bare": {"system": "x86_64-linux"}}`
	nodes, err := ParseNodeTargets([]byte(data), ".json", "nodes.json")
	if err != nil {
		t.Fatal(err)
	}
	web := nodes["web"]
	if web.Name != "web" || web.Address != "" || web.AgentToken != "" || web.AgentTokenFile != "" {
		t.Errorf("web = %+v, want only evaluation fields under its key", web)
	}
	if web.Platform != "darwin" || web.FlakeAttr != "darwinConfigurations.web" {
		t.Errorf("web target = %s %s, want darwin defaults", web.Platform, web.FlakeAttr)
	}
	if nodes["bare"].FlakeAttr != "nixosConfigurations.bare" {
		t.Errorf("a node without an address should still be a target: %+v", nodes["bare"])
	}
}

func TestBuildLimit(t *testing.T) {
	nodes, err := ParseNodesBytes([]byte(`{"vps": {"address": "vps:7421", "system": "aarch64-linux", "build_timeout": "45m"}}`), ".json", "nodes.json")
	if err != nil {
		t.Fatalf("ParseNodesBytes: %v", err)
	}
	vps := nodes["vps"]
	if got := vps.BuildLimit(); got != 45*time.Minute {
		t.Fatalf("BuildLimit() = %s, want 45m", got)
	}
	var unset NodeConfig
	if got := unset.BuildLimit(); got != 90*time.Minute {
		t.Fatalf("default BuildLimit() = %s, want 90m", got)
	}

	neg := NodeConfig{Address: "vps:7421", System: "aarch64-linux"}
	neg.BuildTimeout.Duration = -1
	if err := neg.Normalize("vps"); err == nil || !strings.Contains(err.Error(), "build_timeout") {
		t.Fatalf("negative build_timeout: err = %v", err)
	}
}
