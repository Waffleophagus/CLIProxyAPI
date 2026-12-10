package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// RefreshEvaluator allows runtime state to override refresh decisions.
type RefreshEvaluator interface {
	ShouldRefresh(now time.Time, auth *Auth) bool
}

const (
	refreshCheckInterval    = 5 * time.Second
	refreshMaxConcurrency   = 16
	refreshPendingBackoff   = time.Minute
	refreshFailureBackoff   = 5 * time.Minute
	invalidGrantBackoffBase = time.Minute
	invalidGrantBackoffMax  = 30 * time.Minute
	// refreshIneffectiveBackoff throttles refresh attempts when an executor returns
	// success but the auth still evaluates as needing refresh (e.g. token expiry
	// wasn't updated). Without this guard, the auto-refresh loop can tight-loop and
	// burn CPU at idle.
	refreshIneffectiveBackoff = 30 * time.Second
	quotaBackoffBase          = time.Second
	quotaBackoffMax           = 30 * time.Minute
	minQuotaCooldownFloor     = 10 * time.Second
	transientErrorCooldown    = time.Minute
)

// StartAutoRefresh launches a background loop that evaluates auth freshness
// every few seconds and triggers refresh operations when required.
// Only one loop is kept alive; starting a new one cancels the previous run.
func (m *Manager) StartAutoRefresh(parent context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = refreshCheckInterval
	}

	m.mu.Lock()
	cancelPrev := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancelPrev != nil {
		cancelPrev()
	}

	ctx, cancelCtx := context.WithCancel(parent)
	workers := m.refreshWorkers()
	loop := newAuthAutoRefreshLoop(m, interval, workers)

	m.mu.Lock()
	m.refreshCancel = cancelCtx
	m.refreshLoop = loop
	m.mu.Unlock()

	loop.rebuild(time.Now())
	go loop.run(ctx)
}

// StopAutoRefresh cancels the background refresh loop, if running.
// It also stops the selector if it implements StoppableSelector.
func (m *Manager) StopAutoRefresh() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Stop selector if it implements StoppableSelector (e.g., SessionAffinitySelector)
	sel := m.Selector()
	if stoppable, ok := sel.(StoppableSelector); ok && stoppable != nil {
		stoppable.Stop()
	}
}

// StopAutoRefreshContext cancels the background refresh loop and waits, within ctx,
// for in-flight auto-refresh workers to finish persisting refreshed credentials.
func (m *Manager) StopAutoRefreshContext(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.StopAutoRefresh()

	m.mu.Lock()
	if m.autoRefreshInFlight == 0 {
		m.mu.Unlock()
		return nil
	}
	idleCh := m.autoRefreshIdleCh
	m.mu.Unlock()

	select {
	case <-idleCh:
		return nil
	default:
	}

	select {
	case <-idleCh:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop auth auto-refresh: %w", ctx.Err())
	}
}

func (m *Manager) queueRefreshReschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.queueReschedule(authID)
}

func (m *Manager) queueRefreshUnschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.remove(authID)
}

// codexAutoRefreshUnavailable mirrors the executor's local renewal requirements.
// Runtime evaluators retain control over their own refresh mechanisms.
func (m *Manager) codexAutoRefreshUnavailable(a *Auth, now time.Time) bool {
	if a == nil || !strings.EqualFold(strings.TrimSpace(a.Provider), "codex") {
		return false
	}
	if evaluator, ok := a.Runtime.(RefreshEvaluator); ok && evaluator != nil {
		return false
	}
	if authMetadataString(a, "refresh_token") != "" {
		return false
	}
	_, hasSIWC, _ := CodexSIWCNeedsRefresh(a, now)
	return !hasSIWC
}

func (m *Manager) shouldRefresh(a *Auth, now time.Time) bool {
	if a == nil || m.codexAutoRefreshUnavailable(a, now) {
		return false
	}
	if hasUnauthorizedAuthFailure(a) || hasDisabledInvalidGrantFailure(a) || hasClaudeAccountOnHoldDisabled(a) {
		return false
	}
	if !a.NextRefreshAfter.IsZero() && now.Before(a.NextRefreshAfter) {
		return false
	}
	if evaluator, ok := a.Runtime.(RefreshEvaluator); ok && evaluator != nil {
		return evaluator.ShouldRefresh(now, a)
	}

	if _, hasSIWC, needSIWC := CodexSIWCNeedsRefresh(a, now); hasSIWC {
		if needSIWC {
			return true
		}
		if _, hasOuter, needOuter := CodexOuterNeedsRefresh(a, now); hasOuter {
			return needOuter
		}
		return false
	}

	lastRefresh := a.LastRefreshedAt
	if lastRefresh.IsZero() {
		if ts, ok := authLastRefreshTimestamp(a); ok {
			lastRefresh = ts
		}
	}

	expiry, hasExpiry := a.ExpirationTime()

	if interval := authPreferredInterval(a); interval > 0 {
		if hasExpiry && !expiry.IsZero() {
			if !expiry.After(now) {
				return true
			}
			if expiry.Sub(now) <= interval {
				return true
			}
		}
		if lastRefresh.IsZero() {
			return true
		}
		return now.Sub(lastRefresh) >= interval
	}

	provider := strings.ToLower(a.Provider)
	lead := ProviderRefreshLead(provider, a.Runtime)
	if lead == nil {
		return false
	}
	if *lead <= 0 {
		if hasExpiry && !expiry.IsZero() {
			return now.After(expiry)
		}
		return false
	}
	if hasExpiry && !expiry.IsZero() {
		return expiry.Sub(now) <= *lead
	}
	if !lastRefresh.IsZero() {
		return now.Sub(lastRefresh) >= *lead
	}
	return true
}

func authPreferredInterval(a *Auth) time.Duration {
	if a == nil {
		return 0
	}
	if d := durationFromMetadata(a.Metadata, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	if d := durationFromAttributes(a.Attributes, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	return 0
}

func durationFromMetadata(meta map[string]any, keys ...string) time.Duration {
	if len(meta) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if dur := parseDurationValue(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

func durationFromAttributes(attrs map[string]string, keys ...string) time.Duration {
	if len(attrs) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := attrs[key]; ok {
			if dur := parseDurationString(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

func parseDurationValue(val any) time.Duration {
	switch v := val.(type) {
	case time.Duration:
		if v <= 0 {
			return 0
		}
		return v
	case int:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int32:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint32:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint64:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case float32:
		if v <= 0 {
			return 0
		}
		return time.Duration(float64(v) * float64(time.Second))
	case float64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v * float64(time.Second))
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i <= 0 {
				return 0
			}
			return time.Duration(i) * time.Second
		}
		if f, err := v.Float64(); err == nil && f > 0 {
			return time.Duration(f * float64(time.Second))
		}
	case string:
		return parseDurationString(v)
	}
	return 0
}

func parseDurationString(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if dur, err := time.ParseDuration(s); err == nil && dur > 0 {
		return dur
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	return 0
}

func authLastRefreshTimestamp(a *Auth) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if a.Metadata != nil {
		if ts, ok := lookupMetadataTime(a.Metadata, "last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"); ok {
			return ts, true
		}
	}
	if a.Attributes != nil {
		for _, key := range []string{"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"} {
			if val := strings.TrimSpace(a.Attributes[key]); val != "" {
				if ts, ok := parseTimeValue(val); ok {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

func lookupMetadataTime(meta map[string]any, keys ...string) (time.Time, bool) {
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if ts, ok1 := parseTimeValue(val); ok1 {
				return ts, true
			}
		}
	}
	return time.Time{}, false
}

func (m *Manager) markRefreshPending(loop *authAutoRefreshLoop, id string, registrationEpoch uint64, now time.Time) *authRefreshJob {
	m.mu.Lock()
	auth := m.auths[id]
	if auth == nil || auth.RegistrationEpoch != registrationEpoch || hasUnauthorizedAuthFailure(auth) || hasDisabledInvalidGrantFailure(auth) || hasClaudeAccountOnHoldDisabled(auth) {
		m.mu.Unlock()
		return nil
	}
	if m.refreshJobs[id] != nil || (!auth.NextRefreshAfter.IsZero() && now.Before(auth.NextRefreshAfter)) {
		m.mu.Unlock()
		return nil
	}
	job := &authRefreshJob{
		id:                id,
		registrationEpoch: registrationEpoch,
		pendingUntil:      now.Add(refreshPendingBackoff),
		loop:              loop,
	}
	if m.refreshJobs == nil {
		m.refreshJobs = make(map[string]*authRefreshJob)
	}
	m.refreshJobs[id] = job
	auth.NextRefreshAfter = job.pendingUntil
	auth.Generation++
	auth.UpdatedAt = now
	m.mu.Unlock()

	m.queueRefreshReschedule(id)
	return job
}

type autoRefreshPersistDoneKey struct{}

func withAutoRefreshPersistDone(ctx context.Context, fn func()) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, autoRefreshPersistDoneKey{}, fn)
}

func detachAutoRefreshPersistDone(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		return context.Background(), nil
	}
	fn, _ := ctx.Value(autoRefreshPersistDoneKey{}).(func())
	if fn == nil {
		return ctx, nil
	}
	return context.WithValue(ctx, autoRefreshPersistDoneKey{}, (func())(nil)), fn
}

func (m *Manager) beginRefreshJob(ctx context.Context, job *authRefreshJob) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[job.id]
	if ctx.Err() != nil || m.refreshJobs[job.id] != job || auth == nil || auth.RegistrationEpoch != job.registrationEpoch {
		return false
	}
	job.running = true
	return true
}

func (m *Manager) beginAutoRefreshJob(ctx context.Context, job *authRefreshJob) (func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[job.id]
	if ctx.Err() != nil || m.refreshJobs[job.id] != job || auth == nil || auth.RegistrationEpoch != job.registrationEpoch {
		return nil, false
	}
	job.running = true
	m.autoRefreshInFlight++
	if m.autoRefreshIdleCh == nil {
		m.autoRefreshIdleCh = make(chan struct{})
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			m.finishAutoRefreshInFlight()
		})
	}
	return release, true
}

func (m *Manager) finishAutoRefreshInFlight() {
	m.mu.Lock()
	if m.autoRefreshInFlight > 0 {
		m.autoRefreshInFlight--
	}
	if m.autoRefreshInFlight == 0 && m.autoRefreshIdleCh != nil {
		close(m.autoRefreshIdleCh)
		m.autoRefreshIdleCh = nil
	}
	m.mu.Unlock()
}

func (m *Manager) finishRefreshJob(job *authRefreshJob, retryAt time.Time, queuedOnly bool) {
	m.mu.Lock()
	if m.refreshJobs[job.id] != job || (queuedOnly && job.running) {
		m.mu.Unlock()
		return
	}
	delete(m.refreshJobs, job.id)
	if auth := m.auths[job.id]; auth != nil && auth.RegistrationEpoch == job.registrationEpoch && auth.NextRefreshAfter.Equal(job.pendingUntil) {
		// Clear only this job's pending marker, preserving newer refresh outcomes.
		auth.NextRefreshAfter = retryAt
		auth.Generation++
		auth.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
	// Notify the current loop, which may differ from the job's original loop.
	m.queueRefreshReschedule(job.id)
}

type authRefreshLock struct {
	gate    chan struct{}
	waiters atomic.Int32
}

// lockRefreshContext acquires the per-credential refresh lock while honoring ctx cancellation
// whenever lock acquisition would block behind another holder.
func (m *Manager) lockRefreshContext(ctx context.Context, id string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lockValue, _ := m.refreshLocks.LoadOrStore(id, &authRefreshLock{gate: make(chan struct{}, 1)})
	lock, ok := lockValue.(*authRefreshLock)
	if !ok || lock == nil || lock.gate == nil {
		lock = &authRefreshLock{gate: make(chan struct{}, 1)}
		m.refreshLocks.Store(id, lock)
	}
	select {
	case lock.gate <- struct{}{}:
	default:
		lock.waiters.Add(1)
		select {
		case lock.gate <- struct{}{}:
			lock.waiters.Add(-1)
			if errCtx := ctx.Err(); errCtx != nil {
				<-lock.gate
				return nil, errCtx
			}
		case <-ctx.Done():
			lock.waiters.Add(-1)
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-lock.gate
		})
	}, nil
}

func authOuterAccessToken(auth *Auth) string {
	if token := authMetadataString(auth, "access_token"); token != "" {
		return token
	}
	return authMetadataString(auth, "accessToken")
}

func authAccessToken(auth *Auth) string {
	if IsCodexUseSIWC(auth) {
		return authSIWCTokenField(auth, "access_token")
	}
	return authOuterAccessToken(auth)
}

func authRefreshToken(auth *Auth) string {
	if token := authMetadataString(auth, "refresh_token"); token != "" {
		return token
	}
	return authMetadataString(auth, "refreshToken")
}

func authHasRefreshCredential(auth *Auth) bool {
	if authMetadataString(auth, "refresh_token") != "" {
		return true
	}
	if authMetadataString(auth, "refreshToken") != "" {
		return true
	}
	if _, hasSIWC, _ := CodexSIWCNeedsRefresh(auth, time.Now()); hasSIWC {
		return true
	}
	// Meta exchanges its device token for a replacement API key after a 401.
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "meta") &&
		(authMetadataString(auth, "dca_token") != "" || strings.TrimSpace(auth.Attributes["dca_token"]) != "")
}

// CredentialsChanged reports whether authentication credentials (tokens or API keys)
// differ between two Auth records.
func CredentialsChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	if authAccessToken(existing) != authAccessToken(incoming) || authOuterAccessToken(existing) != authOuterAccessToken(incoming) {
		return true
	}
	if authRefreshToken(existing) != authRefreshToken(incoming) {
		return true
	}
	existingIDToken := authMetadataString(existing, "id_token")
	if existingIDToken == "" {
		existingIDToken = authMetadataString(existing, "idToken")
	}
	incomingIDToken := authMetadataString(incoming, "id_token")
	if incomingIDToken == "" {
		incomingIDToken = authMetadataString(incoming, "idToken")
	}
	if existingIDToken != incomingIDToken {
		return true
	}
	existingKey := ""
	if existing.Attributes != nil {
		existingKey = existing.Attributes[AttributeAPIKey]
	}
	if existingKey == "" {
		existingKey = authMetadataString(existing, "api_key")
	}
	incomingKey := ""
	if incoming.Attributes != nil {
		incomingKey = incoming.Attributes[AttributeAPIKey]
	}
	if incomingKey == "" {
		incomingKey = authMetadataString(incoming, "api_key")
	}
	if existingKey != incomingKey {
		return true
	}
	if authSIWCTokenField(existing, "access_token") != authSIWCTokenField(incoming, "access_token") ||
		authSIWCTokenField(existing, "refresh_token") != authSIWCTokenField(incoming, "refresh_token") ||
		authSIWCTokenField(existing, "id_token") != authSIWCTokenField(incoming, "id_token") ||
		authSIWCTokenField(existing, "client_id") != authSIWCTokenField(incoming, "client_id") {
		return true
	}
	existingUseSIWC, existingHasUseSIWC := parseBoolAny(existing.Metadata["use_siwc"])
	incomingUseSIWC, incomingHasUseSIWC := parseBoolAny(incoming.Metadata["use_siwc"])
	if existingHasUseSIWC != incomingHasUseSIWC || existingUseSIWC != incomingUseSIWC {
		return true
	}
	return false
}

func authSIWCTokenField(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	siwcMap, ok := auth.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return ""
	}
	val, _ := siwcMap[key].(string)
	return strings.TrimSpace(val)
}

func effectiveRejectedSIWCToken(a *Auth) string {
	if a == nil {
		return ""
	}
	siwcTok := authSIWCTokenField(a, "access_token")
	if siwcTok == "" {
		return ""
	}
	if a.RejectedSIWCAccessToken != "" && a.RejectedSIWCAccessToken == siwcTok {
		return siwcTok
	}
	if a.RejectedAccessToken != "" && a.RejectedAccessToken == siwcTok {
		return siwcTok
	}
	return ""
}

func shouldPreserveRejectedSIWCAccessToken(existing, updated *Auth) (string, bool) {
	rejectedSIWC := effectiveRejectedSIWCToken(existing)
	if rejectedSIWC == "" || updated == nil {
		return "", false
	}
	if authSIWCTokenField(updated, "access_token") == rejectedSIWC {
		return rejectedSIWC, true
	}
	return "", false
}

func applyPreservedRejectedTokens(existing, updated *Auth, isRefresh bool) {
	if updated == nil {
		return
	}
	if rejectedSIWC, ok := shouldPreserveRejectedSIWCAccessToken(existing, updated); ok {
		updated.RejectedSIWCAccessToken = rejectedSIWC
	} else {
		updated.RejectedSIWCAccessToken = ""
	}
	if shouldPreserveRejectedAccessToken(existing, updated, isRefresh) {
		updated.RejectedAccessToken = existing.RejectedAccessToken
	} else if IsCodexUseSIWC(updated) && updated.RejectedSIWCAccessToken != "" {
		updated.RejectedAccessToken = updated.RejectedSIWCAccessToken
	} else {
		updated.RejectedAccessToken = ""
	}
}

func recordRejectedTokenOnAuth(auth *Auth, failedToken string) bool {
	if auth == nil {
		return false
	}
	failedToken = strings.TrimSpace(failedToken)
	if failedToken == "" {
		return false
	}
	changed := false
	if siwcTok := authSIWCTokenField(auth, "access_token"); siwcTok != "" && siwcTok == failedToken {
		if auth.RejectedSIWCAccessToken != failedToken {
			auth.RejectedSIWCAccessToken = failedToken
			changed = true
		}
	}
	if authAccessToken(auth) == failedToken && auth.RejectedAccessToken != failedToken {
		auth.RejectedAccessToken = failedToken
		changed = true
	}
	return changed
}

func shouldPreserveRejectedAccessToken(existing, updated *Auth, isRefresh bool) bool {
	if existing == nil || updated == nil {
		return false
	}
	rejected := strings.TrimSpace(existing.RejectedAccessToken)
	if rejected == "" {
		return false
	}
	existingSIWC := authSIWCTokenField(existing, "access_token")
	if existingSIWC != "" && existingSIWC == rejected {
		return authSIWCTokenField(updated, "access_token") == rejected
	}
	existingOuter := authOuterAccessToken(existing)
	if existingOuter != "" && existingOuter == rejected {
		if authOuterAccessToken(updated) != rejected {
			return false
		}
		if !isRefresh {
			return true
		}
		if updated.CodexRefreshPatch != nil {
			return !updated.CodexRefreshPatch.RefreshedOuter()
		}
		return false
	}
	return false
}

// ClearUnauthorizedModelStates resets model states whose last error was an unauthorized failure.
func ClearUnauthorizedModelStates(auth *Auth, now time.Time) []string {
	return clearUnauthorizedModelStates(auth, now)
}

func clearUnauthorizedModelStates(auth *Auth, now time.Time) []string {
	if auth == nil || len(auth.ModelStates) == 0 {
		return nil
	}
	var resumed []string
	anyChanged := false
	for model, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		isUnauth := false
		if state.LastError != nil {
			if state.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(state.LastError.Code, "unauthorized") || isUnauthorizedError(state.LastError) || isInvalidGrantResultError(state.LastError) {
				isUnauth = true
			}
		}
		if !isUnauth && (strings.Contains(strings.ToLower(state.StatusMessage), "unauthorized") || isInvalidGrantErrorMessage(state.StatusMessage)) {
			isUnauth = true
		}
		if !isUnauth {
			continue
		}
		anyChanged = true
		if state.Quota.Exceeded && (state.Quota.NextRecoverAt.IsZero() || state.Quota.NextRecoverAt.After(now)) {
			state.LastError = nil
			if strings.Contains(strings.ToLower(state.StatusMessage), "unauthorized") || isInvalidGrantErrorMessage(state.StatusMessage) {
				state.StatusMessage = state.Quota.Reason
			}
			state.UpdatedAt = now
			continue
		}
		resetModelState(state, now)
		resumed = append(resumed, model)
	}
	if anyChanged {
		updateAggregatedAvailability(auth, now)
	}
	return resumed
}

// tryRefreshAfterUnauthorized refreshes local OAuth credentials once after a
// 401 so the current auth can be retried before fallback/suspend.
func (m *Manager) tryRefreshAfterUnauthorized(ctx context.Context, auth *Auth, execErr error, alreadyTried bool) (*Auth, bool) {
	if m == nil || auth == nil || execErr == nil {
		return auth, false
	}
	// Request-scoped failures describe this request, not stale credentials.
	// Refreshing would turn a direct error response into an implicit retry.
	if isRequestScopedError(execErr) || !isUnauthorizedError(execErr) {
		return auth, false
	}
	// A 401 matched by a configured request-scoped rule is the rule's to handle: no rejection, no refresh.
	if _, ruleMatched := matchRequestScopedErrorAction(auth, execErr, m.runtimeConfigSnapshot()); ruleMatched {
		return auth, false
	}
	failedToken := authAccessToken(auth)
	if failedToken != "" {
		m.markRejectedAccessToken(auth.ID, failedToken)
	}
	if alreadyTried || !authHasRefreshCredential(auth) || hasUnauthorizedAuthFailure(auth) {
		return auth, false
	}
	log.Debugf("unauthorized response for %s (%s), refreshing credentials before fallback", auth.Provider, auth.ID)
	refreshed, errRefresh := m.refreshAuthForRequest(ctx, auth.ID, failedToken)
	if errRefresh != nil || refreshed == nil {
		log.Debugf("credential refresh before fallback failed for %s (%s): %v", auth.Provider, auth.ID, errRefresh)
		return auth, false
	}
	if failedToken != "" && authAccessToken(refreshed) == failedToken && refreshed.RejectedAccessToken == failedToken {
		return auth, false
	}
	return refreshed, true
}

func invalidGrantBackoffDuration(failures int) time.Duration {
	if failures <= 1 {
		return invalidGrantBackoffBase
	}
	shift := failures - 1
	if shift > 10 {
		shift = 10
	}
	backoff := invalidGrantBackoffBase * time.Duration(1<<shift)
	if backoff > invalidGrantBackoffMax {
		return invalidGrantBackoffMax
	}
	return backoff
}

func (m *Manager) refreshAuth(ctx context.Context, id string) {
	_, _ = m.refreshAuthForRequest(ctx, id, "")
}

// refreshAuthForRequest performs a synchronous credential refresh for the given auth.
// failedAccessToken lets concurrent callers reuse a refresh that already replaced the
// access token that produced the unauthorized response.
func (m *Manager) refreshAuthForRequest(ctx context.Context, id, failedAccessToken string) (*Auth, error) {
	return m.refreshAuthForRequestAtEpoch(ctx, id, failedAccessToken, 0)
}

type forceRefreshContextKey struct{}

// WithForceRefresh marks ctx as an explicit forced credential refresh.
func WithForceRefresh(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, forceRefreshContextKey{}, true)
}

// IsForceRefreshContext reports whether ctx carries an explicit forced credential refresh marker.
func IsForceRefreshContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, ok := ctx.Value(forceRefreshContextKey{}).(bool)
	return ok && v
}

func withForceRefresh(ctx context.Context) context.Context {
	return WithForceRefresh(ctx)
}

func isForceRefreshContext(ctx context.Context) bool {
	return IsForceRefreshContext(ctx)
}

func (m *Manager) markRejectedAccessToken(id, failedAccessToken string) {
	if m == nil || id == "" || failedAccessToken == "" {
		return
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	var schedulerSnapshot *Auth
	m.mu.Lock()
	if current := m.auths[id]; current != nil && recordRejectedTokenOnAuth(current, failedAccessToken) {
		current.Generation++
		current.UpdatedAt = time.Now()
		m.auths[id] = current
		if m.scheduler != nil {
			schedulerSnapshot = current.Clone()
		}
	}
	m.mu.Unlock()
	if schedulerSnapshot != nil {
		m.scheduler.upsertAuth(schedulerSnapshot)
	}
}

func (m *Manager) refreshAuthForRequestAtEpoch(ctx context.Context, id, failedAccessToken string, registrationEpoch uint64) (*Auth, error) {
	if m == nil {
		return nil, errors.New("auth manager is nil")
	}
	var onPersistDone func()
	ctx, onPersistDone = detachAutoRefreshPersistDone(ctx)
	forceRefresh := isForceRefreshContext(ctx)
	ctx = cliproxyexecutor.WithoutRequestProxyURL(ctx)
	if ctx == nil {
		ctx = context.Background()
	}
	if forceRefresh {
		ctx = withForceRefresh(ctx)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("auth id is empty")
	}
	if failedAccessToken != "" {
		m.markRejectedAccessToken(id, failedAccessToken)
	}

	releaseRefresh, errLock := m.lockRefreshContext(ctx, id)
	if errLock != nil {
		return nil, errLock
	}
	defer releaseRefresh()

	m.mu.RLock()
	auth := m.auths[id].Clone()
	var exec ProviderExecutor
	if auth != nil {
		// Use the same effective provider key as request execution so OpenAI-compat
		// auths registered under namespaced keys still resolve for refresh.
		exec, _ = m.executorLocked(executorKeyFromAuth(auth))
	}
	m.mu.RUnlock()
	if auth == nil || exec == nil {
		return nil, errors.New("auth or executor not found")
	}
	if registrationEpoch != 0 && auth.RegistrationEpoch != registrationEpoch {
		return nil, errors.New("auth registration changed before refresh")
	}
	if hasDisabledInvalidGrantFailure(auth) && !forceRefresh {
		return nil, errors.New("auth is disabled with invalid grant")
	}
	if hasClaudeAccountOnHoldDisabled(auth) && !forceRefresh {
		return nil, errors.New("auth is disabled due to account_on_hold")
	}
	if hasUnauthorizedAuthFailure(auth) && !forceRefresh {
		return nil, errors.New("auth is unauthorized")
	}

	// Another request may already have refreshed this credential.
	if failedAccessToken != "" {
		if currentToken := authAccessToken(auth); currentToken != "" && currentToken != failedAccessToken {
			return auth.Clone(), nil
		}
	}

	base := auth.Clone()
	updated, err := exec.Refresh(ctx, base.Clone())
	now := time.Now()
	refreshDeferred := errors.Is(err, baseauth.ErrRefreshDeferred)
	if err != nil && (errors.Is(err, context.Canceled) || refreshDeferred) {
		log.Debugf("refresh canceled for %s, %s", auth.Provider, auth.ID)
		backoff := time.Second
		if refreshDeferred {
			backoff = refreshCheckInterval
		}
		retryAfter := now.Add(backoff)
		var schedulerSnapshot *Auth
		m.mu.Lock()
		if current := m.auths[id]; current != nil {
			// A pending auto-refresh job marker is cleared when the job finishes;
			// replace it so a deferral never collapses into a tight retry loop.
			pendingJob := m.refreshJobs[id]
			isJobPending := pendingJob != nil && current.NextRefreshAfter.Equal(pendingJob.pendingUntil)
			if isJobPending || current.NextRefreshAfter.IsZero() || current.NextRefreshAfter.Before(retryAfter) {
				current.NextRefreshAfter = retryAfter
			}
			m.auths[id] = current
			if m.scheduler != nil {
				schedulerSnapshot = current.Clone()
			}
		}
		m.mu.Unlock()
		if schedulerSnapshot != nil {
			m.scheduler.upsertAuth(schedulerSnapshot)
		}
		m.queueRefreshReschedule(id)
		return nil, err
	}
	log.Debugf("refreshed %s, %s, %v", auth.Provider, auth.ID, err)
	if err != nil {
		unauthorized := isUnauthorizedError(err)
		invalidGrant := isInvalidGrantError(err)
		shouldReschedule := false
		isDisabled := false
		shouldUnschedule := false
		accountOnHold := false
		var schedulerSnapshot *Auth
		m.mu.Lock()
		if current := m.auths[id]; current != nil {
			if base != nil && current.RegistrationEpoch != base.RegistrationEpoch {
				m.mu.Unlock()
				return nil, err
			}
			accountOnHold = isClaudeAccountOnHoldRefreshError(current, err)
			// An account hold disables the credential even when it was already
			// marked terminally unauthorized; never let those paths bypass it.
			if hasUnauthorizedAuthFailure(current) && !forceRefresh && !accountOnHold {
				m.mu.Unlock()
				return nil, err
			}
			wasTerminalUnauthorized := hasUnauthorizedAuthFailure(current) && !accountOnHold
			if wasTerminalUnauthorized {
				current.Generation++
				current.UpdatedAt = now
				current.Unavailable = true
				current.Status = StatusError
				current.NextRefreshAfter = time.Time{}
				current.NextRetryAfter = time.Time{}
				if isUnauthorizedError(err) || isInvalidGrantError(err) {
					current.LastError = &Error{Code: "unauthorized", Message: err.Error(), HTTPStatus: http.StatusUnauthorized}
					current.StatusMessage = "unauthorized (refresh token invalid)"
				}
				m.auths[id] = current
				if m.scheduler != nil {
					schedulerSnapshot = current.Clone()
				}
				m.mu.Unlock()
				if schedulerSnapshot != nil {
					m.scheduler.upsertAuth(schedulerSnapshot)
				}
				m.queueRefreshUnschedule(id)
				return nil, err
			}
			current.Generation++
			current.UpdatedAt = now
			current.LastError = refreshErrorFromError(err)

			isDisabled = current.Disabled || current.Status == StatusDisabled
			hasValidAccessToken := current.HasValidAccessToken(now)
			// failedAccessToken is set only when upstream rejected this exact access
			// token. Its expiry time no longer proves it is usable.
			accessTokenRejected := failedAccessToken != "" && authAccessToken(current) == failedAccessToken
			if accountOnHold {
				// Anthropic put the account on hold: refreshing again cannot recover
				// it, so disable the credential durably instead of retrying forever.
				current.LastError = &Error{Code: claudeAccountOnHoldCode, Message: current.LastError.Message, HTTPStatus: http.StatusBadRequest}
				current.StatusMessage = claudeAccountOnHoldCode
				current.Status = StatusDisabled
				current.Disabled = true
				current.Unavailable = true
				current.NextRefreshAfter = time.Time{}
				current.NextRetryAfter = time.Time{}
				current.RefreshFailures = 0
				persistClaudeAccountOnHoldMetadata(current)
				shouldUnschedule = true
				log.Warnf("credential refresh failed for %s (%s): account_on_hold; disabling restricted credential", current.Provider, current.ID)
			} else if isDisabled && invalidGrant {
				current.Unavailable = true
				current.Status = StatusDisabled
				current.NextRefreshAfter = time.Time{}
				current.RefreshFailures = 0
				current.StatusMessage = "disabled (invalid grant)"
				shouldUnschedule = true
			} else if isDisabled {
				current.Unavailable = true
				current.Status = StatusDisabled
				current.NextRefreshAfter = now.Add(refreshFailureBackoff)
				if current.StatusMessage == "" {
					current.StatusMessage = "disabled"
				}
				shouldReschedule = true
			} else if accessTokenRejected && invalidGrant {
				// Neither token can recover without a new login. Stop selecting the
				// credential until its tokens change instead of retrying it after
				// every cooldown and returning the same 401 to clients.
				current.Unavailable = true
				current.Status = StatusError
				current.NextRefreshAfter = time.Time{}
				current.NextRetryAfter = time.Time{}
				current.RefreshFailures = 0
				current.LastError = &Error{Code: "unauthorized", Message: err.Error(), HTTPStatus: http.StatusUnauthorized}
				current.StatusMessage = "unauthorized (refresh token invalid)"
				shouldUnschedule = true
			} else if !hasValidAccessToken || accessTokenRejected {
				current.Unavailable = true
				current.Status = StatusError
				if unauthorized {
					current.NextRefreshAfter = time.Time{}
					current.NextRetryAfter = time.Time{}
					current.RefreshFailures = 0
					current.StatusMessage = "unauthorized"
				} else if invalidGrant {
					current.RefreshFailures++
					current.NextRefreshAfter = now.Add(invalidGrantBackoffDuration(current.RefreshFailures))
					current.StatusMessage = "invalid grant (retrying)"
					shouldReschedule = true
				} else {
					current.RefreshFailures = 0
					current.NextRefreshAfter = now.Add(refreshFailureBackoff)
					current.StatusMessage = "token expired"
					shouldReschedule = true
				}
			} else {
				// Access token remains valid. Preserve current in-flight/cooldown status without overwrite.
				nextRetry := now.Add(refreshFailureBackoff)
				if invalidGrant {
					current.RefreshFailures++
					nextRetry = now.Add(invalidGrantBackoffDuration(current.RefreshFailures))
				} else {
					current.RefreshFailures = 0
				}
				if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && nextRetry.After(exp) {
					nextRetry = exp
				}
				current.NextRefreshAfter = nextRetry
				shouldReschedule = true

				if !current.Unavailable {
					log.Warnf("credential refresh failed for %s (%s): %s; retaining active credential as access token is unexpired", current.Provider, current.ID, safeErrorDiagnosticForLog(err, CredentialSecrets(current)...))
				}
			}
			m.auths[id] = current
			if m.scheduler != nil {
				schedulerSnapshot = current.Clone()
			}
		}
		m.mu.Unlock()
		if schedulerSnapshot != nil {
			m.scheduler.upsertAuth(schedulerSnapshot)
		}
		if accountOnHold {
			m.persistRefreshedClaudeAccountOnHold(ctx, id, base)
			m.applyDisabledModelProjections(id)
			m.invalidateSessionAffinity(id)
		}
		if shouldReschedule {
			m.queueRefreshReschedule(id)
		} else if shouldUnschedule {
			m.queueRefreshUnschedule(id)
		}
		return nil, err
	}
	if updated == nil {
		updated = base.Clone()
	}
	// Preserve runtime created by the executor during Refresh.
	// If executor didn't set one, fall back to the previous runtime.
	if updated.Runtime == nil {
		updated.Runtime = auth.Runtime
	}
	updated.LastRefreshedAt = now
	updated.NextRefreshAfter = time.Time{}
	applyPreservedRejectedTokens(auth, updated, true)
	if updated.RejectedAccessToken == "" || authAccessToken(updated) != updated.RejectedAccessToken {
		updated.LastError = nil
		updated.StatusMessage = ""
		updated.Unavailable = false
		updated.RefreshFailures = 0
		if updated.Status == StatusError || updated.Status == "" {
			updated.Status = StatusActive
		}
		_ = clearUnauthorizedModelStates(updated, now)
	}
	updated.UpdatedAt = now
	if m.shouldRefresh(updated, now) {
		updated.NextRefreshAfter = now.Add(refreshIneffectiveBackoff)
	}
	// A successful refresh may have rotated upstream tokens after cancellation.
	// Commit its result with context values intact; keep epoch checks and save ordering.
	commitCtx := context.WithoutCancel(ctx)
	if onPersistDone != nil {
		commitCtx = withAutoRefreshPersistDone(commitCtx, onPersistDone)
	}
	saved, errUpdate := m.UpdateRefreshedAuth(commitCtx, base, updated)
	if errUpdate != nil {
		// Warn, not debug: a restart after a lost persist fails with invalid_grant.
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("persist refreshed auth %s (%s) failed: %v", auth.Provider, auth.ID, errUpdate)
		return nil, errUpdate
	}
	if saved == nil {
		return nil, fmt.Errorf("auth %s not found", id)
	}
	targetAuth := saved
	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(id)
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(targetAuth, sm.ID, now))
	}
	if targetAuth != nil && len(projections) > 0 {
		registry.GetGlobalRegistry().ApplyClientModelProjections(id, regEpoch, targetAuth.Generation, projections)
	}
	return saved.Clone(), nil
}

// ForceRefreshAuth triggers an immediate synchronous refresh for the credential.
func (m *Manager) ForceRefreshAuth(ctx context.Context, id string) (*Auth, error) {
	if m == nil {
		return nil, errors.New("auth manager is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("auth id is empty")
	}
	return m.refreshAuthForRequest(withForceRefresh(ctx), id, "")
}

func (m *Manager) refreshWorkers() int {
	workers := refreshMaxConcurrency
	if m != nil {
		if cfg, ok := m.runtimeConfig.Load().(*internalconfig.Config); ok && cfg != nil && cfg.AuthAutoRefreshWorkers > 0 {
			workers = cfg.AuthAutoRefreshWorkers
		}
	}
	return workers
}

// ForceRefreshResult records the outcome of a forced refresh for one credential.
type ForceRefreshResult struct {
	ID      string `json:"id"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// ForceRefreshAll triggers an immediate refresh for all credentials that have refresh tokens or custom refresh evaluators.
func (m *Manager) ForceRefreshAll(ctx context.Context) []ForceRefreshResult {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	ids := make([]string, 0, len(m.auths))
	for id, auth := range m.auths {
		if auth != nil && !auth.Disabled && auth.Status != StatusDisabled && (authHasRefreshCredential(auth) || auth.Runtime != nil) {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()

	results := make([]ForceRefreshResult, len(ids))
	if len(ids) == 0 {
		return results
	}

	workers := m.refreshWorkers()
	if workers <= 0 {
		workers = 1
	}
	if workers > len(ids) {
		workers = len(ids)
	}

	type refreshJob struct {
		index  int
		authID string
	}

	jobCh := make(chan refreshJob, len(ids))
	for i, id := range ids {
		jobCh <- refreshJob{index: i, authID: id}
	}
	close(jobCh)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if errCtx := ctx.Err(); errCtx != nil {
					results[job.index] = ForceRefreshResult{
						ID:      job.authID,
						Success: false,
						Error:   errCtx.Error(),
					}
					continue
				}

				_, err := m.ForceRefreshAuth(ctx, job.authID)
				res := ForceRefreshResult{ID: job.authID, Success: err == nil}
				if err != nil {
					res.Error = err.Error()
				}
				results[job.index] = res
			}
		}()
	}
	wg.Wait()
	return results
}
