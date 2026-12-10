package session

import (
	"fmt"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestExtractCanonicalTurnsIgnoresJSONNullFields(t *testing.T) {
	t.Parallel()

	base := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
	baseTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, base)
	if len(baseTurns) != 1 {
		t.Fatalf("unexpected base turns: %#v", baseTurns)
	}
	baseFP := FastTurnFingerprint(baseTurns[0])

	t.Run("null instructions and system do not mis-infer format", func(t *testing.T) {
		t.Parallel()
		for _, payload := range []string{
			`{"instructions":null,"messages":[{"role":"user","content":"hello"}]}`,
			`{"input":null,"messages":[{"role":"user","content":"hello"}]}`,
			`{"system":null,"messages":[{"role":"user","content":"hello"}]}`,
		} {
			turns := ExtractCanonicalTurns("", []byte(payload))
			if len(turns) != 1 || turns[0].Role != "user" || FastTurnFingerprint(turns[0]) != baseFP {
				t.Fatalf("payload %s: expected single OpenAI user turn, got %#v", payload, turns)
			}
		}
	})

	t.Run("claude null system emits no synthetic system turn", func(t *testing.T) {
		t.Parallel()
		turns := ExtractCanonicalTurns(sdktranslator.FormatClaude, []byte(`{"system":null,"messages":[{"role":"user","content":"hello"}]}`))
		if len(turns) != 1 || turns[0].Role != "user" || FastTurnFingerprint(turns[0]) != baseFP {
			t.Fatalf("expected single user turn, got %#v", turns)
		}
	})

	t.Run("responses null instructions emits no synthetic system turn", func(t *testing.T) {
		t.Parallel()
		withNull := ExtractCanonicalTurns(sdktranslator.FormatOpenAIResponse, []byte(`{"instructions":null,"input":"hello"}`))
		without := ExtractCanonicalTurns(sdktranslator.FormatOpenAIResponse, []byte(`{"input":"hello"}`))
		if len(withNull) != 1 || len(without) != 1 || FastTurnFingerprint(withNull[0]) != FastTurnFingerprint(without[0]) {
			t.Fatalf("null instructions changed turns: withNull=%#v without=%#v", withNull, without)
		}
	})

	t.Run("null tool_calls and null array parts are ignored", func(t *testing.T) {
		t.Parallel()
		payload := []byte(`{"messages":[{"role":"user","content":[null,{"type":"text","text":"hello"}],"tool_calls":null}]}`)
		arrayBase := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`))
		turns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, payload)
		if len(turns) != 1 || len(arrayBase) != 1 || FastTurnFingerprint(turns[0]) != FastTurnFingerprint(arrayBase[0]) {
			t.Fatalf("null fields changed fingerprint: got %#v want %#v", turns, arrayBase)
		}
	})

	t.Run("trailing null beyond maxCanonicalPartsPerTurn does not trigger truncation marker", func(t *testing.T) {
		t.Parallel()
		var exact, withTrailingNull strings.Builder
		exact.WriteString(`{"messages":[{"role":"user","content":[`)
		withTrailingNull.WriteString(`{"messages":[{"role":"user","content":[`)
		for i := 0; i < maxCanonicalPartsPerTurn; i++ {
			if i > 0 {
				exact.WriteByte(',')
				withTrailingNull.WriteByte(',')
			}
			part := fmt.Sprintf(`{"type":"text","text":"p-%d"}`, i)
			exact.WriteString(part)
			withTrailingNull.WriteString(part)
		}
		exact.WriteString(`]}]}`)
		withTrailingNull.WriteString(`,null]}]}`)

		exactTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(exact.String()))
		nullTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(withTrailingNull.String()))
		if len(exactTurns) != 1 || len(nullTurns) != 1 {
			t.Fatalf("unexpected turn counts: exact=%d withNull=%d", len(exactTurns), len(nullTurns))
		}
		if FastTurnFingerprint(exactTurns[0]) != FastTurnFingerprint(nullTurns[0]) {
			t.Fatalf("trailing null beyond maxCanonicalPartsPerTurn changed LCP fingerprint")
		}
	})
}

func TestFastTurnFingerprintStripsCamelCaseExtraContentSignatures(t *testing.T) {
	t.Parallel()

	unsigned := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`)
	baseFP := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, unsigned)[0])
	for _, extra := range []string{
		`"extraContent":{"google":{"thoughtSignature":"sig-1"}}`,
		`"extraContent":{"google":{"thought_signature":"sig-2"}}`,
		`"extraContent":{"thoughtSignature":"sig-3"}`,
	} {
		signed := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},` + extra + `}]}]}`)
		if got := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, signed)[0]); got != baseFP {
			t.Fatalf("%s: fingerprint = %s, want %s", extra, got, baseFP)
		}
	}

	metaWithoutSig := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},"extraContent":{"google":{"trace_id":"keep-me"}}}]}]}`)
	metaWithSig := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},"extraContent":{"google":{"thoughtSignature":"drop-me","trace_id":"keep-me"}}}]}]}`)
	metaFP := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, metaWithoutSig)[0])
	if got := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, metaWithSig)[0]); got != metaFP {
		t.Fatalf("extraContent sibling metadata mismatch: got %s, want %s", got, metaFP)
	}
	if metaFP == baseFP {
		t.Fatalf("non-signature extraContent metadata was unexpectedly stripped")
	}

	mediaBase := []byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]}]}`)
	mediaSigned := []byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"},"thoughtSignature":"sig-media"}]}]}`)
	if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatClaude, mediaBase)[0]) !=
		FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatClaude, mediaSigned)[0]) {
		t.Fatalf("media part fingerprint changed with thoughtSignature")
	}
}

func TestDeriveIDIgnoresJSONNullContentFields(t *testing.T) {
	t.Parallel()

	base := []byte(`{"messages":[{"role":"user","content":"prompt-a"}]}`)
	want := DeriveID(sdktranslator.FormatOpenAI, base, "caller-a")
	if want == "" {
		t.Fatal("base DeriveID returned empty")
	}
	withNull := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":null},{"type":"text","text":"prompt-a"}]}]}`)
	if got := DeriveID(sdktranslator.FormatOpenAI, withNull, "caller-a"); got != want {
		t.Fatalf("null image_url part changed DeriveID: got %q want %q", got, want)
	}
}
