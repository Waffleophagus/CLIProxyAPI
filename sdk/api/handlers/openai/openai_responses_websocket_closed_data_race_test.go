package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

func TestForwardResponsesWebsocketClosedDataWithCanceledContextPreservesClientCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	closeErr := &websocket.CloseError{Code: websocket.CloseNormalClosure, Text: "done"}
	for range 100 {
		ctx, cancelCtx := context.WithCancelCause(context.Background())
		cancelCtx(closeErr)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil).WithContext(ctx)

		// Both data (closed) and ctx.Done() are simultaneously ready on entry.
		dataCh := make(chan []byte)
		close(dataCh)
		errCh := make(chan *interfaces.ErrorMessage)
		close(errCh)

		var gotCancelArg any
		cancelFn := func(params ...interface{}) {
			if len(params) > 0 {
				gotCancelArg = params[0]
			}
		}

		_, _, _, errMsg, errFwd := (*OpenAIResponsesAPIHandler)(nil).forwardResponsesWebsocket(
			c,
			nil,
			cancelFn,
			dataCh,
			errCh,
			nil,
			"sess-closed-data-race",
		)
		if errMsg != nil {
			t.Fatalf("errMsg = %+v, want nil (must not turn client disconnect into 408 stream-closed error)", errMsg)
		}
		if !errors.Is(errFwd, closeErr) {
			t.Fatalf("errFwd = %v, want %v", errFwd, closeErr)
		}
		cancelErr, _ := gotCancelArg.(error)
		if !errors.Is(cancelErr, closeErr) {
			t.Fatalf("cancel arg = %v, want request cancel cause", gotCancelArg)
		}
	}
}
