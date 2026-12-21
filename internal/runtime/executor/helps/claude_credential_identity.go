package helps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/tidwall/sjson"
)

// ClaudeAgentSessionUUID maps the downstream agent conversation to one stable UUID,
// preserving native Claude Code session signals.
func ClaudeAgentSessionUUID(headers http.Header, originalPayload, translatedPayload []byte, metadataSets ...map[string]any) string {
	return claudeAgentSessionUUID(headers, originalPayload, translatedPayload, metadataSets...)
}

// ClaudeAgentSessionUUIDForRequest preserves Claude-specific session signals only
// for a confirmed native caller. Other callers use protocol session fields,
// execution metadata, or the stable derived conversation root.
func ClaudeAgentSessionUUIDForRequest(headers http.Header, originalPayload, translatedPayload []byte, confirmedClaudeCode bool, metadataSets ...map[string]any) string {
	if !confirmedClaudeCode {
		headers, originalPayload, translatedPayload = stripUnconfirmedClaudeSessionSignals(headers, originalPayload, translatedPayload)
	}
	return claudeAgentSessionUUID(headers, originalPayload, translatedPayload, metadataSets...)
}

// ClaudeAgentSessionUUIDForRequestWithCredential resolves the outbound Claude
// session UUID for the selected credential. Confirmed native Claude Code
// callers preserve their native session ID, while unconfirmed callers derive a
// deterministic RFC 4122 UUIDv4 scoped to both the conversation and the
// selected credential so different credentials do not share a cloaked
// session_id upstream.
func ClaudeAgentSessionUUIDForRequestWithCredential(headers http.Header, originalPayload, translatedPayload []byte, confirmedClaudeCode bool, auth *cliproxyauth.Auth, apiKey string, metadataSets ...map[string]any) string {
	if confirmedClaudeCode {
		return claudeAgentSessionUUID(headers, originalPayload, translatedPayload, metadataSets...)
	}
	headers, originalPayload, translatedPayload = stripUnconfirmedClaudeSessionSignals(headers, originalPayload, translatedPayload)
	identity := extractClaudeAgentSessionIdentity(headers, originalPayload, translatedPayload, metadataSets...)
	if identity == "" {
		return uuid.NewString()
	}
	credScope := claudeCredentialSessionScope(auth, apiKey)
	if credScope != "" {
		stableInput := "cli-proxy-api\x00claude\x00agent-conversation\x00cred\x00" + credScope + "\x00" + identity
		return claudeDeterministicUUIDv4(stableInput)
	}
	stableInput := "cli-proxy-api\x00claude\x00agent-conversation\x00" + identity
	return claudeDeterministicUUIDv4(stableInput)
}

const openCodeSessionHeader = "X-Opencode-Session-Id"

// ClaudeDatePinSessionIDForRequest returns the credential-independent session
// key used locally for session date pinning. It preserves the
// exact legacy primary identity extraction and SHA-1 UUID derivation so
// existing persisted date pins (including multi-turn message-hash keys) remain
// readable across upgrades and credential switches; this identifier is never
// sent upstream. For non-native OpenCode child requests carrying the parent
// session in X-Session-Id (or X-Session-Affinity) alongside a distinct
// x-opencode-session-id header, the date pin is keyed on x-opencode-session-id
// without changing routing affinity.
func ClaudeDatePinSessionIDForRequest(headers http.Header, originalPayload, translatedPayload []byte, confirmedClaudeCode bool, metadataSets ...map[string]any) string {
	if !confirmedClaudeCode {
		headers, originalPayload, translatedPayload = stripUnconfirmedClaudeSessionSignals(headers, originalPayload, translatedPayload)
	}
	identity := extractClaudeDatePinSessionIdentity(headers, originalPayload, translatedPayload, confirmedClaudeCode, metadataSets...)
	if identity == "" {
		return ""
	}
	if strings.HasPrefix(identity, "claude:") {
		if parsed, errParse := uuid.Parse(strings.TrimPrefix(identity, "claude:")); errParse == nil {
			return parsed.String()
		}
	}
	if parsed, errParse := uuid.Parse(identity); errParse == nil {
		return parsed.String()
	}
	stableInput := "cli-proxy-api\x00claude\x00agent-conversation\x00" + identity
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(stableInput)).String()
}

func stripUnconfirmedClaudeSessionSignals(headers http.Header, originalPayload, translatedPayload []byte) (http.Header, []byte, []byte) {
	headers = headers.Clone()
	for key := range headers {
		if strings.EqualFold(key, "X-Claude-Code-Session-Id") {
			delete(headers, key)
		}
	}
	return headers, withoutClaudeMetadataUserID(originalPayload), withoutClaudeMetadataUserID(translatedPayload)
}

type claudeExecutionMetadataKey struct{}

// WithClaudeExecutionMetadata attaches whether the request had an explicit execution session metadata to ctx.
func WithClaudeExecutionMetadata(ctx context.Context, present bool) context.Context {
	return context.WithValue(ctx, claudeExecutionMetadataKey{}, present)
}

// ClaudeExecutionMetadataFromContext retrieves whether execution metadata was present from ctx.
func ClaudeExecutionMetadataFromContext(ctx context.Context) bool {
	if v, ok := ctx.Value(claudeExecutionMetadataKey{}).(bool); ok {
		return v
	}
	return false
}

// ClaudeRequestHasExecutionMetadata reports whether the request explicitly carried
// an internal execution session metadata key.
func ClaudeRequestHasExecutionMetadata(metadataSets ...map[string]any) bool {
	for _, metadata := range metadataSets {
		if val, ok := metadata[cliproxyexecutor.ExecutionSessionMetadataKey].(string); ok && strings.TrimSpace(val) != "" {
			return true
		}
	}
	return false
}

func extractClaudeDatePinSessionIdentity(headers http.Header, originalPayload, translatedPayload []byte, confirmedClaudeCode bool, metadataSets ...map[string]any) string {
	if !confirmedClaudeCode {
		if openCodeSID := normalizedSessionHeaderValue(headers, openCodeSessionHeader); openCodeSID != "" {
			xSessionID := normalizedSessionHeaderValue(headers, "X-Session-ID")
			xSessionAffinity := ""
			if xSessionID == "" {
				xSessionAffinity = normalizedSessionHeaderValue(headers, "X-Session-Affinity")
			}
			if openCodeSID != xSessionID && (xSessionID != "" || openCodeSID != xSessionAffinity) {
				headerKey := "X-Session-Id"
				if xSessionID == "" && xSessionAffinity != "" {
					headerKey = "X-Session-Affinity"
				}
				if derived := cliproxyauth.ExtractSessionID(http.Header{headerKey: {openCodeSID}}, nil, nil); derived != "" {
					return derived
				}
			}
		}
	}
	return extractClaudeLegacySessionIdentity(headers, originalPayload, translatedPayload, metadataSets...)
}

func normalizedSessionHeaderValue(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	canonical := http.CanonicalHeaderKey(name)
	for _, value := range headers[canonical] {
		if normalized := cliproxysession.NormalizeExplicitID(value); normalized != "" {
			return normalized
		}
	}
	var fallbackKeys []string
	for key := range headers {
		if key != canonical && strings.EqualFold(key, name) {
			fallbackKeys = append(fallbackKeys, key)
		}
	}
	if len(fallbackKeys) == 0 {
		return ""
	}
	sort.Strings(fallbackKeys)
	for _, key := range fallbackKeys {
		for _, value := range headers[key] {
			if normalized := cliproxysession.NormalizeExplicitID(value); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}

func extractClaudeLegacySessionIdentity(headers http.Header, originalPayload, translatedPayload []byte, metadataSets ...map[string]any) string {
	metadata := mergeClaudeSessionMetadata(metadataSets...)
	identity := cliproxyauth.ExtractSessionID(headers, originalPayload, metadata)
	if identity == "" && len(translatedPayload) > 0 {
		identity = cliproxyauth.ExtractSessionID(headers, translatedPayload, metadata)
	}
	return identity
}

func extractClaudeAgentSessionIdentity(headers http.Header, originalPayload, translatedPayload []byte, metadataSets ...map[string]any) string {
	metadata := mergeClaudeSessionMetadata(metadataSets...)
	primary, fallback := cliproxyauth.ExtractSessionIDs(headers, originalPayload, metadata)
	if primary == "" && len(translatedPayload) > 0 {
		primary, fallback = cliproxyauth.ExtractSessionIDs(headers, translatedPayload, metadata)
	}
	// When falling back to message-content hashing (no explicit session signal
	// or derived metadata), anchor on the turn-1 root hash (fallback) so the
	// outbound session_id does not change after the first assistant reply.
	if strings.HasPrefix(primary, "msg:") && strings.HasPrefix(fallback, "msg:") {
		return fallback
	}
	return primary
}

func claudeAgentSessionUUID(headers http.Header, originalPayload, translatedPayload []byte, metadataSets ...map[string]any) string {
	identity := extractClaudeAgentSessionIdentity(headers, originalPayload, translatedPayload, metadataSets...)
	if identity == "" {
		return uuid.NewString()
	}
	if strings.HasPrefix(identity, "claude:") {
		if parsed, errParse := uuid.Parse(strings.TrimPrefix(identity, "claude:")); errParse == nil {
			return parsed.String()
		}
	}
	if parsed, errParse := uuid.Parse(identity); errParse == nil {
		return parsed.String()
	}
	stableInput := "cli-proxy-api\x00claude\x00agent-conversation\x00" + identity
	return claudeDeterministicUUIDv4(stableInput)
}

func claudeDeterministicUUIDv4(seed string) string {
	digest := sha256.Sum256([]byte(seed))
	digest[6] = (digest[6] & 0x0f) | 0x40 // RFC 4122 Version 4
	digest[8] = (digest[8] & 0x3f) | 0x80 // RFC 4122 Variant
	var id uuid.UUID
	copy(id[:], digest[:16])
	return id.String()
}

func claudeCredentialSessionScope(auth *cliproxyauth.Auth, apiKey string) string {
	if auth != nil {
		if id := strings.TrimSpace(auth.ID); id != "" {
			return "id:" + id
		}
		if index := strings.TrimSpace(auth.Index); index != "" {
			return "index:" + index
		}
		if accountUUID := ClaudeCredentialAccountUUID(auth); accountUUID != "" {
			return "account:" + accountUUID
		}
		if deviceIDs := claudeauth.NormalizeDeviceIDPool(claudeauth.ReadDeviceIDPool(&auth.Metadata)); len(deviceIDs) > 0 {
			return "device:" + deviceIDs[0]
		}
		if fileName := strings.TrimSpace(auth.FileName); fileName != "" {
			return "file:" + fileName
		}
	}
	if trimmedKey := strings.TrimSpace(apiKey); trimmedKey != "" {
		sum := sha256.Sum256([]byte(trimmedKey))
		return "key:" + hex.EncodeToString(sum[:16])
	}
	return ""
}

func withoutClaudeMetadataUserID(payload []byte) []byte {
	if len(payload) == 0 {
		return payload
	}
	updated, errDelete := sjson.DeleteBytes(payload, "metadata.user_id")
	if errDelete != nil {
		return payload
	}
	return updated
}

func mergeClaudeSessionMetadata(metadataSets ...map[string]any) map[string]any {
	var merged map[string]any
	for _, metadata := range metadataSets {
		if len(metadata) == 0 {
			continue
		}
		if merged == nil {
			merged = make(map[string]any)
		}
		for key, value := range metadata {
			if _, exists := merged[key]; !exists {
				merged[key] = value
			}
		}
	}
	return merged
}

// EnsureClaudeCredentialDevicePoolRequired initializes a credential device pool locally.
func EnsureClaudeCredentialDevicePoolRequired(_ context.Context, auth *cliproxyauth.Auth) ([]string, error) {
	if auth == nil {
		return nil, fmt.Errorf("ensure Claude credential device pool: auth is nil")
	}
	rawCredentialDeviceIDs := claudeauth.ReadDeviceIDPool(&auth.Metadata)
	if claudeauth.HasCanonicalDeviceIDPool(rawCredentialDeviceIDs) {
		return claudeauth.NormalizeDeviceIDPool(rawCredentialDeviceIDs), nil
	}
	deviceIDs, _, errEnsure := claudeauth.EnsureDeviceIDPoolFor(&auth.Metadata)
	return deviceIDs, errEnsure
}

// ClaudeCredentialAccountUUID returns the selected upstream credential's account UUID.
func ClaudeCredentialAccountUUID(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	for _, key := range []string{"account_uuid", "accountUuid"} {
		value := strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, key))
		if value != "" {
			return value
		}
	}
	return ""
}

type claudeCredentialMetadataRequestError struct {
	cause error
}

func (e *claudeCredentialMetadataRequestError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *claudeCredentialMetadataRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *claudeCredentialMetadataRequestError) StatusCode() int {
	if e == nil {
		return 0
	}
	return http.StatusBadRequest
}

func (e *claudeCredentialMetadataRequestError) IsRequestScoped() bool {
	return e != nil
}

func newClaudeCredentialMetadataRequestError(err error) error {
	if err == nil {
		return nil
	}
	return &claudeCredentialMetadataRequestError{cause: err}
}

// ApplyClaudeCredentialMetadata rewrites the identity exception shared by native and cloaked OAuth requests.
func ApplyClaudeCredentialMetadata(payload []byte, auth *cliproxyauth.Auth, sessionID string) ([]byte, string, error) {
	if auth == nil {
		return nil, "", fmt.Errorf("apply Claude credential metadata: auth is nil")
	}
	metadata, metadataPresent, errMetadata := uniqueClaudeJSONObjectMember(payload, "metadata")
	if errMetadata != nil {
		return nil, "", newClaudeCredentialMetadataRequestError(fmt.Errorf("apply Claude credential metadata: %w", errMetadata))
	}
	var existing string
	if metadataPresent {
		trimmedMetadata := bytes.TrimSpace(metadata)
		if len(trimmedMetadata) >= 2 && trimmedMetadata[0] == '{' {
			userID, userIDPresent, errUserID := uniqueClaudeJSONObjectMember(trimmedMetadata, "user_id")
			if errUserID != nil {
				return nil, "", newClaudeCredentialMetadataRequestError(fmt.Errorf("apply Claude credential metadata: metadata: %w", errUserID))
			}
			if userIDPresent && json.Unmarshal(userID, &existing) != nil {
				existing = ""
			}
		}
	}

	deviceIDs, _, errDeviceIDs := claudeauth.EnsureDeviceIDPoolFor(&auth.Metadata)
	if errDeviceIDs != nil {
		return nil, "", errDeviceIDs
	}
	deviceID, errDeviceID := claudeauth.SelectDeviceID(deviceIDs, sessionID)
	if errDeviceID != nil {
		return nil, "", errDeviceID
	}
	accountUUID := ClaudeCredentialAccountUUID(auth)
	if accountUUID == "" {
		return nil, "", fmt.Errorf("apply Claude credential metadata: account UUID is empty")
	}

	encoded, errIdentity := rebuildClaudeMetadataUserID(existing, deviceID, accountUUID, sessionID)
	if errIdentity != nil {
		return nil, "", newClaudeCredentialMetadataRequestError(fmt.Errorf("apply Claude credential metadata: %w", errIdentity))
	}
	updated, errSet := sjson.SetBytes(payload, "metadata.user_id", string(encoded))
	if errSet != nil {
		return nil, "", fmt.Errorf("set Claude credential metadata: %w", errSet)
	}
	return updated, deviceID, nil
}

type claudeJSONMember struct {
	key   string
	value json.RawMessage
}

func uniqueClaudeJSONObjectMember(raw []byte, target string) ([]byte, bool, error) {
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) || len(raw) < 2 || raw[0] != '{' {
		return nil, false, fmt.Errorf("request must be a JSON object")
	}

	position := 1
	found := false
	var value []byte
	for {
		position = skipClaudeJSONWhitespace(raw, position)
		if position >= len(raw) {
			return nil, false, fmt.Errorf("unterminated JSON object")
		}
		if raw[position] == '}' {
			break
		}
		keyStart := position
		keyEnd := skipClaudeJSONString(raw, keyStart)
		var key string
		if errUnmarshal := json.Unmarshal(raw[keyStart:keyEnd], &key); errUnmarshal != nil {
			return nil, false, fmt.Errorf("decode JSON object key: %w", errUnmarshal)
		}
		position = skipClaudeJSONWhitespace(raw, keyEnd)
		if position >= len(raw) || raw[position] != ':' {
			return nil, false, fmt.Errorf("JSON object key %q is missing a value", key)
		}
		position = skipClaudeJSONWhitespace(raw, position+1)
		valueStart := position
		position = skipClaudeJSONValue(raw, position)
		if key == target {
			if found {
				return nil, false, fmt.Errorf("duplicate JSON object key %q", target)
			}
			found = true
			value = raw[valueStart:position]
		}
		position = skipClaudeJSONWhitespace(raw, position)
		if position < len(raw) && raw[position] == ',' {
			position++
			continue
		}
		if position >= len(raw) || raw[position] != '}' {
			return nil, false, fmt.Errorf("JSON object key %q has an invalid terminator", key)
		}
	}
	return value, found, nil
}

func skipClaudeJSONWhitespace(raw []byte, position int) int {
	for position < len(raw) {
		switch raw[position] {
		case ' ', '\t', '\r', '\n':
			position++
		default:
			return position
		}
	}
	return position
}

func skipClaudeJSONString(raw []byte, position int) int {
	if position >= len(raw) || raw[position] != '"' {
		return position
	}
	position++
	for position < len(raw) {
		switch raw[position] {
		case '\\':
			position += 2
		case '"':
			return position + 1
		default:
			position++
		}
	}
	return position
}

func skipClaudeJSONValue(raw []byte, position int) int {
	if position >= len(raw) {
		return position
	}
	switch raw[position] {
	case '"':
		return skipClaudeJSONString(raw, position)
	case '{', '[':
		stack := []byte{raw[position]}
		position++
		for position < len(raw) && len(stack) > 0 {
			switch raw[position] {
			case '"':
				position = skipClaudeJSONString(raw, position)
				continue
			case '{', '[':
				stack = append(stack, raw[position])
			case '}', ']':
				stack = stack[:len(stack)-1]
			}
			position++
		}
		return position
	default:
		for position < len(raw) {
			switch raw[position] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return position
			default:
				position++
			}
		}
		return position
	}
}

func rebuildClaudeMetadataUserID(existing, deviceID, accountUUID, sessionID string) ([]byte, error) {
	extras := make([]claudeJSONMember, 0)
	rawExisting := []byte(strings.TrimSpace(existing))
	if json.Valid(rawExisting) && len(rawExisting) >= 2 && rawExisting[0] == '{' {
		decoder := json.NewDecoder(bytes.NewReader(rawExisting))
		_, _ = decoder.Token()
		seen := make(map[string]bool)
		for decoder.More() {
			token, errToken := decoder.Token()
			if errToken != nil {
				return nil, errToken
			}
			key, ok := token.(string)
			if !ok {
				return nil, fmt.Errorf("metadata.user_id contains a non-string key")
			}
			if seen[key] {
				return nil, fmt.Errorf("metadata.user_id contains duplicate key %q", key)
			}
			seen[key] = true
			var value json.RawMessage
			if errDecode := decoder.Decode(&value); errDecode != nil {
				return nil, errDecode
			}
			switch key {
			case "device_id", "account_uuid", "session_id":
			case "parent_session_id":
				extras = append(extras, claudeJSONMember{key: key, value: value})
			}
		}
	}

	var output bytes.Buffer
	output.WriteString(`{"device_id":`)
	writeClaudeJSONQuoted(&output, deviceID)
	output.WriteString(`,"account_uuid":`)
	writeClaudeJSONQuoted(&output, accountUUID)
	output.WriteString(`,"session_id":`)
	writeClaudeJSONQuoted(&output, sessionID)
	for _, extra := range extras {
		output.WriteByte(',')
		writeClaudeJSONQuoted(&output, extra.key)
		output.WriteByte(':')
		output.Write(extra.value)
	}
	output.WriteByte('}')
	return output.Bytes(), nil
}

func writeClaudeJSONQuoted(output *bytes.Buffer, value string) {
	encoded, _ := json.Marshal(value)
	output.Write(encoded)
}
