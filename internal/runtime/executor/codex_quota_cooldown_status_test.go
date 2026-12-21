package executor

import (
	"errors"
	"net/http"
	"testing"
)

func TestCodexQuotaAndCooldownVariantsClassifyAs429(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
	}{
		{"websocket usage_limit_reached code", `{"type":"error","status":400,"error":{"code":"usage_limit_reached","message":"limit"}}`},
		{"websocket model_cooldown type", `{"type":"error","status":400,"error":{"type":"model_cooldown","message":"cooling"}}`},
		{"websocket model_cooldown code", `{"type":"error","status":400,"error":{"code":"model_cooldown","message":"cooling"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			err, ok := parseCodexWebsocketError([]byte(test.body))
			if !ok {
				t.Fatal("websocket error was not recognized")
			}
			var status interface{ StatusCode() int }
			if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("status = %v, want 429 (err %T)", err, err)
			}
		})
	}

	for _, body := range []string{
		`{"error":{"code":"model_cooldown"}}`,
		`{"error":{"code":"usage_limit_reached"}}`,
	} {
		if got := codexTerminalFailureStatus([]byte(body)); got != http.StatusTooManyRequests {
			t.Fatalf("codexTerminalFailureStatus(%s) = %d, want 429", body, got)
		}
		if got := newCodexStatusErrWithHeadersAndCooling(http.StatusBadRequest, nil, []byte(body), false).StatusCode(); got != http.StatusTooManyRequests {
			t.Fatalf("newCodexStatusErrWithHeadersAndCooling(%s) = %d, want 429", body, got)
		}
	}
}
