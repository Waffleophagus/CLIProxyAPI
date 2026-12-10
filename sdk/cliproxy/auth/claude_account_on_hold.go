package auth

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// ClaudeAccountOnHoldErrorCode is the canonical error code for Anthropic OAuth
// Trust & Safety account hold / restricted account responses.
const ClaudeAccountOnHoldErrorCode = "account_on_hold"

const (
	// authDisabledReasonMetadataKey persists why a credential was auto-disabled.
	authDisabledReasonMetadataKey = "disabled_reason"
	claudeAccountOnHoldCode       = ClaudeAccountOnHoldErrorCode
)

// IsClaudeAccountOnHoldOAuthBody reports whether an Anthropic OAuth error payload
// carries a structured JSON invalid_grant rejection due to an account hold or restriction.
func IsClaudeAccountOnHoldOAuthBody(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	jsonPart := trimmed
	if idx := strings.IndexByte(trimmed, '{'); idx >= 0 {
		jsonPart = strings.TrimSpace(trimmed[idx:])
		if !gjson.Valid(jsonPart) {
			if lastBrace := strings.LastIndexByte(jsonPart, '}'); lastBrace > 0 {
				jsonPart = strings.TrimSpace(jsonPart[:lastBrace+1])
			}
		}
	}
	if !gjson.Valid(jsonPart) || !strings.HasPrefix(jsonPart, "{") {
		return false
	}
	errRes := gjson.Get(jsonPart, "error")
	if !errRes.Exists() || errRes.Type != gjson.String || !strings.EqualFold(strings.TrimSpace(errRes.String()), "invalid_grant") {
		return false
	}
	descRes := gjson.Get(jsonPart, "error_description")
	if descRes.Exists() && descRes.Type == gjson.String && strings.EqualFold(strings.TrimSpace(descRes.String()), claudeAccountOnHoldCode) {
		return true
	}
	uriRes := gjson.Get(jsonPart, "error_uri")
	if uriRes.Exists() && uriRes.Type == gjson.String {
		return isClaudeRestrictedErrorURI(uriRes.String())
	}
	return false
}

func isClaudeRestrictedErrorURI(rawURI string) bool {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" {
		return false
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Hostname(), "claude.ai") {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	path := strings.ToLower(parsed.Path)
	return path == "/restricted" || strings.HasPrefix(path, "/restricted/")
}

func isClaudeAccountOnHoldRefreshError(auth *Auth, err error) bool {
	if err == nil {
		return false
	}
	if auth != nil && !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	status := statusCodeFromError(err)
	if status != 0 && status != http.StatusBadRequest {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), claudeAccountOnHoldCode) {
		return true
	}
	return IsClaudeAccountOnHoldOAuthBody(err.Error())
}

func isClaudeAccountOnHoldResultError(err *Error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromResult(err)
	if status != 0 && status != http.StatusBadRequest {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(err.Code), claudeAccountOnHoldCode)
}

// HasClaudeAccountOnHoldDisabled reports whether a Claude OAuth credential is
// disabled due to an Anthropic account_on_hold / restricted rejection.
func HasClaudeAccountOnHoldDisabled(auth *Auth) bool {
	return hasClaudeAccountOnHoldDisabled(auth)
}

func hasClaudeAccountOnHoldDisabled(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	if !auth.Disabled && auth.Status != StatusDisabled {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(authMetadataString(auth, authDisabledReasonMetadataKey)), claudeAccountOnHoldCode) {
		return true
	}
	if isClaudeAccountOnHoldResultError(auth.LastError) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(auth.StatusMessage), claudeAccountOnHoldCode)
}

// persistClaudeAccountOnHoldMetadata records explicit disabled metadata so
// process restarts preserve the account_on_hold disablement and skip refreshes.
func persistClaudeAccountOnHoldMetadata(auth *Auth) {
	if auth == nil {
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["disabled"] = true
	auth.Metadata[authDisabledReasonMetadataKey] = claudeAccountOnHoldCode
}

// clearClaudeAccountOnHoldMetadata removes the persisted account_on_hold
// disabled_reason marker when a credential is re-enabled or recovers.
func clearClaudeAccountOnHoldMetadata(auth *Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(authMetadataString(auth, authDisabledReasonMetadataKey)), claudeAccountOnHoldCode) {
		delete(auth.Metadata, authDisabledReasonMetadataKey)
		return true
	}
	return false
}

// preserveClaudeAccountOnHoldMetadata restores the persisted account_on_hold
// disabled_reason marker from current into target while disabled or cooling.
func preserveClaudeAccountOnHoldMetadata(current, target *Auth) {
	if current == nil || len(current.Metadata) == 0 || target == nil {
		return
	}
	if strings.EqualFold(strings.TrimSpace(authMetadataString(current, authDisabledReasonMetadataKey)), claudeAccountOnHoldCode) {
		if target.Metadata == nil {
			target.Metadata = make(map[string]any)
		}
		if val, exists := current.Metadata[authDisabledReasonMetadataKey]; exists {
			target.Metadata[authDisabledReasonMetadataKey] = cloneMetadataValue(val)
		}
	}
}

// persistRefreshedClaudeAccountOnHold durably saves Claude account_on_hold
// disablement recorded during a failed refresh while respecting lock ordering.
func (m *Manager) persistRefreshedClaudeAccountOnHold(ctx context.Context, id string, base *Auth) {
	if m == nil || id == "" {
		return
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.auths[id]
	if current == nil {
		return
	}
	if base != nil && (current.RegistrationEpoch != base.RegistrationEpoch || current.CredentialVersion != base.CredentialVersion) {
		return
	}
	if !hasClaudeAccountOnHoldDisabled(current) {
		return
	}
	authID := current.ID
	provider := current.Provider
	if errPersist := m.persistLocked(context.WithoutCancel(ctx), current); errPersist != nil {
		diag := internallogging.SafeDiagnosticForLog(errPersist.Error())
		if diag == "" {
			diag = internallogging.SafeErrorDiagnostic(errPersist)
		}
		log.WithFields(log.Fields{"auth_id": authID, "credential": authID, "provider": provider}).Warnf("failed to persist refreshed account_on_hold disablement for auth %s (%s): %s", provider, authID, diag)
	}
}

// applyDisabledModelProjections publishes model projections for a credential
// that a refresh failure just disabled, so routing stops advertising it.
func (m *Manager) applyDisabledModelProjections(id string) {
	if m == nil || id == "" {
		return
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()

	m.mu.RLock()
	current := m.auths[id]
	if current == nil || !hasClaudeAccountOnHoldDisabled(current) {
		m.mu.RUnlock()
		return
	}
	snapshot := current.Clone()
	m.mu.RUnlock()

	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(snapshot.ID)
	if len(supportedModels) == 0 {
		return
	}
	now := time.Now()
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	if len(projections) > 0 {
		registry.GetGlobalRegistry().ApplyClientModelProjections(snapshot.ID, regEpoch, snapshot.Generation, projections)
	}
}
