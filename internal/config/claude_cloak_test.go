package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeClaudeCloakCacheTTL(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"5m", ClaudeCloakCacheTTL5m, true},
		{" 5M ", ClaudeCloakCacheTTL5m, true},
		{"1h", ClaudeCloakCacheTTL1h, true},
		{" 1H ", ClaudeCloakCacheTTL1h, true},
		{"30m", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeClaudeCloakCacheTTL(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeClaudeCloakCacheTTL(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
		err := ValidateClaudeCloakCacheTTL(tc.in)
		if tc.wantOK && err != nil {
			t.Errorf("ValidateClaudeCloakCacheTTL(%q) unexpected error: %v", tc.in, err)
		}
		if !tc.wantOK && err == nil {
			t.Errorf("ValidateClaudeCloakCacheTTL(%q) expected error, got nil", tc.in)
		}
	}
}

func TestLoadConfig_V8ClaudeCloakCacheTTLDefaultsAndKeyOptions(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlBody := "upstream:\n" +
		"  claude:\n" +
		"    cloak:\n" +
		"      cache-ttl: \" 5M \"\n" +
		"api-keys:\n" +
		"  claude:\n" +
		"    - base-url: \"https://api.anthropic.com\"\n" +
		"      keys:\n" +
		"        - api-key: \"sk-ant-test\"\n" +
		"          cloak:\n" +
		"            mode: \"always\"\n" +
		"            cache-ttl: \" 1H \"\n"
	if errWrite := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg, errLoad := LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig: %v", errLoad)
	}
	if cfg.Claude.Cloak.CacheTTL != ClaudeCloakCacheTTL5m {
		t.Errorf("cfg.Claude.Cloak.CacheTTL = %q, want %q", cfg.Claude.Cloak.CacheTTL, ClaudeCloakCacheTTL5m)
	}
	if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].Cloak == nil {
		t.Fatalf("expected 1 ClaudeKey with Cloak config, got %+v", cfg.ClaudeKey)
	}
	if kc := cfg.ClaudeKey[0].Cloak; kc.CacheTTL != ClaudeCloakCacheTTL1h {
		t.Errorf("key cloak.CacheTTL = %q, want %q", kc.CacheTTL, ClaudeCloakCacheTTL1h)
	}
}

func TestSaveConfigPreserveComments_OmitsEmptyClaudeCloakDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("upstream:\n  claude:\n    disable-claude-cloak-mode: false\n"), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg, errLoad := LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig: %v", errLoad)
	}
	if errSave := SaveConfigPreserveComments(cfgPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments: %v", errSave)
	}
	raw, errRead := os.ReadFile(cfgPath)
	if errRead != nil {
		t.Fatalf("read config: %v", errRead)
	}
	if strings.Contains(string(raw), "cache-ttl") {
		t.Fatalf("unset claude cloak defaults must not pollute saved config:\n%s", string(raw))
	}
}
