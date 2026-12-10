package session

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

const (
	canonicalTurnVersion      = "cpa-session-turn-v1"
	largePartThreshold        = 16 * 1024
	sparseFingerprintBytes    = 12 * 1024
	defaultMatcherMaxTurns    = 1024
	defaultMatcherMaxGroups   = 4096
	defaultMatcherMaxPrefixes = 262144
	maxCanonicalTurns         = 4096
	maxCanonicalPartsPerTurn  = 256
	minCompactionOverlapTurns = 2
	maxCompactionProbeWindow  = 32
	maxTailsPerKey            = 16
)

var (
	iso8601Pattern = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	uuidPattern    = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}\b`)
	thinkPattern   = regexp.MustCompile(`(?is)\s*<(?:think|thinking)>.*?</(?:think|thinking)>\s*`)
)

// CanonicalPart is a normalized logical part of a conversation turn.
// Large values are represented by a bounded sparse sample and retain their original size.
type CanonicalPart struct {
	Kind         string `json:"kind"`
	MIME         string `json:"mime,omitempty"`
	Value        string `json:"value"`
	Digest       string `json:"digest,omitempty"`
	OriginalSize int    `json:"original_size,omitempty"`
	Sampled      bool   `json:"sampled,omitempty"`
}

// CanonicalTurn is a protocol-independent conversation turn.
type CanonicalTurn struct {
	Role  string          `json:"role"`
	Parts []CanonicalPart `json:"parts"`
}

// FastTurnFingerprint returns a deterministic, bounded fingerprint for one turn.
// Values larger than 16 KiB are represented by a 12 KiB head/middle/tail sample and full digest.
func FastTurnFingerprint(turn CanonicalTurn) string {
	turn = normalizeCanonicalTurn(turn)
	hash := sha256.New()
	writeFingerprintField(hash, canonicalTurnVersion)
	writeFingerprintField(hash, turn.Role)
	for _, part := range turn.Parts {
		writeFingerprintField(hash, part.Kind)
		writeFingerprintField(hash, part.MIME)
		writeFingerprintField(hash, strconv.Itoa(part.OriginalSize))
		if turn.Role != "system" || !part.Sampled {
			writeFingerprintField(hash, part.Digest)
		}
		value := part.Value
		if !part.Sampled && (part.OriginalSize > largePartThreshold || len(value) > largePartThreshold) {
			value = sparseSample(value, sparseFingerprintBytes)
		}
		writeFingerprintField(hash, value)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func writeFingerprintField(hash interface{ Write([]byte) (int, error) }, value string) {
	_, _ = hash.Write([]byte(strconv.Itoa(len(value))))
	_, _ = hash.Write([]byte(":"))
	_, _ = hash.Write([]byte(value))
	_, _ = hash.Write([]byte("\x00"))
}

// ExtractCanonicalTurns extracts all logical turns from the five supported inbound protocols.
// Invalid or empty payloads return an empty slice.
func ExtractCanonicalTurns(format sdktranslator.Format, payload []byte) []CanonicalTurn {
	if len(payload) == 0 {
		return nil
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.Exists() {
		return nil
	}
	if format == "" {
		format = inferCanonicalFormat(root)
	}

	turns := make([]CanonicalTurn, 0)
	switch {
	case formatEqual(format, sdktranslator.FormatClaude):
		appendMessagesTurns(&turns, root, true)
	case formatEqual(format, sdktranslator.FormatOpenAIResponse), formatEqual(format, sdktranslator.FormatCodex):
		appendResponsesTurns(&turns, root)
	default:
		appendMessagesTurns(&turns, root, false)
	}
	return normalizeCanonicalTurns(turns)
}

func isPresentJSON(value gjson.Result) bool {
	return value.Exists() && value.Type != gjson.Null
}

func inferCanonicalFormat(root gjson.Result) sdktranslator.Format {
	if isPresentJSON(root.Get("instructions")) {
		return sdktranslator.FormatOpenAIResponse
	}
	if isPresentJSON(root.Get("input")) {
		return sdktranslator.FormatOpenAIResponse
	}
	if isPresentJSON(root.Get("system")) {
		return sdktranslator.FormatClaude
	}
	return sdktranslator.FormatOpenAI
}

func appendMessagesTurns(turns *[]CanonicalTurn, root gjson.Result, includeTopLevelSystem bool) {
	if includeTopLevelSystem {
		if system := root.Get("system"); isPresentJSON(system) {
			appendTurn(turns, "system", canonicalPartsFromJSON(system, true))
		}
	}
	root.Get("messages").ForEach(func(_, message gjson.Result) bool {
		if !hasCanonicalTurnCapacity(turns) {
			return false
		}
		role := canonicalRole(message.Get("role").String())
		if role == "" {
			role = "unknown"
		}
		maskSystem := role == "system"
		content := message.Get("content")
		parts := canonicalPartsFromJSON(content, maskSystem)
		for _, key := range []string{"tool_calls", "tool_call", "function_call", "tool_use"} {
			if value := message.Get(key); isPresentJSON(value) {
				parts = append(parts, canonicalPartsFromJSON(value, maskSystem)...)
			}
		}
		if len(parts) == 0 && !content.Exists() {
			parts = canonicalPartsFromJSON(message, maskSystem)
		}
		appendTurn(turns, role, parts)
		return true
	})
}

func appendResponsesTurns(turns *[]CanonicalTurn, root gjson.Result) {
	if instructions := root.Get("instructions"); isPresentJSON(instructions) {
		appendTurn(turns, "system", canonicalPartsFromJSON(instructions, true))
	}
	if !hasCanonicalTurnCapacity(turns) {
		return
	}
	input := root.Get("input")
	if !isPresentJSON(input) {
		return
	}
	if input.Type == gjson.String {
		appendTurn(turns, "user", canonicalPartsFromJSON(input, false))
		return
	}
	input.ForEach(func(_, item gjson.Result) bool {
		if !hasCanonicalTurnCapacity(turns) {
			return false
		}
		typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
		if typ == "reasoning" || typ == "response.output_text" {
			return true
		}
		role := canonicalRole(item.Get("role").String())
		switch {
		case role != "":
		case strings.Contains(typ, "function_call_output") || strings.Contains(typ, "tool_result"):
			role = "tool"
		case strings.Contains(typ, "function_call") || strings.Contains(typ, "tool_call"):
			role = "assistant"
		case strings.Contains(typ, "compaction"):
			role = "system"
		default:
			role = "unknown"
		}
		maskSystem := role == "system"
		content := item.Get("content")
		parts := canonicalPartsFromJSON(content, maskSystem)
		if len(parts) == 0 && !content.Exists() {
			parts = canonicalPartsFromJSON(item, maskSystem)
		}
		appendTurn(turns, role, parts)
		return true
	})
}

func appendTurn(turns *[]CanonicalTurn, role string, parts []CanonicalPart) {
	if !hasCanonicalTurnCapacity(turns) || len(parts) == 0 {
		return
	}
	*turns = append(*turns, CanonicalTurn{Role: role, Parts: limitCanonicalParts(nil, parts)})
}

func hasCanonicalTurnCapacity(turns *[]CanonicalTurn) bool {
	return turns != nil && len(*turns) < maxCanonicalTurns
}

func canonicalPartsFromJSON(value gjson.Result, maskSystemDynamics bool) []CanonicalPart {
	if !isPresentJSON(value) {
		return nil
	}
	switch value.Type {
	case gjson.String:
		return []CanonicalPart{canonicalTextPart(value, maskSystemDynamics)}
	case gjson.Number, gjson.True, gjson.False:
		return []CanonicalPart{{Kind: "value", Value: value.Raw, OriginalSize: len(value.Raw)}}
	case gjson.JSON:
		if isReasoningJSONPart(value) {
			return nil
		}
		if value.IsArray() {
			parts := make([]CanonicalPart, 0, maxCanonicalPartsPerTurn+1)
			var droppedCount int
			value.ForEach(func(_, child gjson.Result) bool {
				if !isPresentJSON(child) {
					return true
				}
				if len(parts) >= maxCanonicalPartsPerTurn {
					droppedCount++
					return true
				}
				childParts := canonicalPartsFromJSON(child, maskSystemDynamics)
				parts = limitCanonicalParts(parts, childParts)
				return true
			})
			if droppedCount > 0 {
				parts = limitCanonicalPartsCount(parts, droppedCount)
			}
			return parts
		}
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		if text := value.Get("text"); text.Type == gjson.String {
			textPart := canonicalTextPart(text, maskSystemDynamics)
			if textPart.Value != "" ||
				(!isPresentJSON(value.Get("content")) && !isPresentJSON(value.Get("parts")) && !isToolPartType(typ) && !hasMediaField(value)) {
				return []CanonicalPart{textPart}
			}
		}
		content := value.Get("content")
		if isPresentJSON(content) {
			return canonicalPartsFromJSON(content, maskSystemDynamics)
		}
		parts := value.Get("parts")
		if isPresentJSON(parts) {
			return canonicalPartsFromJSON(parts, maskSystemDynamics)
		}
		if typ == "input_text" || typ == "output_text" || typ == "text" {
			if text := value.Get("text"); isPresentJSON(text) {
				return []CanonicalPart{canonicalTextPart(text, maskSystemDynamics)}
			}
		}
		if isToolPartType(typ) {
			return []CanonicalPart{canonicalToolJSONPart("tool:"+typ, value)}
		}
		if hasMediaField(value) {
			return []CanonicalPart{canonicalToolJSONPart("media", value)}
		}
		if content.Exists() || parts.Exists() {
			return nil
		}
		return []CanonicalPart{canonicalToolJSONPart("json", value)}
	default:
		return []CanonicalPart{canonicalJSONPart("value", value)}
	}
}

func hasMediaField(value gjson.Result) bool {
	return isPresentJSON(value.Get("image_url")) ||
		isPresentJSON(value.Get("inlineData")) ||
		isPresentJSON(value.Get("inline_data")) ||
		isPresentJSON(value.Get("fileData")) ||
		isPresentJSON(value.Get("file_data")) ||
		isPresentJSON(value.Get("source"))
}

func canonicalTextPart(value gjson.Result, maskSystemDynamics bool) CanonicalPart {
	text := normalizeText(value.String(), maskSystemDynamics)
	if len(text) > largePartThreshold {
		return CanonicalPart{
			Kind:         "text",
			Value:        sparseSample(text, sparseFingerprintBytes),
			Digest:       computeHexSHA256(text),
			OriginalSize: len(text),
			Sampled:      true,
		}
	}
	return CanonicalPart{Kind: "text", Value: text, OriginalSize: len(text)}
}

func canonicalJSONPart(kind string, value gjson.Result) CanonicalPart {
	return canonicalJSONPartRaw(kind, value.Raw)
}

func canonicalToolJSONPart(kind string, value gjson.Result) CanonicalPart {
	return canonicalJSONPartRaw(kind, stripVolatileToolFields(value))
}

// stripVolatileToolFields drops volatile thought signature keys (top level and under
// extra_content / extraContent / .google) from a tool, media or generic JSON part so
// they do not perturb fingerprints. Objects are always rebuilt with compact framing
// so sampled large payloads fingerprint stably.
func stripVolatileToolFields(value gjson.Result) string {
	if !value.IsObject() {
		return value.Raw
	}
	var pairs []string
	value.ForEach(func(key, val gjson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		case "extra_content", "extraContent":
			if val.IsObject() {
				rebuiltExtra, keepExtra := stripVolatileExtraContentObject(val)
				if !keepExtra {
					return true
				}
				pairs = append(pairs, key.Raw+":"+rebuiltExtra)
				return true
			}
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	return "{" + strings.Join(pairs, ",") + "}"
}

func stripVolatileExtraContentObject(extra gjson.Result) (string, bool) {
	var pairs []string
	extra.ForEach(func(key, val gjson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		case "google":
			if val.IsObject() {
				rebuiltGoogle, keepGoogle := stripVolatileGoogleObject(val)
				if !keepGoogle {
					return true
				}
				pairs = append(pairs, key.Raw+":"+rebuiltGoogle)
				return true
			}
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	if len(pairs) == 0 {
		return "", false
	}
	return "{" + strings.Join(pairs, ",") + "}", true
}

func stripVolatileGoogleObject(google gjson.Result) (string, bool) {
	var pairs []string
	google.ForEach(func(key, val gjson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	if len(pairs) == 0 {
		return "", false
	}
	return "{" + strings.Join(pairs, ",") + "}", true
}

func canonicalJSONPartRaw(kind, raw string) CanonicalPart {
	if len(raw) > largePartThreshold {
		return CanonicalPart{
			Kind:         kind,
			Value:        sparseSample(raw, sparseFingerprintBytes),
			Digest:       computeHexSHA256(raw),
			OriginalSize: len(raw),
			Sampled:      true,
		}
	}
	var decoded any
	if errUnmarshal := json.Unmarshal([]byte(raw), &decoded); errUnmarshal == nil {
		if encoded, errMarshal := json.Marshal(decoded); errMarshal == nil {
			raw = string(encoded)
		}
	}
	return CanonicalPart{Kind: kind, Value: raw, OriginalSize: len(raw)}
}

func computeHexSHA256(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// limitCanonicalParts keeps a single turn bounded so a pathological payload with an
// unbounded number of parts cannot blow up the fingerprint input. Dropped parts are
// folded into one deterministic marker part that records their count, so the same
// input still produces the same fingerprint.
func limitCanonicalParts(parts, added []CanonicalPart) []CanonicalPart {
	if len(added) == 0 {
		return parts
	}
	var existingDropped int
	hasAddedMarker := false
	if len(added) > 0 && added[len(added)-1].Kind == "value" && strings.HasPrefix(added[len(added)-1].Value, "<truncated:") {
		hasAddedMarker = true
		existingDropped = added[len(added)-1].OriginalSize
		added = added[:len(added)-1]
	}

	space := maxCanonicalPartsPerTurn - len(parts)
	if space <= 0 {
		return limitCanonicalPartsCount(parts, len(added)+existingDropped)
	}

	if len(added) > space {
		dropped := (len(added) - space) + existingDropped
		parts = append(parts, added[:space]...)
		return limitCanonicalPartsCount(parts, dropped)
	}

	parts = append(parts, added...)
	if hasAddedMarker || existingDropped > 0 {
		return limitCanonicalPartsCount(parts, existingDropped)
	}
	return parts
}

func limitCanonicalPartsCount(parts []CanonicalPart, dropped int) []CanonicalPart {
	if dropped <= 0 {
		return parts
	}
	if len(parts) > 0 && parts[len(parts)-1].Kind == "value" && strings.HasPrefix(parts[len(parts)-1].Value, "<truncated:") {
		marker := &parts[len(parts)-1]
		marker.OriginalSize += dropped
		marker.Value = "<truncated:" + strconv.Itoa(marker.OriginalSize) + " parts>"
		return parts
	}
	parts = append(parts, CanonicalPart{
		Kind:         "value",
		Value:        "<truncated:" + strconv.Itoa(dropped) + " parts>",
		OriginalSize: dropped,
	})
	return parts
}

func isReasoningJSONPart(value gjson.Result) bool {
	if value.Type != gjson.JSON || value.IsArray() {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
	if typ == "thinking" || typ == "reasoning" || typ == "thought" || strings.Contains(typ, "reasoning") {
		return true
	}
	return value.Get("thought").Type == gjson.True && value.Get("thought").Bool()
}

func isToolPartType(value string) bool {
	return strings.Contains(value, "tool") || strings.Contains(value, "function_call") || value == "function"
}

func canonicalRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return "system"
	case "assistant", "model", "ai":
		return "assistant"
	case "tool", "function":
		return "tool"
	case "user":
		return "user"
	default:
		return strings.ToLower(strings.TrimSpace(role))
	}
}

func normalizeCanonicalTurns(turns []CanonicalTurn) []CanonicalTurn {
	if len(turns) == 0 {
		return nil
	}
	capacity := len(turns)
	if capacity > maxCanonicalTurns {
		capacity = maxCanonicalTurns
	}
	normalized := make([]CanonicalTurn, 0, capacity)
	for _, turn := range turns {
		turn = normalizeCanonicalTurn(turn)
		if turn.Role == "" || len(turn.Parts) == 0 {
			continue
		}
		normalized = append(normalized, turn)
		if len(normalized) >= maxCanonicalTurns {
			break
		}
	}
	return normalized
}

func normalizeCanonicalTurn(turn CanonicalTurn) CanonicalTurn {
	turn.Role = canonicalRole(turn.Role)
	parts := make([]CanonicalPart, 0, len(turn.Parts))
	for _, part := range turn.Parts {
		if part.Value == "" {
			continue
		}
		part.Kind = strings.ToLower(strings.TrimSpace(part.Kind))
		part.MIME = strings.ToLower(strings.TrimSpace(part.MIME))
		if part.OriginalSize <= 0 {
			part.OriginalSize = len(part.Value)
		}
		if part.Kind == "text" {
			if turn.Role == "system" {
				part.Value = normalizeText(part.Value, true)
			} else if !part.Sampled {
				part.Value = normalizeText(part.Value, false)
			}
			if !part.Sampled {
				part.OriginalSize = len(part.Value)
			}
		}
		if part.Value != "" {
			parts = append(parts, part)
		}
	}
	parts = limitCanonicalParts(nil, parts)
	toolIndexes := make([]int, 0)
	toolParts := make([]CanonicalPart, 0)
	for index, part := range parts {
		if strings.HasPrefix(part.Kind, "tool:") || strings.Contains(part.Kind, "function_call") {
			toolIndexes = append(toolIndexes, index)
			toolParts = append(toolParts, part)
		}
	}
	if len(toolParts) > 1 {
		sort.SliceStable(toolParts, func(i, j int) bool {
			if toolParts[i].Value != toolParts[j].Value {
				return toolParts[i].Value < toolParts[j].Value
			}
			return toolParts[i].Digest < toolParts[j].Digest
		})
		for index, partIndex := range toolIndexes {
			parts[partIndex] = toolParts[index]
		}
	}
	turn.Parts = parts
	return turn
}

func normalizeText(value string, maskSystemDynamics bool) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = thinkPattern.ReplaceAllString(value, " ")
	if maskSystemDynamics {
		value = iso8601Pattern.ReplaceAllString(value, "<timestamp>")
		value = uuidPattern.ReplaceAllString(value, "<uuid>")
	}
	return strings.TrimSpace(value)
}

func sparseSample(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	head := limit / 3
	middle := limit / 3
	tail := limit - head - middle
	middleStart := (len(value) - middle) / 2
	return value[:head] + value[middleStart:middleStart+middle] + value[len(value)-tail:]
}

func formatEqual(left, right sdktranslator.Format) bool {
	return strings.EqualFold(strings.TrimSpace(left.String()), strings.TrimSpace(right.String()))
}

// MerklePrefixMatch describes the best known affinity match for a request.
type MerklePrefixMatch struct {
	AuthID          string
	SessionID       string
	ParentSessionID string
	PrefixLength    int
	IsFork          bool
	IsCompaction    bool
	NodeKind        string
	AccessNumber    uint64
}

// MerklePrefixMatcherConfig controls the bounded in-memory LCP index.
type MerklePrefixMatcherConfig struct {
	TTL       time.Duration
	MaxTurns  int
	MaxGroups int
	// MaxPrefixes bounds group-to-prefix index entries, not just groups.
	MaxPrefixes int
	// NowFunc provides a mockable clock for deterministic TTL/expiration tests.
	NowFunc func() time.Time
}

// MerklePrefixMatcher stores rolling Merkle prefixes and their selected auth bindings.
// It ignores prefixes that contain only system instructions, because a shared system
// prompt is not enough evidence that two requests belong to the same conversation.
// It is safe for concurrent use and has no background goroutine.
type MerklePrefixMatcher struct {
	mu            sync.Mutex
	ttl           time.Duration
	maxTurns      int
	maxGroups     int
	maxPrefixes   int
	nowFunc       func() time.Time
	groups        map[string]*lcpNamespace
	lru           *list.List
	lruElements   map[*lcpGroup]*list.Element
	groupCount    int
	prefixCount   int
	accessCounter uint64
	operations    uint64
}

type lcpNamespace struct {
	groups   map[string]*lcpGroup
	prefixes map[string]map[string]*lcpGroup
	tails    map[string]map[*lcpGroup]struct{}
}

type lcpGroup struct {
	key               string
	namespace         string
	authID            string
	sessionID         string
	parentSessionID   string
	minPrefixLength   int
	isFork            bool
	isCompaction      bool
	nodeKind          string
	environmentDigest string
	fingerprints      []string
	tailFingerprints  []string
	prefixKeys        []string
	expiresAt         time.Time
	lastAccessNumber  uint64
	// unboundAccessNumber records the access generation at which UnbindSessionBefore
	// cleared authID; zero while the group is bound.
	unboundAccessNumber uint64
}

// NewMerklePrefixMatcher creates a bounded matcher with a one-hour default TTL.
func NewMerklePrefixMatcher(ttl time.Duration) *MerklePrefixMatcher {
	return NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: ttl})
}

// NewMerklePrefixMatcherWithConfig creates a matcher with explicit resource bounds.
func NewMerklePrefixMatcherWithConfig(cfg MerklePrefixMatcherConfig) *MerklePrefixMatcher {
	if cfg.TTL <= 0 {
		cfg.TTL = time.Hour
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = defaultMatcherMaxTurns
	}
	if cfg.MaxGroups <= 0 {
		cfg.MaxGroups = defaultMatcherMaxGroups
	}
	if cfg.MaxPrefixes <= 0 {
		cfg.MaxPrefixes = defaultMatcherMaxPrefixes
	}
	if cfg.MaxPrefixes < cfg.MaxTurns {
		cfg.MaxPrefixes = cfg.MaxTurns
	}
	nowFunc := cfg.NowFunc
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &MerklePrefixMatcher{
		ttl:         cfg.TTL,
		maxTurns:    cfg.MaxTurns,
		maxGroups:   cfg.MaxGroups,
		maxPrefixes: cfg.MaxPrefixes,
		nowFunc:     nowFunc,
		groups:      make(map[string]*lcpNamespace),
		lru:         list.New(),
		lruElements: make(map[*lcpGroup]*list.Element),
	}
}

func (m *MerklePrefixMatcher) now() time.Time {
	if m != nil && m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

// Prepare returns bounded turn fingerprints and the first eligible prefix boundary.
// The returned fingerprints can be retained in request-scoped metadata.
func (m *MerklePrefixMatcher) Prepare(turns []CanonicalTurn) ([]string, int) {
	if m == nil {
		return nil, 0
	}
	return m.fingerprints(turns), minimumAffinityPrefixLength(turns)
}

// PrepareExt returns bounded turn fingerprints, the first eligible prefix boundary,
// actual trailing turn fingerprints, and the environment digest across all system turns.
func (m *MerklePrefixMatcher) PrepareExt(turns []CanonicalTurn) (fingerprints []string, minPrefixLength int, tailFingerprints []string, envDigest string) {
	if m == nil {
		return nil, 0, nil, ""
	}
	return m.fingerprints(turns), minimumAffinityPrefixLength(turns), m.tailFingerprints(turns), EnvironmentDigest(turns)
}

// EnvironmentDigest computes a deterministic SHA-256 digest across all system and developer turns in a conversation.
func EnvironmentDigest(turns []CanonicalTurn) string {
	hash := sha256.New()
	hasSystem := false
	for _, turn := range turns {
		if canonicalRole(turn.Role) == "system" {
			hasSystem = true
			writeFingerprintField(hash, FastTurnFingerprint(turn))
		}
	}
	if !hasSystem {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func fallbackEnvironmentDigest(fingerprints []string, minPrefixLength int) string {
	if minPrefixLength <= 1 || len(fingerprints) == 0 {
		return ""
	}
	systemTurnsCount := minPrefixLength - 1
	if systemTurnsCount > len(fingerprints) {
		systemTurnsCount = len(fingerprints)
	}
	hash := sha256.New()
	for i := 0; i < systemTurnsCount; i++ {
		writeFingerprintField(hash, fingerprints[i])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (m *MerklePrefixMatcher) tailFingerprints(turns []CanonicalTurn) []string {
	if len(turns) == 0 {
		return nil
	}
	start := 0
	if len(turns) > maxCompactionProbeWindow {
		start = len(turns) - maxCompactionProbeWindow
	}
	tails := turns[start:]
	res := make([]string, len(tails))
	for i, t := range tails {
		res[i] = FastTurnFingerprint(t)
	}
	return res
}

func extractTailFingerprints(fingerprints []string) []string {
	if len(fingerprints) == 0 {
		return nil
	}
	start := 0
	if len(fingerprints) > maxCompactionProbeWindow {
		start = len(fingerprints) - maxCompactionProbeWindow
	}
	return append([]string(nil), fingerprints[start:]...)
}

// Match returns the longest known prefix match for a request namespace.
func (m *MerklePrefixMatcher) Match(namespace string, turns []CanonicalTurn) (MerklePrefixMatch, bool) {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
}

func (m *MerklePrefixMatcher) sanitizeFingerprints(fingerprints []string, minPrefixLength int) ([]string, int, bool) {
	if len(fingerprints) == 0 || minPrefixLength <= 0 || minPrefixLength > len(fingerprints) {
		return nil, 0, false
	}
	maxTurns := m.maxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMatcherMaxTurns
	}
	if len(fingerprints) > maxTurns {
		fingerprints = fingerprints[:maxTurns]
		if minPrefixLength > len(fingerprints) {
			return nil, 0, false
		}
	}
	return fingerprints, minPrefixLength, true
}

// MatchFingerprints returns the longest known prefix match without reparsing turns.
func (m *MerklePrefixMatcher) MatchFingerprints(namespace string, fingerprints []string, minPrefixLength int) (MerklePrefixMatch, bool) {
	return m.MatchFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength)
}

// MatchFingerprintsWithContext returns the longest known prefix match or compaction continuation with explicit tail and environment context.
func (m *MerklePrefixMatcher) MatchFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int) (MerklePrefixMatch, bool) {
	if m == nil || namespace == "" {
		return MerklePrefixMatch{}, false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return MerklePrefixMatch{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	match, matchOK := m.matchLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, m.now())
	if !matchOK {
		return MerklePrefixMatch{}, false
	}
	return match, true
}

// Bind records a request sequence for an auth and returns its stable LCP session identity.
func (m *MerklePrefixMatcher) Bind(namespace string, turns []CanonicalTurn, authID string) string {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.BindFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID).SessionID
}

// BindWithResult records a request sequence for an auth and returns detailed session identities.
func (m *MerklePrefixMatcher) BindWithResult(namespace string, turns []CanonicalTurn, authID string) MerklePrefixBindResult {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.BindFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID)
}

// MerklePrefixBindResult describes the session identities produced by binding an LCP sequence.
type MerklePrefixBindResult struct {
	SessionID       string
	ParentSessionID string
	IsFork          bool
	IsCompaction    bool
	NodeKind        string
	AccessNumber    uint64
}

// BindFingerprints records a precomputed request sequence for an auth.
func (m *MerklePrefixMatcher) BindFingerprints(namespace string, fingerprints []string, minPrefixLength int, authID string) string {
	return m.BindFingerprintsWithResult(namespace, fingerprints, minPrefixLength, authID).SessionID
}

// BindFingerprintsWithResult records a precomputed request sequence for an auth and returns detailed session identities.
func (m *MerklePrefixMatcher) BindFingerprintsWithResult(namespace string, fingerprints []string, minPrefixLength int, authID string) MerklePrefixBindResult {
	return m.BindFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength, authID)
}

// BindFingerprintsWithContext records a precomputed request sequence for an auth with explicit tail and environment context.
func (m *MerklePrefixMatcher) BindFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string) MerklePrefixBindResult {
	if m == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(authID) == "" {
		return MerklePrefixBindResult{}
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return MerklePrefixBindResult{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	return m.bindLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, strings.TrimSpace(authID), m.now())
}

// Touch refreshes an existing sequence or binds it to authID when it is a new extension.
func (m *MerklePrefixMatcher) Touch(namespace string, turns []CanonicalTurn, authID string) bool {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.TouchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID)
}

// TouchFingerprints refreshes or binds a precomputed request sequence.
func (m *MerklePrefixMatcher) TouchFingerprints(namespace string, fingerprints []string, minPrefixLength int, authID string) bool {
	return m.TouchFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength, authID)
}

// TouchFingerprintsWithContext refreshes or binds a precomputed request sequence with explicit tail and environment context.
func (m *MerklePrefixMatcher) TouchFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string) bool {
	if m == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(authID) == "" {
		return false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	return m.touchLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, strings.TrimSpace(authID), m.now())
}

// Remove removes the exact request sequence when it is still bound to authID.
func (m *MerklePrefixMatcher) Remove(namespace string, turns []CanonicalTurn, authID string) bool {
	fingerprints, _ := m.Prepare(turns)
	return m.RemoveFingerprints(namespace, fingerprints, authID)
}

// RemoveFingerprints removes an exact precomputed request sequence.
func (m *MerklePrefixMatcher) RemoveFingerprints(namespace string, fingerprints []string, authID string) bool {
	return m.RemoveFingerprintsBefore(namespace, fingerprints, authID, 0)
}

// RemoveFingerprintsBefore removes an exact precomputed request sequence only if it has not
// been refreshed after maxGeneration. If maxGeneration is 0, it removes the sequence unconditionally.
func (m *MerklePrefixMatcher) RemoveFingerprintsBefore(namespace string, fingerprints []string, authID string, maxGeneration uint64) bool {
	if m == nil || namespace == "" || authID == "" || len(fingerprints) == 0 {
		return false
	}
	maxTurns := m.maxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMatcherMaxTurns
	}
	if len(fingerprints) > maxTurns {
		fingerprints = fingerprints[:maxTurns]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	ns := m.groups[namespace]
	if ns == nil {
		return false
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	if len(prefixKeys) == 0 {
		return false
	}
	group := ns.groups[prefixKeys[len(prefixKeys)-1]]
	if group == nil || group.authID != authID {
		return false
	}
	if maxGeneration > 0 && group.lastAccessNumber > maxGeneration {
		// Entry was refreshed/touched by a newer concurrent request; preserve the active binding.
		return false
	}
	m.removeGroupLocked(group)
	return true
}

// RemoveSessionBefore removes groups for sessionID bound to authID in namespace
// that have not been refreshed after maxGeneration.
func (m *MerklePrefixMatcher) RemoveSessionBefore(namespace, sessionID, authID string, maxGeneration uint64) bool {
	if m == nil || namespace == "" || sessionID == "" || authID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	ns := m.groups[namespace]
	if ns == nil {
		return false
	}
	var toRemove []*lcpGroup
	for _, group := range ns.groups {
		if group == nil || group.sessionID != sessionID || group.authID != authID {
			continue
		}
		if maxGeneration > 0 && group.lastAccessNumber > maxGeneration {
			continue
		}
		toRemove = append(toRemove, group)
	}
	for _, group := range toRemove {
		m.removeGroupLocked(group)
	}
	return len(toRemove) > 0
}

// UnbindSessionBefore clears the credential route binding for groups belonging to sessionID
// bound to authID in namespace that have not been refreshed after maxGeneration, while
// preserving the session lineage (prefix tree, sessionID, parentSessionID, compaction state)
// so retries and failovers keep a stable session identity.
func (m *MerklePrefixMatcher) UnbindSessionBefore(namespace, sessionID, authID string, maxGeneration uint64) bool {
	if m == nil || namespace == "" || sessionID == "" || authID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	ns := m.groups[namespace]
	if ns == nil {
		return false
	}
	unbound := false
	var unbindGen uint64
	for _, group := range ns.groups {
		if group == nil || group.sessionID != sessionID || group.authID != authID {
			continue
		}
		if maxGeneration > 0 && group.lastAccessNumber > maxGeneration {
			continue
		}
		if unbindGen == 0 {
			unbindGen = m.nextAccessNumberLocked()
		}
		group.authID = ""
		group.unboundAccessNumber = unbindGen
		unbound = true
	}
	return unbound
}

// InvalidateAuth removes every LCP binding owned by authID.
func (m *MerklePrefixMatcher) InvalidateAuth(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, namespace := range m.groups {
		for _, group := range namespace.groups {
			if group.authID == authID {
				m.removeGroupLocked(group)
			}
		}
	}
}

// Clear removes all remembered prefix bindings.
func (m *MerklePrefixMatcher) Clear() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.groups = make(map[string]*lcpNamespace)
	m.lru = list.New()
	m.lruElements = make(map[*lcpGroup]*list.Element)
	m.groupCount = 0
	m.prefixCount = 0
	// Do NOT reset accessCounter to 0. Keeping accessCounter monotonically increasing
	// across Clear() ensures that in-flight requests with pre-clear generations cannot
	// accidentally evict newly created post-clear bindings.
	m.mu.Unlock()
}

// LookupSession observes the bound authIDs for an LCP sessionID without side effects or TTL refresh.
// It skips expired groups and cleans them up, returning all distinct active authIDs.
func (m *MerklePrefixMatcher) LookupSession(sessionID string) (authIDs []string, namespace string, ok bool) {
	if m == nil || sessionID == "" {
		return nil, "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()

	var expired []*lcpGroup
	var active []*lcpGroup

	for _, ns := range m.groups {
		if ns == nil {
			continue
		}
		for _, group := range ns.groups {
			if group == nil || group.sessionID != sessionID {
				continue
			}
			if now.Before(group.expiresAt) {
				active = append(active, group)
			} else {
				expired = append(expired, group)
			}
		}
	}

	for _, exp := range expired {
		m.removeGroupLocked(exp)
	}

	if len(active) == 0 {
		return nil, "", false
	}

	ns := active[0].namespace
	seen := make(map[string]struct{})
	var (
		result              []string
		maxBoundAccess      uint64
		latestUnboundAccess uint64
	)
	for _, grp := range active {
		if grp.authID == "" {
			if grp.unboundAccessNumber > latestUnboundAccess {
				latestUnboundAccess = grp.unboundAccessNumber
			}
			continue
		}
		if grp.lastAccessNumber > maxBoundAccess {
			maxBoundAccess = grp.lastAccessNumber
		}
		if _, exists := seen[grp.authID]; !exists {
			seen[grp.authID] = struct{}{}
			result = append(result, grp.authID)
		}
	}
	// A route binding cleared after the newest bound group means the session is unbound;
	// do not fall back to an older, stale credential.
	if latestUnboundAccess > 0 && maxBoundAccess < latestUnboundAccess {
		return nil, "", false
	}
	sort.Strings(result)
	return result, ns, len(result) > 0
}

func (m *MerklePrefixMatcher) fingerprints(turns []CanonicalTurn) []string {
	if len(turns) == 0 {
		return nil
	}
	limit := len(turns)
	if limit > maxCanonicalTurns {
		limit = maxCanonicalTurns
	}
	fingerprints := make([]string, 0, limit)
	for _, turn := range turns[:limit] {
		fingerprints = append(fingerprints, FastTurnFingerprint(turn))
	}
	return fingerprints
}

func (m *MerklePrefixMatcher) prepareLocked() {
	if m.groups == nil {
		m.groups = make(map[string]*lcpNamespace)
	}
	if m.lru == nil {
		m.lru = list.New()
	}
	if m.lruElements == nil {
		m.lruElements = make(map[*lcpGroup]*list.Element)
	}
	m.operations++
	if m.operations%128 == 0 {
		m.cleanupLocked(m.now())
	}
}

func (m *MerklePrefixMatcher) namespaceLocked(namespace string) *lcpNamespace {
	result := m.groups[namespace]
	if result == nil {
		result = &lcpNamespace{
			groups:   make(map[string]*lcpGroup),
			prefixes: make(map[string]map[string]*lcpGroup),
			tails:    make(map[string]map[*lcpGroup]struct{}),
		}
		m.groups[namespace] = result
	}
	return result
}

func (m *MerklePrefixMatcher) touchLocked(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string, now time.Time) bool {
	ns := m.namespaceLocked(namespace)
	key := sequenceKey(fingerprints)
	if existing := ns.groups[key]; existing != nil {
		if !now.Before(existing.expiresAt) {
			// Entry is expired; remove it and re-bind.
			m.removeGroupLocked(existing)
			m.bindLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, now)
			return true
		}
		if existing.authID != authID {
			if existing.authID == "" {
				existing.authID = authID
				existing.unboundAccessNumber = 0
			} else {
				// Sequence was already rebound to a different auth (e.g. after failover).
				// Delayed success must not overwrite the active binding.
				return false
			}
		}
		existing.expiresAt = now.Add(m.ttl)
		existing.lastAccessNumber = m.nextAccessNumberLocked()
		existing.environmentDigest = envDigest
		if len(tailFingerprints) > 0 && !equalStrings(existing.tailFingerprints, tailFingerprints) {
			m.removeGroupLocked(existing)
			existing.tailFingerprints = tailFingerprints
			m.addGroupLocked(existing)
		}
		if element := m.lruElements[existing]; element != nil {
			m.lru.MoveToBack(element)
		}
		return true
	}
	m.bindLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, now)
	return true
}

func (m *MerklePrefixMatcher) bindLocked(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string, now time.Time) MerklePrefixBindResult {
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = environmentDigest(fingerprints, minPrefixLength)
	}
	ns := m.namespaceLocked(namespace)
	key := sequenceKey(fingerprints)
	if existing := ns.groups[key]; existing != nil {
		if now.Before(existing.expiresAt) {
			sessionID := existing.sessionID
			parentSessionID := existing.parentSessionID
			isFork := existing.isFork
			isCompaction := existing.isCompaction
			nodeKind := existing.nodeKind
			m.removeGroupLocked(existing)
			reboundGroup := &lcpGroup{
				key:               key,
				namespace:         namespace,
				authID:            authID,
				sessionID:         sessionID,
				parentSessionID:   parentSessionID,
				minPrefixLength:   minPrefixLength,
				isFork:            isFork,
				isCompaction:      isCompaction,
				nodeKind:          nodeKind,
				environmentDigest: envDigest,
				fingerprints:      append([]string(nil), fingerprints...),
				tailFingerprints:  tailFingerprints,
				prefixKeys:        existing.prefixKeys,
				expiresAt:         now.Add(m.ttl),
				lastAccessNumber:  m.nextAccessNumberLocked(),
			}
			m.addGroupLocked(reboundGroup)
			return MerklePrefixBindResult{
				SessionID:       sessionID,
				ParentSessionID: parentSessionID,
				IsFork:          isFork,
				IsCompaction:    isCompaction,
				NodeKind:        nodeKind,
				AccessNumber:    reboundGroup.lastAccessNumber,
			}
		}
		m.removeGroupLocked(existing)
	}

	sessionID := ""
	parentSessionID := ""
	isFork := false
	isCompaction := false
	nodeKind := ""
	if match, ok := m.matchLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, now); ok {
		sessionID = match.SessionID
		parentSessionID = match.ParentSessionID
		isFork = match.IsFork
		isCompaction = match.IsCompaction
		nodeKind = match.NodeKind
		if isCompaction && match.AuthID != "" && authID == "" {
			authID = match.AuthID
		}
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	if sessionID == "" {
		firstKey := ""
		if len(prefixKeys) > 0 {
			targetIndex := 0
			if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
				targetIndex = minPrefixLength - 1
			}
			firstKey = prefixKeys[targetIndex]
		}
		sessionID = newLCPSessionID(namespace, firstKey)
	}
	createdGroup := &lcpGroup{
		key:               key,
		namespace:         namespace,
		authID:            authID,
		sessionID:         sessionID,
		parentSessionID:   parentSessionID,
		minPrefixLength:   minPrefixLength,
		isFork:            isFork,
		isCompaction:      isCompaction,
		nodeKind:          nodeKind,
		environmentDigest: envDigest,
		fingerprints:      append([]string(nil), fingerprints...),
		tailFingerprints:  tailFingerprints,
		prefixKeys:        prefixKeys,
		expiresAt:         now.Add(m.ttl),
		lastAccessNumber:  m.nextAccessNumberLocked(),
	}
	m.addGroupLocked(createdGroup)
	return MerklePrefixBindResult{
		SessionID:       sessionID,
		ParentSessionID: parentSessionID,
		IsFork:          isFork,
		IsCompaction:    isCompaction,
		NodeKind:        nodeKind,
		AccessNumber:    createdGroup.lastAccessNumber,
	}
}

func (m *MerklePrefixMatcher) addGroupLocked(group *lcpGroup) {
	ns := m.namespaceLocked(group.namespace)
	if len(group.prefixKeys) == 0 {
		group.prefixKeys = rollingPrefixKeys(group.fingerprints)
	}
	ns.groups[group.key] = group
	for _, prefix := range group.prefixKeys {
		bucket := ns.prefixes[prefix]
		if bucket == nil {
			bucket = make(map[string]*lcpGroup)
			ns.prefixes[prefix] = bucket
		}
		bucket[group.key] = group
	}
	tails := group.tailFingerprints
	if len(tails) == 0 {
		tails = group.fingerprints
	}
	if len(tails) >= minCompactionOverlapTurns {
		tailKey := tails[len(tails)-2] + "\x00" + tails[len(tails)-1]
		if ns.tails == nil {
			ns.tails = make(map[string]map[*lcpGroup]struct{})
		}
		bucket := ns.tails[tailKey]
		if bucket == nil {
			bucket = make(map[*lcpGroup]struct{})
			ns.tails[tailKey] = bucket
		}
		bucket[group] = struct{}{}
	}
	group.lastAccessNumber = m.nextAccessNumberLocked()
	m.lruElements[group] = m.lru.PushBack(group)
	m.groupCount++
	m.prefixCount += len(group.prefixKeys)
	for m.groupCount > m.maxGroups || m.prefixCount > m.maxPrefixes {
		oldest := m.lru.Front()
		if oldest == nil {
			break
		}
		oldGroup, _ := oldest.Value.(*lcpGroup)
		if oldGroup == nil {
			m.lru.Remove(oldest)
			continue
		}
		m.removeGroupLocked(oldGroup)
	}
}

func (m *MerklePrefixMatcher) removeGroupLocked(group *lcpGroup) {
	if group == nil {
		return
	}
	ns := m.groups[group.namespace]
	if ns != nil {
		if current := ns.groups[group.key]; current == group {
			delete(ns.groups, group.key)
		}
		for _, prefix := range group.prefixKeys {
			bucket := ns.prefixes[prefix]
			if bucket == nil {
				continue
			}
			delete(bucket, group.key)
			if len(bucket) == 0 {
				delete(ns.prefixes, prefix)
			}
		}
		tails := group.tailFingerprints
		if len(tails) == 0 {
			tails = group.fingerprints
		}
		if len(tails) >= minCompactionOverlapTurns && ns.tails != nil {
			tailKey := tails[len(tails)-2] + "\x00" + tails[len(tails)-1]
			if bucket := ns.tails[tailKey]; bucket != nil {
				delete(bucket, group)
				if len(bucket) == 0 {
					delete(ns.tails, tailKey)
				}
			}
		}
		if len(ns.groups) == 0 {
			delete(m.groups, group.namespace)
		}
	}
	if element := m.lruElements[group]; element != nil {
		m.lru.Remove(element)
		delete(m.lruElements, group)
	}
	if m.groupCount > 0 {
		m.groupCount--
	}
	if m.prefixCount >= len(group.prefixKeys) {
		m.prefixCount -= len(group.prefixKeys)
	} else {
		m.prefixCount = 0
	}
}

func (m *MerklePrefixMatcher) matchLocked(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, now time.Time) (MerklePrefixMatch, bool) {
	ns := m.groups[namespace]
	if ns == nil || len(fingerprints) == 0 || minPrefixLength <= 0 || minPrefixLength > len(fingerprints) {
		return MerklePrefixMatch{}, false
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	low, high := minPrefixLength, len(fingerprints)
	var best *lcpGroup
	bestLength := 0
	for low <= high {
		middle := low + (high-low)/2
		prefix := prefixKeys[middle-1]
		candidate := newestMatchingGroup(ns.prefixes[prefix], fingerprints[:middle], now)
		if candidate == nil {
			high = middle - 1
			continue
		}
		best = candidate
		bestLength = middle
		low = middle + 1
	}
	if best != nil {
		best.expiresAt = now.Add(m.ttl)
		best.lastAccessNumber = m.nextAccessNumberLocked()
		if element := m.lruElements[best]; element != nil {
			m.lru.MoveToBack(element)
		}

		sessionID := best.sessionID
		parentSessionID := best.parentSessionID
		isFork := false
		nodeKind := best.nodeKind

		// Divergence check:
		// A request represents a true fork if the longest matched common prefix is strictly
		// shorter than the matched group's trajectory, and the request extends past that prefix.
		if bestLength < len(best.fingerprints) && len(fingerprints) > bestLength {
			// Before declaring this a divergent fork, check if the candidate request preserves
			// a trailing subsequence of the parent trajectory (in-place compaction milestone).
			if compactionMatch, okCompaction := m.matchCompactionLocked(ns, namespace, fingerprints, tailFingerprints, envDigest, prefixKeys, minPrefixLength, bestLength, now); okCompaction {
				return compactionMatch, true
			}

			isFork = true
			nodeKind = "fork"
			parentSessionID = newLCPSessionID(namespace, prefixKeys[bestLength-1])
			sessionID = newLCPSessionID(namespace, prefixKeys[bestLength])
		}

		return MerklePrefixMatch{
			AuthID:          best.authID,
			SessionID:       sessionID,
			ParentSessionID: parentSessionID,
			PrefixLength:    bestLength,
			IsFork:          isFork,
			IsCompaction:    best.isCompaction && !isFork,
			NodeKind:        nodeKind,
			AccessNumber:    best.lastAccessNumber,
		}, true
	}

	return m.matchCompactionLocked(ns, namespace, fingerprints, tailFingerprints, envDigest, prefixKeys, minPrefixLength, 0, now)
}

func (m *MerklePrefixMatcher) matchCompactionLocked(ns *lcpNamespace, namespace string, fingerprints, tailFingerprints []string, envDigest string, prefixKeys []string, minPrefixLength int, bestLength int, now time.Time) (MerklePrefixMatch, bool) {
	candTail := tailFingerprints
	if len(candTail) == 0 {
		candTail = extractTailFingerprints(fingerprints)
	}
	n := len(candTail)
	if n < minCompactionOverlapTurns {
		return MerklePrefixMatch{}, false
	}

	var maxCandidates []*lcpGroup
	bestOverlap := 0
	hasOverflow := false

	minEnd := minCompactionOverlapTurns - 1
	for candEnd := n - 1; candEnd >= minEnd; candEnd-- {
		tailKey := candTail[candEnd-1] + "\x00" + candTail[candEnd]
		candidateGroups := ns.tails[tailKey]
		if len(candidateGroups) == 0 {
			continue
		}
		// Lazy prune expired entries from the bucket and count live active groups
		activeCount := 0
		for group := range candidateGroups {
			if group == nil || !now.Before(group.expiresAt) {
				delete(candidateGroups, group)
				continue
			}
			activeCount++
		}
		if len(candidateGroups) == 0 {
			delete(ns.tails, tailKey)
			continue
		}
		if activeCount > maxTailsPerKey {
			hasOverflow = true
			continue
		}
		for group := range candidateGroups {
			if group.environmentDigest != envDigest {
				continue
			}
			tails := group.tailFingerprints
			if len(tails) == 0 {
				tails = group.fingerprints
			}
			tLen := len(tails)
			if tLen < minCompactionOverlapTurns {
				continue
			}
			overlap := calculateOverlap(candTail, tails, candEnd, tLen-1)
			if overlap >= minCompactionOverlapTurns && isCompactionOverlap(len(fingerprints), len(candTail), candEnd, len(group.fingerprints), tLen, tLen-1, overlap, minPrefixLength, bestLength) {
				if overlap > bestOverlap {
					bestOverlap = overlap
					maxCandidates = []*lcpGroup{group}
				} else if overlap == bestOverlap {
					alreadyIn := false
					for _, existing := range maxCandidates {
						if existing.sessionID == group.sessionID {
							alreadyIn = true
							break
						}
					}
					if !alreadyIn {
						maxCandidates = append(maxCandidates, group)
					}
				}
			}
		}
	}

	if hasOverflow || len(maxCandidates) == 0 {
		return MerklePrefixMatch{}, false
	}

	// Filter out any candidate that is an ancestor of another candidate in maxCandidates
	var leaves []*lcpGroup
	for _, c1 := range maxCandidates {
		isAncestor := false
		for _, c2 := range maxCandidates {
			if c1.sessionID != c2.sessionID && isAncestorSession(ns, c1.sessionID, c2.sessionID) {
				isAncestor = true
				break
			}
		}
		if !isAncestor {
			leaves = append(leaves, c1)
		}
	}

	if len(leaves) != 1 {
		// Ambiguous: multiple distinct lineage leaves share the exact same tail overlap
		return MerklePrefixMatch{}, false
	}

	best := leaves[0]

	best.expiresAt = now.Add(m.ttl)
	best.lastAccessNumber = m.nextAccessNumberLocked()
	if element := m.lruElements[best]; element != nil {
		m.lru.MoveToBack(element)
	}

	parentSessionID := best.sessionID
	// Anchor the compaction session ID on a stable prefix (the first turn past the shared
	// prefix, or the minimum prefix) so it does not drift as the compacted conversation grows.
	anchorIdx := minPrefixLength - 1
	if bestLength >= minPrefixLength && bestLength < len(prefixKeys) {
		anchorIdx = bestLength
	}
	anchorKey := sequenceKey(fingerprints)
	if anchorIdx >= 0 && anchorIdx < len(prefixKeys) {
		anchorKey = prefixKeys[anchorIdx]
	}
	sessionID := newLCPCompactionSessionID(namespace, parentSessionID, anchorKey)

	return MerklePrefixMatch{
		AuthID:          best.authID,
		SessionID:       sessionID,
		ParentSessionID: parentSessionID,
		PrefixLength:    bestOverlap,
		IsFork:          false,
		IsCompaction:    true,
		NodeKind:        "compaction",
		AccessNumber:    best.lastAccessNumber,
	}, true
}

func environmentDigest(fingerprints []string, minPrefixLength int) string {
	if minPrefixLength <= 1 || len(fingerprints) == 0 {
		return ""
	}
	systemTurnsCount := minPrefixLength - 1
	if systemTurnsCount > len(fingerprints) {
		systemTurnsCount = len(fingerprints)
	}
	hash := sha256.New()
	for i := 0; i < systemTurnsCount; i++ {
		_, _ = hash.Write([]byte(strconv.Itoa(len(fingerprints[i]))))
		_, _ = hash.Write([]byte(":"))
		_, _ = hash.Write([]byte(fingerprints[i]))
		_, _ = hash.Write([]byte("\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func isAncestorSession(ns *lcpNamespace, ancestorID, descendantID string) bool {
	if ns == nil || ancestorID == "" || descendantID == "" || ancestorID == descendantID {
		return false
	}
	currID := descendantID
	for depth := 0; depth < 32; depth++ {
		parentID := ""
		for _, g := range ns.groups {
			if g.sessionID == currID && g.parentSessionID != "" {
				parentID = g.parentSessionID
				break
			}
		}
		if parentID == "" {
			break
		}
		if parentID == ancestorID {
			return true
		}
		currID = parentID
	}
	return false
}

func isCompactionOverlap(fullCandLen, candTailLen, candEnd int, fullParentLen, parentTailLen, parentEnd int, overlap int, minPrefixLength int, bestLength int) bool {
	candStartInTail := candEnd - overlap + 1
	parentStart := fullParentLen - 1 - (parentTailLen - 1 - parentEnd) - overlap + 1

	allowedStart := minPrefixLength
	if bestLength+1 > allowedStart {
		allowedStart = bestLength + 1
	}

	if candStartInTail > 0 {
		candStartInFull := fullCandLen - 1 - (candTailLen - 1 - candEnd) - overlap + 1
		if candStartInFull > allowedStart {
			return false
		}
	}

	// Must exhibit history reduction:
	// either early candidate turns were collapsed into a summary,
	// or early parent turns were truncated away (parentStart > 0).
	return (candEnd-overlap+1 > 0) || parentStart > 0
}

func newLCPCompactionSessionID(namespace, parentSessionID, seqKey string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:lcp-compaction-session:v1\x00" + namespace + "\x00" + parentSessionID + "\x00" + seqKey))
	return "lcp:v1:" + hex.EncodeToString(sum[:])
}

func calculateOverlap(cand, parent []string, candEnd, parentEnd int) int {
	overlap := 0
	for overlap < maxCompactionProbeWindow &&
		candEnd-overlap >= 0 &&
		parentEnd-overlap >= 0 &&
		cand[candEnd-overlap] == parent[parentEnd-overlap] {
		overlap++
	}
	return overlap
}

func newestMatchingGroup(bucket map[string]*lcpGroup, fingerprints []string, now time.Time) *lcpGroup {
	var best *lcpGroup
	for _, group := range bucket {
		if group == nil || !now.Before(group.expiresAt) || group.minPrefixLength > len(fingerprints) || len(group.fingerprints) < len(fingerprints) || !equalStrings(group.fingerprints[:len(fingerprints)], fingerprints) {
			continue
		}
		// Prefer the longest known trajectory so an exact prefix match on an earlier turn
		// does not mask a deeper divergent fork. Break ties by recency of access.
		if best == nil || len(group.fingerprints) > len(best.fingerprints) ||
			(len(group.fingerprints) == len(best.fingerprints) &&
				(group.lastAccessNumber > best.lastAccessNumber ||
					(group.lastAccessNumber == best.lastAccessNumber && group.expiresAt.After(best.expiresAt)))) {
			best = group
		}
	}
	return best
}

func (m *MerklePrefixMatcher) nextAccessNumberLocked() uint64 {
	m.accessCounter++
	return m.accessCounter
}

func (m *MerklePrefixMatcher) cleanupLocked(now time.Time) {
	for _, namespace := range m.groups {
		for _, group := range namespace.groups {
			if !now.Before(group.expiresAt) {
				m.removeGroupLocked(group)
			}
		}
	}
}

func minimumAffinityPrefixLength(turns []CanonicalTurn) int {
	for index, turn := range turns {
		if canonicalRole(turn.Role) != "system" {
			return index + 1
		}
	}
	return 0
}

func rollingPrefixKeys(fingerprints []string) []string {
	keys := make([]string, 0, len(fingerprints))
	var previous [32]byte
	for index, fingerprint := range fingerprints {
		hash := sha256.New()
		_, _ = hash.Write(previous[:])
		_, _ = hash.Write([]byte("\x00"))
		_, _ = hash.Write([]byte(fingerprint))
		sum := hash.Sum(nil)
		for offset, value := range sum {
			previous[offset] = value
		}
		keys = append(keys, strconv.Itoa(index+1)+":"+hex.EncodeToString(previous[:]))
	}
	return keys
}

func sequenceKey(fingerprints []string) string {
	keys := rollingPrefixKeys(fingerprints)
	if len(keys) == 0 {
		return ""
	}
	return keys[len(keys)-1]
}

func newLCPSessionID(namespace, firstPrefix string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:lcp-session:v1\x00" + namespace + "\x00" + firstPrefix))
	return "lcp:v1:" + hex.EncodeToString(sum[:])
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
