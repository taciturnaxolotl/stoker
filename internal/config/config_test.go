package config

import (
	"os"
	"path/filepath"
	"testing"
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
