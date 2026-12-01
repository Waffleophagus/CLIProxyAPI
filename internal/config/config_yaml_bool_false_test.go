package config

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func pointerBoolExplicitFalseConfig() *Config {
	falseVal := false
	cfg := &Config{
		Port: 8317,
		CodexKey: []CodexKey{
			{
				APIKey:               "codex-key-1",
				BaseURL:              "https://example.invalid",
				DisableCodexCloaking: &falseVal,
			},
		},
	}
	cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile = &falseVal
	cfg.ClaudeHeaderDefaults.InjectDiagnostics = &falseVal
	cfg.Routing.SessionAffinitySubagents = &falseVal
	cfg.UsageTracking.Enabled = &falseVal
	cfg.UsageTracking.Pricing.Enabled = &falseVal
	cfg.Tailscale.HTTPS = &falseVal
	return cfg
}

func assertPointerBoolExplicitFalse(t *testing.T, loaded *Config, savedBytes []byte) {
	t.Helper()
	isFalse := func(v *bool) bool { return v != nil && !*v }
	if len(loaded.CodexKey) != 1 || !isFalse(loaded.CodexKey[0].DisableCodexCloaking) {
		t.Fatalf("loaded CodexKey DisableCodexCloaking = %+v, want explicit false\nsaved YAML:\n%s", loaded.CodexKey, savedBytes)
	}
	if !isFalse(loaded.ClaudeHeaderDefaults.StabilizeDeviceProfile) {
		t.Fatalf("loaded StabilizeDeviceProfile = %v, want explicit false\nsaved YAML:\n%s", loaded.ClaudeHeaderDefaults.StabilizeDeviceProfile, savedBytes)
	}
	if !isFalse(loaded.ClaudeHeaderDefaults.InjectDiagnostics) {
		t.Fatalf("loaded InjectDiagnostics = %v, want explicit false\nsaved YAML:\n%s", loaded.ClaudeHeaderDefaults.InjectDiagnostics, savedBytes)
	}
	if !isFalse(loaded.Routing.SessionAffinitySubagents) {
		t.Fatalf("loaded SessionAffinitySubagents = %v, want explicit false\nsaved YAML:\n%s", loaded.Routing.SessionAffinitySubagents, savedBytes)
	}
	if !isFalse(loaded.UsageTracking.Enabled) {
		t.Fatalf("loaded UsageTracking.Enabled = %v, want explicit false\nsaved YAML:\n%s", loaded.UsageTracking.Enabled, savedBytes)
	}
	if !isFalse(loaded.UsageTracking.Pricing.Enabled) {
		t.Fatalf("loaded UsageTracking.Pricing.Enabled = %v, want explicit false\nsaved YAML:\n%s", loaded.UsageTracking.Pricing.Enabled, savedBytes)
	}
	if !isFalse(loaded.Tailscale.HTTPS) {
		t.Fatalf("loaded Tailscale.HTTPS = %v, want explicit false\nsaved YAML:\n%s", loaded.Tailscale.HTTPS, savedBytes)
	}
}

func TestSaveConfigPreserveComments_PointerBoolExplicitFalse(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	if errSave := SaveConfigPreserveComments(configPath, pointerBoolExplicitFalseConfig()); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}

	savedBytes, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile() error = %v", errRead)
	}

	var doc yaml.Node
	if errUnmarshal := yaml.Unmarshal(savedBytes, &doc); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errUnmarshal)
	}
	if len(doc.Content) == 0 || doc.Content[0] == nil {
		t.Fatalf("saved YAML produced empty document:\n%s", savedBytes)
	}

	// Default non-pointer codex.disable-codex-cloaking must not pollute the saved file.
	if yamlPath(doc.Content[0], "codex") != nil {
		t.Fatalf("saved YAML unexpectedly contains default codex section:\n%s", savedBytes)
	}

	loaded, errLoad := LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	assertPointerBoolExplicitFalse(t, loaded, savedBytes)
}

func TestSaveConfigPreserveComments_PointerBoolExplicitFalse_ExistingEntriesAndReset(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	initialYAML := "port: 8317\ncodex-api-key:\n  - api-key: codex-key-1\n    base-url: https://example.invalid\n"
	if errWrite := os.WriteFile(configPath, []byte(initialYAML), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	falseVal := false
	cfg := &Config{
		Port: 8317,
		CodexKey: []CodexKey{
			{
				APIKey:               "codex-key-1",
				BaseURL:              "https://example.invalid",
				DisableCodexCloaking: &falseVal,
			},
		},
	}

	if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}

	loaded, errLoad := LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	if loaded.CodexKey[0].DisableCodexCloaking == nil || *loaded.CodexKey[0].DisableCodexCloaking {
		t.Fatalf("existing codex entry DisableCodexCloaking = %v, want explicit false", loaded.CodexKey[0].DisableCodexCloaking)
	}

	// Clearing overrides back to nil must remove them on subsequent save.
	cfg.CodexKey[0].DisableCodexCloaking = nil
	if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
		t.Fatalf("second SaveConfigPreserveComments() error = %v", errSave)
	}

	reloaded, errReload := LoadConfig(configPath)
	if errReload != nil {
		t.Fatalf("second LoadConfigOptional() error = %v", errReload)
	}
	if reloaded.CodexKey[0].DisableCodexCloaking != nil {
		t.Fatalf("reloaded DisableCodexCloaking = %v, want nil", reloaded.CodexKey[0].DisableCodexCloaking)
	}
}

func TestSaveConfigPreserveComments_PointerBoolExplicitFalse_V8Layout(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	initialYAML := "config-version: 8\nserver:\n  port: 8317\n"
	if errWrite := os.WriteFile(configPath, []byte(initialYAML), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	if errSave := SaveConfigPreserveComments(configPath, pointerBoolExplicitFalseConfig()); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}

	savedBytes, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile() error = %v", errRead)
	}
	if errValidate := ValidateV8Config(savedBytes); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v\nsaved YAML:\n%s", errValidate, savedBytes)
	}

	var doc yaml.Node
	if errUnmarshal := yaml.Unmarshal(savedBytes, &doc); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errUnmarshal)
	}
	if yamlPath(doc.Content[0], "upstream.codex.disable-codex-cloaking") != nil {
		t.Fatalf("v8 saved YAML unexpectedly contains default upstream.codex.disable-codex-cloaking:\n%s", savedBytes)
	}

	loaded, errLoad := LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	assertPointerBoolExplicitFalse(t, loaded, savedBytes)
}

func TestIsKnownDefaultValue_PointerBoolMappingSurvivalAndScope(t *testing.T) {
	makeFalseMap := func(key string) *yaml.Node {
		return &yaml.Node{
			Kind: yaml.MappingNode,
			Tag:  "!!map",
			Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
				{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"},
			},
		}
	}
	falseScalar := func() *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"} }

	for _, tc := range []struct {
		parent []string
		key    string
	}{
		{[]string{"codex-api-key"}, "disable-codex-cloaking"},
		{[]string{"claude-header-defaults"}, "stabilize-device-profile"},
		{[]string{"claude-header-defaults"}, "inject-diagnostics"},
		{[]string{"routing"}, "session-affinity-subagents"},
		{[]string{"usage-tracking"}, "enabled"},
		{[]string{"usage-tracking", "pricing"}, "enabled"},
		{[]string{"tailscale"}, "https"},
	} {
		if isKnownDefaultValue(tc.parent, makeFalseMap(tc.key)) {
			t.Fatalf("%v mapping carrying only %s: false should not be pruned", tc.parent, tc.key)
		}
	}
	if !isKnownDefaultValue([]string{"codex"}, makeFalseMap("disable-codex-cloaking")) {
		t.Fatalf("global codex mapping carrying only non-pointer disable-codex-cloaking: false should be pruned as default")
	}
	if !isKnownDefaultValue([]string{"codex", "disable-codex-cloaking"}, falseScalar()) {
		t.Fatalf("global codex.disable-codex-cloaking: false should be treated as known default")
	}
	if !isKnownDefaultValue([]string{"payload", "override", "params", "enabled"}, falseScalar()) {
		t.Fatalf("dynamic payload.override.params.enabled: false should not match pointer-backed enabled exemption")
	}
	if !isKnownDefaultValue([]string{"payload", "override", "params"}, makeFalseMap("https")) {
		t.Fatalf("dynamic payload.override.params mapping with only https: false should not match pointer-backed https exemption")
	}
}

func TestSaveConfigPreserveComments_NestedPointerBoolExplicitFalseOnly(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	falseVal := false
	cfg := &Config{}
	cfg.Port = 8317
	// Only the nested override is set; usage-tracking.enabled stays nil.
	cfg.UsageTracking.Pricing.Enabled = &falseVal

	if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}
	savedBytes, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile() error = %v", errRead)
	}
	loaded, errLoad := LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if got := loaded.UsageTracking.Pricing.Enabled; got == nil || *got {
		t.Fatalf("usage-tracking.pricing.enabled = %v, want explicit false:\n%s", got, savedBytes)
	}
}
