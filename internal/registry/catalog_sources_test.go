package registry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCatalogFetcherSources(t *testing.T) {
	for _, tc := range []struct {
		name     string
		data     []byte
		validate func([]byte) error
	}{
		{"general", embeddedModelsJSON, validateCatalogBytes},
		{"codex", embeddedCodexClientModelsJSON, ValidateCodexClientModelsJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var officialHits atomic.Int32
			official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { officialHits.Add(1); _, _ = w.Write(tc.data) }))
			defer official.Close()
			custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(tc.data) }))
			defer custom.Close()
			broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("invalid")) }))
			defer broken.Close()
			path := filepath.Join(t.TempDir(), "catalog.json")
			if errWrite := os.WriteFile(path, tc.data, 0600); errWrite != nil {
				t.Fatal(errWrite)
			}
			fetch := catalogFetcher(tc.data, []string{official.URL}, tc.validate)
			for _, source := range []string{embeddedCatalogSource, custom.URL, path} {
				data, errFetch := fetch(context.Background(), source)
				if errFetch != nil || string(data) != string(tc.data) {
					t.Fatalf("source %s: %v", source, errFetch)
				}
			}
			for _, source := range []string{broken.URL, path + ".missing"} {
				if _, errFetch := fetch(context.Background(), source); errFetch == nil {
					t.Fatal("accepted invalid custom source")
				}
			}
			if officialHits.Load() != 0 {
				t.Fatal("custom sources fell back to official URL")
			}
			if _, errFetch := fetch(context.Background(), ""); errFetch != nil {
				t.Fatal(errFetch)
			}
			if officialHits.Load() != 1 {
				t.Fatal("default source was not fetched")
			}
			if errWrite := os.WriteFile(path, []byte("invalid"), 0600); errWrite != nil {
				t.Fatal(errWrite)
			}
			if _, errFetch := fetch(context.Background(), path); errFetch == nil {
				t.Fatal("file was not reread")
			}
		})
	}
}

func TestCatalogSourceSwitchRejectsStalePublication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	published := make(chan string, 3)
	u := &catalogUpdater{
		generation: 1,
		fetch: func(ctx context.Context, source string) ([]byte, error) {
			if source == "old" {
				close(started)
				<-release
			}
			return []byte(source), nil
		},
		publish: func(data []byte) ([]string, error) { published <- string(data); return nil, nil },
	}
	go func() { u.refresh(ctx, "old", 1); close(done) }()
	<-started
	u.configure(ctx, "new")
	select {
	case value := <-published:
		if value != "new" {
			t.Fatalf("published %s", value)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new source blocked behind old fetch")
	}
	close(release)
	<-done
	select {
	case value := <-published:
		t.Fatalf("stale publication: %s", value)
	default:
	}
	u.configure(ctx, "new")
	u.mu.Lock()
	generation := u.generation
	u.mu.Unlock()
	if generation != 2 {
		t.Fatal("unchanged source restarted")
	}
}

func TestCatalogRefreshKeepsLastValidData(t *testing.T) {
	last := "last valid"
	u := &catalogUpdater{
		fetch:   func(context.Context, string) ([]byte, error) { return nil, errors.New("unavailable") },
		publish: func(data []byte) ([]string, error) { last = string(data); return nil, nil },
	}
	u.refresh(context.Background(), "", 0)
	if last != "last valid" {
		t.Fatal("failed fetch changed catalog")
	}
	u.fetch = func(context.Context, string) ([]byte, error) { return []byte("invalid"), nil }
	u.publish = func([]byte) ([]string, error) { return nil, errors.New("invalid") }
	u.refresh(context.Background(), "", 0)
	if last != "last valid" {
		t.Fatal("invalid catalog changed data")
	}
}

func setCatalogFetchTimeoutForTest(t *testing.T, timeout time.Duration) {
	t.Helper()
	catalogRuntime.Lock()
	old := catalogRuntime.fetchTimeout
	catalogRuntime.fetchTimeout = timeout
	catalogRuntime.Unlock()
	t.Cleanup(func() {
		catalogRuntime.Lock()
		catalogRuntime.fetchTimeout = old
		catalogRuntime.Unlock()
	})
}

func TestCatalogFetcherTimesOutStalledPrimaryAndFailsOver(t *testing.T) {
	if got := currentCatalogFetchTimeout(); got != 30*time.Second {
		t.Fatalf("default currentCatalogFetchTimeout() = %v, want %v", got, 30*time.Second)
	}
	setCatalogFetchTimeoutForTest(t, 120*time.Millisecond)

	t.Run("stalled_headers", func(t *testing.T) {
		stalledPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer stalledPrimary.Close()

		var secondaryHits atomic.Int32
		healthySecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secondaryHits.Add(1)
			_, _ = w.Write(embeddedModelsJSON)
		}))
		defer healthySecondary.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fetch := catalogFetcher(embeddedModelsJSON, []string{stalledPrimary.URL, healthySecondary.URL}, validateCatalogBytes)

		type fetchResult struct {
			data []byte
			err  error
		}
		done := make(chan fetchResult, 1)
		go func() {
			data, errFetch := fetch(ctx, "")
			done <- fetchResult{data: data, err: errFetch}
		}()

		select {
		case res := <-done:
			if res.err != nil {
				t.Fatalf("fetch failed after stalled primary: %v", res.err)
			}
			if secondaryHits.Load() != 1 {
				t.Fatalf("secondaryHits = %d, want 1", secondaryHits.Load())
			}
			if len(res.data) == 0 {
				t.Fatal("expected non-empty catalog payload from secondary mirror")
			}
		case <-time.After(3 * time.Second):
			cancel()
			<-done
			t.Fatal("catalog fetch hung on stalled primary mirror instead of failing over to secondary mirror")
		}
	})

	t.Run("stalled_body", func(t *testing.T) {
		stalledBodyPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		defer stalledBodyPrimary.Close()

		var secondaryHits atomic.Int32
		healthySecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secondaryHits.Add(1)
			_, _ = w.Write(embeddedModelsJSON)
		}))
		defer healthySecondary.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		fetch := catalogFetcher(embeddedModelsJSON, []string{stalledBodyPrimary.URL, healthySecondary.URL}, validateCatalogBytes)
		data, errFetch := fetch(ctx, "")
		if errFetch != nil {
			t.Fatalf("fetch failed after body-stalled primary: %v", errFetch)
		}
		if secondaryHits.Load() != 1 || len(data) == 0 {
			t.Fatalf("unexpected secondary failover result: hits=%d len=%d", secondaryHits.Load(), len(data))
		}
	})

	t.Run("parent_canceled_aborts_without_failover", func(t *testing.T) {
		setCatalogFetchTimeoutForTest(t, 5*time.Second)

		started := make(chan struct{})
		stalledPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}))
		defer stalledPrimary.Close()

		var secondaryHits atomic.Int32
		healthySecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secondaryHits.Add(1)
			_, _ = w.Write(embeddedModelsJSON)
		}))
		defer healthySecondary.Close()

		ctx, cancel := context.WithCancel(context.Background())
		fetch := catalogFetcher(embeddedModelsJSON, []string{stalledPrimary.URL, healthySecondary.URL}, validateCatalogBytes)

		errCh := make(chan error, 1)
		go func() {
			_, errFetch := fetch(ctx, "")
			errCh <- errFetch
		}()

		<-started
		cancel()

		select {
		case errFetch := <-errCh:
			if errFetch == nil {
				t.Fatal("expected error when parent context is canceled")
			}
			if secondaryHits.Load() != 0 {
				t.Fatalf("secondaryHits = %d, want 0 after parent cancellation", secondaryHits.Load())
			}
		case <-time.After(3 * time.Second):
			t.Fatal("fetch did not abort promptly when parent context was canceled")
		}
	})
}

func TestReadCatalogSourceProxyHandling(t *testing.T) {
	t.Run("configured_http_proxy", func(t *testing.T) {
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(embeddedModelsJSON)
		}))
		defer targetSrv.Close()

		var proxied atomic.Bool
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxied.Store(true)
			outbound, errReq := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
			if errReq != nil {
				http.Error(w, errReq.Error(), http.StatusBadGateway)
				return
			}
			outbound.Header = r.Header.Clone()
			direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
			resp, errDo := direct.Do(outbound)
			if errDo != nil {
				http.Error(w, errDo.Error(), http.StatusBadGateway)
				return
			}
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Errorf("proxy upstream response body close error: %v", errClose)
				}
			}()
			for key, values := range resp.Header {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		defer proxySrv.Close()

		ctx := withCatalogProxyURL(context.Background(), proxySrv.URL)
		data, errRead := readCatalogSource(ctx, targetSrv.URL)
		if errRead != nil {
			t.Fatalf("readCatalogSource() error = %v", errRead)
		}
		if !proxied.Load() {
			t.Fatal("expected readCatalogSource to route through configured proxy")
		}
		if string(data) != string(embeddedModelsJSON) {
			t.Fatal("readCatalogSource returned unexpected payload")
		}
	})

	t.Run("direct_mode_disables_env_proxy", func(t *testing.T) {
		for _, mode := range []string{"direct", "none"} {
			client, closeTransport, errClient := catalogHTTPClient(mode)
			if errClient != nil {
				t.Fatalf("catalogHTTPClient(%q) error = %v", mode, errClient)
			}
			if closeTransport != nil {
				defer closeTransport()
			}
			transport, ok := client.Transport.(*http.Transport)
			if !ok || transport == nil {
				t.Fatalf("client.Transport = %T, want non-nil *http.Transport for %q", client.Transport, mode)
			}
			if transport.Proxy != nil {
				t.Fatalf("expected transport.Proxy == nil for %q mode", mode)
			}
		}
	})

	t.Run("invalid_proxy_rejects_without_direct_fallback", func(t *testing.T) {
		var targetHits atomic.Int32
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write(embeddedModelsJSON)
		}))
		defer targetSrv.Close()

		ctx := withCatalogProxyURL(context.Background(), "ftp://secret-user:secret-pass@127.0.0.1:21")
		_, errRead := readCatalogSource(ctx, targetSrv.URL)
		if errRead == nil {
			t.Fatal("readCatalogSource() error = nil, want error for invalid proxy")
		}
		if strings.Contains(errRead.Error(), "secret-user") || strings.Contains(errRead.Error(), "secret-pass") {
			t.Fatalf("error leaked proxy credentials: %v", errRead)
		}
		if hits := targetHits.Load(); hits != 0 {
			t.Fatalf("target server received %d direct requests on invalid proxy, want 0", hits)
		}
	})

	t.Run("local_file_ignores_invalid_proxy", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "models.json")
		if errWrite := os.WriteFile(path, embeddedModelsJSON, 0600); errWrite != nil {
			t.Fatal(errWrite)
		}
		ctx := withCatalogProxyURL(context.Background(), "ftp://bad-proxy:21")
		data, errRead := readCatalogSource(ctx, path)
		if errRead != nil {
			t.Fatalf("readCatalogSource(local) error = %v", errRead)
		}
		if string(data) != string(embeddedModelsJSON) {
			t.Fatal("readCatalogSource(local) returned unexpected payload")
		}
	})
}

func TestCatalogUpdaterRestartsWhenProxyChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxies := make(chan string, 4)
	u := &catalogUpdater{
		fetch: func(ctx context.Context, _ string) ([]byte, error) {
			proxyURL, _ := catalogProxyURLFromContext(ctx)
			proxies <- proxyURL
			return nil, errors.New("not published")
		},
		publish: func([]byte) ([]string, error) { return nil, nil },
	}
	u.configureWithProxy(ctx, "https://catalog.example/models.json", "http://proxy-a:8080")
	if got := <-proxies; got != "http://proxy-a:8080" {
		t.Fatalf("first fetch proxy = %q, want proxy-a", got)
	}
	generation := u.generation
	u.configureWithProxy(ctx, "https://catalog.example/models.json", "http://proxy-a:8080")
	if u.generation != generation {
		t.Fatal("unchanged source and proxy must not restart the updater")
	}
	u.configureWithProxy(ctx, "https://catalog.example/models.json", "http://proxy-b:8080")
	if u.generation == generation {
		t.Fatal("changed proxy must restart the updater")
	}
	if got := <-proxies; got != "http://proxy-b:8080" {
		t.Fatalf("fetch proxy after reload = %q, want proxy-b", got)
	}
}
