package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ClaudeExecutor handles Anthropic Claude over the messages API and keeps bounded
// in-memory thread alias state for OAuth continuations.
// If api_key is unavailable on auth, it falls back to legacy via ClientAdapter.
type ClaudeExecutor struct {
	cfg                     *config.Config
	requestLogProvider      string
	upstreamModelNormalizer func(string) string
	oauthProfileFetcher     claudeOAuthProfileFetcher
	oauthTokenRefresher     claudeOAuthTokenRefresher
	// oauthToolAliases is shared by every ForAPIKey copy of this executor;
	// constructors allocate it so copies made per request reuse one store.
	oauthToolAliases *claudeOAuthToolAliasStore
	// advisorOwners records which credential minted each advisor block.
	// NewClaudeExecutor hands every executor the process-wide store, because
	// the service builds a new executor whenever a Claude credential is
	// (re)bound or the config reloads, and ownership must survive that.
	advisorOwners *helps.ClaudeAdvisorOwnerStore
	// streamDrainTimeout overrides claudeStreamDrainTimeout when positive.
	// Tests set it per executor so no test mutates shared state that a
	// previous test's still-running drain may read.
	streamDrainTimeout time.Duration
}

type claudeOAuthCancellationError struct {
	cause error
}

func (e *claudeOAuthCancellationError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *claudeOAuthCancellationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *claudeOAuthCancellationError) IsRequestScoped() bool {
	return e != nil
}

func newClaudeOAuthCancellationError(ctx context.Context, oauth bool, err error) error {
	if !oauth {
		return nil
	}
	cause := err
	if ctx != nil && ctx.Err() != nil {
		cause = ctx.Err()
	}
	if !errors.Is(cause, context.Canceled) {
		return nil
	}
	return &claudeOAuthCancellationError{cause: cause}
}

func shouldSanitizeClaudeMessagesForUpstream(baseModel string) bool {
	return sigcompat.SignatureProviderFromModelName(baseModel) == sigcompat.SignatureProviderClaude
}

func sanitizeClaudeMessagesForClaudeUpstreamWithDebug(ctx context.Context, body []byte, baseModel string, preserveEmptyThinkingBlocks ...bool) []byte {
	// The internal commentary marker must never reach any upstream, so its
	// restore runs unconditionally, independent of the provider signature
	// sanitization gate below (which non-Claude model names skip entirely).
	sanitized, _ := sigcompat.RestoreCodexCommentaryMarkers(body)
	preserveEmpty := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if shouldSanitizeClaudeMessagesForUpstream(baseModel) || preserveEmpty {
		var report sigcompat.SignatureSanitizeReport
		sanitized, report = sigcompat.SanitizeClaudeMessagesForClaudeUpstream(body, baseModel, preserveEmptyThinkingBlocks...)
		logClaudeSignatureSanitizeReport(ctx, baseModel, report)
	}
	return helps.NormalizeClaudeToolCallIDs(sanitizeClaudeAdvisorToolModels(sanitizeClaudeWebSearchDomains(sanitized)))
}

// Anthropic rejects zero-length text blocks. Other Messages gateways own their
// validation policy, and whitespace-only text is meaningful to callers.
func stripEmptyAnthropicTextBlocks(body []byte, baseURL string) []byte {
	if !isAnthropicUpstreamBase(baseURL) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() || !strings.Contains(messages.Raw, `""`) {
		return body
	}
	// Delete in reverse order so the original message and block indices stay valid.
	turns := messages.Array()
	for i := len(turns) - 1; i >= 0; i-- {
		content := turns[i].Get("content")
		if !content.IsArray() || !strings.Contains(content.Raw, `""`) {
			continue
		}
		parts := content.Array()
		var empty []int
		for j, part := range parts {
			if part.Get("type").String() == "text" && part.Get("text").Raw == `""` {
				empty = append(empty, j)
			}
		}
		if len(empty) == len(parts) && len(empty) > 0 && turns[i].Get("role").String() == "assistant" {
			body, _ = sjson.DeleteBytes(body, fmt.Sprintf("messages.%d", i))
			continue
		}
		for j := len(empty) - 1; j >= 0; j-- {
			body, _ = sjson.DeleteBytes(body, fmt.Sprintf("messages.%d.content.%d", i, empty[j]))
		}
	}
	return body
}

// sanitizeClaudeWebSearchDomains removes empty allowed_domains/blocked_domains
// arrays from built-in web_search tools. Some clients (e.g. litellm) emit an
// empty array instead of omitting the field, and Anthropic rejects it with
// "Empty list of domains is ambiguous. Provide at least one domain or null.".
// Deleting the key is equivalent to leaving it unset.
// sanitizeClaudeAdvisorToolModels strips thinking suffixes from the model
// field of advisor_* server tools so Anthropic receives a valid model ID.
func sanitizeClaudeAdvisorToolModels(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return body
	}
	for idx, tool := range tools.Array() {
		toolType := strings.ToLower(strings.TrimSpace(tool.Get("type").String()))
		if !strings.HasPrefix(toolType, "advisor_") {
			continue
		}
		modelRes := tool.Get("model")
		if !modelRes.Exists() || modelRes.Type != gjson.String {
			continue
		}
		rawModel := strings.TrimSpace(modelRes.String())
		if rawModel == "" {
			continue
		}
		parsed := thinking.ParseSuffix(rawModel)
		baseModel := strings.TrimSpace(parsed.ModelName)
		if !parsed.HasSuffix || baseModel == "" {
			continue
		}
		if updated, errSet := sjson.SetBytes(body, fmt.Sprintf("tools.%d.model", idx), baseModel); errSet == nil {
			body = updated
		}
	}
	return body
}

func sanitizeClaudeWebSearchDomains(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return body
	}
	tools.ForEach(func(index, tool gjson.Result) bool {
		if !strings.HasPrefix(tool.Get("type").String(), "web_search_") {
			return true
		}
		for _, field := range []string{"allowed_domains", "blocked_domains"} {
			value := tool.Get(field)
			if value.Exists() && value.IsArray() && len(value.Array()) == 0 {
				path := fmt.Sprintf("tools.%d.%s", index.Int(), field)
				if updated, errDelete := sjson.DeleteBytes(body, path); errDelete == nil {
					body = updated
				}
			}
		}
		return true
	})
	return body
}

func logClaudeSignatureSanitizeReport(ctx context.Context, baseModel string, report sigcompat.SignatureSanitizeReport) {
	if report.DroppedBlocks == 0 && report.DroppedSignatures == 0 && report.ReplacedSignatures == 0 {
		return
	}

	fields := log.Fields{
		"component":           "signature_sanitizer",
		"executor":            "claude",
		"action":              "sanitize_claude_messages",
		"target_provider":     string(report.TargetProvider),
		"target_model":        baseModel,
		"preserved":           report.Preserved,
		"dropped_blocks":      report.DroppedBlocks,
		"dropped_signatures":  report.DroppedSignatures,
		"replaced_signatures": report.ReplacedSignatures,
	}
	if len(report.Decisions) > 0 {
		decision := report.Decisions[0]
		fields["first_block_kind"] = string(decision.BlockKind)
		fields["first_detected_provider"] = string(decision.DetectedProvider)
		fields["first_reason"] = decision.Reason
	}

	helps.LogWithRequestID(ctx).WithFields(fields).Debug("claude executor: sanitized signature history before upstream")
}

// Anthropic-compatible upstreams may reject or even crash when Claude models
// omit max_tokens. Prefer registered model metadata before using a fallback.
const defaultModelMaxTokens = 1024

// stripTranslatedDefaultMaxTokens removes the translator-synthesized default
// max_tokens from originalTranslated when the caller's original request did not
// explicitly supply an output token limit in the source protocol, allowing
// payload.default rules targeting max_tokens to take effect.
func stripTranslatedDefaultMaxTokens(from sdktranslator.Format, originalPayload, originalTranslated []byte) []byte {
	if len(originalTranslated) == 0 || from == sdktranslator.FormatClaude {
		return originalTranslated
	}
	hasExplicitMaxTokens := func(paths ...string) bool {
		for _, path := range paths {
			if v := gjson.GetBytes(originalPayload, path); v.Exists() && v.Type != gjson.Null {
				return true
			}
		}
		return false
	}
	switch from {
	case sdktranslator.FormatOpenAI:
		if hasExplicitMaxTokens("max_tokens", "max_completion_tokens") {
			return originalTranslated
		}
	case sdktranslator.FormatOpenAIResponse:
		if hasExplicitMaxTokens("max_output_tokens") {
			return originalTranslated
		}
	default:
		return originalTranslated
	}
	stripped, errDelete := sjson.DeleteBytes(originalTranslated, "max_tokens")
	if errDelete != nil {
		return originalTranslated
	}
	return stripped
}

// sharedClaudeAdvisorOwners is the process-wide advisor owner store. It is
// bounded by entry count and TTL (see helps.ClaudeAdvisorOwnerStore).
var sharedClaudeAdvisorOwners = helps.NewClaudeAdvisorOwnerStore()

func NewClaudeExecutor(cfg *config.Config) *ClaudeExecutor {
	return &ClaudeExecutor{
		cfg:              cfg,
		oauthToolAliases: &claudeOAuthToolAliasStore{},
		advisorOwners:    sharedClaudeAdvisorOwners,
	}
}

func (e *ClaudeExecutor) claudeAdvisorOwnerStore() *helps.ClaudeAdvisorOwnerStore {
	claudeOAuthToolAliasStoreInitMu.Lock()
	defer claudeOAuthToolAliasStoreInitMu.Unlock()
	if e.advisorOwners == nil {
		e.advisorOwners = helps.NewClaudeAdvisorOwnerStore()
	}
	return e.advisorOwners
}

func claudeAdvisorCredentialOwner(auth *cliproxyauth.Auth, apiKey string) string {
	if identity := claudeDiagnosticsCredentialIdentity(auth); identity != "" {
		return identity
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		sum := sha256.Sum256([]byte(key))
		return "key:" + hex.EncodeToString(sum[:])
	}
	return ""
}

// stripForeignClaudeAdvisorBlocks removes advisor state minted by another
// credential from body.messages and returns per-request ownership tracking.
func (e *ClaudeExecutor) stripForeignClaudeAdvisorBlocks(ctx context.Context, auth *cliproxyauth.Auth, apiKey string, body []byte) ([]byte, *helps.ClaudeAdvisorRequestState) {
	if e == nil || len(body) == 0 {
		return body, nil
	}
	owner := claudeAdvisorCredentialOwner(auth, apiKey)
	if owner == "" {
		return body, nil
	}
	scope := e.upstreamRequestLogProvider()
	body, state, stripped := e.claudeAdvisorOwnerStore().StripForeignAdvisorBlocks(body, scope, owner)
	if stripped > 0 {
		helps.LogWithRequestID(ctx).WithFields(log.Fields{
			"component":       "advisor_sanitizer",
			"executor":        scope,
			"stripped_blocks": stripped,
		}).Debug("claude executor: stripped foreign advisor blocks before upstream")
	}
	return body, state
}

func (e *ClaudeExecutor) Identifier() string { return "claude" }

func (e *ClaudeExecutor) claudeWebSearchResultCacheScope(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, originalPayload []byte) (string, time.Duration, int) {
	if e == nil || e.cfg == nil || !e.cfg.Client.Codex.WebSearchResultCache.Enabled {
		return "", 0, 0
	}
	if !sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		return "", 0, 0
	}
	sessionKey := xaiReasoningReplayIsolateSessionKey(ctx, codexReasoningReplaySessionKey(ctx, from, req, opts, originalPayload))
	if sessionKey == "" {
		return "", 0, 0
	}
	if credScope := claudeWebSearchResultCacheCredentialScope(auth); credScope != "" {
		sessionKey = credScope + ":" + sessionKey
	}
	cacheCfg := e.cfg.Client.Codex.WebSearchResultCache
	return sessionKey, cacheCfg.EffectiveTTL(), cacheCfg.EffectiveLimit()
}

func claudeWebSearchResultCacheCredentialScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	identity := strings.TrimSpace(auth.ID)
	if identity == "" {
		identity = helps.ClaudeCLIAuthIdentitySeed(auth)
	}
	if identity == "" {
		apiKey, baseURL := claudeCreds(auth)
		identity = strings.TrimSpace(apiKey)
		if identity == "" {
			identity = strings.TrimSpace(baseURL)
		}
	}
	if identity == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(identity))
	return "claude:" + hex.EncodeToString(sum[:8])
}

var _ cliproxyauth.NativeToolSearchSupport = (*ClaudeExecutor)(nil)

// SupportsNativeToolSearch reports whether a credential can receive Codex
// tool_search as Anthropic native tool search (defer_loading tools and
// tool_reference results) for the given upstream model. Anthropic's own origin
// qualifies; a custom base URL qualifies only when native-tool-search is
// enabled for it. Models that predate tool search never qualify, and nothing
// qualifies while upstream.claude.tool-search is off. That switch is read from
// the translator so the executor and the translator always agree on it.
func (e *ClaudeExecutor) SupportsNativeToolSearch(auth *cliproxyauth.Auth, upstreamModel string) bool {
	return e.supportsNativeToolSearch(responsesclaude.ClientToolSearchEnabled(), auth, upstreamModel)
}

func (e *ClaudeExecutor) supportsNativeToolSearch(toolSearch bool, auth *cliproxyauth.Auth, upstreamModel string) bool {
	if !toolSearch || helps.ClaudeModelLacksToolSearch(upstreamModel) {
		return false
	}
	_, baseURL := claudeCreds(auth)
	if baseURL = strings.TrimSpace(baseURL); baseURL == "" || isAnthropicUpstreamBase(baseURL) {
		return true
	}
	if auth != nil && auth.Attributes != nil && strings.EqualFold(strings.TrimSpace(auth.Attributes["native_tool_search"]), "true") {
		return true
	}
	entry := resolveClaudeKeyConfig(e.cfg, auth)
	return entry != nil && entry.NativeToolSearch
}

// applyNativeToolSearchFallback removes Codex tool_search from a Responses
// request before translation when the credential cannot use native tool
// search, so the translated body matches the pre-tool-search translation.
// While upstream.claude.tool-search is off the translator already produces
// that translation from the unmodified request, so nothing is removed.
//
// The returned context pins upstream.claude.tool-search for the rest of the
// request, so this decision and the request and response translations agree
// even if the configuration is reloaded mid-request.
func (e *ClaudeExecutor) applyNativeToolSearchFallback(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, upstreamModel string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (context.Context, cliproxyexecutor.Request, cliproxyexecutor.Options) {
	if from != sdktranslator.FormatOpenAIResponse {
		return ctx, req, opts
	}
	toolSearch := responsesclaude.ClientToolSearchEnabledFor(ctx)
	ctx = responsesclaude.WithClientToolSearch(ctx, toolSearch)
	if !toolSearch {
		return ctx, req, opts
	}
	if !helps.ResponsesHasToolSearch(req.Payload) && !helps.ResponsesHasToolSearch(opts.OriginalRequest) {
		return ctx, req, opts
	}
	if e.supportsNativeToolSearch(toolSearch, auth, upstreamModel) {
		return ctx, req, opts
	}
	req.Payload = helps.StripResponsesToolSearch(req.Payload)
	if len(opts.OriginalRequest) > 0 {
		opts.OriginalRequest = helps.StripResponsesToolSearch(opts.OriginalRequest)
	}
	log.Debugf("claude executor: native tool search unavailable, removed tool_search from request (model=%s)", upstreamModel)
	return ctx, req, opts
}

// pinResponsesSystemItemPlacement decides, before translation, whether the
// OpenAI Responses and Chat Completions translators keep mid-session system
// items in place as role=system turns, which keeps the prompt-cache prefix of
// earlier turns stable. The turn needs the cloaked Claude Code wire, which
// sends the mid-conversation system beta, and a model that accepts it. Strict
// cloaking drops every caller system instruction and rebuild_mid_system_message
// folds the turns into the system field, so both keep the top-level path, as
// does an uncloaked request, which forwards the caller's betas unchanged.
func (e *ClaudeExecutor) pinResponsesSystemItemPlacement(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, upstreamModel string, policy claudeWirePolicy, settings claudeCloakSettings) context.Context {
	if from != sdktranslator.FormatOpenAIResponse && from != sdktranslator.FormatOpenAI {
		return ctx
	}
	inPlace := policy.Cloak &&
		!settings.strictMode &&
		!util.IsClaudeLegacySystemReminderModel(upstreamModel) &&
		!rebuildMidSystemMessageEnabled(e.cfg, auth)
	return translatorcommon.WithClaudeTopLevelSystemItems(ctx, !inPlace)
}

// pinResponsesInlineAdditionalTools decides, before translation, whether
// mid-conversation Responses additional_tools items become in-place role=system
// tool_addition blocks (inline-tools-2026-09-15) instead of mutating Claude's
// top-level tools[]. It requires first-party Anthropic, a cloaked CLI wire that
// emits both mid-conversation-tool-changes and inline-tools betas, and a model
// that accepts them.
func (e *ClaudeExecutor) pinResponsesInlineAdditionalTools(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, baseURL, upstreamModel string, policy claudeWirePolicy) context.Context {
	if from != sdktranslator.FormatOpenAIResponse {
		return ctx
	}
	inline := isAnthropicUpstreamBase(baseURL) &&
		policy.Cloak &&
		!policy.Uncloak &&
		!util.IsClaudeLegacySystemReminderModel(upstreamModel) &&
		!isClaudeSonnet5Model(upstreamModel) &&
		!rebuildMidSystemMessageEnabled(e.cfg, auth) &&
		!e.claudeBetaStripped(claudeInlineToolsBeta) &&
		!e.claudeBetaStripped(claudeMidConvToolChangesBeta)
	return responsesclaude.WithInlineAdditionalTools(ctx, inline)
}

func (e *ClaudeExecutor) claudeBetaStripped(beta string) bool {
	if e == nil || e.cfg == nil {
		return false
	}
	for _, entry := range e.cfg.ClaudeHeaderDefaults.AnthropicBetaStrip {
		if strings.EqualFold(strings.TrimSpace(entry), beta) {
			return true
		}
	}
	return false
}

func (e *ClaudeExecutor) modelLevelCooling() bool {
	return e != nil && e.cfg != nil && e.cfg.Claude.ModelLevelCooling
}

func (e *ClaudeExecutor) upstreamRequestLogProvider() string {
	if provider := strings.TrimSpace(e.requestLogProvider); provider != "" {
		return provider
	}
	return e.Identifier()
}

func (e *ClaudeExecutor) upstreamModel(baseModel string) string {
	if e.upstreamModelNormalizer != nil {
		return e.upstreamModelNormalizer(baseModel)
	}
	return baseModel
}

func (e *ClaudeExecutor) restoreResponseModel(payload []byte, model string) []byte {
	if e.upstreamModelNormalizer == nil || strings.TrimSpace(model) == "" {
		return payload
	}
	return restoreClaudeResponseModel(payload, model)
}

func restoreClaudeResponseModel(payload []byte, model string) []byte {
	if updated, changed := setClaudeResponseModel(payload, model); changed {
		return updated
	}

	trimmed := bytes.TrimSpace(payload)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return payload
	}
	dataIndex := bytes.Index(payload, []byte("data:"))
	if dataIndex < 0 {
		return payload
	}
	rawJSON := bytes.TrimSpace(payload[dataIndex+len("data:"):])
	updated, changed := setClaudeResponseModel(rawJSON, model)
	if !changed {
		return payload
	}
	rebuilt := make([]byte, 0, dataIndex+len("data: ")+len(updated))
	rebuilt = append(rebuilt, payload[:dataIndex]...)
	rebuilt = append(rebuilt, []byte("data: ")...)
	rebuilt = append(rebuilt, updated...)
	return rebuilt
}

func setClaudeResponseModel(payload []byte, model string) ([]byte, bool) {
	if !gjson.ValidBytes(payload) {
		return payload, false
	}
	updated := payload
	changed := false
	for _, path := range []string{"model", "message.model"} {
		if !gjson.GetBytes(updated, path).Exists() {
			continue
		}
		next, errSet := sjson.SetBytes(updated, path, model)
		if errSet != nil {
			continue
		}
		updated = next
		changed = true
	}
	return updated, changed
}

// PrepareRequest injects Claude credentials into the outgoing HTTP request.
func (e *ClaudeExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := claudeCreds(auth)
	useAPIKey := auth != nil && (auth.AuthKind() == cliproxyauth.AuthKindAPIKey || (auth.Attributes != nil && strings.TrimSpace(auth.Attributes["api_key"]) != ""))
	isAnthropicBase := isAnthropicUpstreamURL(req.URL)
	if strings.TrimSpace(apiKey) != "" {
		if isAnthropicBase && useAPIKey {
			req.Header.Del("Authorization")
			req.Header.Set("x-api-key", apiKey)
		} else {
			req.Header.Del("x-api-key")
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	} else {
		req.Header.Del("Authorization")
		req.Header.Del("x-api-key")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Claude credentials into the request and executes it.
func (e *ClaudeExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("claude executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *ClaudeExecutor) SupportsApplyPatch() bool { return e != nil }
