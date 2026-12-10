package auth

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestReconcileRegistryModelStates_PreservesCredentialLevelLockout_Issue8874(t *testing.T) {
	ctx := context.Background()
	reg := registry.GetGlobalRegistry()

	t.Run("credential_quota preserved when dropped model pruned", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		authID := "issue8874-reconcile-credential-quota"
		droppedModel := "issue8874-dropped-quota"
		keptModel := "issue8874-kept-quota"

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{
			{ID: droppedModel},
			{ID: keptModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
		}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 30 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:          authID,
			Provider:        "claude",
			Model:           droppedModel,
			Success:         false,
			CredentialScope: true,
			RetryAfter:      &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit_exceeded",
				Message:    "credential quota exceeded",
			},
		})

		before, okBefore := manager.GetByID(authID)
		if !okBefore || before == nil {
			t.Fatal("auth missing after MarkResult")
		}
		now := time.Now()
		if !before.Unavailable || before.Status != StatusError || before.LastError == nil || !before.Quota.Exceeded || before.Quota.Reason != "credential_quota" || !before.Quota.NextRecoverAt.After(now) {
			t.Fatalf("unexpected precondition before reconcile: unavailable=%v status=%q err=%+v quota=%+v",
				before.Unavailable, before.Status, before.LastError, before.Quota)
		}

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: keptModel}})
		manager.ReconcileRegistryModelStates(ctx, authID)

		after, okAfter := manager.GetByID(authID)
		if !okAfter || after == nil {
			t.Fatal("auth missing after ReconcileRegistryModelStates")
		}
		if !after.Unavailable || !after.Quota.Exceeded || after.Quota.Reason != "credential_quota" {
			t.Fatalf("expected active credential_quota to remain unavailable: unavailable=%v quota=%+v", after.Unavailable, after.Quota)
		}
		if after.Status != StatusError {
			t.Fatalf("auth.Status = %q, want %q while credential_quota is active", after.Status, StatusError)
		}
		if after.LastError == nil {
			t.Fatal("auth.LastError = nil, want preserved quota error")
		}
		if after.StatusMessage == "" {
			t.Fatal("auth.StatusMessage is empty, want preserved quota status message")
		}
	})

	t.Run("control: pruning last errored model without credential lockout resets to StatusActive", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		authID := "issue8874-reconcile-control"
		droppedModel := "issue8874-control-dropped"
		keptModel := "issue8874-control-kept"

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{
			{ID: droppedModel},
			{ID: keptModel},
		})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		if _, errReg := manager.Register(ctx, &Auth{
			ID:       authID,
			Provider: "claude",
			Status:   StatusActive,
		}); errReg != nil {
			t.Fatalf("Register error = %v", errReg)
		}

		retryAfter := 10 * time.Minute
		manager.MarkResult(ctx, Result{
			AuthID:     authID,
			Provider:   "claude",
			Model:      droppedModel,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &Error{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "rate_limit_exceeded",
				Message:    "model quota exceeded",
			},
		})

		reg.RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: keptModel}})
		manager.ReconcileRegistryModelStates(ctx, authID)

		after, okAfter := manager.GetByID(authID)
		if !okAfter || after == nil {
			t.Fatal("auth missing after ReconcileRegistryModelStates")
		}
		if after.Unavailable {
			t.Fatalf("auth.Unavailable = true, want false after pruning last errored model")
		}
		if after.Status != StatusActive {
			t.Fatalf("auth.Status = %q, want %q", after.Status, StatusActive)
		}
		if after.LastError != nil || after.StatusMessage != "" {
			t.Fatalf("expected cleared error/message, got err=%+v msg=%q", after.LastError, after.StatusMessage)
		}
	})
}

func TestProviderHelpers_CanonicalSchedulingProviderAndExecutorKey_Issue8874(t *testing.T) {
	ctx := context.Background()

	t.Run("AvailableProviders and HasProviderAuth resolve executorKeyFromAuth", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		auths := []*Auth{
			{
				ID:       "issue8874-compat-attr",
				Provider: "openai-compatibility",
				Status:   StatusActive,
				Attributes: map[string]string{
					"compat_name":  "Review",
					"provider_key": "review",
				},
			},
			{
				ID:       "issue8874-compat-label",
				Provider: "openai-compatibility",
				Label:    "CustomLabel",
				Status:   StatusActive,
			},
			{
				ID:       "issue8874-claude-mixed-case",
				Provider: " Claude ",
				Status:   StatusActive,
			},
		}
		for _, a := range auths {
			if _, errReg := manager.Register(ctx, a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
		}

		gotProviders := manager.AvailableProviders()
		wantProviders := []string{"claude", "openai-compatible-customlabel", "openai-compatible-review"}
		if !slices.Equal(gotProviders, wantProviders) {
			t.Fatalf("AvailableProviders() = %v, want %v", gotProviders, wantProviders)
		}

		for _, provider := range []string{"openai-compatible-review", "openai-compatible-customlabel", "claude", " CLAUDE "} {
			if !manager.HasProviderAuth(provider) {
				t.Errorf("HasProviderAuth(%q) = false, want true", provider)
			}
		}
		if manager.HasProviderAuth("openai-compatibility") {
			t.Error("HasProviderAuth(openai-compatibility) = true, want false when all compat auths map to custom keys")
		}
	})

	t.Run("LookupSessionAffinity canonicalizes provider keys and resolves openai-compatibility keys", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		selector := NewSessionAffinitySelector(nil)
		t.Cleanup(selector.Stop)
		manager.SetSelector(selector)

		authCompatAttr := &Auth{
			ID:       "issue8874-aff-compat-attr",
			Provider: "openai-compatibility",
			Status:   StatusActive,
			Attributes: map[string]string{
				"compat_name":  "Review",
				"provider_key": "review",
			},
		}
		authCompatLabel := &Auth{
			ID:       "issue8874-aff-compat-label",
			Provider: "openai-compatibility",
			Label:    "CustomLabel",
			Status:   StatusActive,
		}
		for _, a := range []*Auth{authCompatAttr, authCompatLabel} {
			a.EnsureIndex()
			if _, errReg := manager.Register(ctx, a); errReg != nil {
				t.Fatalf("Register(%s) error = %v", a.ID, errReg)
			}
		}

		bindOpts := func(sessionID string) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Headers:  map[string][]string{"X-Claude-Code-Session-Id": {sessionID}},
				Metadata: make(map[string]any),
			}
		}

		if picked, errPick := selector.Pick(ctx, "mixed", "review-model", bindOpts("sess-compat-attr"), []*Auth{authCompatAttr}); errPick != nil || picked.ID != authCompatAttr.ID {
			t.Fatalf("Pick(mixed/compat-attr) = (%v, %v), want %q", picked, errPick, authCompatAttr.ID)
		}
		if picked, errPick := selector.Pick(ctx, "openai-compatible-customlabel", "label-model", bindOpts("sess-compat-label"), []*Auth{authCompatLabel}); errPick != nil || picked.ID != authCompatLabel.ID {
			t.Fatalf("Pick(compat-label) = (%v, %v), want %q", picked, errPick, authCompatLabel.ID)
		}

		cases := []struct {
			name       string
			provider   string
			model      string
			sessionID  string
			wantStatus string
			wantAuthID string
		}{
			{name: "compat attrs key hits mixed openai-compatibility binding", provider: "openai-compatible-review", model: "review-model", sessionID: "sess-compat-attr", wantStatus: "bound", wantAuthID: authCompatAttr.ID},
			{name: "raw openai-compatibility does not match custom compat key", provider: "openai-compatibility", model: "review-model", sessionID: "sess-compat-attr", wantStatus: "unbound"},
			{name: "compat label key hits direct binding", provider: "openai-compatible-customlabel", model: "label-model", sessionID: "sess-compat-label", wantStatus: "bound", wantAuthID: authCompatLabel.ID},
			{name: "compat label key mixed case hits direct binding", provider: " OpenAI-Compatible-CustomLabel ", model: "label-model", sessionID: "sess-compat-label", wantStatus: "bound", wantAuthID: authCompatLabel.ID},
			{name: "mixed with whitespace/case hits mixed binding", provider: " Mixed ", model: "review-model", sessionID: "sess-compat-attr", wantStatus: "bound", wantAuthID: authCompatAttr.ID},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, status := manager.LookupSessionAffinity(tc.provider, tc.model, tc.sessionID)
				if status != tc.wantStatus {
					t.Fatalf("LookupSessionAffinity(%q, %q, %q) status = %q (auth=%v), want %q",
						tc.provider, tc.model, tc.sessionID, status, got, tc.wantStatus)
				}
				if tc.wantAuthID == "" {
					if got != nil {
						t.Fatalf("LookupSessionAffinity(%q, %q, %q) auth = %v, want nil",
							tc.provider, tc.model, tc.sessionID, got)
					}
					return
				}
				if got == nil || got.ID != tc.wantAuthID {
					t.Fatalf("LookupSessionAffinity(%q, %q, %q) auth = %v, want %q",
						tc.provider, tc.model, tc.sessionID, got, tc.wantAuthID)
				}
			})
		}
	})
}
