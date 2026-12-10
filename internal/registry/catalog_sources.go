package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	embeddedCatalogSource = "embed"
	// defaultCatalogFetchTimeout bounds each remote catalog metadata GET
	// (including headers and body read) so a stalled mirror fails over cleanly.
	defaultCatalogFetchTimeout = 30 * time.Second
)

type catalogProxyContextKey struct{}

func withCatalogProxyURL(ctx context.Context, proxyURL string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, catalogProxyContextKey{}, strings.TrimSpace(proxyURL))
}

func catalogProxyURLFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	proxyURL, ok := ctx.Value(catalogProxyContextKey{}).(string)
	return strings.TrimSpace(proxyURL), ok
}

// resolveCatalogProxyURLForContext prefers the proxy bound to the updater's
// fetch context and otherwise asks the running service's proxy provider.
func resolveCatalogProxyURLForContext(ctx context.Context) string {
	if proxyURL, ok := catalogProxyURLFromContext(ctx); ok {
		return proxyURL
	}
	catalogRuntime.Lock()
	var provider func() string
	if catalogRuntime.ctx != nil && catalogRuntime.ctx.Err() == nil {
		provider = catalogRuntime.proxyProvider
	}
	catalogRuntime.Unlock()
	if provider != nil {
		return strings.TrimSpace(provider())
	}
	return ""
}

func isRemoteCatalogSource(source string) bool {
	return source != "disabled" && source != embeddedCatalogSource && !filepath.IsAbs(source)
}

// catalogUpdater serializes source changes with publication, not network I/O.
// Cancellation saves work; the generation check also protects against readers
// that finish after cancellation (including local file reads).
type catalogUpdater struct {
	mu         sync.Mutex
	source     string
	proxyURL   string
	generation uint64
	cancel     context.CancelFunc
	ctx        context.Context
	parentDone <-chan struct{}
	fetch      func(context.Context, string) ([]byte, error)
	publish    func([]byte) ([]string, error)
}

func (u *catalogUpdater) configure(ctx context.Context, source string) {
	u.configureWithProxy(ctx, source, "")
}

// configureWithProxy (re)starts the updater for source. A changed proxy URL
// restarts a remote reader so the next fetch uses the new transport.
func (u *catalogUpdater) configureWithProxy(ctx context.Context, source, proxyURL string) {
	proxyKey := ""
	if isRemoteCatalogSource(source) {
		proxyKey = strings.TrimSpace(proxyURL)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.cancel != nil && u.source == source && u.proxyURL == proxyKey && u.parentDone == ctx.Done() && u.ctx.Err() == nil {
		return
	}
	if u.cancel != nil {
		u.cancel()
	}
	u.generation++
	u.source = source
	u.proxyURL = proxyKey
	refreshCtx, cancel := context.WithCancel(ctx)
	u.cancel = cancel
	u.ctx = refreshCtx
	u.parentDone = ctx.Done()
	if source == "disabled" {
		return
	}
	generation := u.generation
	fetchCtx := refreshCtx
	if isRemoteCatalogSource(source) {
		fetchCtx = withCatalogProxyURL(refreshCtx, proxyKey)
	}
	go func() {
		u.refresh(fetchCtx, source, generation)
		if source == embeddedCatalogSource {
			return
		}
		ticker := time.NewTicker(ModelsRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-refreshCtx.Done():
				return
			case <-ticker.C:
				u.refresh(fetchCtx, source, generation)
			}
		}
	}()
}

func (u *catalogUpdater) refresh(ctx context.Context, source string, generation uint64) {
	data, errFetch := u.fetch(ctx, source)
	if errFetch != nil {
		if ctx.Err() == nil {
			log.Warn("model catalog refresh failed; keeping last valid catalog")
		}
		return
	}
	u.mu.Lock()
	if generation != u.generation || ctx.Err() != nil {
		u.mu.Unlock()
		return
	}
	changed, errPublish := u.publish(data)
	u.mu.Unlock()
	if errPublish != nil {
		log.Warn("model catalog rejected; keeping last valid catalog")
		return
	}
	notifyModelRefresh(changed)
}

func readCatalogSource(ctx context.Context, source string) ([]byte, error) {
	var reader io.ReadCloser
	if filepath.IsAbs(source) {
		file, errOpen := os.Open(source)
		if errOpen != nil {
			return nil, errOpen
		}
		reader = file
	} else {
		if ctx == nil {
			ctx = context.Background()
		}
		client, closeTransport, errClient := catalogHTTPClient(resolveCatalogProxyURLForContext(ctx))
		if errClient != nil {
			return nil, errClient
		}
		if closeTransport != nil {
			defer closeTransport()
		}
		// Control-plane poll: bound each attempt (headers and body) so a stalled
		// mirror fails over instead of pinning the refresh loop.
		attemptCtx, cancel := context.WithTimeout(ctx, currentCatalogFetchTimeout())
		defer cancel()

		req, errRequest := http.NewRequestWithContext(attemptCtx, http.MethodGet, source, nil)
		if errRequest != nil {
			return nil, errRequest
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			return nil, errDo
		}
		reader = resp.Body
		if resp.StatusCode != http.StatusOK {
			if errClose := reader.Close(); errClose != nil {
				log.Debug("catalog response close failed")
			}
			return nil, fmt.Errorf("catalog HTTP status %d", resp.StatusCode)
		}
	}
	defer func() {
		if errClose := reader.Close(); errClose != nil {
			log.Debug("catalog reader close failed")
		}
	}()
	data, errRead := io.ReadAll(io.LimitReader(reader, maxCodexClientModelsSize+1))
	if errRead != nil {
		return nil, errRead
	}
	if len(data) > maxCodexClientModelsSize {
		return nil, fmt.Errorf("catalog exceeds size limit")
	}
	return data, nil
}

func catalogFetcher(embedded []byte, urls []string, validate func([]byte) error) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, source string) ([]byte, error) {
		if source == embeddedCatalogSource {
			return embedded, nil
		}
		sources := urls
		if source != "" {
			sources = []string{source}
		}
		for _, candidate := range sources {
			data, errRead := readCatalogSource(ctx, candidate)
			if errRead == nil && validate(data) == nil {
				return data, nil
			}
			if ctx != nil && ctx.Err() != nil {
				break
			}
		}
		return nil, fmt.Errorf("no valid model catalog source")
	}
}

func validateCatalogBytes(data []byte) error {
	var parsed staticModelsJSON
	if errUnmarshal := json.Unmarshal(data, &parsed); errUnmarshal != nil {
		return errUnmarshal
	}
	return validateModelsCatalog(&parsed)
}

func publishCatalogBytes(data []byte) ([]string, error) {
	var parsed staticModelsJSON
	if errUnmarshal := json.Unmarshal(data, &parsed); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if errValidate := validateModelsCatalog(&parsed); errValidate != nil {
		return nil, errValidate
	}
	old := getModels()
	if len(parsed.Meta) == 0 && old != nil {
		parsed.Meta = old.Meta
	}
	changed := detectChangedProviders(old, &parsed)
	modelsCatalogStore.mu.Lock()
	modelsCatalogStore.data = &parsed
	modelsCatalogStore.mu.Unlock()
	return changed, nil
}

var generalCatalogUpdater = &catalogUpdater{
	fetch:   catalogFetcher(embeddedModelsJSON, modelsURLs, validateCatalogBytes),
	publish: publishCatalogBytes,
}
var codexCatalogUpdater = &catalogUpdater{
	fetch: catalogFetcher(embeddedCodexClientModelsJSON, codexClientModelsURLs, ValidateCodexClientModelsJSON),
	publish: func(data []byte) ([]string, error) {
		_, errLoad := loadCodexClientModelsFromBytes(data, "catalog")
		return nil, errLoad
	},
}

var catalogRuntime struct {
	sync.Mutex
	ctx              context.Context
	local            bool
	proxyProvider    func() string
	proxyProviderSeq uint64
	fetchTimeout     time.Duration
}

func currentCatalogFetchTimeout() time.Duration {
	catalogRuntime.Lock()
	timeout := catalogRuntime.fetchTimeout
	catalogRuntime.Unlock()
	if timeout > 0 {
		return timeout
	}
	return defaultCatalogFetchTimeout
}

func catalogHTTPClient(proxyURL string) (*http.Client, func(), error) {
	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		return nil, nil, fmt.Errorf("build catalog proxy transport (%s): %w", proxyutil.Redact(proxyURL), errBuild)
	}
	client := &http.Client{}
	if transport != nil {
		client.Transport = transport
		return client, transport.CloseIdleConnections, nil
	}
	return client, nil, nil
}

// SetLocalModelCatalogs sets the process default before the service starts.
// Explicit catalog sources still take precedence over this default.
func SetLocalModelCatalogs(local bool) {
	catalogRuntime.Lock()
	defer catalogRuntime.Unlock()
	catalogRuntime.local = local
}

// StartModelCatalogUpdaters binds process-wide readers to the service lifetime.
func StartModelCatalogUpdaters(ctx context.Context, sources CatalogSources) {
	StartModelCatalogUpdatersWithProxyProvider(ctx, sources, nil)
}

// StartModelCatalogUpdatersWithProxyProvider binds process-wide readers to the
// service lifetime and resolves the current proxy URL (requests.proxy-url) on
// each start or reload, so remote catalog fetches honor the configured proxy.
func StartModelCatalogUpdatersWithProxyProvider(ctx context.Context, sources CatalogSources, proxyProvider func() string) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolvedProxy := ""
	if proxyProvider != nil {
		resolvedProxy = strings.TrimSpace(proxyProvider())
	}
	catalogRuntime.Lock()
	defer catalogRuntime.Unlock()
	catalogRuntime.ctx = ctx
	catalogRuntime.proxyProvider = proxyProvider
	catalogRuntime.proxyProviderSeq++
	configureCatalogs(ctx, sources, catalogRuntime.local, resolvedProxy)
}

// UpdateModelCatalogSources updates an already-started process policy on reload.
// Updates before service startup or after shutdown do not start readers.
func UpdateModelCatalogSources(sources CatalogSources) {
	for {
		catalogRuntime.Lock()
		provider := catalogRuntime.proxyProvider
		seq := catalogRuntime.proxyProviderSeq
		catalogRuntime.Unlock()

		// Resolve outside the lock: the provider may read service config.
		resolvedProxy := ""
		if provider != nil {
			resolvedProxy = strings.TrimSpace(provider())
		}

		catalogRuntime.Lock()
		if catalogRuntime.proxyProviderSeq != seq {
			catalogRuntime.Unlock()
			continue
		}
		if catalogRuntime.ctx != nil && catalogRuntime.ctx.Err() == nil {
			configureCatalogs(catalogRuntime.ctx, sources, catalogRuntime.local, resolvedProxy)
		}
		catalogRuntime.Unlock()
		return
	}
}

func configureCatalogs(ctx context.Context, sources CatalogSources, local bool, proxyURL string) {
	if errValidate := sources.Validate(); errValidate != nil {
		log.WithError(errValidate).Warn("invalid catalog sources")
		return
	}
	sources = effectiveCatalogSources(sources, local)
	generalCatalogUpdater.configureWithProxy(ctx, sources.Catalog, proxyURL)
	codexCatalogUpdater.configureWithProxy(ctx, sources.CodexCatalog, proxyURL)
}

func effectiveCatalogSources(sources CatalogSources, local bool) CatalogSources {
	selectSource := func(source string) string {
		if source == "" && local {
			return embeddedCatalogSource
		}
		return source
	}
	return CatalogSources{Catalog: selectSource(sources.Catalog), CodexCatalog: selectSource(sources.CodexCatalog)}
}
