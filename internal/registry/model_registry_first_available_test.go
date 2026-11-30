package registry

import (
	"fmt"
	"strings"
	"testing"
)

func TestGetFirstAvailableModel_ClaudeHandler(t *testing.T) {
	t.Run("with display name and newest first", func(t *testing.T) {
		r := newTestModelRegistry()
		r.RegisterClient("client-1", "claude", []*ModelInfo{
			{
				ID:      "claude-sonnet-5",
				Name:    "Claude Sonnet 5",
				Created: 100,
			},
			{
				ID:      "claude-z-newest",
				Name:    "Claude Z Newest",
				Created: 200,
			},
		})

		got, err := r.GetFirstAvailableModel("claude")
		if err != nil {
			t.Fatalf("GetFirstAvailableModel(%q) unexpected error: %v", "claude", err)
		}
		if got != "claude-z-newest" {
			t.Fatalf("GetFirstAvailableModel(%q) = %q, want %q", "claude", got, "claude-z-newest")
		}

		// When the newest model is quota-exceeded, fall back to the next available model.
		r.SetModelQuotaExceeded("client-1", "claude-z-newest")
		gotFallback, errFallback := r.GetFirstAvailableModel("claude")
		if errFallback != nil {
			t.Fatalf("GetFirstAvailableModel(%q) fallback unexpected error: %v", "claude", errFallback)
		}
		if gotFallback != "claude-sonnet-5" {
			t.Fatalf("GetFirstAvailableModel(%q) fallback = %q, want %q", "claude", gotFallback, "claude-sonnet-5")
		}
	})

	t.Run("without Name field", func(t *testing.T) {
		r := newTestModelRegistry()
		r.RegisterClient("client-1", "claude", []*ModelInfo{
			{
				ID:      "claude-haiku-5",
				Created: 100,
			},
		})

		got, err := r.GetFirstAvailableModel("claude")
		if err != nil {
			t.Fatalf("GetFirstAvailableModel(%q) unexpected error: %v", "claude", err)
		}
		if got != "claude-haiku-5" {
			t.Fatalf("GetFirstAvailableModel(%q) = %q, want %q", "claude", got, "claude-haiku-5")
		}
	})

	t.Run("all clients quota exceeded returns error", func(t *testing.T) {
		r := newTestModelRegistry()
		r.RegisterClient("client-1", "claude", []*ModelInfo{
			{
				ID:   "claude-sonnet-5",
				Name: "Claude Sonnet 5",
			},
		})
		r.SetModelQuotaExceeded("client-1", "claude-sonnet-5")

		_, err := r.GetFirstAvailableModel("claude")
		if err == nil {
			t.Fatalf("expected error when all clients are quota-exceeded, got nil")
		}
		if !strings.Contains(err.Error(), "no available clients for any model in handler type: claude") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestGetFirstAvailableModel_MixedCreatedStrictWeakOrdering(t *testing.T) {
	t.Run("mixed created and missing created selects newest deterministically", func(t *testing.T) {
		handlerTypes := []string{"", "openai", "claude"}
		for _, handlerType := range handlerTypes {
			for iter := 0; iter < 50; iter++ {
				r := newTestModelRegistry()
				models := []*ModelInfo{
					{ID: "model-old", Created: 100},
					{ID: "model-mid", Created: 200},
					{ID: "model-z-newest", Created: 300},
				}
				for i := 0; i < 15; i++ {
					models = append(models, &ModelInfo{
						ID:      fmt.Sprintf("model-no-created-%02d", i),
						Created: 0,
					})
				}
				r.RegisterClient("client-1", "openai", models)

				got, err := r.GetFirstAvailableModel(handlerType)
				if err != nil {
					t.Fatalf("handlerType=%q iter=%d unexpected error: %v", handlerType, iter, err)
				}
				if got != "model-z-newest" {
					t.Fatalf("handlerType=%q iter=%d got %q, want %q", handlerType, iter, got, "model-z-newest")
				}
			}
		}
	})

	t.Run("equal created timestamps tie-break lexicographically by ID", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			r := newTestModelRegistry()
			r.RegisterClient("client-1", "openai", []*ModelInfo{
				{ID: "model-c", Created: 500},
				{ID: "model-a", Created: 500},
				{ID: "model-b", Created: 500},
				{ID: "model-older", Created: 100},
				{ID: "model-0-no-created", Created: 0},
			})

			got, err := r.GetFirstAvailableModel("openai")
			if err != nil {
				t.Fatalf("iter=%d unexpected error: %v", iter, err)
			}
			if got != "model-a" {
				t.Fatalf("iter=%d got %q, want %q", iter, got, "model-a")
			}
		}
	})

	t.Run("negative and zero created timestamps preserve non-zero ordering", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			r := newTestModelRegistry()
			r.RegisterClient("client-1", "openai", []*ModelInfo{
				{ID: "model-a", Created: -2},
				{ID: "model-z", Created: -1},
				{ID: "model-0-unset", Created: 0},
			})

			got, err := r.GetFirstAvailableModel("")
			if err != nil {
				t.Fatalf("iter=%d unexpected error: %v", iter, err)
			}
			if got != "model-z" {
				t.Fatalf("iter=%d got %q, want %q", iter, got, "model-z")
			}
		}
	})

	t.Run("all missing created timestamps tie-break lexicographically by ID", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			r := newTestModelRegistry()
			r.RegisterClient("client-1", "openai", []*ModelInfo{
				{ID: "model-c"},
				{ID: "model-a"},
				{ID: "model-b"},
			})

			got, err := r.GetFirstAvailableModel("")
			if err != nil {
				t.Fatalf("iter=%d unexpected error: %v", iter, err)
			}
			if got != "model-a" {
				t.Fatalf("iter=%d got %q, want %q", iter, got, "model-a")
			}
		}
	})
}
