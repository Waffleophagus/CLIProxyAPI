package helps

import (
	"strconv"
	"strings"
	"unicode/utf8"

	applypatch "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/apply-patch"
)

const (
	bareApplyPatchMarker    = "*** Begin Patch"
	bareApplyPatchEndMarker = "*** End Patch"
)

// applyPatchShape classifies only the argument prefix: a JSON object, a bare patch, or other text.
func applyPatchShape(prefix string, size int) string {
	switch {
	case size == 0:
		return "empty"
	case strings.HasPrefix(prefix, bareApplyPatchMarker):
		return "raw_patch"
	case strings.HasPrefix(prefix, "{"):
		return "json_object"
	default:
		return "other"
	}
}

// applyPatchReasonCode maps a rejection error to an allowlisted, content-free reason.
func applyPatchReasonCode(reason string) string {
	switch reason {
	case "legacy freeform arguments are invalid for apply_patch",
		"invalid bare apply_patch", "incomplete bare apply_patch",
		"apply_patch arguments received after completion",
		"apply_patch arguments must be a JSON object",
		"apply_patch arguments must contain the input field",
		"invalid control character in apply_patch input key",
		"apply_patch input key must be followed by a colon",
		"apply_patch input must be a string",
		"apply_patch arguments must contain only one input field",
		"apply_patch arguments must not contain trailing JSON",
		"invalid Unicode escape in apply_patch input",
		"invalid UTF-8 in apply_patch input",
		"apply_patch input high surrogate requires a low surrogate",
		"invalid escape in apply_patch input",
		"unpaired low surrogate in apply_patch input",
		"invalid control character in apply_patch input",
		"conflicting apply_patch arguments completion",
		"final apply_patch input conflicts with streamed input",
		"upstream apply_patch stream ended before protocol completion",
		"apply_patch delta after source stop",
		"apply_patch delta after item completion",
		"apply_patch complete source conflicts with snapshot",
		"conflicting apply_patch item type",
		"conflicting apply_patch call identity",
		"conflicting apply_patch call name",
		"conflicting apply_patch full snapshots",
		"apply_patch snapshot conflicts with completed input":
		return reason
	}
	if strings.HasPrefix(reason, "decode apply_patch input value: ") {
		switch {
		case strings.HasSuffix(reason, "in string literal"):
			return "invalid control character in apply_patch input"
		case strings.HasPrefix(reason, "decode apply_patch input value: invalid character ") && strings.HasSuffix(reason, " in string"):
			quoted := strings.TrimSuffix(strings.TrimPrefix(reason, "decode apply_patch input value: invalid character "), " in string")
			if character, errUnquote := strconv.Unquote(quoted); errUnquote == nil && len(character) == 1 && character[0] < 0x20 {
				return "invalid control character in apply_patch input"
			}
		case strings.Contains(reason, "in \\u hexadecimal character escape"):
			return "invalid Unicode escape in apply_patch input"
		case strings.Contains(reason, "in string escape code"):
			return "invalid escape in apply_patch input"
		}
	}
	return "other"
}

// canBeBareApplyPatchPrefix reports whether raw can still become a bare apply_patch payload.
func canBeBareApplyPatchPrefix(raw string) bool {
	trimmed := strings.TrimLeft(raw, " \t\r\n")
	if trimmed == "" {
		return true
	}
	if len(trimmed) < len(bareApplyPatchMarker) {
		return strings.HasPrefix(bareApplyPatchMarker, trimmed)
	}
	if !strings.HasPrefix(trimmed, bareApplyPatchMarker) {
		return false
	}
	if len(trimmed) == len(bareApplyPatchMarker) {
		return true
	}
	next := trimmed[len(bareApplyPatchMarker)]
	return next == '\n' || next == '\r'
}

// recoverBareApplyPatch validates that raw is a complete, well-framed bare Codex
// apply_patch payload and wraps it into {"input": "..."}.
func recoverBareApplyPatch(raw string) (string, bool) {
	if !utf8.ValidString(raw) {
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 3 {
		return "", false
	}
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	if lines[0] != bareApplyPatchMarker || lines[len(lines)-1] != bareApplyPatchEndMarker {
		return "", false
	}

	sawEnvID := false
	mode := ""
	fileOps := 0
	sectionHasBody := false
	hasMove := false
	inHunk := false
	hunkHasLines := false
	afterEOF := false

	canCloseSection := func() bool {
		if (mode == "add" || mode == "update") && !sectionHasBody {
			return false
		}
		if mode == "update" && inHunk && !hunkHasLines {
			return false
		}
		return true
	}

	for _, line := range lines[1 : len(lines)-1] {
		if strings.HasPrefix(line, "***") {
			switch {
			case strings.HasPrefix(line, "*** Environment ID: "):
				if mode != "" || sawEnvID || strings.TrimSpace(strings.TrimPrefix(line, "*** Environment ID: ")) == "" {
					return "", false
				}
				sawEnvID = true
			case strings.HasPrefix(line, "*** Add File: "):
				if !canCloseSection() || strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: ")) == "" {
					return "", false
				}
				mode = "add"
				sectionHasBody = false
				hasMove = false
				inHunk = false
				hunkHasLines = false
				afterEOF = false
				fileOps++
			case strings.HasPrefix(line, "*** Delete File: "):
				if !canCloseSection() || strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: ")) == "" {
					return "", false
				}
				mode = "delete"
				sectionHasBody = true
				hasMove = false
				inHunk = false
				hunkHasLines = false
				afterEOF = false
				fileOps++
			case strings.HasPrefix(line, "*** Update File: "):
				if !canCloseSection() || strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: ")) == "" {
					return "", false
				}
				mode = "update"
				sectionHasBody = false
				hasMove = false
				inHunk = false
				hunkHasLines = false
				afterEOF = false
				fileOps++
			case strings.HasPrefix(line, "*** Move to: "):
				if mode != "update" || hasMove || sectionHasBody || inHunk || afterEOF || strings.TrimSpace(strings.TrimPrefix(line, "*** Move to: ")) == "" {
					return "", false
				}
				hasMove = true
			case line == "*** End of File":
				if mode != "update" || !inHunk || !hunkHasLines || afterEOF {
					return "", false
				}
				afterEOF = true
			default:
				return "", false
			}
			continue
		}

		switch mode {
		case "add":
			if !strings.HasPrefix(line, "+") {
				return "", false
			}
			sectionHasBody = true
		case "update":
			if afterEOF {
				return "", false
			}
			if line == "@@" || strings.HasPrefix(line, "@@ ") {
				if inHunk && !hunkHasLines {
					return "", false
				}
				inHunk = true
				hunkHasLines = false
				continue
			}
			if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, " ") {
				inHunk = true
				hunkHasLines = true
				sectionHasBody = true
				continue
			}
			return "", false
		default:
			return "", false
		}
	}

	if fileOps == 0 || !canCloseSection() {
		return "", false
	}
	return applypatch.WrapInput(trimmed), true
}
