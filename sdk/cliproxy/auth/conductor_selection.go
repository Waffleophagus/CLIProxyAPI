package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func isBuiltInSelector(selector Selector) bool {
	switch selector.(type) {
	case *RoundRobinSelector, *WeightedRoundRobinSelector, *FillFirstSelector:
		return true
	default:
		return false
	}
}

type requiredAuthKindContextKey struct{}
type credentialPolicyContextKey struct{}

type authSelectionEligibility struct {
	requiredKind     string
	credentialPolicy string
	disallowFreeAuth bool
}

func withRequiredAuthKind(ctx context.Context, requiredKind string) context.Context {
	return context.WithValue(ctx, requiredAuthKindContextKey{}, requiredKind)
}

func withCredentialPolicy(ctx context.Context, policy string) context.Context {
	return context.WithValue(ctx, credentialPolicyContextKey{}, policy)
}

func authSelectionEligibilityForRequest(ctx context.Context, opts cliproxyexecutor.Options) authSelectionEligibility {
	eligibility := authSelectionEligibility{disallowFreeAuth: disallowFreeAuthFromMetadata(opts.Metadata)}
	if ctx != nil {
		eligibility.requiredKind, _ = ctx.Value(requiredAuthKindContextKey{}).(string)
		eligibility.credentialPolicy, _ = ctx.Value(credentialPolicyContextKey{}).(string)
	}
	return eligibility
}

func (e authSelectionEligibility) allows(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if e.requiredKind != "" && auth.AuthKind() != e.requiredKind {
		return false
	}
	if e.credentialPolicy != "" && !credentialPolicyAllows(e.credentialPolicy, auth) {
		return false
	}
	return !e.disallowFreeAuth || !isFreeCodexAuth(auth)
}

func (m *Manager) syncSchedulerFromSnapshot(auths []*Auth) {
	if m == nil || m.scheduler == nil {
		return
	}
	m.scheduler.rebuild(auths)
}

func (m *Manager) currentVersion() uint64 {
	if m == nil {
		return 0
	}
	return m.structuralEpoch.Load() + registry.GetGlobalRegistry().RegistrationEpoch()
}

func (m *Manager) syncScheduler() {
	if m == nil || m.scheduler == nil {
		return
	}
	currentVer := m.currentVersion()
	if currentVer == m.syncedVersion.Load() {
		return
	}
	m.checkAndSyncScheduler()
}

func (m *Manager) snapshotAuths() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Auth, 0, len(m.auths))
	for _, a := range m.auths {
		out = append(out, a.Clone())
	}
	return out
}

// RefreshSchedulerEntry re-upserts a single auth into the scheduler so that its
// supportedModelSet is rebuilt from the current global model registry state.
// This must be called after models have been registered for a newly added auth,
// because the initial scheduler.upsertAuth during Register/Update runs before
// registerModelsForAuth and therefore snapshots an empty model set.
func (m *Manager) RefreshSchedulerEntry(authID string) {
	if m == nil || m.scheduler == nil || authID == "" {
		return
	}
	m.mu.RLock()
	auth, ok := m.auths[authID]
	if !ok || auth == nil {
		m.mu.RUnlock()
		return
	}
	snapshot := auth.Clone()
	m.mu.RUnlock()
	m.structuralEpoch.Add(1)
	m.scheduler.upsertAuth(snapshot)
}

// RefreshSchedulerAll rebuilds scheduler entries for every known auth.
func (m *Manager) RefreshSchedulerAll() {
	if m == nil {
		return
	}
	m.mu.RLock()
	ids := make([]string, 0, len(m.auths))
	for id := range m.auths {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	for _, id := range ids {
		m.RefreshSchedulerEntry(id)
	}
}

func isAuthDisabled(auth *Auth) bool {
	return auth == nil || auth.Disabled || auth.Status == StatusDisabled
}

func reconcileAggregatedAuthState(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	wasDisabled := isAuthDisabled(auth)
	wasUnavailable := auth.Unavailable
	updateAggregatedAvailability(auth, now)
	if wasDisabled {
		auth.Unavailable = wasUnavailable
		return
	}
	if !auth.Unavailable && !hasModelError(auth, now) && !hasUnauthorizedAuthFailure(auth) {
		auth.LastError = nil
		auth.StatusMessage = ""
		auth.Status = StatusActive
	}
}

// ReconcileRegistryModelStates aligns per-model runtime state with the current
// registry snapshot for one auth.
//
// Active cooldown and quota states for supported models (including models
// reachable via alias routes) are preserved, while stale/expired errors on
// supported models are reset. ModelStates for models that are no longer
// reachable either directly or via alias routes are pruned entirely so
// renamed/removed models cannot keep auth-level status stale.
func (m *Manager) ReconcileRegistryModelStates(ctx context.Context, authID string) {
	if m == nil || authID == "" {
		return
	}

	globalReg := registry.GetGlobalRegistry()
	var (
		snapshot             *Auth
		supportedModels      []*registry.ModelInfo
		regEpoch             uint64
		now                  time.Time
		cooldownStateChanged bool
	)

	releaseMutation := m.lockAuthMutation(authID)
	defer releaseMutation()
	m.mu.Lock()
	auth, ok := m.auths[authID]
	if ok && auth != nil {
		now = time.Now()
		trackCooldownState := m.cooldownStore != nil
		var cooldownRecordsBefore []CooldownStateRecord
		if trackCooldownState {
			cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
		}

		for retry := 0; retry < 10; retry++ {
			supportedModels, regEpoch = globalReg.GetModelsAndEpochForClient(authID)
			candidateAuth := &Auth{
				ID:          auth.ID,
				Prefix:      auth.Prefix,
				Provider:    auth.Provider,
				Attributes:  auth.Attributes,
				Metadata:    auth.Metadata,
				ModelStates: cloneModelStates(auth.ModelStates),
			}
			candidateChanged := m.migrateAuthAliasModelStatesLocked(candidateAuth, supportedModels, now, true)

			supported := make(map[string]struct{}, len(supportedModels))
			if len(supportedModels) > 0 {
				authoritativeTargets, _ := m.buildAliasMigrationMapsLocked(candidateAuth, supportedModels, true)
				for targetLookup := range authoritativeTargets {
					if targetLookup != "" {
						supported[targetLookup] = struct{}{}
					}
				}
			}
			for _, model := range supportedModels {
				if model == nil || strings.TrimSpace(model.ID) == "" {
					continue
				}
				stateKey := m.selectionModelKeyForAuth(auth, model.ID)
				if stateKey == "" {
					stateKey = canonicalModelKey(model.ID)
				}
				if lookupKey := canonicalModelLookupKey(stateKey); lookupKey != "" {
					supported[lookupKey] = struct{}{}
				}
			}

			for modelKey, state := range candidateAuth.ModelStates {
				lookupKey := canonicalModelLookupKey(modelKey)
				if lookupKey == "" {
					lookupKey = strings.ToLower(strings.TrimSpace(modelKey))
				}
				if _, isSupported := supported[lookupKey]; !isSupported {
					// Drop state for models that disappeared from the current registry
					// snapshot and are not reachable via any alias route.
					delete(candidateAuth.ModelStates, modelKey)
					candidateChanged = true
					continue
				}
				if state == nil {
					continue
				}
				if modelStateIsClean(state) {
					continue
				}
				if isModelStateActiveCooldown(state, now) {
					continue
				}
				clonedState := state.Clone()
				resetModelState(clonedState, now)
				candidateAuth.ModelStates[modelKey] = clonedState
				candidateChanged = true
			}
			if len(candidateAuth.ModelStates) == 0 {
				candidateAuth.ModelStates = nil
			}

			if globalReg.ClientRegistrationEpoch(authID) == regEpoch {
				auth.ModelStates = candidateAuth.ModelStates
				if candidateChanged {
					reconcileAggregatedAuthState(auth, now)
					auth.Generation++
					auth.UpdatedAt = now
					if errPersist := m.persistLocked(context.Background(), auth); errPersist != nil {
						logEntryWithRequestID(ctx).WithField("auth_id", auth.ID).Warnf("failed to persist auth changes during model state reconciliation: %v", errPersist)
					}
				}
				if trackCooldownState {
					cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
					cooldownStateChanged = candidateChanged || !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter)
				}
				snapshot = auth.Clone()
				break
			}
		}
	}
	m.mu.Unlock()
	releaseMutation()

	if snapshot == nil {
		return
	}

	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	globalReg.ApplyClientModelProjections(authID, regEpoch, snapshot.Generation, projections)

	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
}

func compactModelSpellingKey(model string) string {
	key := canonicalModelLookupKey(model)
	if key == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		ch := key[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func isSameUnderlyingModelSpelling(a, b string) bool {
	ca := compactModelSpellingKey(a)
	cb := compactModelSpellingKey(b)
	if ca == "" || cb == "" {
		return false
	}
	return ca == cb || strings.HasPrefix(ca, cb) || strings.HasPrefix(cb, ca)
}

func (m *Manager) buildAliasMigrationMapsLocked(auth *Auth, supportedModels []*registry.ModelInfo, fromExplicitReconcile bool) (map[string]string, map[string]string) {
	if m == nil || auth == nil {
		return nil, nil
	}
	if !fromExplicitReconcile && len(supportedModels) == 0 && auth.ID != "" {
		supportedModels = registry.GetGlobalRegistry().GetModelsForClient(auth.ID)
	}

	allRegistered := make(map[string]struct{}, len(supportedModels))
	nativeRegistered := make(map[string]struct{}, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		key := canonicalModelLookupKey(sm.ID)
		if key == "" {
			continue
		}
		allRegistered[key] = struct{}{}
		if strings.TrimSpace(sm.MetadataModelID) != "" && !sameCanonicalModelKey(sm.ID, sm.MetadataModelID) {
			continue
		}
		nativeRegistered[key] = struct{}{}
	}

	authoritativeTargets := make(map[string]string, len(supportedModels))
	routeToTarget := make(map[string]string, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		routeID := strings.TrimSpace(sm.ID)
		canonicalRoute := canonicalModelKey(routeID)
		routeLookup := canonicalModelLookupKey(canonicalRoute)
		targetKey := m.selectionModelKeyForAuth(auth, routeID)
		if targetKey == "" {
			targetKey = canonicalRoute
		}
		targetLookup := canonicalModelLookupKey(targetKey)
		if !fromExplicitReconcile && routeLookup != "" && targetLookup != "" && routeLookup != targetLookup {
			_, routeIsNative := nativeRegistered[routeLookup]
			_, targetIsNative := nativeRegistered[targetLookup]
			if routeIsNative && targetIsNative && !isSameUnderlyingModelSpelling(canonicalRoute, targetKey) {
				authoritativeTargets[routeLookup] = canonicalRoute
				routeToTarget[routeLookup] = canonicalRoute
				continue
			}
		}
		if targetLookup != "" {
			authoritativeTargets[targetLookup] = targetKey
		}
		if routeLookup != "" && targetKey != "" {
			routeToTarget[routeLookup] = targetKey
		}
	}
	for _, route := range m.configuredOAuthAliasRoutes(auth) {
		aliasLookup := canonicalModelLookupKey(route.aliasKey)
		targetLookup := canonicalModelLookupKey(route.targetKey)
		if aliasLookup == "" || targetLookup == "" || aliasLookup == targetLookup {
			continue
		}
		if !fromExplicitReconcile {
			_, routeIsNative := nativeRegistered[aliasLookup]
			_, targetIsNative := nativeRegistered[targetLookup]
			if routeIsNative && targetIsNative && !isSameUnderlyingModelSpelling(route.aliasKey, route.targetKey) {
				continue
			}
		}
		reachable := len(supportedModels) == 0
		if !reachable {
			_, aliasRegistered := allRegistered[aliasLookup]
			_, targetRegistered := allRegistered[targetLookup]
			reachable = aliasRegistered || targetRegistered
		}
		if !reachable {
			continue
		}
		if _, exists := authoritativeTargets[targetLookup]; !exists {
			authoritativeTargets[targetLookup] = route.targetKey
		}
		if _, exists := routeToTarget[aliasLookup]; !exists {
			routeToTarget[aliasLookup] = route.targetKey
		}
	}
	return authoritativeTargets, routeToTarget
}

func (m *Manager) resolveMarkResultModelKeyLocked(auth *Auth, modelKey, routeModel string) string {
	canonicalModel := canonicalModelKey(modelKey)
	if canonicalModel == "" || m == nil || auth == nil {
		return canonicalModel
	}
	canonicalRoute := canonicalModelKey(routeModel)
	if canonicalRoute != "" && !sameCanonicalModelKey(canonicalModel, canonicalRoute) {
		if routeTarget := m.selectionModelKeyForAuth(auth, canonicalRoute); sameCanonicalModelKey(canonicalModel, routeTarget) {
			return canonicalModel
		}
	}
	lookupKey := canonicalModelLookupKey(canonicalModel)
	authoritativeTargets, routeToTarget := m.buildAliasMigrationMapsLocked(auth, nil, false)
	if authTarget, isAuthTarget := authoritativeTargets[lookupKey]; isAuthTarget && authTarget != "" {
		return authTarget
	}
	targetKey := routeToTarget[lookupKey]
	if targetKey == "" {
		targetKey = m.selectionModelKeyForAuth(auth, canonicalModel)
	}
	if targetKey != "" && !sameCanonicalModelKey(canonicalModel, targetKey) {
		if authTarget, isAuthTarget := authoritativeTargets[canonicalModelLookupKey(targetKey)]; isAuthTarget && authTarget != "" {
			targetKey = authTarget
		}
		return targetKey
	}
	return canonicalModel
}

func (m *Manager) migrateAuthAliasModelStatesLocked(auth *Auth, supportedModels []*registry.ModelInfo, now time.Time, fromExplicitReconcile bool) bool {
	if auth == nil {
		return false
	}
	changed := normalizeModelStates(auth)
	if m == nil || len(auth.ModelStates) == 0 {
		return changed
	}
	authoritativeTargets, routeToTarget := m.buildAliasMigrationMapsLocked(auth, supportedModels, fromExplicitReconcile)

	existingKeys := make([]string, 0, len(auth.ModelStates))
	for stateKey := range auth.ModelStates {
		existingKeys = append(existingKeys, stateKey)
	}
	if len(existingKeys) > 1 {
		sort.Strings(existingKeys)
	}

	var working *Auth
	for _, stateKey := range existingKeys {
		sourceStates := auth.ModelStates
		if working != nil {
			sourceStates = working.ModelStates
		}
		state, exists := sourceStates[stateKey]
		if !exists {
			continue
		}
		canonicalRoute := canonicalModelKey(stateKey)
		routeLookup := canonicalModelLookupKey(canonicalRoute)
		if routeLookup == "" {
			continue
		}
		if _, isAuthTarget := authoritativeTargets[routeLookup]; isAuthTarget {
			continue
		}
		targetKey := routeToTarget[routeLookup]
		if targetKey == "" {
			targetKey = m.selectionModelKeyForAuth(auth, stateKey)
		}
		if targetKey == "" || sameCanonicalModelKey(canonicalRoute, targetKey) {
			continue
		}
		if authTarget, isAuthTarget := authoritativeTargets[canonicalModelLookupKey(targetKey)]; isAuthTarget && authTarget != "" {
			targetKey = authTarget
		}
		if working == nil {
			working = &Auth{ModelStates: cloneModelStates(auth.ModelStates)}
		}
		if state != nil && (!modelStateIsClean(state) || isModelStateActiveCooldown(state, now)) {
			mergeOrSetModelState(working, targetKey, state)
		}
		delete(working.ModelStates, stateKey)
		changed = true
	}
	if working != nil {
		if len(working.ModelStates) == 0 {
			auth.ModelStates = nil
		} else {
			auth.ModelStates = working.ModelStates
		}
	}
	return changed
}

func mergeOrSetModelState(auth *Auth, targetKey string, state *ModelState) {
	if auth == nil || targetKey == "" || state == nil {
		return
	}
	if auth.ModelStates == nil {
		auth.ModelStates = make(map[string]*ModelState)
	}
	if existingTarget, exists := auth.ModelStates[targetKey]; exists && existingTarget != nil {
		auth.ModelStates[targetKey] = mergeModelState(existingTarget, state)
		return
	}
	targetLookup := canonicalModelLookupKey(targetKey)
	for existingKey, existingState := range auth.ModelStates {
		if canonicalModelLookupKey(existingKey) != targetLookup {
			continue
		}
		if existingState != nil {
			auth.ModelStates[existingKey] = mergeModelState(existingState, state)
		} else {
			auth.ModelStates[existingKey] = state.Clone()
		}
		return
	}
	auth.ModelStates[targetKey] = state.Clone()
}

func (m *Manager) publishOAuthModelAliasAndReconcileStates(ctx context.Context, table *oauthModelAliasTable) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if table == nil {
		table = &oauthModelAliasTable{}
	}

	globalReg := registry.GetGlobalRegistry()
	type reconciledAuthItem struct {
		authID          string
		snapshot        *Auth
		supportedModels []*registry.ModelInfo
		regEpoch        uint64
		changed         bool
	}

	loadGateAcquired := m.authLoadGate.Acquire(ctx, 1) == nil
	now := time.Now()
	cooldownStateChanged := false

	m.mu.Lock()
	m.oauthModelAlias.Store(table)
	trackCooldownState := m.cooldownStore != nil
	items := make([]reconciledAuthItem, 0, len(m.auths))
	for authID, auth := range m.auths {
		if auth == nil || authID == "" {
			continue
		}
		var cooldownRecordsBefore []CooldownStateRecord
		if trackCooldownState {
			cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
		}
		supportedModels, regEpoch := globalReg.GetModelsAndEpochForClient(authID)
		candidateChanged := m.migrateAuthAliasModelStatesLocked(auth, supportedModels, now, false)
		if candidateChanged {
			reconcileAggregatedAuthState(auth, now)
			auth.Generation++
			auth.UpdatedAt = now
		}
		if trackCooldownState {
			cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
			if candidateChanged || !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter) {
				cooldownStateChanged = true
			}
		}
		snapshot := auth.Clone()
		if m.scheduler != nil {
			m.scheduler.upsertAuth(snapshot.Clone())
		}
		items = append(items, reconciledAuthItem{
			authID:          authID,
			snapshot:        snapshot,
			supportedModels: supportedModels,
			regEpoch:        regEpoch,
			changed:         candidateChanged,
		})
	}
	if len(items) > 0 {
		m.structuralEpoch.Add(1)
	}
	m.mu.Unlock()
	if loadGateAcquired {
		m.authLoadGate.Release(1)
	}

	for _, item := range items {
		if len(item.supportedModels) > 0 && item.snapshot != nil {
			projections := make([]registry.ClientModelProjection, 0, len(item.supportedModels))
			for _, sm := range item.supportedModels {
				if sm == nil || strings.TrimSpace(sm.ID) == "" {
					continue
				}
				projections = append(projections, m.clientModelProjectionForAuth(item.snapshot, sm.ID, now))
			}
			globalReg.ApplyClientModelProjections(item.authID, item.regEpoch, item.snapshot.Generation, projections)
		}
		if item.changed {
			releaseMutation := m.lockAuthMutation(item.authID)
			m.mu.Lock()
			if current, ok := m.auths[item.authID]; ok && current != nil {
				if errPersist := m.persistLocked(context.Background(), current); errPersist != nil {
					logEntryWithRequestID(ctx).WithField("auth_id", current.ID).Warnf("failed to persist auth changes during alias state reconciliation: %v", errPersist)
				}
				postNow := time.Now()
				if m.migrateAuthAliasModelStatesLocked(current, nil, postNow, false) {
					reconcileAggregatedAuthState(current, postNow)
					current.Generation++
					current.UpdatedAt = postNow
					if m.scheduler != nil {
						m.scheduler.upsertAuth(current.Clone())
					}
					m.structuralEpoch.Add(1)
					cooldownStateChanged = true
				}
			}
			m.mu.Unlock()
			releaseMutation()
		}
	}
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
}

func cloneModelStates(states map[string]*ModelState) map[string]*ModelState {
	if len(states) == 0 {
		return nil
	}
	cloned := make(map[string]*ModelState, len(states))
	for k, v := range states {
		if v != nil {
			cloned[k] = v.Clone()
		} else {
			cloned[k] = nil
		}
	}
	return cloned
}

func isSameSelector(a, b Selector) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return false
}

func (m *Manager) SetSelector(selector Selector) {
	if m == nil {
		return
	}
	if selector == nil {
		selector = &RoundRobinSelector{}
	}
	m.selectorMu.Lock()
	defer m.selectorMu.Unlock()

	m.mu.Lock()
	oldSelector := m.selector
	if isSameSelector(oldSelector, selector) {
		m.mu.Unlock()
		return
	}
	m.selector = selector
	m.mu.Unlock()

	if oldSelector != nil {
		if stoppable, ok := oldSelector.(StoppableSelector); ok {
			stoppable.Stop()
		}
	}
	if m.scheduler != nil {
		m.scheduler.setSelector(selector)
		m.syncScheduler()
	}
}

// Selector returns the current credential selector.
func (m *Manager) Selector() Selector {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.selector
}

// LookupSessionAffinity observes the current session affinity binding without side effects.
// It returns (auth, status) where status can be "bound", "unbound", "ambiguous", or "unsupported".
func (m *Manager) LookupSessionAffinity(provider, model, sessionID string) (*Auth, string) {
	if m == nil {
		return nil, "unsupported"
	}
	targetProvider := canonicalSchedulingProvider(provider)
	m.mu.RLock()
	sel := m.selector
	authProviderMap := make(map[string]string, len(m.auths))
	for id, a := range m.auths {
		if a != nil {
			authProviderMap[id] = canonicalSchedulingProvider(executorKeyFromAuth(a))
		}
	}
	m.mu.RUnlock()

	if sel == nil {
		return nil, "unsupported"
	}

	authFilter := func(authID string) bool {
		if targetProvider == "mixed" {
			return true
		}
		p, ok := authProviderMap[authID]
		return ok && p == targetProvider
	}

	var authID, status string
	if observerWithFilter, ok := sel.(interface {
		LookupAffinity(provider, model, sessionID string, authFilters ...func(authID string) bool) (string, string)
	}); ok && observerWithFilter != nil {
		authID, status = observerWithFilter.LookupAffinity(targetProvider, model, sessionID, authFilter)
	} else if observer, ok := sel.(interface {
		LookupAffinity(provider, model, sessionID string) (string, string)
	}); ok && observer != nil {
		authID, status = observer.LookupAffinity(targetProvider, model, sessionID)
	} else {
		return nil, "unsupported"
	}

	if status != "bound" || authID == "" {
		return nil, status
	}

	m.mu.RLock()
	auth, okAuth := m.auths[authID]
	if !okAuth || auth == nil {
		m.mu.RUnlock()
		return nil, "unbound"
	}
	snapshot := auth.Clone()
	m.mu.RUnlock()

	if targetProvider != "mixed" && canonicalSchedulingProvider(executorKeyFromAuth(snapshot)) != targetProvider {
		return nil, "unbound"
	}
	snapshot.EnsureIndex()
	return snapshot, "bound"
}

// SetStore swaps the underlying persistence store.
func (m *Manager) SetStore(store Store) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store = store
}

// SetCooldownStateStore swaps the independent runtime cooldown state store.
func (m *Manager) SetCooldownStateStore(store CooldownStateStore) {
	if m == nil {
		return
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cooldownStore = store
}

// SetRoundTripperProvider register a provider that returns a per-auth RoundTripper.
func (m *Manager) SetRoundTripperProvider(p RoundTripperProvider) {
	m.mu.Lock()
	m.rtProvider = p
	m.mu.Unlock()
}

func (m *Manager) availableAuthsForRouteModel(auths []*Auth, provider, routeModel string, now time.Time) ([]*Auth, error) {
	return m.availableAuthsForRouteModelWithPriorityMode(auths, provider, routeModel, now, false)
}

func (m *Manager) availableAuthsForRouteModelAcrossPriorities(auths []*Auth, provider, routeModel string, now time.Time) ([]*Auth, error) {
	return m.availableAuthsForRouteModelWithPriorityMode(auths, provider, routeModel, now, true)
}

func (m *Manager) availableAuthsForRouteModelWithPriorityMode(auths []*Auth, provider, routeModel string, now time.Time, allPriorities bool) ([]*Auth, error) {
	if len(auths) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth candidates"}
	}

	availableByPriority := make(map[int][]*Auth)
	cooldownCount := 0
	unauthorizedCount := 0
	var earliest time.Time
	var blockingReasons unavailableReasonCounts
	for _, candidate := range auths {
		checkModel := m.selectionModelForAuth(candidate, routeModel)
		blocked, reason, next := isAuthBlockedForModel(candidate, checkModel, now)
		if !blocked {
			priority := authPriority(candidate)
			availableByPriority[priority] = append(availableByPriority[priority], candidate)
			continue
		}
		if reason == blockReasonCooldown {
			cooldownCount++
		}
		if reason != blockReasonDisabled {
			blockingReasons.recordCandidate(candidate, checkModel, now)
		}
		if reason != blockReasonDisabled && next.After(now) && (earliest.IsZero() || next.Before(earliest)) {
			earliest = next
		}
		if hasUnauthorizedAuthFailure(candidate) {
			unauthorizedCount++
		}
	}

	if len(availableByPriority) == 0 {
		lastCandidateErr := latestCandidateErrorForModel(auths, func(candidate *Auth) string {
			return m.selectionModelForAuth(candidate, routeModel)
		})

		if cooldownCount == len(auths) && !earliest.IsZero() {
			providerForError := provider
			if providerForError == "mixed" {
				providerForError = ""
			}
			resetIn := earliest.Sub(now)
			if resetIn < 0 {
				resetIn = 0
			}
			return nil, newModelCooldownErrorWithCause(routeModel, providerForError, resetIn, lastCandidateErr)
		}
		if unauthorizedCount == len(auths) && len(auths) > 0 {
			terminalCause := latestUnauthorizedCandidateError(auths)
			if terminalCause == nil {
				terminalCause = lastCandidateErr
			}
			return nil, NewTerminalAuthError(&Error{
				Code:       "auth_unavailable",
				Message:    "no auth available",
				Retryable:  false,
				HTTPStatus: http.StatusServiceUnavailable,
			}, terminalCause)
		}
		return nil, newAuthUnavailableErrorWithCauseAndSummary(earliest, now, lastCandidateErr, blockingReasons.summary())
	}

	return availableAuthsFromPriorityBuckets(availableByPriority, allPriorities), nil
}

// availableAuthsForSelector reports the candidates handed to the configured selector.
// Session affinity selectors additionally receive lower priority tiers.
func (m *Manager) availableAuthsForSelector(selector Selector, auths []*Auth, provider, routeModel string, now time.Time) ([]*Auth, error) {
	if _, sessionAffinity := selector.(*SessionAffinitySelector); !sessionAffinity {
		available, err := m.availableAuthsForRouteModel(auths, provider, routeModel, now)
		if err != nil {
			return nil, err
		}
		return cloneAuthSlice(available), nil
	}
	allAuths, err := m.availableAuthsForRouteModelAcrossPriorities(auths, provider, routeModel, now)
	if err != nil {
		return nil, err
	}
	return cloneAuthSlice(allAuths), nil
}

func selectionArgForSelector(selector Selector, routeModel string) string {
	if isBuiltInSelector(selector) {
		return ""
	}
	return routeModel
}

func selectorContextForAvailableAuths(ctx context.Context, selector Selector, routeModel string) context.Context {
	ctx = withWeightedSelectorStateModel(ctx, selector, routeModel)
	if !isBuiltInSelector(selector) {
		if _, sessionAffinity := selector.(*SessionAffinitySelector); !sessionAffinity {
			return ctx
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, prevalidatedAuthCandidatesKey{}, true)
}

func (m *Manager) transientlyUnavailableSessionAffinityAuthIDs(selector Selector, affinityCandidates []*Auth, routeModel string, now time.Time) map[string]struct{} {
	affinity, ok := selector.(*SessionAffinitySelector)
	if !ok || affinity == nil || !affinity.rebindOnQuotaOnly || len(affinityCandidates) == 0 {
		return nil
	}
	if _, weighted := affinity.fallback.(*WeightedRoundRobinSelector); weighted {
		affinityCandidates = positiveWeightAuths(affinityCandidates)
	}
	var authIDs map[string]struct{}
	for _, candidate := range affinityCandidates {
		if candidate == nil || candidate.ID == "" {
			continue
		}
		checkModel := m.selectionModelForAuth(candidate, routeModel)
		if !isAuthBlockedByQuotaOrAuthForModel(candidate, checkModel, now) {
			if authIDs == nil {
				authIDs = make(map[string]struct{}, len(affinityCandidates))
			}
			authIDs[candidate.ID] = struct{}{}
		}
	}
	return authIDs
}

func restoreModelCooldownErrorModel(err error, requestedModel string) error {
	if err == nil || requestedModel == "" {
		return err
	}
	var cooldownErr *modelCooldownError
	if !errors.As(err, &cooldownErr) || cooldownErr == nil || cooldownErr.model != "" {
		return err
	}
	return newModelCooldownErrorWithCause(requestedModel, cooldownErr.provider, cooldownErr.resetIn, cooldownErr.cause)
}

func latestUnauthorizedCandidateError(auths []*Auth) error {
	var latestTime time.Time
	var latestAuthID string
	var latestErr error

	for _, candidate := range auths {
		if candidate == nil || !hasUnauthorizedAuthFailure(candidate) {
			continue
		}
		curTime := candidate.UpdatedAt
		if candidate.LastError != nil {
			if latestErr == nil || curTime.After(latestTime) || (curTime.Equal(latestTime) && candidate.ID > latestAuthID) {
				latestTime = curTime
				latestAuthID = candidate.ID
				latestErr = candidate.LastError
			}
		}
	}
	return latestErr
}

func latestCandidateErrorForModel(auths []*Auth, selectionModelFunc func(*Auth) string) error {
	var latestModelTime time.Time
	var latestModelAuthID string
	var latestModelErr error

	var latestAuthTime time.Time
	var latestAuthID string
	var latestAuthErr error

	for _, candidate := range auths {
		if candidate == nil {
			continue
		}
		checkModel := candidate.ID
		if selectionModelFunc != nil {
			checkModel = selectionModelFunc(candidate)
		}
		var modelErr error
		var modelTime time.Time
		if len(candidate.ModelStates) > 0 {
			if state := existingModelState(candidate, checkModel); state != nil {
				if state.LastError != nil {
					modelErr = state.LastError
					modelTime = state.UpdatedAt
				} else if strings.TrimSpace(state.StatusMessage) != "" {
					modelErr = errors.New(state.StatusMessage)
					modelTime = state.UpdatedAt
				}
			}
		}

		if modelErr != nil {
			if modelTime.IsZero() {
				modelTime = candidate.UpdatedAt
			}
			if latestModelErr == nil || modelTime.After(latestModelTime) || (modelTime.Equal(latestModelTime) && candidate.ID > latestModelAuthID) {
				latestModelTime = modelTime
				latestModelAuthID = candidate.ID
				latestModelErr = modelErr
			}
		}

		var authErr error
		var authTime time.Time
		if candidate.LastError != nil {
			authErr = candidate.LastError
			authTime = candidate.UpdatedAt
		} else if strings.TrimSpace(candidate.StatusMessage) != "" {
			authErr = errors.New(candidate.StatusMessage)
			authTime = candidate.UpdatedAt
		}
		if authErr != nil {
			if authTime.IsZero() {
				authTime = candidate.UpdatedAt
			}
			if latestAuthErr == nil || authTime.After(latestAuthTime) || (authTime.Equal(latestAuthTime) && candidate.ID > latestAuthID) {
				latestAuthTime = authTime
				latestAuthID = candidate.ID
				latestAuthErr = authErr
			}
		}
	}

	if latestModelErr != nil {
		return latestModelErr
	}
	return latestAuthErr
}

func cloneAuthSlice(auths []*Auth) []*Auth {
	if len(auths) == 0 {
		return nil
	}
	out := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		out = append(out, auth.Clone())
	}
	return out
}

func (m *Manager) authSupportsRouteModel(registryRef *registry.ModelRegistry, auth *Auth, routeModel string) bool {
	if registryRef == nil || auth == nil {
		return true
	}
	exactRouteModel := strings.TrimSpace(routeModel)
	routeKey := canonicalModelKey(routeModel)
	if routeKey == "" {
		return true
	}
	if exactRouteModel != "" && exactRouteModel != routeKey && registryRef.ClientSupportsModel(auth.ID, exactRouteModel) {
		return true
	}
	if registryRef.ClientSupportsModel(auth.ID, routeKey) {
		return true
	}
	selectionKey := m.selectionModelKeyForAuth(auth, routeModel)
	return selectionKey != "" && !sameCanonicalModelKey(selectionKey, routeKey) && registryRef.ClientSupportsModel(auth.ID, selectionKey)
}

func (m *Manager) normalizeProviders(providers []string) []string {
	if len(providers) == 0 {
		return nil
	}
	result := make([]string, 0, len(providers))
	seen := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		p := canonicalSchedulingProvider(provider)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		result = append(result, p)
	}
	return result
}

// AvailableProviders returns the set of provider keys that currently have at least one
// registered auth record that is not disabled. It is a best-effort snapshot for routing
// decisions and does not account for per-model cooldowns or transient runtime availability.
// Disabled auths (Disabled flag or StatusDisabled) are excluded so routing does not target
// providers that auth selection would refuse to use, which would otherwise cause execution
// failures instead of falling back to lower-priority routers.
func (m *Manager) AvailableProviders() []string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := make(map[string]struct{}, len(m.auths))
	out := make([]string, 0, len(m.auths))
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		provider := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if provider == "" {
			continue
		}
		if _, ok := seen[provider]; !ok {
			seen[provider] = struct{}{}
			out = append(out, provider)
		}
	}
	sort.Strings(out)
	return out
}

// HasProviderAuth reports whether at least one non-disabled auth record is registered for
// the provider. Disabled auths (Disabled flag or StatusDisabled) are excluded to match the
// behavior of auth selection, which refuses to pick disabled credentials.
func (m *Manager) HasProviderAuth(provider string) bool {
	if m == nil {
		return false
	}
	targetKey := canonicalSchedulingProvider(provider)
	if targetKey == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if canonicalSchedulingProvider(executorKeyFromAuth(auth)) == targetKey {
			return true
		}
	}
	return false
}

func (m *Manager) retrySettings() (int, int, time.Duration) {
	if m == nil {
		return 0, 0, 0
	}
	return int(m.requestRetry.Load()), int(m.maxRetryCredentials.Load()), time.Duration(m.maxRetryInterval.Load())
}

func effectiveRequestRetryLimit(auth *Auth, defaultRetry int) int {
	if defaultRetry < 0 {
		defaultRetry = 0
	}
	if override, ok := auth.RequestRetryOverride(); ok {
		return override
	}
	return defaultRetry
}

func (m *Manager) requestRetryRoundExclusions(retryRound int, defaultRequestRetry int) map[string]struct{} {
	excluded := make(map[string]struct{})
	if m == nil || retryRound <= 0 {
		return excluded
	}
	if defaultRequestRetry < 0 {
		defaultRequestRetry = 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		if effectiveRequestRetryLimit(auth, defaultRequestRetry) < retryRound {
			excluded[auth.ID] = struct{}{}
		}
	}
	return excluded
}

func retryRoundAvailabilityForAuth(auth *Auth, model string, now time.Time) (bool, time.Time) {
	blocked, reason, next := isAuthBlockedForModel(auth, model, now)
	if !blocked {
		return true, time.Time{}
	}
	if auth == nil || next.IsZero() || reason == blockReasonDisabled {
		return false, time.Time{}
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		return credentialRetryRoundStateEligible(auth.LastError, true), next
	}

	modelKey := canonicalModelLookupKey(model)
	if modelKey != "" && len(auth.ModelStates) > 0 {
		matchedBlocked := false
		for stateModel, state := range auth.ModelStates {
			if state == nil || canonicalModelLookupKey(stateModel) != modelKey {
				continue
			}
			if state.Status == StatusDisabled {
				return false, time.Time{}
			}
			stateBlocked, _, stateNext := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
			if !stateBlocked {
				continue
			}
			matchedBlocked = true
			if stateNext.IsZero() || !credentialRetryRoundStateEligible(state.LastError, state.Quota.Exceeded) {
				return false, time.Time{}
			}
		}
		if matchedBlocked {
			return true, next
		}
	}
	if !credentialRetryRoundStateEligible(auth.LastError, auth.Quota.Exceeded) {
		return false, time.Time{}
	}
	return true, next
}

// hasLiveQuotaCooldown reports whether a quota deadline still gates the
// requested model: a credential-wide quota whose deadline is in the future
// (or unknown) always does, and so does the model's own live quota state.
// A sibling model's quota and an expired quota marker are history, not a
// live gate: the just-attempted failure's own deadline governs instead.
func hasLiveQuotaCooldown(auth *Auth, model string, now time.Time) bool {
	if auth == nil {
		return false
	}
	quotaLive := func(quota QuotaState) bool {
		return quota.Exceeded && (quota.NextRecoverAt.IsZero() || quota.NextRecoverAt.After(now))
	}
	if auth.Quota.Reason == "credential_quota" && quotaLive(auth.Quota) {
		return true
	}
	modelKey := canonicalModelLookupKey(model)
	if modelKey == "" {
		return quotaLive(auth.Quota)
	}
	for stateModel, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if canonicalModelLookupKey(stateModel) == modelKey && quotaLive(state.Quota) {
			return true
		}
	}
	return false
}

// hasTransientZeroWaitEligibility reports whether the auth's last failure
// for the model was a transient capacity rejection, which carries no quota
// wait floor.
func hasTransientZeroWaitEligibility(auth *Auth, model string) bool {
	if auth == nil {
		return false
	}
	if state := existingModelState(auth, model); state != nil {
		return isTransientRateLimitResultError(state.LastError)
	}
	return isTransientRateLimitResultError(auth.LastError)
}

func credentialRetryRoundStateEligible(lastErr *Error, quotaExceeded bool) bool {
	if lastErr == nil {
		return quotaExceeded
	}
	return isCredentialRetryRoundStatus(statusCodeFromResult(lastErr))
}

func (m *Manager) closestCooldownWaitWithAttempted(providers []string, model string, attempt int, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int, status int, attempted map[string]struct{}) (time.Duration, bool) {
	if m == nil || len(providers) == 0 {
		return 0, false
	}
	now := time.Now()
	if defaultRequestRetry < 0 {
		defaultRequestRetry = 0
	}
	providerSet := make(map[string]struct{}, len(providers))
	for i := range providers {
		key := canonicalSchedulingProvider(providers[i])
		if key == "" {
			continue
		}
		providerSet[key] = struct{}{}
	}
	registryRef := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		found   bool
		minWait time.Duration
	)
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if pinnedAuthID != "" && auth.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(auth) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, auth, model) {
			continue
		}
		effectiveRetry := effectiveRequestRetryLimit(auth, defaultRequestRetry)
		if attempt >= effectiveRetry {
			continue
		}
		checkModel := model
		if strings.TrimSpace(model) != "" {
			checkModel = m.selectionModelForAuth(auth, model)
		}
		retryEligible, next := retryRoundAvailabilityForAuth(auth, checkModel, now)
		if !retryEligible {
			continue
		}

		wasAttempted := false
		if len(attempted) > 0 {
			_, wasAttempted = attempted[auth.ID]
		}
		coolingDisabled := m.cooldownDisabledForAuth(auth)
		// A transient capacity rejection cools only until its provider hint,
		// so an attempted credential whose last failure was transient and
		// which carries no live quota deadline for this model must schedule
		// by its actual remaining cooldown (including an explicit zero
		// hint) instead of gaining the quota wait floor.
		transientZeroWait := !hasLiveQuotaCooldown(auth, checkModel, now) && hasTransientZeroWaitEligibility(auth, checkModel)
		if !wasAttempted || coolingDisabled || status != http.StatusTooManyRequests || transientZeroWait {
			if next.IsZero() {
				return 0, true
			}
			wait := next.Sub(now)
			if wait < 0 {
				continue
			}
			if !found || wait < minWait {
				minWait = wait
				found = true
			}
			continue
		}

		// auth was already attempted in the round that just failed with 429,
		// and cooling is enabled. It must not trigger an immediate zero-wait retry round.
		var wait time.Duration
		if next.IsZero() {
			wait = minQuotaCooldownFloor
		} else {
			wait = next.Sub(now)
			if wait < minQuotaCooldownFloor {
				wait = minQuotaCooldownFloor
			}
		}
		if !found || wait < minWait {
			minWait = wait
			found = true
		}
	}
	return minWait, found
}

func (m *Manager) retryAllowed(attempt int, providers []string, model string, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int) bool {
	if m == nil || attempt < 0 || len(providers) == 0 {
		return false
	}
	now := time.Now()
	if defaultRequestRetry < 0 {
		defaultRequestRetry = 0
	}
	providerSet := make(map[string]struct{}, len(providers))
	for i := range providers {
		key := canonicalSchedulingProvider(providers[i])
		if key == "" {
			continue
		}
		providerSet[key] = struct{}{}
	}
	if len(providerSet) == 0 {
		return false
	}

	registryRef := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if pinnedAuthID != "" && auth.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(auth) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, auth, model) {
			continue
		}
		effectiveRetry := effectiveRequestRetryLimit(auth, defaultRequestRetry)
		if attempt >= effectiveRetry {
			continue
		}
		checkModel := model
		if strings.TrimSpace(model) != "" {
			checkModel = m.selectionModelForAuth(auth, model)
		}
		if retryEligible, _ := retryRoundAvailabilityForAuth(auth, checkModel, now); retryEligible {
			return true
		}
	}
	return false
}

func (m *Manager) shouldRetryAfterError(err error, attempt int, providers []string, model string, maxWait time.Duration) (time.Duration, bool) {
	defaultRequestRetry, _, _ := m.retrySettings()
	return m.shouldRetryAfterErrorWithOptions(context.Background(), cliproxyexecutor.Options{}, err, attempt, providers, model, maxWait, defaultRequestRetry)
}

// maxWait limits only positive cooldown waits between credential retry rounds.
// A non-positive value means no waiting: it does not disable same-round
// credential failover or an additional round that request-retry permits to start
// immediately. If every eligible credential still needs a positive cooldown,
// retry stops without waiting.
func (m *Manager) shouldRetryAfterErrorWithOptions(ctx context.Context, opts cliproxyexecutor.Options, err error, attempt int, providers []string, model string, maxWait time.Duration, defaultRequestRetry int) (time.Duration, bool) {
	return m.shouldRetryAfterErrorWithAttempted(ctx, opts, err, attempt, providers, model, maxWait, defaultRequestRetry, nil)
}

func (m *Manager) shouldRetryAfterErrorWithAttempted(ctx context.Context, opts cliproxyexecutor.Options, err error, attempt int, providers []string, model string, maxWait time.Duration, defaultRequestRetry int, attempted map[string]struct{}) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	status := statusCodeFromError(err)
	if status == http.StatusOK {
		return 0, false
	}
	if isRequestInvalidError(err) || isRequestStopError(err) {
		return 0, false
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	if !isRequestRetryRoundError(err) || !m.retryAllowed(attempt, providers, model, eligibility, pinnedAuthID, defaultRequestRetry) {
		return 0, false
	}
	wait, found := m.closestCooldownWaitWithAttempted(providers, model, attempt, eligibility, pinnedAuthID, defaultRequestRetry, status, attempted)
	if found {
		if wait > 0 && (maxWait <= 0 || wait > maxWait) {
			return 0, false
		}
		return wait, true
	}
	if retryAfter := retryAfterFromError(err); retryAfter != nil {
		if *retryAfter < 0 || (*retryAfter > 0 && (maxWait <= 0 || *retryAfter > maxWait)) {
			return 0, false
		}
		return *retryAfter, true
	}
	return 0, true
}

func isCredentialRetryRoundStatus(status int) bool {
	switch status {
	case http.StatusForbidden,
		http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isRequestRetryRoundError(err error) bool {
	if err == nil {
		return false
	}
	return isCredentialRetryRoundStatus(statusCodeFromError(err)) || isTransientTransportError(err)
}

// cooldownWaitJitterCap bounds the random jitter added to cooldown waits so a
// long wait is never extended by more than this amount.
const cooldownWaitJitterCap = 2 * time.Second

// jitteredCooldownWait adds a small random delay to a cooldown wait so
// concurrent requests waiting on the same recovery deadline do not wake in
// lockstep and stampede the first credential that recovers. The jitter never
// pushes the total wait past maxWait, which callers have already enforced as
// the retry ceiling; maxWait <= 0 is reserved for immediate retries.
func jitteredCooldownWait(wait, maxWait time.Duration) time.Duration {
	if wait <= 0 {
		return wait
	}
	jitterRange := wait / 4
	if jitterRange > cooldownWaitJitterCap {
		jitterRange = cooldownWaitJitterCap
	}
	if maxWait > 0 && jitterRange > maxWait-wait {
		jitterRange = maxWait - wait
	}
	if jitterRange <= 0 {
		return wait
	}
	return wait + rand.N(jitterRange)
}

func waitForCooldown(ctx context.Context, wait, maxWait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(jitteredCooldownWait(wait, maxWait))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// List returns all auth entries currently known by the manager.
func (m *Manager) List() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := make([]*Auth, 0, len(m.auths))
	for _, auth := range m.auths {
		list = append(list, auth.Clone())
	}
	return list
}

// GetByID retrieves an auth entry by its ID.
func (m *Manager) GetByID(id string) (*Auth, bool) {
	if id == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	auth, ok := m.auths[id]
	if !ok {
		return nil, false
	}
	return auth.Clone(), true
}

// PublishIfRegistrationCurrent serializes the final model-registration
// publication against identity mutations for this auth, then calls publish
// only if the manager still holds auth with the same model-registration
// inputs. It does not persist or clone auth state. publish must be fast and
// must not re-enter the manager.
func (m *Manager) PublishIfRegistrationCurrent(id string, registrationEpoch uint64, prefix, provider string, disabled bool, authKind string, attributes map[string]string, publish func() bool) bool {
	if m == nil || id == "" || publish == nil {
		return false
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.RLock()
	current, ok := m.auths[id]
	matches := ok && current != nil && modelRegistrationInputsMatch(current, registrationEpoch, prefix, provider, disabled, authKind, attributes)
	m.mu.RUnlock()
	if !matches {
		return false
	}
	return publish()
}

func modelRegistrationInputsMatch(current *Auth, registrationEpoch uint64, prefix, provider string, disabled bool, authKind string, attributes map[string]string) bool {
	if current == nil {
		return false
	}
	currentDisabled := current.Disabled || current.Status == StatusDisabled
	return current.RegistrationEpoch == registrationEpoch &&
		current.Prefix == prefix &&
		current.Provider == provider &&
		currentDisabled == disabled &&
		current.AuthKind() == authKind &&
		maps.Equal(current.Attributes, attributes)
}

func canonicalSchedulingProvider(key string) string {
	return strings.ToLower(strings.TrimSpace(key))
}

func (m *Manager) executorLocked(provider string) (ProviderExecutor, bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, false
	}

	executor, okExecutor := m.executors[provider]
	if !okExecutor {
		lowerProvider := strings.ToLower(provider)
		if lowerProvider != provider {
			executor, okExecutor = m.executors[lowerProvider]
		}
	}
	if !okExecutor || executor == nil {
		return nil, false
	}
	return executor, true
}

// Executor returns the registered provider executor for a provider key.
func (m *Manager) Executor(provider string) (ProviderExecutor, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.executorLocked(provider)
}

// CloseExecutionSession asks all registered executors to release the supplied execution session.
func (m *Manager) CloseExecutionSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || sessionID == "" {
		return
	}

	m.mu.Lock()
	executors := make([]ProviderExecutor, 0, len(m.executors))
	for _, exec := range m.executors {
		executors = append(executors, exec)
	}
	m.mu.Unlock()

	for i := range executors {
		if closer, ok := executors[i].(ExecutionSessionCloser); ok && closer != nil {
			closer.CloseExecutionSession(sessionID)
		}
	}
}

func (m *Manager) useSchedulerFastPath() bool {
	if m == nil || m.scheduler == nil {
		return false
	}
	return isBuiltInSelector(m.Selector())
}

func shouldRetrySchedulerPick(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	return authErr.Code == "auth_not_found" || authErr.Code == "auth_unavailable"
}

func (m *Manager) shouldRetrySchedulerPick(err error, beforeVersion uint64) bool {
	if m == nil || m.scheduler == nil || err == nil {
		return false
	}
	syncedVer := m.syncedVersion.Load()
	if syncedVer > beforeVersion {
		// A concurrent sync completed while this pick was in-flight; allow one bounded retry.
		return true
	}
	currentVer := m.currentVersion()
	if currentVer == syncedVer {
		return false
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) {
		return m.checkAndSyncScheduler()
	}
	if !shouldRetrySchedulerPick(err) {
		return false
	}
	return m.checkAndSyncScheduler()
}

func (m *Manager) checkAndSyncScheduler() bool {
	m.syncSchedulerMu.Lock()
	defer m.syncSchedulerMu.Unlock()
	currentVer := m.currentVersion()
	if currentVer == m.syncedVersion.Load() {
		// Another goroutine already completed sync for this version; allow retry.
		return true
	}
	if !m.schedulerNeedsSync() {
		m.advanceSyncedVersion(currentVer)
		return true
	}
	m.syncSchedulerFromSnapshot(m.snapshotAuths())
	if !m.schedulerNeedsSync() {
		m.advanceSyncedVersion(currentVer)
	}
	return true
}

func (m *Manager) schedulerNeedsSync() bool {
	if m == nil || m.scheduler == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.scheduler.needsSyncFromMap(m.auths)
}

func (m *Manager) advanceSyncedVersion(version uint64) {
	for {
		cur := m.syncedVersion.Load()
		if cur >= version || m.syncedVersion.CompareAndSwap(cur, version) {
			break
		}
	}
}

func (m *Manager) routeAwareSelectionRequired(auth *Auth, routeModel string) bool {
	if auth == nil || strings.TrimSpace(routeModel) == "" {
		return false
	}
	return !sameCanonicalModelKey(m.selectionModelForAuth(auth, routeModel), routeModel)
}

func (m *Manager) pickNextLegacy(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, error) {

	opts.EnsureMetadata()
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider

	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)

	m.mu.RLock()
	selector := m.selector
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = selectionArgForSelector(selector, model)
	executor, okExecutor := m.executorLocked(provider)
	if !okExecutor {
		m.mu.RUnlock()
		return nil, nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	candidates := make([]*Auth, 0, len(m.auths))
	modelKey := strings.TrimSpace(model)
	// Always use base model name (without thinking suffix) for auth matching.
	if modelKey != "" {
		parsed := thinking.ParseSuffix(modelKey)
		if parsed.ModelName != "" {
			modelKey = strings.TrimSpace(parsed.ModelName)
		}
	}
	registryRef := registry.GetGlobalRegistry()
	targetKey := canonicalSchedulingProvider(provider)
	affinitySelector, hasAffinity := selector.(*SessionAffinitySelector)
	trackTransientAffinity := hasAffinity && affinitySelector != nil && affinitySelector.rebindOnQuotaOnly
	var affinityCandidates []*Auth
	if trackTransientAffinity {
		affinityCandidates = make([]*Auth, 0, len(m.auths))
	}
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) || canonicalSchedulingProvider(executorKeyFromAuth(candidate)) != targetKey {
			continue
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate) {
			continue
		}
		if modelKey != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		if trackTransientAffinity {
			affinityCandidates = append(affinityCandidates, candidate)
		}
		if _, used := tried[candidate.ID]; used {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		m.mu.RUnlock()
		return nil, nil, &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	now := time.Now()
	selectorAuths, errAvailable := m.availableAuthsForSelector(selector, candidates, provider, model, now)
	if errAvailable != nil {
		m.mu.RUnlock()
		m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, tried, errAvailable)
		return nil, nil, errAvailable
	}
	transientAuthIDs := m.transientlyUnavailableSessionAffinityAuthIDs(selector, affinityCandidates, model, now)
	m.mu.RUnlock()

	selectorCtx := selectorContextForAvailableAuths(ctx, selector, model)
	selectorCtx = withSessionAffinityTransientAuthIDs(selectorCtx, transientAuthIDs)
	selected, errPick := selector.Pick(selectorCtx, provider, selectionArgForSelector(selector, model), opts, selectorAuths)
	if errPick != nil {
		if isBuiltInSelector(selector) {
			errPick = restoreModelCooldownErrorModel(errPick, model)
		}
		m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, tried, errPick)
		return nil, nil, errPick
	}
	if selected == nil {
		return nil, nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, nil
}

// SelectAuth selects one credential through the configured scheduling strategy.
// It does not execute or alter the selected credential's result state.
func (m *Manager) SelectAuth(ctx context.Context, provider, model string, opts cliproxyexecutor.Options) (*Auth, error) {
	selected, _, errPick := m.pickNextLegacy(ctx, provider, model, opts, nil)
	if errPick != nil {
		return nil, errPick
	}
	return selected, nil
}

// SelectAuthByKind selects one credential of the required kind through the
// configured scheduling strategy. Credentials of other kinds are skipped.
func (m *Manager) SelectAuthByKind(ctx context.Context, provider, model, requiredKind string, opts cliproxyexecutor.Options) (*Auth, error) {
	requiredKind = normalizeAuthKind(requiredKind)
	if requiredKind == "" {
		return nil, &Error{Code: "invalid_auth_kind", Message: "required auth kind is invalid", HTTPStatus: http.StatusBadRequest}
	}

	selectionCtx := withRequiredAuthKind(ctx, requiredKind)
	selected, _, errPick := m.pickNextLegacy(selectionCtx, provider, model, opts, nil)
	if errPick != nil {
		return nil, errPick
	}
	if selected == nil {
		return nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	return selected, nil
}

// SelectAuthWithCredentialPolicy selects one local credential allowed by a fixed policy.
func (m *Manager) SelectAuthWithCredentialPolicy(ctx context.Context, provider, model, policy string, opts cliproxyexecutor.Options) (*Auth, error) {
	policy = normalizeCredentialPolicy(policy)
	if policy == "" {
		return nil, &Error{Code: "invalid_credential_policy", Message: "credential policy is invalid", HTTPStatus: http.StatusBadRequest}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	selectionCtx := withCredentialPolicy(ctx, policy)
	selected, _, errPick := m.pickNextLegacy(selectionCtx, provider, model, opts, nil)
	if errPick != nil {
		return nil, errPick
	}
	if selected == nil || !credentialPolicyAllows(policy, selected) {
		return nil, &Error{Code: "auth_not_found", Message: "selector returned no eligible auth"}
	}
	return selected, nil
}

func (m *Manager) pickNext(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, error) {
	opts.EnsureMetadata()
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = model

	if !m.useSchedulerFastPath() {
		return m.pickNextLegacy(ctx, provider, model, opts, tried)
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	if strings.TrimSpace(model) != "" {
		m.mu.RLock()
		targetKey := canonicalSchedulingProvider(provider)
		for _, candidate := range m.auths {
			if isAuthDisabled(candidate) || canonicalSchedulingProvider(executorKeyFromAuth(candidate)) != targetKey {
				continue
			}
			if !eligibility.allows(candidate) {
				continue
			}
			if _, used := tried[candidate.ID]; used {
				continue
			}
			if m.routeAwareSelectionRequired(candidate, model) {
				m.mu.RUnlock()
				return m.pickNextLegacy(ctx, provider, model, opts, tried)
			}
		}
		m.mu.RUnlock()
	}
	executor, okExecutor := m.Executor(provider)
	if !okExecutor {
		return nil, nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	beforeVer := m.syncedVersion.Load()
	selected, errPick := m.scheduler.pickSingle(ctx, provider, model, opts, tried)
	if errPick != nil && model != "" && m.shouldRetrySchedulerPick(errPick, beforeVer) {
		selected, errPick = m.scheduler.pickSingle(ctx, provider, model, opts, tried)
	}
	if errPick != nil {
		m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, tried, errPick)
		return nil, nil, errPick
	}
	if selected == nil {
		return nil, nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, nil
}

// HasAlternativeTargetForModel reports whether at least one eligible credential
// other than excludedAuthID can serve model across providers.
func (m *Manager) HasAlternativeTargetForModel(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, excludedAuthID string) bool {
	if m == nil {
		return false
	}
	excludedAuthID = strings.TrimSpace(excludedAuthID)
	opts = ensureRequestedModelMetadata(opts, model)
	normalized := m.normalizeProviders(providers)
	providerSet := make(map[string]struct{}, len(normalized))
	for _, provider := range normalized {
		p := canonicalSchedulingProvider(provider)
		if p == "" {
			continue
		}
		if _, ok := m.Executor(p); !ok {
			continue
		}
		providerSet[p] = struct{}{}
	}
	if len(providerSet) == 0 {
		return false
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	modelKey := canonicalModelKey(model)
	registryRef := registry.GetGlobalRegistry()

	m.mu.RLock()
	defer m.mu.RUnlock()
	candidates := make([]*Auth, 0, len(m.auths))
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		candidateID := strings.TrimSpace(candidate.ID)
		if candidateID == "" || candidateID == excludedAuthID {
			continue
		}
		if !eligibility.allows(candidate) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if providerKey == "" {
			continue
		}
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if modelKey != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		return false
	}
	available, errAvailable := m.availableAuthsForSelector(m.selector, candidates, "mixed", model, time.Now())
	return errAvailable == nil && len(available) > 0
}

func (m *Manager) pickNextMixedLegacy(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {

	opts.EnsureMetadata()
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = "mixed"

	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)

	providerSet := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		p := canonicalSchedulingProvider(provider)
		if p == "" {
			continue
		}
		providerSet[p] = struct{}{}
	}
	if len(providerSet) == 0 {
		return nil, nil, "", &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}

	m.mu.RLock()
	selector := m.selector
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = selectionArgForSelector(selector, model)
	candidates := make([]*Auth, 0, len(m.auths))
	modelKey := strings.TrimSpace(model)
	// Always use base model name (without thinking suffix) for auth matching.
	if modelKey != "" {
		parsed := thinking.ParseSuffix(modelKey)
		if parsed.ModelName != "" {
			modelKey = strings.TrimSpace(parsed.ModelName)
		}
	}
	registryRef := registry.GetGlobalRegistry()
	affinitySelector, hasAffinity := selector.(*SessionAffinitySelector)
	trackTransientAffinity := hasAffinity && affinitySelector != nil && affinitySelector.rebindOnQuotaOnly
	var affinityCandidates []*Auth
	if trackTransientAffinity {
		affinityCandidates = make([]*Auth, 0, len(m.auths))
	}
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if providerKey == "" {
			continue
		}
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if modelKey != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		if trackTransientAffinity {
			affinityCandidates = append(affinityCandidates, candidate)
		}
		if _, used := tried[candidate.ID]; used {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		m.mu.RUnlock()
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	now := time.Now()
	selectorAuths, errAvailable := m.availableAuthsForSelector(selector, candidates, "mixed", model, now)
	if errAvailable != nil {
		m.mu.RUnlock()
		m.warnLogAuthUnavailable(ctx, providers, model, opts, tried, errAvailable)
		return nil, nil, "", errAvailable
	}
	transientAuthIDs := m.transientlyUnavailableSessionAffinityAuthIDs(selector, affinityCandidates, model, now)
	m.mu.RUnlock()

	selectorCtx := selectorContextForAvailableAuths(ctx, selector, model)
	selectorCtx = withSessionAffinityTransientAuthIDs(selectorCtx, transientAuthIDs)
	selected, errPick := selector.Pick(selectorCtx, "mixed", selectionArgForSelector(selector, model), opts, selectorAuths)
	if errPick != nil {
		if isBuiltInSelector(selector) {
			errPick = restoreModelCooldownErrorModel(errPick, model)
		}
		m.warnLogAuthUnavailable(ctx, providers, model, opts, tried, errPick)
		return nil, nil, "", errPick
	}
	if selected == nil {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	providerKey := canonicalSchedulingProvider(executorKeyFromAuth(selected))
	executor, okExecutor := m.Executor(providerKey)
	if !okExecutor {
		return nil, nil, "", &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, providerKey, nil
}

func (m *Manager) pickNextMixed(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	opts.EnsureMetadata()
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = "mixed"
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = model

	if !m.useSchedulerFastPath() {
		return m.pickNextMixedLegacy(ctx, providers, model, opts, tried)
	}

	eligibleProviders := make([]string, 0, len(providers))
	seenProviders := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		providerKey := canonicalSchedulingProvider(provider)
		if providerKey == "" {
			continue
		}
		if _, seen := seenProviders[providerKey]; seen {
			continue
		}
		if _, okExecutor := m.Executor(providerKey); !okExecutor {
			continue
		}
		seenProviders[providerKey] = struct{}{}
		eligibleProviders = append(eligibleProviders, providerKey)
	}
	if len(eligibleProviders) == 0 {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	if strings.TrimSpace(model) != "" {
		providerSet := make(map[string]struct{}, len(eligibleProviders))
		for _, providerKey := range eligibleProviders {
			providerSet[providerKey] = struct{}{}
		}
		m.mu.RLock()
		for _, candidate := range m.auths {
			if isAuthDisabled(candidate) {
				continue
			}
			if _, ok := providerSet[canonicalSchedulingProvider(executorKeyFromAuth(candidate))]; !ok {
				continue
			}
			if !eligibility.allows(candidate) {
				continue
			}
			if _, used := tried[candidate.ID]; used {
				continue
			}
			if m.routeAwareSelectionRequired(candidate, model) {
				m.mu.RUnlock()
				return m.pickNextMixedLegacy(ctx, providers, model, opts, tried)
			}
		}
		m.mu.RUnlock()
	}

	beforeVer := m.syncedVersion.Load()
	selected, providerKey, errPick := m.scheduler.pickMixed(ctx, eligibleProviders, model, opts, tried)
	if errPick != nil && model != "" && m.shouldRetrySchedulerPick(errPick, beforeVer) {
		selected, providerKey, errPick = m.scheduler.pickMixed(ctx, eligibleProviders, model, opts, tried)
	}
	if errPick != nil {
		m.warnLogAuthUnavailable(ctx, eligibleProviders, model, opts, tried, errPick)
		return nil, nil, "", errPick
	}
	if selected == nil {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	executor, okExecutor := m.Executor(providerKey)
	if !okExecutor {
		return nil, nil, "", &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, providerKey, nil
}

func isAuthUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) && cooldownErr != nil {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		return authErr.Code == "auth_unavailable" || authErr.Code == "model_cooldown"
	}
	return false
}

func authCoolingSummary(auth *Auth, model string, next time.Time, now time.Time) string {
	if auth == nil {
		return ""
	}
	ident := formatAuthIdentity(auth, auth.Provider)
	reason := ""
	if model != "" && len(auth.ModelStates) > 0 {
		if state := existingModelState(auth, model); state != nil {
			reason = cooldownReason(state.StatusMessage, state.Quota, state.LastError)
		}
	}
	if reason == "" {
		reason = cooldownReason(auth.StatusMessage, auth.Quota, auth.LastError)
	}
	if reason == "" {
		reason = "cooldown"
	}
	remaining := "0s"
	if !next.IsZero() && next.After(now) {
		remaining = next.Sub(now).Round(time.Second).String()
	}
	return fmt.Sprintf("[%s, reason=%s, remaining=%s]", ident, reason, remaining)
}

func selectorExcludesZeroWeight(selector Selector) bool {
	if _, weighted := selector.(*WeightedRoundRobinSelector); weighted {
		return true
	}
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		_, weighted := affinity.fallback.(*WeightedRoundRobinSelector)
		return weighted
	}
	return false
}

type routeProvidersContextKey struct{}

func withRouteProviders(ctx context.Context, providers []string) context.Context {
	if ctx == nil || len(providers) == 0 {
		return ctx
	}
	cloned := append([]string(nil), providers...)
	return context.WithValue(ctx, routeProvidersContextKey{}, cloned)
}

func routeProvidersFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	if providers, ok := ctx.Value(routeProvidersContextKey{}).([]string); ok && len(providers) > 0 {
		return providers
	}
	return nil
}

type poolAvailabilitySnapshot struct {
	earliest          time.Time
	hasUnblocked      bool
	hasOtherUnblocked bool
	hasQuotaCooldown  bool
	totalCandidates   int
	otherCandidates   int
}

func (m *Manager) inspectPoolAvailabilityForModelAt(
	ctx context.Context,
	providers []string,
	model string,
	opts cliproxyexecutor.Options,
	now time.Time,
	excluded map[string]struct{},
	ignorePinned bool,
) poolAvailabilitySnapshot {
	if m == nil {
		return poolAvailabilitySnapshot{}
	}
	excludeZeroWeight := selectorExcludesZeroWeight(m.Selector())
	m.mu.RLock()
	defer m.mu.RUnlock()
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := ""
	if !ignorePinned {
		pinnedAuthID = pinnedAuthIDFromMetadata(opts.Metadata)
	}
	providerSet := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if norm := canonicalSchedulingProvider(p); norm != "" && norm != "mixed" {
			providerSet[norm] = struct{}{}
		}
	}
	registryRef := registry.GetGlobalRegistry()
	trimmedModel := strings.TrimSpace(model)
	hasExcluded := len(excluded) > 0

	var snap poolAvailabilitySnapshot
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		if excludeZeroWeight && authWeight(candidate) <= 0 {
			continue
		}
		rawProvider := executorKeyFromAuth(candidate)
		providerKey := canonicalSchedulingProvider(rawProvider)
		if providerKey == "" {
			continue
		}
		if len(providerSet) > 0 {
			if _, match := providerSet[providerKey]; !match {
				continue
			}
		}
		if _, hasExec := m.executorLocked(rawProvider); !hasExec {
			if _, hasNormExec := m.executorLocked(providerKey); !hasNormExec {
				continue
			}
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate) {
			continue
		}
		if trimmedModel != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		snap.totalCandidates++
		isOther := false
		if hasExcluded {
			_, isExcluded := excluded[candidate.ID]
			isOther = !isExcluded
		}
		if isOther {
			snap.otherCandidates++
		}
		checkModel := m.selectionModelForAuth(candidate, model)
		blocked, reason, next := isAuthBlockedForModel(candidate, checkModel, now)
		if !blocked {
			snap.hasUnblocked = true
			if !hasExcluded {
				return snap
			}
			if isOther {
				snap.hasOtherUnblocked = true
				return snap
			}
			continue
		}
		if reason == blockReasonCooldown {
			snap.hasQuotaCooldown = true
		}
		// Count every timed auto-recovery toward the pool's earliest reset,
		// including transient non-cooldown blocks (e.g. a short capacity 429
		// or 502/503 transient_error cooldown), matching how selection computes
		// the earliest availability.
		if reason != blockReasonDisabled && !next.IsZero() && next.After(now) {
			if snap.earliest.IsZero() || next.Before(snap.earliest) {
				snap.earliest = next
			}
		}
	}
	return snap
}

// earliestPoolCooldownForModelAt scans the model's candidate credentials with
// the same filters selection uses. It reports:
//   - earliest: the earliest active timed cooldown recovery instant
//   - hasUnblocked: true when at least one eligible candidate is still available
//   - ok: true when no candidate is available and at least one is in a timed cooldown
func (m *Manager) earliestPoolCooldownForModelAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, now time.Time) (earliest time.Time, hasUnblocked bool, ok bool) {
	snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, nil, false)
	if snap.hasUnblocked {
		return time.Time{}, true, false
	}
	if snap.totalCandidates > 0 && snap.hasQuotaCooldown && !snap.earliest.IsZero() {
		return snap.earliest, false, true
	}
	return time.Time{}, false, false
}

func observeSelectionCooldownDeadline(dst *time.Time, err error, now time.Time) {
	if dst == nil || err == nil {
		return
	}
	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) || cooldown == nil || cooldown.resetIn <= 0 {
		return
	}
	candidate := now.Add(cooldown.resetIn)
	if dst.IsZero() || candidate.Before(*dst) {
		*dst = candidate
	}
}

func (m *Manager) annotatePoolCooldownTerminalError(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time) error {
	return m.annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx, providers, model, opts, lastErr, selectionCooldownDeadline, nil, time.Now())
}

func (m *Manager) annotatePoolCooldownTerminalErrorWithAttempted(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time, attempted map[string]struct{}) error {
	return m.annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx, providers, model, opts, lastErr, selectionCooldownDeadline, attempted, time.Now())
}

func (m *Manager) annotatePoolCooldownTerminalErrorAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time, now time.Time) error {
	return m.annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx, providers, model, opts, lastErr, selectionCooldownDeadline, nil, now)
}

func (m *Manager) annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time, attempted map[string]struct{}, now time.Time) error {
	if m == nil || lastErr == nil {
		return lastErr
	}
	switch statusCodeFromError(lastErr) {
	case http.StatusTooManyRequests:
		var marker interface{ IsModelCooldown() bool }
		if errors.As(lastErr, &marker) && marker != nil && marker.IsModelCooldown() {
			return lastErr
		}
		var existing *poolCooldownTerminalError
		if errors.As(lastErr, &existing) && existing != nil {
			return lastErr
		}
		deadline, hasUnblocked, ok := m.earliestPoolCooldownForModelAt(ctx, providers, model, opts, now)
		if hasUnblocked {
			return lastErr
		}
		if !ok && !selectionCooldownDeadline.IsZero() && selectionCooldownDeadline.After(now) {
			deadline = selectionCooldownDeadline
			ok = true
		}
		if !ok {
			return lastErr
		}
		return &poolCooldownTerminalError{cause: lastErr, deadline: deadline}
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		if isAuthUnavailableError(lastErr) {
			return lastErr
		}
		var existing *poolRetryAfterError
		if errors.As(lastErr, &existing) && existing != nil {
			return lastErr
		}
		if !errorHasRetryAfterSignal(lastErr) {
			return lastErr
		}
		snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, attempted, false)
		if snap.hasOtherUnblocked {
			// At least one eligible credential outside the failed attempt set is
			// currently available, so suppress the single failed credential's backoff.
			return &poolRetryAfterError{cause: lastErr}
		}
		if snap.hasUnblocked {
			return lastErr
		}
		deadline := snap.earliest
		if deadline.IsZero() && !selectionCooldownDeadline.IsZero() && selectionCooldownDeadline.After(now) {
			deadline = selectionCooldownDeadline
		}
		if deadline.IsZero() {
			return lastErr
		}
		return &poolRetryAfterError{cause: lastErr, deadline: deadline}
	default:
		return lastErr
	}
}

// AnnotateMidStreamOverloadRetryAfter reconciles a mid-stream 502/503 Retry-After
// against the credential pool. When another eligible credential for the model is
// currently unblocked across the routed providers, the failed credential's
// Retry-After is suppressed so the client can retry immediately instead of
// stalling on a single-account backoff. When all sibling credentials are blocked
// with timed recovery, Retry-After is clamped to the pool's earliest recovery
// deadline.
func (m *Manager) AnnotateMidStreamOverloadRetryAfter(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, failedAuthID string, err error) error {
	return m.annotateMidStreamOverloadRetryAfterAt(ctx, providers, model, opts, failedAuthID, err, time.Now())
}

func (m *Manager) annotateMidStreamOverloadRetryAfterAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, failedAuthID string, err error, now time.Time) error {
	if m == nil || err == nil {
		return err
	}
	status := statusCodeFromError(err)
	if status != http.StatusBadGateway && status != http.StatusServiceUnavailable {
		return err
	}
	if isAuthUnavailableError(err) {
		return err
	}
	var existing *poolRetryAfterError
	if errors.As(err, &existing) && existing != nil {
		return err
	}
	if !errorHasRetryAfterSignal(err) {
		return err
	}
	var excluded map[string]struct{}
	if trimmedFailed := strings.TrimSpace(failedAuthID); trimmedFailed != "" {
		excluded = map[string]struct{}{trimmedFailed: {}}
	}
	snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, excluded, true)
	if snap.hasOtherUnblocked {
		return &poolRetryAfterError{cause: err}
	}
	if snap.otherCandidates > 0 && !snap.earliest.IsZero() && snap.earliest.After(now) {
		deadline := snap.earliest
		if hint := errorRetryAfterHintDuration(err, now); hint > 0 {
			if failedDeadline := now.Add(hint); failedDeadline.Before(deadline) {
				deadline = failedDeadline
			}
		}
		return &poolRetryAfterError{cause: err, deadline: deadline}
	}
	return err
}

func (m *Manager) warnLogAuthUnavailable(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}, err error) {
	if m == nil || err == nil || !isAuthUnavailableError(err) {
		return
	}
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	providerSet := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if norm := canonicalSchedulingProvider(p); norm != "" && norm != "mixed" {
			providerSet[norm] = struct{}{}
		}
	}
	registryRef := registry.GetGlobalRegistry()

	coolingSummaries := make([]string, 0)
	totalCandidates := 0
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if providerKey == "" {
			continue
		}
		if len(providerSet) > 0 {
			if _, ok := providerSet[providerKey]; !ok {
				continue
			}
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate) {
			continue
		}
		if tried != nil {
			if _, used := tried[candidate.ID]; used {
				continue
			}
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		totalCandidates++
		checkModel := m.selectionModelForAuth(candidate, model)
		blocked, reason, next := isAuthBlockedForModel(candidate, checkModel, now)
		if blocked && reason == blockReasonCooldown {
			coolingSummaries = append(coolingSummaries, authCoolingSummary(candidate, checkModel, next, now))
		}
	}

	if len(coolingSummaries) > 0 {
		sort.Strings(coolingSummaries)
		entry := logEntryWithRequestID(ctx)
		providerText := strings.Join(providers, ",")
		if len(providers) == 1 {
			entry.Warnf("auth unavailable: %d of %d candidate(s) for model %q (provider=%s) are in cooldown: %s", len(coolingSummaries), totalCandidates, model, providerText, strings.Join(coolingSummaries, ", "))
		} else {
			entry.Warnf("auth unavailable: %d of %d candidate(s) for model %q (providers=%s) are in cooldown: %s", len(coolingSummaries), totalCandidates, model, providerText, strings.Join(coolingSummaries, ", "))
		}
	}
}
