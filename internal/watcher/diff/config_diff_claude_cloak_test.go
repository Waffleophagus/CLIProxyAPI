package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestDiffConfigs_ClaudeCloakCacheTTL(t *testing.T) {
	oldCfg := &config.Config{
		Claude: config.ClaudeConfig{Cloak: config.ClaudeCloakDefaults{CacheTTL: "1h"}},
		ClaudeKey: []config.ClaudeKey{
			{APIKey: "k", Cloak: &config.CloakConfig{CacheTTL: "1h"}},
		},
	}
	newCfg := &config.Config{
		Claude: config.ClaudeConfig{Cloak: config.ClaudeCloakDefaults{CacheTTL: "5m"}},
		ClaudeKey: []config.ClaudeKey{
			{APIKey: "k", Cloak: &config.CloakConfig{CacheTTL: "5m"}},
		},
	}
	joined := strings.Join(BuildConfigChangeDetails(oldCfg, newCfg), "\n")
	for _, want := range []string{
		"claude.cloak.cache-ttl: 1h -> 5m",
		"claude[0].cloak.cache-ttl: 1h -> 5m",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("BuildConfigChangeDetails() missing %q in:\n%s", want, joined)
		}
	}
}
