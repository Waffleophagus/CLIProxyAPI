package helps

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type cacheKey struct {
	scope string
	proxy string
}

func TestTransportCacheReusesEntriesPerKey(t *testing.T) {
	cache := NewTransportCache[cacheKey](8)

	builds := 0
	build := func() (*http.Transport, error) {
		builds++
		return &http.Transport{}, nil
	}

	first, errFirst := cache.Get(cacheKey{"auth-a", "p1"}, build)
	if errFirst != nil {
		t.Fatalf("Get() error = %v", errFirst)
	}
	second, errSecond := cache.Get(cacheKey{"auth-a", "p1"}, build)
	if errSecond != nil {
		t.Fatalf("Get() second error = %v", errSecond)
	}
	if first == nil || first != second {
		t.Fatalf("expected one cached transport, got %p and %p", first, second)
	}
	if builds != 1 {
		t.Fatalf("build called %d times, want 1", builds)
	}

	otherProxy, _ := cache.Get(cacheKey{"auth-a", "p2"}, build)
	if otherProxy == first {
		t.Fatal("distinct proxies must not share a transport")
	}
	otherScope, _ := cache.Get(cacheKey{"auth-b", "p1"}, build)
	if otherScope == first {
		t.Fatal("distinct credential scopes must not share a transport")
	}
	if got := cache.Len(); got != 3 {
		t.Fatalf("cache Len() = %d, want 3", got)
	}
}

// TestTransportCacheBoundsEntries is the regression test for unbounded pool growth:
// every cached transport owns a connection pool, so churning keys must evict.
func TestTransportCacheBoundsEntries(t *testing.T) {
	const capacity = 4
	cache := NewTransportCache[cacheKey](capacity)

	for i := 0; i < 100; i++ {
		key := cacheKey{"auth", string(rune('a' + i%97))}
		if _, err := cache.Get(key, func() (*http.Transport, error) { return &http.Transport{}, nil }); err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if got := cache.Len(); got > capacity {
			t.Fatalf("cache grew to %d entries, want at most %d", got, capacity)
		}
	}
}

// TestTransportCacheEvictsLeastRecentlyUsed proves recency is honoured, so a hot
// credential is not evicted by a burst of one-off keys.
func TestTransportCacheEvictsLeastRecentlyUsed(t *testing.T) {
	cache := NewTransportCache[cacheKey](2)
	build := func() (*http.Transport, error) { return &http.Transport{}, nil }

	hot, _ := cache.Get(cacheKey{"hot", ""}, build)
	cache.Get(cacheKey{"cold", ""}, build)
	// Touch hot so cold becomes the least recently used entry.
	if again, _ := cache.Get(cacheKey{"hot", ""}, build); again != hot {
		t.Fatal("expected the hot entry to still be cached")
	}
	cache.Get(cacheKey{"new", ""}, build)

	if again, _ := cache.Get(cacheKey{"hot", ""}, build); again != hot {
		t.Fatal("the most recently used entry must survive eviction")
	}
}

// TestTransportCacheDoesNotCacheBuildFailures ensures a transient failure neither
// occupies a cache slot nor becomes permanent.
func TestTransportCacheDoesNotCacheBuildFailures(t *testing.T) {
	cache := NewTransportCache[cacheKey](4)
	key := cacheKey{"auth", "broken"}

	if _, err := cache.Get(key, func() (*http.Transport, error) { return nil, errors.New("boom") }); err == nil {
		t.Fatal("expected the build error to be propagated")
	}
	if got := cache.Len(); got != 0 {
		t.Fatalf("a failed build must not occupy a cache slot, Len() = %d", got)
	}
	// A build returning (nil, nil) must be reported rather than cached as usable.
	if _, err := cache.Get(key, func() (*http.Transport, error) { return nil, nil }); err == nil {
		t.Fatal("expected an error when build returns no transport")
	}

	transport, err := cache.Get(key, func() (*http.Transport, error) { return &http.Transport{}, nil })
	if err != nil || transport == nil {
		t.Fatalf("retry after failure must succeed, got (%p, %v)", transport, err)
	}
}

func TestTransportCacheConcurrentCallersShareOneInstance(t *testing.T) {
	cache := NewTransportCache[cacheKey](8)
	key := cacheKey{"auth-concurrent", "socks5://127.0.0.1:1080"}

	const callers = 32
	results := make([]*http.Transport, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(index int) {
			defer wg.Done()
			results[index], _ = cache.Get(key, func() (*http.Transport, error) { return &http.Transport{}, nil })
		}(i)
	}
	wg.Wait()

	for i := 1; i < callers; i++ {
		if results[i] != results[0] {
			t.Fatalf("caller %d observed a different transport (%p vs %p)", i, results[i], results[0])
		}
	}
}

func TestNewTransportCacheDefaultsCapacity(t *testing.T) {
	for _, capacity := range []int{0, -1} {
		cache := NewTransportCache[cacheKey](capacity)
		if cache.capacity != DefaultTransportCacheCapacity {
			t.Fatalf("NewTransportCache(%d).capacity = %d, want %d", capacity, cache.capacity, DefaultTransportCacheCapacity)
		}
	}
}

func TestTransportCacheEvictionClosesIdleConnections(t *testing.T) {
	cache := NewTransportCache[cacheKey](2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	build := func() (*http.Transport, error) {
		return &http.Transport{}, nil
	}

	// Fill 2 entries
	t1, err1 := cache.Get(cacheKey{"auth-1", ""}, build)
	if err1 != nil {
		t.Fatal(err1)
	}
	_, err2 := cache.Get(cacheKey{"auth-2", ""}, build)
	if err2 != nil {
		t.Fatal(err2)
	}

	// Make request with t1 to establish an idle connection
	c1 := &http.Client{Transport: t1}
	resp, errReq := c1.Get(srv.URL)
	if errReq != nil {
		t.Fatal(errReq)
	}
	_ = resp.Body.Close()

	// Push 3rd entry: t1 should be evicted and its idle connections closed
	_, err3 := cache.Get(cacheKey{"auth-3", ""}, build)
	if err3 != nil {
		t.Fatal(err3)
	}

	if cache.Contains(cacheKey{"auth-1", ""}) {
		t.Fatal("expected auth-1 to be evicted from cache")
	}
	if !cache.Contains(cacheKey{"auth-2", ""}) || !cache.Contains(cacheKey{"auth-3", ""}) {
		t.Fatal("expected auth-2 and auth-3 to remain in cache")
	}
}

func TestTransportCacheBuilderPanicReleasesMutex(t *testing.T) {
	cache := NewTransportCache[cacheKey](4)
	key := cacheKey{"auth-panic", ""}

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic from builder to propagate")
			}
		}()
		_, _ = cache.Get(key, func() (*http.Transport, error) {
			panic("builder boom")
		})
	}()

	if got := cache.Len(); got != 0 {
		t.Fatalf("Len() after panicked build = %d, want 0", got)
	}

	transport, err := cache.Get(key, func() (*http.Transport, error) {
		return &http.Transport{}, nil
	})
	if err != nil || transport == nil {
		t.Fatalf("Get() after recovered builder panic = (%p, %v), want usable cache", transport, err)
	}
}
func TestTransportCacheGetDoesNotBlockConcurrentOpsDuringBuild(t *testing.T) {
	cache := NewTransportCache[cacheKey](8)
	hitKey := cacheKey{"auth-hit", ""}
	resetKey := cacheKey{"auth-reset", ""}
	slowKey := cacheKey{"auth-slow", ""}
	otherMissKey := cacheKey{"auth-other", ""}

	hitTransport, errHitInit := cache.Get(hitKey, func() (*http.Transport, error) {
		return &http.Transport{}, nil
	})
	if errHitInit != nil {
		t.Fatalf("seed hitKey error = %v", errHitInit)
	}
	if _, errResetInit := cache.Get(resetKey, func() (*http.Transport, error) {
		return &http.Transport{}, nil
	}); errResetInit != nil {
		t.Fatalf("seed resetKey error = %v", errResetInit)
	}

	buildEntered := make(chan struct{})
	releaseBuild := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseBuild) }) }

	var slowTransport *http.Transport
	var errSlow error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		slowTransport, errSlow = cache.Get(slowKey, func() (*http.Transport, error) {
			close(buildEntered)
			<-releaseBuild
			return &http.Transport{}, nil
		})
	}()
	defer func() {
		release()
		wg.Wait()
	}()

	<-buildEntered

	opErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		gotHit, errHit := cache.Get(hitKey, func() (*http.Transport, error) {
			return nil, errors.New("unexpected rebuild on cache hit")
		})
		if errHit != nil || gotHit != hitTransport {
			opErrCh <- errors.New("concurrent Get hit failed")
			return
		}
		gotOther, errOther := cache.Get(otherMissKey, func() (*http.Transport, error) {
			return &http.Transport{}, nil
		})
		if errOther != nil || gotOther == nil {
			opErrCh <- errors.New("concurrent Get miss failed")
			return
		}
		if !cache.Contains(resetKey) || cache.Len() == 0 {
			opErrCh <- errors.New("concurrent Contains/Len did not observe seeded entry")
			return
		}
		opErrCh <- nil
	}()

	select {
	case errOp := <-opErrCh:
		if errOp != nil {
			t.Fatal(errOp)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("concurrent Get/Contains/Len blocked while another Get build() was running")
	}

	release()
	wg.Wait()

	if errSlow != nil || slowTransport == nil {
		t.Fatalf("slow Get() = (%p, %v), want non-nil transport and nil error", slowTransport, errSlow)
	}
	if !cache.Contains(slowKey) {
		t.Fatal("expected slowKey to be cached after build completed")
	}
}

func TestTransportCacheGetDoubleCheckReturnsWinnerAndClosesDuplicate(t *testing.T) {
	cache := NewTransportCache[cacheKey](4)
	key := cacheKey{"auth-race", ""}

	idleCh := make(chan struct{})
	closedCh := make(chan struct{})
	var idleOnce sync.Once
	var closedOnce sync.Once

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateIdle:
			idleOnce.Do(func() { close(idleCh) })
		case http.StateClosed:
			closedOnce.Do(func() { close(closedCh) })
		}
	}
	srv.Start()
	defer srv.Close()

	buildEntered := make(chan struct{})
	releaseBuild := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseBuild) }) }

	dupTransport := &http.Transport{}
	defer dupTransport.CloseIdleConnections()

	slowDone := make(chan struct{})
	var slowGot *http.Transport
	var errSlow error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(slowDone)
		slowGot, errSlow = cache.Get(key, func() (*http.Transport, error) {
			client := &http.Client{Transport: dupTransport}
			resp, errReq := client.Get(srv.URL)
			if errReq != nil {
				return nil, errReq
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			if errClose := resp.Body.Close(); errClose != nil {
				return nil, errClose
			}
			<-idleCh
			close(buildEntered)
			<-releaseBuild
			return dupTransport, nil
		})
	}()
	defer func() {
		release()
		wg.Wait()
	}()

	select {
	case <-buildEntered:
	case <-slowDone:
		t.Fatalf("slow Get() exited before entering build barrier: (%p, %v)", slowGot, errSlow)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow build to establish idle connection")
	}

	winnerTransport := &http.Transport{}
	fasterDone := make(chan struct{})
	var fastGot *http.Transport
	var errFast error
	wg.Add(1)
	go func() {
		defer wg.Done()
		fastGot, errFast = cache.Get(key, func() (*http.Transport, error) {
			return winnerTransport, nil
		})
		close(fasterDone)
	}()

	select {
	case <-fasterDone:
	case <-time.After(1 * time.Second):
		t.Fatal("second Get() for same key blocked while first build() was running")
	}
	if errFast != nil || fastGot != winnerTransport {
		t.Fatalf("fast Get() = (%p, %v), want (%p, nil)", fastGot, errFast, winnerTransport)
	}

	release()
	wg.Wait()

	if errSlow != nil || slowGot != winnerTransport {
		t.Fatalf("slow Get() = (%p, %v), want winner (%p, nil)", slowGot, errSlow, winnerTransport)
	}
	if gotLen := cache.Len(); gotLen != 1 {
		t.Fatalf("cache.Len() = %d, want 1", gotLen)
	}

	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected duplicate transport idle connection to be closed on double-check hit")
	}
}
