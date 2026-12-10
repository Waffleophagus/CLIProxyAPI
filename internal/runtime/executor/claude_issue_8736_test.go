package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

func assertRFC4122UUIDv4(t *testing.T, label, value string) {
	t.Helper()
	parsed, errParse := uuid.Parse(value)
	if errParse != nil {
		t.Fatalf("%s = %q: invalid UUID: %v", label, value, errParse)
	}
	if parsed.Version() != 4 {
		t.Errorf("%s = %q: UUID version = %d, want 4", label, value, parsed.Version())
	}
	if parsed.Variant() != uuid.RFC4122 {
		t.Errorf("%s = %q: UUID variant = %v, want RFC4122", label, value, parsed.Variant())
	}
}

func makeIssue8736OAuthAuth(id, token, accountUUID, deviceID string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: id,
		Attributes: map[string]string{
			"api_key":          token,
			"base_url":         "https://api.anthropic.com",
			"cloak_entrypoint": "sdk-cli",
		},
		Metadata: map[string]any{
			"account_uuid":                        accountUUID,
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{deviceID},
		},
	}
}

func TestClaudeIssue8736_CloakedSessionIDIsUUIDv4AndScopedPerCredential(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var seenHeaders http.Header
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		if strings.Contains(req.URL.Path, "count_tokens") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":12}`)),
				Request:    req,
			}, nil
		}
		if gjson.GetBytes(seenBody, "stream").Bool() {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	cfg := &config.Config{}
	executor := NewClaudeExecutor(cfg)

	authA := makeIssue8736OAuthAuth(
		"oauth-hesapA.json",
		"sk-ant-oat-hesapA",
		"11111111-1111-4111-8111-111111111111",
		strings.Repeat("a", 64),
	)
	authB := makeIssue8736OAuthAuth(
		"oauth-hesapB.json",
		"sk-ant-oat-hesapB",
		"22222222-2222-4222-8222-222222222222",
		strings.Repeat("b", 64),
	)

	sendExecute := func(auth *cliproxyauth.Auth, payload []byte, headers http.Header, metadata map[string]any) string {
		t.Helper()
		seenHeaders = nil
		seenBody = nil
		_, errExec := executor.Execute(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      headers,
			Metadata:     metadata,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		headerSID := seenHeaders.Get("X-Claude-Code-Session-Id")
		rawUserID := gjson.GetBytes(seenBody, "metadata.user_id").String()
		bodySID := gjson.Get(rawUserID, "session_id").String()
		if headerSID == "" || headerSID != bodySID {
			t.Fatalf("session mismatch: header=%q body=%q", headerSID, bodySID)
		}
		return headerSID
	}

	sendStream := func(auth *cliproxyauth.Auth, payload []byte, headers http.Header) string {
		t.Helper()
		seenHeaders = nil
		seenBody = nil
		res, errStream := executor.ExecuteStream(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      headers,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range res.Chunks {
		}
		headerSID := seenHeaders.Get("X-Claude-Code-Session-Id")
		rawUserID := gjson.GetBytes(seenBody, "metadata.user_id").String()
		bodySID := gjson.Get(rawUserID, "session_id").String()
		if headerSID == "" || headerSID != bodySID {
			t.Fatalf("stream session mismatch: header=%q body=%q", headerSID, bodySID)
		}
		return headerSID
	}

	sendCountTokens := func(auth *cliproxyauth.Auth, payload []byte, headers http.Header) string {
		t.Helper()
		seenHeaders = nil
		seenBody = nil
		_, errCount := executor.CountTokens(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      headers,
		})
		if errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		headerSID := seenHeaders.Get("X-Claude-Code-Session-Id")
		if headerSID == "" {
			t.Fatal("count_tokens missing X-Claude-Code-Session-Id")
		}
		return headerSID
	}

	plainHeaders := http.Header{"User-Agent": {"curl/8.7.1"}}
	convXTurn1 := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation X turn 1"}]}`)
	convXTurn2 := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation X turn 1"},{"role":"assistant","content":"reply 1"},{"role":"user","content":"conversation X turn 2"}]}`)
	convXTurn3 := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation X turn 1"},{"role":"assistant","content":"reply 1"},{"role":"user","content":"conversation X turn 2"},{"role":"assistant","content":"reply 2"},{"role":"user","content":"conversation X turn 3"}]}`)
	convY := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation Y"}]}`)
	convZFixedUser := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"metadata":{"user_id":"fixed-123"},"messages":[{"role":"user","content":"conversation Z"}]}`)
	derivedMeta := map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:conv-x-root"}

	// 1. Same conversation across credentials A and B must produce distinct RFC 4122 UUIDv4 values.
	sidATurn1 := sendExecute(authA, convXTurn1, plainHeaders, nil)
	sidBTurn1 := sendExecute(authB, convXTurn1, plainHeaders, nil)
	assertRFC4122UUIDv4(t, "convX turn1 authA", sidATurn1)
	assertRFC4122UUIDv4(t, "convX turn1 authB", sidBTurn1)
	if sidATurn1 == sidBTurn1 {
		t.Errorf("derived session_id is identical across credentials: authA=%q authB=%q", sidATurn1, sidBTurn1)
	}

	// 2. Multi-turn (including turn 1 -> turn 2 -> turn 3 without metadata), stream,
	// and count_tokens continuity must remain stable within each credential.
	sidATurn2 := sendExecute(authA, convXTurn2, plainHeaders, nil)
	sidBTurn2 := sendExecute(authB, convXTurn2, plainHeaders, nil)
	sidATurn3 := sendExecute(authA, convXTurn3, plainHeaders, nil)
	if sidATurn2 != sidATurn1 {
		t.Errorf("authA session_id drifted between turn 1 and turn 2 without metadata: turn1=%q turn2=%q", sidATurn1, sidATurn2)
	}
	if sidBTurn2 != sidBTurn1 {
		t.Errorf("authB session_id drifted between turn 1 and turn 2 without metadata: turn1=%q turn2=%q", sidBTurn1, sidBTurn2)
	}
	if sidATurn3 != sidATurn1 {
		t.Errorf("authA session_id drifted across multi-turn history: turn1=%q turn3=%q", sidATurn1, sidATurn3)
	}
	sidADerived1 := sendExecute(authA, convXTurn1, plainHeaders, derivedMeta)
	sidADerived2 := sendExecute(authA, convXTurn2, plainHeaders, derivedMeta)
	sidBDerived1 := sendExecute(authB, convXTurn1, plainHeaders, derivedMeta)
	sidBDerived2 := sendExecute(authB, convXTurn2, plainHeaders, derivedMeta)
	assertRFC4122UUIDv4(t, "derived convX authA", sidADerived1)
	assertRFC4122UUIDv4(t, "derived convX authB", sidBDerived1)
	if sidADerived2 != sidADerived1 {
		t.Errorf("authA derived session_id drifted across turns: turn1=%q turn2=%q", sidADerived1, sidADerived2)
	}
	if sidBDerived2 != sidBDerived1 {
		t.Errorf("authB derived session_id drifted across turns: turn1=%q turn2=%q", sidBDerived1, sidBDerived2)
	}
	if sidADerived1 == sidBDerived1 {
		t.Errorf("derived-meta session_id is identical across credentials: authA=%q authB=%q", sidADerived1, sidBDerived1)
	}
	sidAStream := sendStream(authA, convXTurn1, plainHeaders)
	sidBStream := sendStream(authB, convXTurn1, plainHeaders)
	if sidAStream != sidATurn1 {
		t.Errorf("authA stream session_id = %q, want %q", sidAStream, sidATurn1)
	}
	if sidBStream != sidBTurn1 {
		t.Errorf("authB stream session_id = %q, want %q", sidBStream, sidBTurn1)
	}
	sidACount := sendCountTokens(authA, convXTurn1, plainHeaders)
	sidBCount := sendCountTokens(authB, convXTurn1, plainHeaders)
	if sidACount != sidATurn1 {
		t.Errorf("authA count_tokens session_id = %q, want %q", sidACount, sidATurn1)
	}
	if sidBCount != sidBTurn1 {
		t.Errorf("authB count_tokens session_id = %q, want %q", sidBCount, sidBTurn1)
	}

	// 3. Different conversation on the same credential produces a different UUIDv4.
	sidAConvY := sendExecute(authA, convY, plainHeaders, nil)
	assertRFC4122UUIDv4(t, "convY authA", sidAConvY)
	if sidAConvY == sidATurn1 {
		t.Errorf("different conversations collided on authA: convX=%q convY=%q", sidATurn1, sidAConvY)
	}

	// 4. Caller-supplied metadata.user_id on unconfirmed caller still yields per-credential UUIDv4.
	sidAConvZ := sendExecute(authA, convZFixedUser, plainHeaders, nil)
	sidBConvZ := sendExecute(authB, convZFixedUser, plainHeaders, nil)
	assertRFC4122UUIDv4(t, "convZ authA", sidAConvZ)
	assertRFC4122UUIDv4(t, "convZ authB", sidBConvZ)
	if sidAConvZ == sidBConvZ {
		t.Errorf("convZ session_id is identical across credentials: authA=%q authB=%q", sidAConvZ, sidBConvZ)
	}

	// 5. Unconfirmed caller passing an explicit UUID via X-Session-ID must also be scoped per credential as UUIDv4.
	uuidSessionHeaders := http.Header{
		"User-Agent":   {"curl/8.7.1"},
		"X-Session-ID": {"e4bf5289-31a2-55e5-8111-aaaaaaaaaaaa"},
	}
	sidAUUIDHeader := sendExecute(authA, convXTurn1, uuidSessionHeaders, nil)
	sidBUUIDHeader := sendExecute(authB, convXTurn1, uuidSessionHeaders, nil)
	assertRFC4122UUIDv4(t, "uuid header authA", sidAUUIDHeader)
	assertRFC4122UUIDv4(t, "uuid header authB", sidBUUIDHeader)
	if sidAUUIDHeader == sidBUUIDHeader {
		t.Errorf("explicit X-Session-ID UUID produced identical session_id across credentials: authA=%q authB=%q", sidAUUIDHeader, sidBUUIDHeader)
	}
}
