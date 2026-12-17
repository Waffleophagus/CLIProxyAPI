package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func isPeerClosedReadError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}

// startBlackholeSOCKS5GreetingProxy accepts one connection, reads the SOCKS5
// greeting and then never answers, reporting how the client side ended.
func startBlackholeSOCKS5GreetingProxy(t *testing.T) (addr string, greetingRead <-chan struct{}, serverDone <-chan error) {
	t.Helper()

	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("net.Listen() error = %v", errListen)
	}

	greetingCh := make(chan struct{})
	doneCh := make(chan error, 1)
	stopServer := make(chan struct{})

	t.Cleanup(func() {
		close(stopServer)
		_ = listener.Close()
	})

	go func() {
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			doneCh <- errAccept
			return
		}
		defer func() { _ = conn.Close() }()
		go func() {
			<-stopServer
			_ = conn.Close()
		}()
		if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
			doneCh <- errDeadline
			return
		}
		var greeting [3]byte
		if _, errRead := io.ReadFull(conn, greeting[:]); errRead != nil {
			doneCh <- errRead
			return
		}
		if greeting != [3]byte{0x05, 0x01, 0x00} {
			doneCh <- fmt.Errorf("unexpected SOCKS5 greeting: %x", greeting)
			return
		}
		close(greetingCh)
		var buf [1]byte
		_, errEOF := conn.Read(buf[:])
		doneCh <- errEOF
	}()

	return listener.Addr().String(), greetingCh, doneCh
}

func TestCodexWebsocketsCancelSOCKSHandshake(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			addr, greeting, peerDone := startBlackholeSOCKS5GreetingProxy(t)
			dialer := newProxyAwareWebsocketDialer(context.Background(), nil, &cliproxyauth.Auth{ProxyURL: scheme + "://" + addr})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				conn, err := dialer.NetDialContext(ctx, "tcp", "example.com:443")
				if conn != nil {
					_ = conn.Close()
				}
				done <- err
			}()
			select {
			case <-greeting:
			case <-time.After(2 * time.Second):
				t.Fatal("missing SOCKS greeting")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("dial error = %v, want cancellation", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SOCKS handshake outlived cancellation")
			}
			select {
			case err := <-peerDone:
				if !isPeerClosedReadError(err) {
					t.Fatalf("expected proxy socket close, got %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("proxy socket left open")
			}
		})
	}
}

// $CPA-SESSION-ID in custom headers must expand on the websocket handshake for
// both JSON and streaming requests.
func TestCodexWebsocketsExpandsSessionIDInCustomHeaders(t *testing.T) {
	var mu sync.Mutex
	var got []string
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("X-Custom-Session"))
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
			completed := []byte(`{"type":"response.completed","response":{"id":"resp-1","object":"response","status":"completed","model":"gpt-5.5","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				return
			}
		}
	}))
	defer server.Close()

	exec := NewCodexWebsocketsExecutor(&config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}})
	auth := codexOAuthTestAuth(server.URL)
	auth.ID = "codex-session-header"
	auth.Attributes["header:X-Custom-Session"] = "$CPA-SESSION-ID"
	req := cliproxyexecutor.Request{
		Model:   "gpt-5.5",
		Payload: []byte(`{"model":"gpt-5.5","prompt_cache_key":"pc-999","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`),
	}
	for _, stream := range []bool{false, true} {
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: stream}
		if stream {
			result, err := exec.ExecuteStream(context.Background(), auth, req, opts)
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}
		} else if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("handshakes = %q, want 2", got)
	}
	for i, value := range got {
		if value != "pck:pc-999" {
			t.Errorf("handshake %d X-Custom-Session = %q, want pck:pc-999", i, value)
		}
	}
}
