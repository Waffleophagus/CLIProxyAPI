package helps

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// NormalizeCodexInputAudio rewrites inline input_audio content parts in the
// Codex Responses body's input[*].content[*] arrays into the sibling audio_url
// data URL shape ({"type":"input_audio","audio_url":...}) accepted by the
// ChatGPT Codex backend, preserving message and part ordering. Parts that
// already specify a non-empty audio_url or lack inline audio data are left
// unchanged. It returns body untouched when no rewrite applies.
func NormalizeCodexInputAudio(body []byte) []byte {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"input_audio"`)) {
		return body
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}

	type rewrite struct {
		path string
		raw  []byte
	}
	var rewrites []rewrite
	for itemIdx, item := range input.Array() {
		content := item.Get("content")
		if !content.IsArray() {
			continue
		}
		for partIdx, part := range content.Array() {
			if !part.IsObject() || part.Get("type").String() != "input_audio" {
				continue
			}
			if existingURL := part.Get("audio_url"); existingURL.Type == gjson.String && strings.TrimSpace(existingURL.String()) != "" {
				continue
			}
			audioData := strings.TrimSpace(part.Get("input_audio.data").String())
			if audioData == "" {
				audioData = strings.TrimSpace(part.Get("data").String())
			}
			if audioData == "" {
				continue
			}
			audioFormat := firstNonEmptyTrimmed(
				part.Get("input_audio.format").String(),
				part.Get("input_audio.mime_type").String(),
				part.Get("format").String(),
				part.Get("mime_type").String(),
			)
			audioURL := audioData
			if len(audioData) < len("data:") || !strings.EqualFold(audioData[:len("data:")], "data:") {
				audioURL = "data:" + codexInputAudioMIMEType(audioFormat) + ";base64," + audioData
			}
			raw, errSet := sjson.SetBytes([]byte(`{"type":"input_audio","audio_url":""}`), "audio_url", audioURL)
			if errSet != nil {
				continue
			}
			rewrites = append(rewrites, rewrite{
				path: fmt.Sprintf("input.%d.content.%d", itemIdx, partIdx),
				raw:  raw,
			})
		}
	}
	if len(rewrites) == 0 {
		return body
	}

	out := body
	for _, rw := range rewrites {
		if updated, errSet := sjson.SetRawBytes(out, rw.path, rw.raw); errSet == nil {
			out = updated
		}
	}
	return out
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func codexInputAudioMIMEType(audioFormat string) string {
	normalized := strings.ToLower(strings.TrimSpace(audioFormat))
	if strings.Contains(normalized, "/") {
		return normalized
	}
	switch normalized {
	case "", "wav":
		return "audio/wav"
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "webm":
		return "audio/webm"
	case "m4a", "mp4":
		return "audio/mp4"
	case "pcm16", "pcm":
		return "audio/pcm"
	case "g711_ulaw", "g711_alaw":
		return "audio/basic"
	default:
		return "audio/" + normalized
	}
}
