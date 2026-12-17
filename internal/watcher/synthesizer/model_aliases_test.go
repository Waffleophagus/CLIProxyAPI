package synthesizer

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDecodeOAuthModelAliases(t *testing.T) {
	for _, tc := range []struct {
		name, value, wantError string
		count                  int
	}{
		{"null", `null`, "", 0},
		{"empty", `[]`, "", 0},
		{"flags", `[{"name":"upstream","alias":"public","force-mapping":true,"fork":false}]`, "", 1},
		{"object", `{"name":"upstream","alias":"public"}`, "model_aliases", 0},
		{"null entry", `[null]`, "model_aliases[0]", 0},
		{"wrong flag type", `[{"name":"upstream","alias":"public","force-mapping":"private-value"}]`, "model_aliases[0].force-mapping", 0},
		{"mixed", `[{"name":"one","alias":"first"},{"alias":42},{"name":"two","alias":"second"}]`, "model_aliases[1].alias", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw any
			if err := json.Unmarshal([]byte(tc.value), &raw); err != nil {
				t.Fatal(err)
			}
			aliases, err := DecodeOAuthModelAliases(raw)
			if len(aliases) != tc.count || (err == nil) != (tc.wantError == "") {
				t.Fatalf("decoded %d aliases, error = %v", len(aliases), err)
			}
			if err != nil && (!errors.Is(err, ErrInvalidOAuthModelAliases) || !strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "private-value")) {
				t.Fatalf("expected a field-specific error without values, got %v", err)
			}
		})
	}
}

func TestExtractOAuthModelAliasesFromMetadataKeepsValidLegacyEntries(t *testing.T) {
	metadata := map[string]any{
		"model_aliases": []any{"invalid", map[string]any{"name": "file", "alias": "public"}},
		"models":        []any{"plain", map[string]any{"name": "other", "alias": "second"}},
	}
	aliases := ExtractOAuthModelAliasesFromMetadata(metadata)
	if len(aliases) != 2 || aliases[0].Name != "file" || aliases[1].Name != "other" {
		t.Fatalf("aliases = %+v, want valid entries from mixed lists", aliases)
	}
}
