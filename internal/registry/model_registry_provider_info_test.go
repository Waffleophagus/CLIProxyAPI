package registry

import "testing"

func TestGetAvailableModelsByProviderFallsBackToProviderScopedInfo(t *testing.T) {
	const modelID = "shared-model"

	reg := newTestModelRegistry()
	reg.RegisterClient("codex-client", "codex", []*ModelInfo{
		{ID: modelID, Type: "codex", DisplayName: "Codex Shared"},
	})
	reg.RegisterClient("xai-client", "xai", []*ModelInfo{
		{ID: modelID, Type: "xai", DisplayName: "xAI Shared"},
	})

	// Drop the per-client metadata so the registration fallback is exercised.
	reg.mutex.Lock()
	delete(reg.clientModelInfos, "codex-client")
	delete(reg.clientModelInfos, "xai-client")
	reg.mutex.Unlock()

	for provider, want := range map[string]string{"codex": "Codex Shared", "xai": "xAI Shared"} {
		models := reg.GetAvailableModelsByProvider(provider)
		if len(models) != 1 {
			t.Fatalf("%s: expected 1 model, got %d", provider, len(models))
		}
		if models[0].DisplayName != want {
			t.Fatalf("%s: DisplayName = %q, want provider-scoped %q", provider, models[0].DisplayName, want)
		}
	}
}
