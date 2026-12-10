package handlers

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type modelExecutionCaptureExecutor struct {
	provider string

	mu          sync.Mutex
	lastRequest coreexecutor.Request
	lastOptions coreexecutor.Options
	execute     func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error)
	stream      func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error)
}

func (e *modelExecutionCaptureExecutor) Identifier() string {
	if e.provider != "" {
		return e.provider
	}
	return "codex"
}

func (e *modelExecutionCaptureExecutor) Execute(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.capture(req, opts)
	if e.execute != nil {
		return e.execute(ctx, auth, req, opts)
	}
	return coreexecutor.Response{Payload: []byte("model-execution-ok")}, nil
}

func (e *modelExecutionCaptureExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.capture(req, opts)
	if e.stream != nil {
		return e.stream(ctx, auth, req, opts)
	}
	chunks := make(chan coreexecutor.StreamChunk)
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *modelExecutionCaptureExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *modelExecutionCaptureExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte("0")}, nil
}

func (e *modelExecutionCaptureExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "HttpRequest not implemented", HTTPStatus: http.StatusNotImplemented}
}

func (e *modelExecutionCaptureExecutor) capture(req coreexecutor.Request, opts coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastRequest = coreexecutor.Request{
		Model:    req.Model,
		Payload:  cloneBytes(req.Payload),
		Format:   req.Format,
		Metadata: req.Metadata,
	}
	e.lastOptions = coreexecutor.Options{
		Stream:          opts.Stream,
		Alt:             opts.Alt,
		Headers:         cloneHeader(opts.Headers),
		Query:           cloneURLValues(opts.Query),
		OriginalRequest: cloneBytes(opts.OriginalRequest),
		SourceFormat:    opts.SourceFormat,
		ResponseFormat:  opts.ResponseFormat,
		Metadata:        opts.Metadata,
	}
}

func (e *modelExecutionCaptureExecutor) captured() (coreexecutor.Request, coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastRequest, e.lastOptions
}

func newModelExecutionHandler(t *testing.T, model string, executor *modelExecutionCaptureExecutor, cfg *sdkconfig.SDKConfig) *BaseAPIHandler {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:       "model-execution-" + model,
		Provider: executor.Identifier(),
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"email": model + "@example.com"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	return NewBaseAPIHandlers(cfg, manager)
}

func TestExecuteModelStreamContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	dataChan := make(chan []byte)
	errChan := make(chan *interfaces.ErrorMessage)
	chunks := wrapModelExecutionChunks(ctx, dataChan, errChan, nil)

	cancel()

	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	select {
	case chunk, ok := <-chunks:
		if ok {
			t.Fatalf("stream chunks yielded after cancel: %+v", chunk)
		}
	case <-timeout.C:
		t.Fatal("stream chunks did not close after context cancellation")
	}
}

func TestExecuteProtocolWithAuthManagerUsesForcedProvider(t *testing.T) {
	model := "forced-provider-target"
	requestBody := []byte(`{"model":"forced-provider-target","messages":[{"role":"user","content":"hi"}]}`)
	executor := &modelExecutionCaptureExecutor{
		provider: "gemini",
		execute: func(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
			return coreexecutor.Response{Payload: []byte(`{"id":"chatcmpl_1"}`)}, nil
		},
	}
	handler := newModelExecutionHandler(t, model, executor, &sdkconfig.SDKConfig{})

	resp, errMsg := handler.ExecuteProtocolWithAuthManager(context.Background(), ProtocolExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		ForcedProvider: "gemini",
		Model:          model,
		Body:           requestBody,
	})
	if errMsg != nil {
		t.Fatalf("ExecuteProtocolWithAuthManager() error = %+v", errMsg)
	}
	if string(resp.Body) != `{"id":"chatcmpl_1"}` {
		t.Fatalf("body = %q, want native openai response", resp.Body)
	}

	gotReq, gotOpts := executor.captured()
	if gotReq.Model != model {
		t.Fatalf("executor model = %q, want %q", gotReq.Model, model)
	}
	if gotOpts.SourceFormat != sdktranslator.FormatOpenAI {
		t.Fatalf("SourceFormat = %q, want %q", gotOpts.SourceFormat, sdktranslator.FormatOpenAI)
	}
	if gotOpts.ResponseFormat != sdktranslator.FormatOpenAI {
		t.Fatalf("ResponseFormat = %q, want %q", gotOpts.ResponseFormat, sdktranslator.FormatOpenAI)
	}
	if gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey] != model {
		t.Fatalf("requested model metadata = %#v, want %q", gotOpts.Metadata[coreexecutor.RequestedModelMetadataKey], model)
	}
}

func TestProvidersForExecutionForcedGeminiUsesGeminiProvider(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	providers, model, errMsg := handler.providersForExecution("agents/test-agent", "agents/test-agent", false, modelExecutionOptions{ForcedProvider: "gemini"})
	if errMsg != nil {
		t.Fatalf("providersForExecution() error = %+v", errMsg)
	}
	if len(providers) != 1 || providers[0] != "gemini" {
		t.Fatalf("providers = %#v, want [gemini]", providers)
	}
	if model != "agents/test-agent" {
		t.Fatalf("model = %q, want agents/test-agent", model)
	}
}
func TestReceiveInitialModelExecutionChunkReturnsErrorOnContextCancellation(t *testing.T) {
	t.Run("canceled_while_waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		dataChan := make(chan []byte)
		errChan := make(chan *interfaces.ErrorMessage)
		done := make(chan struct{})
		var (
			pending []ModelExecutionChunk
			errMsg  *interfaces.ErrorMessage
		)
		go func() {
			defer close(done)
			pending, _, _, errMsg = receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
		}()
		cancel()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			t.Fatal("receiveInitialModelExecutionChunk did not return after cancel")
		}
		if len(pending) != 0 {
			t.Fatalf("pending = %+v, want empty", pending)
		}
		if errMsg == nil {
			t.Fatal("errMsg = nil, want 499 cancellation error")
		}
		if errMsg.StatusCode != clienterror.StatusClientClosedRequest {
			t.Fatalf("StatusCode = %d, want %d", errMsg.StatusCode, clienterror.StatusClientClosedRequest)
		}
		if !errors.Is(errMsg.Error, context.Canceled) {
			t.Fatalf("Error = %v, want context.Canceled", errMsg.Error)
		}
	})

	t.Run("deadline_exceeded_while_waiting", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		dataChan := make(chan []byte)
		errChan := make(chan *interfaces.ErrorMessage)
		pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
		if len(pending) != 0 {
			t.Fatalf("pending = %+v, want empty", pending)
		}
		if errMsg == nil {
			t.Fatal("errMsg = nil, want 504 deadline exceeded error")
		}
		if errMsg.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("StatusCode = %d, want %d", errMsg.StatusCode, http.StatusGatewayTimeout)
		}
		if !errors.Is(errMsg.Error, context.DeadlineExceeded) {
			t.Fatalf("Error = %v, want context.DeadlineExceeded", errMsg.Error)
		}
	})

	t.Run("channels_closed_alongside_cancellation", func(t *testing.T) {
		for round := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			dataChan := make(chan []byte)
			errChan := make(chan *interfaces.ErrorMessage)
			close(dataChan)
			close(errChan)
			pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
			if len(pending) != 0 {
				t.Fatalf("round %d: pending = %+v, want empty", round, pending)
			}
			if errMsg == nil {
				t.Fatalf("round %d: errMsg = nil, want 499 cancellation error", round)
			}
			if errMsg.StatusCode != clienterror.StatusClientClosedRequest || !errors.Is(errMsg.Error, context.Canceled) {
				t.Fatalf("round %d: errMsg = %+v, want 499/context.Canceled", round, errMsg)
			}
		}
	})

	t.Run("already_canceled_with_ready_payload", func(t *testing.T) {
		for round := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			dataChan := make(chan []byte, 1)
			dataChan <- []byte("data: {\"ok\":true}\n\n")
			errChan := make(chan *interfaces.ErrorMessage)
			pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
			if len(pending) != 0 {
				t.Fatalf("round %d: pending = %+v, want empty", round, pending)
			}
			if errMsg == nil || errMsg.StatusCode != clienterror.StatusClientClosedRequest || !errors.Is(errMsg.Error, context.Canceled) {
				t.Fatalf("round %d: errMsg = %+v, want 499/context.Canceled", round, errMsg)
			}
		}
	})

	t.Run("canceled_with_pending_upstream_error_prefers_cancellation", func(t *testing.T) {
		for round := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			dataChan := make(chan []byte)
			errChan := make(chan *interfaces.ErrorMessage, 1)
			errChan <- &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("upstream 502")}
			close(errChan)
			pending, _, _, errMsg := receiveInitialModelExecutionChunk(ctx, dataChan, errChan)
			if len(pending) != 0 {
				t.Fatalf("round %d: pending = %+v, want empty", round, pending)
			}
			if errMsg == nil || errMsg.StatusCode != clienterror.StatusClientClosedRequest || !errors.Is(errMsg.Error, context.Canceled) {
				t.Fatalf("round %d: errMsg = %+v, want 499/context.Canceled", round, errMsg)
			}
		}
	})

	t.Run("clean_empty_stream_without_cancellation", func(t *testing.T) {
		dataChan := make(chan []byte)
		errChan := make(chan *interfaces.ErrorMessage)
		close(dataChan)
		close(errChan)
		pending, _, _, errMsg := receiveInitialModelExecutionChunk(context.Background(), dataChan, errChan)
		if len(pending) != 0 || errMsg != nil {
			t.Fatalf("got pending=%+v errMsg=%+v, want empty/nil", pending, errMsg)
		}
	})
}
