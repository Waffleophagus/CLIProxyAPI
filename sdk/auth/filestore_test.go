package auth

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestExtractAccessToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		metadata map[string]any
		expected string
	}{
		{
			"acme top-level access_token",
			map[string]any{"access_token": "tok-abc"},
			"tok-abc",
		},
		{
			"gemini nested token.access_token",
			map[string]any{
				"token": map[string]any{"access_token": "tok-nested"},
			},
			"tok-nested",
		},
		{
			"top-level takes precedence over nested",
			map[string]any{
				"access_token": "tok-top",
				"token":        map[string]any{"access_token": "tok-nested"},
			},
			"tok-top",
		},
		{
			"empty metadata",
			map[string]any{},
			"",
		},
		{
			"whitespace-only access_token",
			map[string]any{"access_token": "   "},
			"",
		},
		{
			"wrong type access_token",
			map[string]any{"access_token": 12345},
			"",
		},
		{
			"token is not a map",
			map[string]any{"token": "not-a-map"},
			"",
		},
		{
			"nested whitespace-only",
			map[string]any{
				"token": map[string]any{"access_token": "  "},
			},
			"",
		},
		{
			"fallback to nested when top-level empty",
			map[string]any{
				"access_token": "",
				"token":        map[string]any{"access_token": "tok-fallback"},
			},
			"tok-fallback",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractAccessToken(tt.metadata)
			if got != tt.expected {
				t.Errorf("extractAccessToken() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestFileTokenStoreSaveExistingMetadataSetsFileAttributes(t *testing.T) {
	tests := []struct {
		name          string
		existingToken string
		savedToken    string
	}{
		{name: "unchanged content", existingToken: "token", savedToken: "token"},
		{name: "overwritten content", existingToken: "old-token", savedToken: "new-token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			fileName := "acme-user.json"
			path := filepath.Join(baseDir, fileName)
			existing := []byte(`{"type":"acme","access_token":"` + tt.existingToken + `","disabled":false}`)
			if errWrite := os.WriteFile(path, existing, 0o600); errWrite != nil {
				t.Fatalf("write existing auth file: %v", errWrite)
			}

			store := NewFileTokenStore()
			store.SetBaseDir(baseDir)
			auth := &cliproxyauth.Auth{
				ID:       fileName,
				FileName: fileName,
				Metadata: map[string]any{
					"type":         "acme",
					"access_token": tt.savedToken,
				},
			}

			savedPath, errSave := store.Save(context.Background(), auth)
			if errSave != nil {
				t.Fatalf("Save() error = %v", errSave)
			}
			if savedPath != path {
				t.Fatalf("Save() path = %q, want %q", savedPath, path)
			}
			if got := auth.Attributes[cliproxyauth.AttributePath]; got != path {
				t.Errorf("path attribute = %q, want %q", got, path)
			}
			if got := auth.Attributes[cliproxyauth.AttributeSource]; got != path {
				t.Errorf("source attribute = %q, want %q", got, path)
			}
			if got := auth.Attributes[cliproxyauth.AttributeSourceBackend]; got != cliproxyauth.AuthSourceFile {
				t.Errorf("source backend attribute = %q, want %q", got, cliproxyauth.AuthSourceFile)
			}
			persisted, errRead := os.ReadFile(path)
			if errRead != nil {
				t.Fatalf("read saved auth file: %v", errRead)
			}
			expected := []byte(`{"type":"acme","access_token":"` + tt.savedToken + `","disabled":false}`)
			if !jsonEqual(persisted, expected) {
				t.Errorf("saved auth file = %s, want JSON equal to %s", persisted, expected)
			}
		})
	}
}

func TestFileTokenStoreNormalizesLegacyCredentialMetadata(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		baseDir := t.TempDir()
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)
		auth := &cliproxyauth.Auth{
			ID:       "legacy-save.json",
			FileName: "legacy-save.json",
			Metadata: map[string]any{
				"type":            "codex",
				"request-retry":   2,
				"request_retry":   0,
				"disable-cooling": true,
			},
		}

		path, errSave := store.Save(context.Background(), auth)
		if errSave != nil {
			t.Fatalf("Save() error = %v", errSave)
		}
		persisted, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatalf("read saved auth file: %v", errRead)
		}
		want := []byte(`{"type":"codex","request_retry":0,"disable_cooling":true,"disabled":false}`)
		if !jsonEqual(persisted, want) {
			t.Fatalf("saved auth file = %s, want JSON equal to %s", persisted, want)
		}
	})

	t.Run("list", func(t *testing.T) {
		baseDir := t.TempDir()
		path := filepath.Join(baseDir, "legacy-list.json")
		if errWrite := os.WriteFile(path, []byte(`{"type":"codex","request-retry":2,"disable-cooling":true}`), 0o600); errWrite != nil {
			t.Fatalf("write legacy auth file: %v", errWrite)
		}
		store := NewFileTokenStore()
		store.SetBaseDir(baseDir)

		auths, errList := store.List(context.Background())
		if errList != nil {
			t.Fatalf("List() error = %v", errList)
		}
		if len(auths) != 1 {
			t.Fatalf("List() len = %d, want 1", len(auths))
		}
		if got := auths[0].Metadata["request_retry"]; got != float64(2) {
			t.Fatalf("listed request_retry = %#v, want 2", got)
		}
		if got := auths[0].Metadata["disable_cooling"]; got != true {
			t.Fatalf("listed disable_cooling = %#v, want true", got)
		}
		for _, legacy := range []string{"request-retry", "disable-cooling"} {
			if _, exists := auths[0].Metadata[legacy]; exists {
				t.Fatalf("listed metadata retained %q: %#v", legacy, auths[0].Metadata)
			}
		}
	})
}

func TestFileTokenStoreSaveRejectsInvalidWeight(t *testing.T) {
	baseDir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auth := &cliproxyauth.Auth{
		ID:       "invalid.json",
		FileName: "invalid.json",
		Metadata: map[string]any{
			"type":                       "test",
			cliproxyauth.AttributeWeight: 1.5,
		},
	}

	if _, errSave := store.Save(context.Background(), auth); errSave == nil {
		t.Fatal("Save() accepted an invalid weight")
	}
	if _, errStat := os.Stat(filepath.Join(baseDir, auth.FileName)); !os.IsNotExist(errStat) {
		t.Fatalf("invalid auth file was persisted: %v", errStat)
	}
}

func TestFileTokenStoreSaveReadModifyWritePreservesSIWC(t *testing.T) {
	baseDir := t.TempDir()
	fileName := "codex-siwc.json"
	path := filepath.Join(baseDir, fileName)
	onDisk := []byte(`{"type":"codex","access_token":"outer-disk","refresh_token":"outer-ref-disk","use_siwc":true,"siwc":{"access_token":"siwc-disk","refresh_token":"siwc-ref-disk","client_id":"oaiapp_disk","device_id":"e61bbe28-07ef-466d-8e5d-a344f94ab305"}}`)
	if errWrite := os.WriteFile(path, onDisk, 0o600); errWrite != nil {
		t.Fatalf("write initial file: %v", errWrite)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)

	// Save an Auth whose in-memory Metadata only updated outer tokens and forgot siwc/use_siwc
	authOuter := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "codex",
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "outer-new",
			"refresh_token": "outer-ref-new",
		},
	}
	var original map[string]any
	if errUnmarshal := json.Unmarshal(onDisk, &original); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	authOuter.CodexRefreshPatch = codex.NewCredentialRefreshPatch(original, authOuter.Metadata, true, false)
	if _, errSave := store.Save(context.Background(), authOuter); errSave != nil {
		t.Fatalf("Save outer error: %v", errSave)
	}
	if authOuter.Metadata["use_siwc"] != true {
		t.Fatalf("in-memory Metadata should be synced with disk use_siwc, got %v", authOuter.Metadata["use_siwc"])
	}
	siwcMem, ok := authOuter.Metadata["siwc"].(map[string]any)
	if !ok || siwcMem["access_token"] != "siwc-disk" || siwcMem["client_id"] != "oaiapp_disk" {
		t.Fatalf("in-memory Metadata should be synced with disk siwc, got %#v", authOuter.Metadata["siwc"])
	}

	// Now save an Auth that updates only siwc.access_token and siwc.refresh_token
	authSIWC := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "codex",
		Metadata: map[string]any{
			"type": "codex",
			"siwc": map[string]any{
				"access_token":  "siwc-new",
				"refresh_token": "siwc-ref-new",
			},
		},
	}
	authSIWC.CodexRefreshPatch = codex.NewCredentialRefreshPatch(authOuter.Metadata, authSIWC.Metadata, false, true)
	if _, errSave := store.Save(context.Background(), authSIWC); errSave != nil {
		t.Fatalf("Save siwc error: %v", errSave)
	}
	if authSIWC.Metadata["access_token"] != "outer-new" || authSIWC.Metadata["use_siwc"] != true {
		t.Fatalf("outer or use_siwc lost on disk/memory: %#v", authSIWC.Metadata)
	}
	siwcFinal, ok := authSIWC.Metadata["siwc"].(map[string]any)
	if !ok || siwcFinal["access_token"] != "siwc-new" || siwcFinal["client_id"] != "oaiapp_disk" || siwcFinal["device_id"] != "e61bbe28-07ef-466d-8e5d-a344f94ab305" {
		t.Fatalf("siwcFinal unexpected: %#v", siwcFinal)
	}
}

func TestFileTokenStoreSaveAllowsDeletingNonCredentialMetadata(t *testing.T) {
	baseDir := t.TempDir()
	fileName := "codex-proxy.json"
	path := filepath.Join(baseDir, fileName)
	onDisk := []byte(`{"type":"codex","access_token":"outer-1","proxy_url":"http://old-proxy:8080","use_siwc":true,"siwc":{"access_token":"siwc-1","refresh_token":"siwc-ref-1","client_id":"oaiapp_1"}}`)
	if errWrite := os.WriteFile(path, onDisk, 0o600); errWrite != nil {
		t.Fatalf("write initial file: %v", errWrite)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)

	// Operator clears proxy_url from Metadata and saves
	auth := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "codex",
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-1",
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token":  "siwc-1",
				"refresh_token": "siwc-ref-1",
				"client_id":     "oaiapp_1",
			},
		},
	}
	if _, errSave := store.Save(context.Background(), auth); errSave != nil {
		t.Fatalf("Save error: %v", errSave)
	}
	if _, exists := auth.Metadata["proxy_url"]; exists {
		t.Fatalf("deleted proxy_url was resurrected in memory: %v", auth.Metadata["proxy_url"])
	}
}

func TestFileTokenStoreListSkipsRemovedProviders(t *testing.T) {
	baseDir := t.TempDir()
	for name, content := range map[string]string{
		"gemini.json":      `{"type":"gemini","email":"user@example.com"}`,
		"antigravity.json": `{"type":"antigravity","email":"user@example.com"}`,
		"vertex.json":      `{"type":"vertex","project_id":"p"}`,
		"aistudio.json":    `{"type":"aistudio"}`,
		"kimi.json":        `{"type":"kimi"}`,
		"devin.json":       `{"type":"devin"}`,
		"claude.json":      `{"type":"claude","email":"user@example.com"}`,
	} {
		if err := os.WriteFile(filepath.Join(baseDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, err := store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(auths) != 1 || auths[0].Provider != "claude" {
		providers := make([]string, 0, len(auths))
		for _, auth := range auths {
			providers = append(providers, auth.Provider)
		}
		t.Fatalf("listed providers = %v, want only claude", providers)
	}
}

func TestFileTokenStoreSaveReplacesAuthFileAtomically(t *testing.T) {
	baseDir := t.TempDir()
	fileName := "claude-atomic.json"
	path := filepath.Join(baseDir, fileName)
	initialRaw := []byte(`{"type":"claude","access_token":"old-token","refresh_token":"old-refresh","disabled":false}`)
	if errWrite := os.WriteFile(path, initialRaw, 0o600); errWrite != nil {
		t.Fatalf("seed auth file: %v", errWrite)
	}

	var beforeInfo os.FileInfo
	var oldFile *os.File
	if runtime.GOOS != "windows" {
		var errStatBefore error
		beforeInfo, errStatBefore = os.Stat(path)
		if errStatBefore != nil {
			t.Fatalf("stat before save: %v", errStatBefore)
		}
		var errOpenOld error
		oldFile, errOpenOld = os.Open(path)
		if errOpenOld != nil {
			t.Fatalf("open existing auth file: %v", errOpenOld)
		}
		defer func() {
			if errClose := oldFile.Close(); errClose != nil {
				t.Errorf("close old file handle: %v", errClose)
			}
		}()
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auth := &cliproxyauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "new-token",
			"refresh_token": "new-refresh",
		},
	}

	if _, errSave := store.Save(context.Background(), auth); errSave != nil {
		t.Fatalf("Save() error = %v", errSave)
	}

	afterInfo, errStatAfter := os.Stat(path)
	if errStatAfter != nil {
		t.Fatalf("stat after save: %v", errStatAfter)
	}
	if runtime.GOOS != "windows" {
		if os.SameFile(beforeInfo, afterInfo) {
			t.Fatalf("Save() overwrote existing auth file in place instead of atomic rename")
		}
		if gotPerm := afterInfo.Mode().Perm(); gotPerm != 0o600 {
			t.Fatalf("saved auth file mode = %o, want 0600", gotPerm)
		}
		oldContent, errReadOld := io.ReadAll(oldFile)
		if errReadOld != nil {
			t.Fatalf("read old file handle: %v", errReadOld)
		}
		if string(oldContent) != string(initialRaw) {
			t.Fatalf("existing file handle saw mutated content %q, want original %q", oldContent, initialRaw)
		}
	}

	persisted, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read saved auth file: %v", errRead)
	}
	want := []byte(`{"type":"claude","access_token":"new-token","refresh_token":"new-refresh","disabled":false}`)
	if !jsonEqual(persisted, want) {
		t.Fatalf("saved auth file = %s, want JSON equal to %s", persisted, want)
	}

	entries, errReadDir := os.ReadDir(baseDir)
	if errReadDir != nil {
		t.Fatalf("read base dir: %v", errReadDir)
	}
	if len(entries) != 1 || entries[0].Name() != fileName {
		t.Fatalf("unexpected files left in auth dir: %v", entries)
	}
}
