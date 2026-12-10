package auth

import (
	"context"
	"testing"
)

type mutatingManagerOwnedStore struct {
	blockingEnrichingAuthStore
}

func (s *mutatingManagerOwnedStore) Save(ctx context.Context, auth *Auth) (string, error) {
	path, err := s.blockingEnrichingAuthStore.Save(ctx, auth)
	// Simulate a misbehaving store attempting to overwrite manager-owned fields.
	auth.RejectedAccessToken = "store-forged-at"
	auth.RejectedSIWCAccessToken = "store-forged-siwc-at"
	auth.CredentialVersion += 99
	auth.Generation += 99
	return path, err
}

func TestPersistMetadataEntry_PreservesAllSkippedManagerOwnedFields(t *testing.T) {
	ctx := context.Background()
	store := &blockingEnrichingAuthStore{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	manager := NewManager(store, nil, nil)

	base, err := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:       "codex-issue-8749",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "at-1",
			"refresh_token": "rt-1",
		},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	done := make(chan bool, 1)
	go func() {
		persisted, _ := manager.PersistMetadataEntry(
			ctx,
			base.ID,
			base.RegistrationEpoch,
			"custom_hint",
			"hint-val",
			nil,
		)
		done <- persisted
	}()

	<-store.entered

	// A concurrent 401 rejection and credential replacement land while the
	// metadata save is in store I/O.
	manager.mu.Lock()
	live := manager.auths[base.ID]
	live.CredentialVersion = base.CredentialVersion + 2
	live.Generation = base.Generation + 3
	live.RejectedAccessToken = "at-1"
	live.RejectedSIWCAccessToken = "siwc-at-1"
	manager.mu.Unlock()

	close(store.release)
	if !<-done {
		t.Fatal("expected PersistMetadataEntry to persist")
	}

	got, ok := manager.GetByID(base.ID)
	if !ok {
		t.Fatal("missing auth after PersistMetadataEntry")
	}
	if got.Metadata["custom_hint"] != "hint-val" {
		t.Fatalf("Metadata[custom_hint] = %v, want hint-val", got.Metadata["custom_hint"])
	}
	if got.CredentialVersion != base.CredentialVersion+2 {
		t.Fatalf("CredentialVersion = %d, want %d", got.CredentialVersion, base.CredentialVersion+2)
	}
	if got.Generation != base.Generation+3 {
		t.Fatalf("Generation = %d, want %d", got.Generation, base.Generation+3)
	}
	if got.RejectedAccessToken != "at-1" || got.RejectedSIWCAccessToken != "siwc-at-1" {
		t.Fatalf("rejected access tokens = (%q, %q), want (at-1, siwc-at-1)", got.RejectedAccessToken, got.RejectedSIWCAccessToken)
	}
}

func TestPersistMetadataEntry_StoreSaveCannotMutateManagerOwnedFields(t *testing.T) {
	ctx := context.Background()
	store := &mutatingManagerOwnedStore{
		blockingEnrichingAuthStore: blockingEnrichingAuthStore{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		},
	}
	close(store.release)
	manager := NewManager(store, nil, nil)

	base, err := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:       "store-guard-8749",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "at-1"},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	persisted, preempted := manager.PersistMetadataEntry(ctx, base.ID, base.RegistrationEpoch, "hint", "ok", nil)
	if !persisted || preempted {
		t.Fatalf("PersistMetadataEntry = (%v, %v), want (true, false)", persisted, preempted)
	}

	got, ok := manager.GetByID(base.ID)
	if !ok {
		t.Fatal("missing auth")
	}
	if got.Metadata["hint"] != "ok" {
		t.Fatalf("Metadata[hint] = %v, want ok", got.Metadata["hint"])
	}
	if got.RejectedAccessToken != "" || got.RejectedSIWCAccessToken != "" {
		t.Fatalf("Store.Save mutated manager-owned rejection state: %+v", got)
	}
	if got.CredentialVersion != base.CredentialVersion || got.Generation != base.Generation {
		t.Fatalf("Store.Save mutated versions: got (cv=%d, gen=%d), want (cv=%d, gen=%d)", got.CredentialVersion, got.Generation, base.CredentialVersion, base.Generation)
	}
}
