package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type mockOAuthErrorExecutor struct {
	id           string
	refreshCalls atomic.Int32
	errToReturn  error
}

func (e *mockOAuthErrorExecutor) Identifier() string { return e.id }

func (e *mockOAuthErrorExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *mockOAuthErrorExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *mockOAuthErrorExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.refreshCalls.Add(1)
	if e.errToReturn != nil {
		return nil, e.errToReturn
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["access_token"] = "new-valid-token"
	return auth, nil
}

func (e *mockOAuthErrorExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *mockOAuthErrorExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type oauthStatusError struct {
	code int
	msg  string
}

func (e oauthStatusError) Error() string   { return fmt.Sprintf("status %d: %s", e.code, e.msg) }
func (e oauthStatusError) StatusCode() int { return e.code }

func TestRefreshAuthForRequest_NormalDisabledAuth_RefreshesTokenSuccessfully(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &mockOAuthErrorExecutor{id: "test-provider"}
	manager.RegisterExecutor(executor)

	// Normal disabled auth without invalid_grant should refresh tokens normally (expected behavior)
	auth := &Auth{
		ID:       "normal-disabled-auth",
		Provider: "test-provider",
		Disabled: true,
		Status:   StatusDisabled,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	refreshed, errRefresh := manager.refreshAuthForRequest(ctx, auth.ID, "")
	if errRefresh != nil {
		t.Fatalf("expected successful refresh for normal disabled auth, got error: %v", errRefresh)
	}
	if executor.refreshCalls.Load() != 1 {
		t.Fatalf("executor.Refresh called %d times, want 1 for normal disabled auth", executor.refreshCalls.Load())
	}
	if refreshed.Metadata["access_token"] != "new-valid-token" {
		t.Fatalf("refreshed token = %v, want new-valid-token", refreshed.Metadata["access_token"])
	}
}

func TestRefreshAuthForRequest_DisabledAuth_InvalidGrant_NeverRetries(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	invalidGrantErr := oauthStatusError{
		code: http.StatusBadRequest,
		msg:  `{"error": "invalid_grant", "error_description": "Bad Request"}`,
	}
	executor := &mockOAuthErrorExecutor{
		id:          "test-provider",
		errToReturn: invalidGrantErr,
	}
	manager.RegisterExecutor(executor)

	auth := &Auth{
		ID:       "disabled-invalid-grant",
		Provider: "test-provider",
		Disabled: true,
		Status:   StatusDisabled,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	// 1st call encounters invalid_grant
	_, errRefresh := manager.refreshAuthForRequest(ctx, auth.ID, "")
	if errRefresh == nil {
		t.Fatalf("expected refresh error, got nil")
	}

	manager.mu.RLock()
	current := manager.auths[auth.ID]
	manager.mu.RUnlock()

	if current == nil {
		t.Fatalf("auth not found in manager")
	}
	// Disabled + invalid_grant must never schedule retry
	if current.Status != StatusDisabled {
		t.Fatalf("auth status = %v, want StatusDisabled", current.Status)
	}
	if !current.NextRefreshAfter.IsZero() {
		t.Fatalf("NextRefreshAfter = %v, want zero time (never refresh)", current.NextRefreshAfter)
	}

	// 2nd call should be blocked immediately without calling executor
	callsBefore := executor.refreshCalls.Load()
	_, errSecond := manager.refreshAuthForRequest(ctx, auth.ID, "")
	if errSecond == nil {
		t.Fatalf("expected second call to fail, got nil")
	}
	if executor.refreshCalls.Load() != callsBefore {
		t.Fatalf("executor was called again for disabled+invalid_grant, calls=%d", executor.refreshCalls.Load())
	}
}

func TestRefreshAuthForRequest_EnabledAuth_InvalidGrant_ExponentialBackoff(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	invalidGrantErr := oauthStatusError{
		code: http.StatusBadRequest,
		msg:  `{"error": "invalid_grant", "error_description": "Bad Request"}`,
	}
	executor := &mockOAuthErrorExecutor{
		id:          "test-provider",
		errToReturn: invalidGrantErr,
	}
	manager.RegisterExecutor(executor)

	now := time.Now()
	expiredAt := now.Add(-time.Hour).Format(time.RFC3339)
	auth := &Auth{
		ID:       "enabled-auth-invalid-grant-exp",
		Provider: "test-provider",
		Disabled: false,
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    expiredAt,
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	// 1st failure: backoff 1m
	t1 := time.Now()
	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current := manager.auths[auth.ID]
	manager.mu.RUnlock()
	if current.Status != StatusError {
		t.Fatalf("attempt 1: status = %v, want StatusError", current.Status)
	}
	if current.RefreshFailures != 1 {
		t.Fatalf("attempt 1: RefreshFailures = %d, want 1", current.RefreshFailures)
	}
	diff1 := current.NextRefreshAfter.Sub(t1)
	if diff1 < 50*time.Second || diff1 > 70*time.Second {
		t.Fatalf("attempt 1: backoff diff = %v, want ~1m", diff1)
	}

	// 2nd failure: backoff 2m
	t2 := time.Now()
	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current = manager.auths[auth.ID]
	manager.mu.RUnlock()
	if current.RefreshFailures != 2 {
		t.Fatalf("attempt 2: RefreshFailures = %d, want 2", current.RefreshFailures)
	}
	diff2 := current.NextRefreshAfter.Sub(t2)
	if diff2 < 110*time.Second || diff2 > 130*time.Second {
		t.Fatalf("attempt 2: backoff diff = %v, want ~2m", diff2)
	}

	// 3rd failure: backoff 4m
	t3 := time.Now()
	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current = manager.auths[auth.ID]
	manager.mu.RUnlock()
	if current.RefreshFailures != 3 {
		t.Fatalf("attempt 3: RefreshFailures = %d, want 3", current.RefreshFailures)
	}
	diff3 := current.NextRefreshAfter.Sub(t3)
	if diff3 < 230*time.Second || diff3 > 250*time.Second {
		t.Fatalf("attempt 3: backoff diff = %v, want ~4m", diff3)
	}
}

func TestManager_AutoRefreshLoop_DisabledAuthWithInvalidGrantNeverRefreshes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &mockOAuthErrorExecutor{id: "test-provider"}
	manager.RegisterExecutor(executor)

	now := time.Now()
	expiredAt := now.Add(-time.Hour).Format(time.RFC3339)
	auth := &Auth{
		ID:       "disabled-invalid-grant-loop",
		Provider: "test-provider",
		Disabled: true,
		Status:   StatusDisabled,
		LastError: &Error{
			HTTPStatus: 400,
			Message:    `{"error": "invalid_grant", "error_description": "Bad Request"}`,
		},
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    expiredAt,
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	manager.StartAutoRefresh(ctx, 10*time.Millisecond)
	defer manager.StopAutoRefresh()

	// Wait 100ms to allow refresh loop cycles
	time.Sleep(100 * time.Millisecond)

	if calls := executor.refreshCalls.Load(); calls != 0 {
		t.Fatalf("executor.Refresh called %d times for disabled+invalid_grant auth, want 0", calls)
	}
}

func TestRefreshAuthForRequest_RawFmtError_RecognizesInvalidGrant(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	// Error created via fmt.Errorf without implementing StatusCode()
	rawErr := fmt.Errorf("oauth token refresh failed: invalid_grant: account checkpoint required")
	executor := &mockOAuthErrorExecutor{
		id:          "test-provider",
		errToReturn: rawErr,
	}
	manager.RegisterExecutor(executor)

	now := time.Now()
	expiredAt := now.Add(-time.Hour).Format(time.RFC3339)
	auth := &Auth{
		ID:       "raw-fmt-invalid-grant",
		Provider: "test-provider",
		Disabled: false,
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expires_at":    expiredAt,
		},
	}
	if _, err := manager.Register(ctx, auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
	manager.mu.RLock()
	current := manager.auths[auth.ID]
	manager.mu.RUnlock()

	if current.RefreshFailures != 1 {
		t.Fatalf("RefreshFailures = %d, want 1 (should recognize raw fmt.Errorf invalid_grant)", current.RefreshFailures)
	}
	diff := current.NextRefreshAfter.Sub(now)
	if diff < 50*time.Second || diff > 70*time.Second {
		t.Fatalf("backoff diff = %v, want ~1m", diff)
	}
}

func TestRefreshAuthForRequest_ClaudeAccountOnHold_DisablesAndStopsRetries(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	tests := []struct {
		name        string
		expiredAt   time.Time
		errToReturn error
	}{
		{
			name:        "expired_access_token_account_on_hold",
			expiredAt:   now.Add(-time.Hour),
			errToReturn: fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-12345"}`)),
		},
		{
			name:        "unexpired_access_token_account_on_hold",
			expiredAt:   now.Add(2 * time.Hour),
			errToReturn: fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-67890"}`)),
		},
		{
			name:        "restricted_uri_only",
			expiredAt:   now.Add(-time.Hour),
			errToReturn: fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "restricted", "error_uri": "https://claude.ai/restricted?ref=TS-99999"}`)),
		},
		{
			name:      "typed_generic_invalid_grant_code",
			expiredAt: now.Add(-time.Hour),
			errToReturn: &Error{
				Code:       "invalid_grant",
				HTTPStatus: http.StatusBadRequest,
				Message:    `{"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-typed"}`,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			executor := &mockOAuthErrorExecutor{id: "claude", errToReturn: tc.errToReturn}
			manager.RegisterExecutor(executor)

			auth := &Auth{
				ID:       "claude-" + tc.name,
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{
					"type":          "claude",
					"access_token":  "claude-access-token",
					"refresh_token": "claude-refresh-token",
					"expired":       tc.expiredAt.Format(time.RFC3339),
				},
			}
			if _, errReg := manager.Register(ctx, auth); errReg != nil {
				t.Fatalf("Register error: %v", errReg)
			}

			_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
			manager.mu.RLock()
			current := manager.auths[auth.ID].Clone()
			shouldRef := manager.shouldRefresh(current, now)
			manager.mu.RUnlock()
			_, okNext := nextRefreshCheckAt(now, current, refreshCheckInterval)

			if !current.Disabled || current.Status != StatusDisabled || !current.Unavailable {
				t.Fatalf("auth state = (disabled=%v status=%q unavailable=%v), want (true, %q, true)", current.Disabled, current.Status, current.Unavailable, StatusDisabled)
			}
			if current.StatusMessage != ClaudeAccountOnHoldErrorCode {
				t.Fatalf("StatusMessage = %q, want %q", current.StatusMessage, ClaudeAccountOnHoldErrorCode)
			}
			if current.LastError == nil || current.LastError.Code != ClaudeAccountOnHoldErrorCode || current.LastError.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("LastError = %+v, want 400 account_on_hold", current.LastError)
			}
			if !current.NextRefreshAfter.IsZero() || !current.NextRetryAfter.IsZero() || current.RefreshFailures != 0 {
				t.Fatalf("schedule = (nextRefresh=%v nextRetry=%v failures=%d), want zero/zero/0", current.NextRefreshAfter, current.NextRetryAfter, current.RefreshFailures)
			}
			if gotReason := authMetadataString(current, "disabled_reason"); gotReason != ClaudeAccountOnHoldErrorCode {
				t.Fatalf("Metadata[disabled_reason] = %q, want %q", gotReason, ClaudeAccountOnHoldErrorCode)
			}
			if disabled, _ := current.Metadata["disabled"].(bool); !disabled {
				t.Fatalf("Metadata[disabled] = %v, want true", current.Metadata["disabled"])
			}
			if shouldRef || okNext {
				t.Fatalf("shouldRefresh=%v nextRefreshCheckAt=%v, want false/false", shouldRef, okNext)
			}

			// Subsequent non-forced refresh must not contact upstream again.
			_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
			if calls := executor.refreshCalls.Load(); calls != 1 {
				t.Fatalf("executor.Refresh called %d times, want 1", calls)
			}
		})
	}

	notDisabled := []struct {
		name        string
		provider    string
		errToReturn error
	}{
		{
			name:     "http_500_mentioning_account_on_hold",
			provider: "claude",
			errToReturn: &Error{
				HTTPStatus: http.StatusInternalServerError,
				Message:    `{"error": "invalid_grant", "error_description": "account_on_hold"}`,
			},
		},
		{
			name:        "non_claude_provider",
			provider:    "other-provider",
			errToReturn: fmt.Errorf("token refresh failed: %w", errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold"}`)),
		},
		{
			name:     "unstructured_plaintext_negation",
			provider: "claude",
			errToReturn: &Error{
				HTTPStatus: http.StatusBadRequest,
				Message:    "token refresh failed with status 400: invalid_grant: token expired; not account_on_hold",
			},
		},
	}
	for _, tc := range notDisabled {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.RegisterExecutor(&mockOAuthErrorExecutor{id: tc.provider, errToReturn: tc.errToReturn})
			auth := &Auth{
				ID:       tc.provider + "-" + tc.name,
				Provider: tc.provider,
				Status:   StatusActive,
				Metadata: map[string]any{
					"type":          tc.provider,
					"access_token":  "expired-token",
					"refresh_token": "refresh-1",
					"expired":       now.Add(-time.Hour).Format(time.RFC3339),
				},
			}
			if _, errReg := manager.Register(ctx, auth); errReg != nil {
				t.Fatalf("Register error: %v", errReg)
			}
			_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
			current, _ := manager.GetByID(auth.ID)
			if current.Disabled || current.Status == StatusDisabled {
				t.Fatalf("auth unexpectedly disabled: disabled=%v status=%q", current.Disabled, current.Status)
			}
			if current.StatusMessage == ClaudeAccountOnHoldErrorCode {
				t.Fatalf("StatusMessage = %q, must not be account_on_hold", current.StatusMessage)
			}
			if authMetadataString(current, "disabled_reason") != "" {
				t.Fatalf("unexpected disabled_reason=%q", authMetadataString(current, "disabled_reason"))
			}
		})
	}
}

func TestReconcileReenabledAuthStateClearsClaudeAccountOnHold(t *testing.T) {
	auth := &Auth{
		ID:        "claude-reenabled",
		Provider:  "claude",
		Status:    StatusActive,
		LastError: &Error{Code: ClaudeAccountOnHoldErrorCode, HTTPStatus: http.StatusBadRequest},
		Metadata:  map[string]any{"disabled": false, "disabled_reason": ClaudeAccountOnHoldErrorCode},
	}
	if !reconcileReenabledAuthState(auth, nil, time.Now()) {
		t.Fatal("reconcileReenabledAuthState() = false, want true")
	}
	if _, ok := auth.Metadata["disabled_reason"]; ok {
		t.Fatalf("disabled_reason still present: %v", auth.Metadata)
	}
	if auth.LastError != nil {
		t.Fatalf("LastError = %+v, want nil", auth.LastError)
	}
}

func TestForceRefreshAuth_TerminalUnauthorizedTransitionsToClaudeAccountOnHold(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(&mockOAuthErrorExecutor{
		id: "claude",
		errToReturn: fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(
			`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-401"}`,
		)),
	})
	auth := &Auth{
		ID:          "claude-unauth-then-hold",
		Provider:    "claude",
		Status:      StatusError,
		Unavailable: true,
		LastError:   &Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized},
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "expired-token",
			"refresh_token": "refresh-1",
			"expired":       now.Add(-time.Hour).Format(time.RFC3339),
		},
	}
	if _, errReg := manager.Register(ctx, auth); errReg != nil {
		t.Fatalf("Register error: %v", errReg)
	}

	_, _ = manager.ForceRefreshAuth(ctx, auth.ID)
	current, _ := manager.GetByID(auth.ID)
	if !current.Disabled || current.Status != StatusDisabled || current.StatusMessage != ClaudeAccountOnHoldErrorCode {
		t.Fatalf("after ForceRefreshAuth: disabled=%v status=%q msg=%q, want true/disabled/account_on_hold", current.Disabled, current.Status, current.StatusMessage)
	}
	if gotReason := authMetadataString(current, "disabled_reason"); gotReason != ClaudeAccountOnHoldErrorCode {
		t.Fatalf("Metadata[disabled_reason] = %q, want account_on_hold", gotReason)
	}
}

func TestForceRefreshAll_SkipsStatusDisabledCredentials(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &mockOAuthErrorExecutor{id: "test-provider"}
	manager.RegisterExecutor(executor)
	auth := &Auth{
		ID:       "status-disabled-only",
		Provider: "test-provider",
		Status:   StatusDisabled,
		Metadata: map[string]any{"access_token": "token", "refresh_token": "refresh-1"},
	}
	if _, errReg := manager.Register(ctx, auth); errReg != nil {
		t.Fatalf("Register error: %v", errReg)
	}
	manager.mu.Lock()
	manager.auths[auth.ID].Disabled = false
	manager.auths[auth.ID].Status = StatusDisabled
	manager.mu.Unlock()

	if results := manager.ForceRefreshAll(ctx); len(results) != 0 {
		t.Fatalf("ForceRefreshAll() results = %+v, want none for StatusDisabled credential", results)
	}
	if calls := executor.refreshCalls.Load(); calls != 0 {
		t.Fatalf("executor.Refresh called %d times, want 0", calls)
	}
}
