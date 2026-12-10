package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue8873ResultHook struct {
	mu      sync.Mutex
	results []Result
	sigCh   chan Result
}

func (h *issue8873ResultHook) OnAuthRegistered(context.Context, *Auth) {}
func (h *issue8873ResultHook) OnAuthUpdated(context.Context, *Auth)    {}
func (h *issue8873ResultHook) OnResult(_ context.Context, r Result) {
	h.mu.Lock()
	h.results = append(h.results, r)
	h.mu.Unlock()
	if h.sigCh != nil {
		select {
		case h.sigCh <- r:
		default:
		}
	}
}

func (h *issue8873ResultHook) waitResult(t *testing.T) Result {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case res := <-h.sigCh:
		return res
	case <-timer.C:
		t.Fatal("timed out waiting for recorded Result")
		return Result{}
	}
}

func (h *issue8873ResultHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.results)
}

type issue8873Executor struct {
	provider string
	calls    atomic.Int32
	streamFn func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, call int32) (*cliproxyexecutor.StreamResult, error)
}

func (e *issue8873Executor) Identifier() string { return e.provider }

func (*issue8873Executor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *issue8873Executor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	call := e.calls.Add(1)
	return e.streamFn(ctx, auth, req, opts, call)
}

func (e *issue8873Executor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	return auth.Clone(), nil
}

func (*issue8873Executor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (*issue8873Executor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func registerIssue8873Auth(t *testing.T, manager *Manager, provider, model, token string) *Auth {
	t.Helper()
	auth := &Auth{
		ID:       "issue8873-auth-" + uuid.NewString(),
		Provider: provider,
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  token,
			"refresh_token": "rt-8873-initial",
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	saved, errReg := manager.Register(WithSkipPersist(context.Background()), auth)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	return saved
}

func TestIssue8873_ExecuteStream_CanceledPrimaryBootstrapDoesNotRecordEmptyStreamCooldown(t *testing.T) {
	t.Run("client_cancel_closes_primary_bootstrap_channel_without_error", func(t *testing.T) {
		const provider = "issue8873-provider"
		model := "issue8873-cancel-bootstrap-closed-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-healthy")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				// Simulate the executor observing client cancellation and closing Chunks
				// without sending an error chunk before readStreamBootstrap selects.
				ch := make(chan cliproxyexecutor.StreamChunk)
				cancel()
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		_, errStream := manager.ExecuteStream(ctx, []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		if !errors.Is(errStream, context.Canceled) {
			t.Fatalf("ExecuteStream() error = %v, want context.Canceled (must not synthesize empty_stream)", errStream)
		}
		if got := hook.count(); got != 0 {
			t.Fatalf("recorded results count = %d, want 0 on plain client cancellation", got)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		if current.Unavailable || current.Failed != 0 {
			t.Fatalf("auth state = (Unavailable=%v Failed=%d), want healthy credential without cooldown", current.Unavailable, current.Failed)
		}
		if state := current.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
			t.Fatalf("model state = %+v, want no empty_stream cooldown", state)
		}
	})

	t.Run("control_uncanceled_empty_stream_still_cools_down", func(t *testing.T) {
		const provider = "issue8873-provider"
		model := "issue8873-uncanceled-empty-" + uuid.NewString()
		hook := &issue8873ResultHook{sigCh: make(chan Result, 4)}
		manager := NewManager(nil, nil, hook)
		manager.SetRetryConfig(0, 0, 0)
		registered := registerIssue8873Auth(t, manager, provider, model, "at-healthy")

		manager.RegisterExecutor(&issue8873Executor{
			provider: provider,
			streamFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options, _ int32) (*cliproxyexecutor.StreamResult, error) {
				ch := make(chan cliproxyexecutor.StreamChunk)
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
		_, finalErr := collectStreamResult(streamRes, errStream)
		var authErr *Error
		if !errors.As(finalErr, &authErr) || authErr.Code != "empty_stream" {
			t.Fatalf("ExecuteStream() error = %v, want *Error{Code: empty_stream}", finalErr)
		}

		res := hook.waitResult(t)
		if res.Error == nil || res.Error.Code != "empty_stream" {
			t.Fatalf("recorded Result.Error = %+v, want Code=empty_stream", res.Error)
		}

		current, ok := manager.GetByID(registered.ID)
		if !ok || current == nil {
			t.Fatalf("GetByID(%q) missing", registered.ID)
		}
		state := current.ModelStates[model]
		if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() {
			t.Fatalf("model state after uncanceled empty_stream = %+v, want active cooldown", state)
		}
	})
}
