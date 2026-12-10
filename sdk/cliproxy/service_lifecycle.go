package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pricing"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

// Run starts the service and blocks until the context is cancelled or the server stops.
// It initializes all components including authentication, file watching, HTTP server,
// and starts processing requests. The method blocks until the context is cancelled.
//
// Parameters:
//   - ctx: The context for controlling the service lifecycle
//
// Returns:
//   - error: An error if the service fails to start or run
func (s *Service) Run(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("cliproxy: service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, runCancel := context.WithCancel(ctx)
	s.runMu.Lock()
	s.runCancel = runCancel
	s.runMu.Unlock()
	defer func() {
		runCancel()
		s.runMu.Lock()
		if s.runCancel != nil {
			s.runCancel = nil
		}
		s.runMu.Unlock()
	}()

	s.startModelCatalogUpdaters(ctx)

	usage.StartDefault(ctx)
	cfg := s.currentConfig()

	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		if errShutdown := s.Shutdown(shutdownCtx); errShutdown != nil {
			log.Errorf("service shutdown returned error: %v", errShutdown)
		}
	}()

	if errEnsureAuthDir := s.ensureAuthDir(); errEnsureAuthDir != nil {
		return errEnsureAuthDir
	}

	s.applyRetryConfig(cfg)
	s.configureCooldownStateStore(cfg)
	s.applyUsageConfig(s.currentSourceConfig())

	if s.coreManager != nil {
		if errLoad := s.coreManager.Load(ctx); errLoad != nil {
			log.Warnf("failed to load auth store: %v", errLoad)
		}
		s.registerConfigAPIKeyAuths(coreauth.WithSkipPersist(ctx), cfg)
		if cfg != nil && cfg.SaveCooldownStatus {
			if errRestoreCooldown := s.coreManager.RestoreCooldownStates(ctx); errRestoreCooldown != nil {
				log.Warnf("failed to restore cooldown state: %v", errRestoreCooldown)
			}
		}
		s.registerAvailableExecutors(ctx, executorRegistrationOptions{
			includeBaseline: true,
			auths:           s.coreManager.List(),
		})
		interval := 15 * time.Minute
		s.coreManager.StartAutoRefresh(ctx, interval)
		log.Infof("core auth auto-refresh started (interval=%s)", interval)
	}

	tokenResult, err := s.tokenProvider.Load(ctx, cfg)
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if tokenResult == nil {
		tokenResult = &TokenClientResult{}
	}

	apiKeyResult, err := s.apiKeyProvider.Load(ctx, cfg)
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if apiKeyResult == nil {
		apiKeyResult = &APIKeyClientResult{}
	}

	// legacy clients removed; no caches to refresh

	// handlers no longer depend on legacy clients; pass nil slice initially
	// The server persists management edits, so it gets the config as loaded.
	serverOptions := s.serverOptions
	s.tailnet = s.newTailnetNode()
	if s.tailnet != nil {
		serverOptions = append(append([]api.ServerOption(nil), s.serverOptions...), api.WithTailnet(s.tailnet))
	}
	s.server = api.NewServer(s.currentSourceConfig(), s.coreManager, s.accessManager, s.configPath, serverOptions...)

	if s.authManager == nil {
		s.authManager = newDefaultAuthManager()
	}

	if s.hooks.OnBeforeStart != nil {
		s.hooks.OnBeforeStart(s.currentConfig())
	}

	s.serverErr = make(chan error, 1)
	go func() {
		if errStart := s.server.Start(); errStart != nil {
			s.serverErr <- errStart
		} else {
			s.serverErr <- nil
		}
	}()

	time.Sleep(100 * time.Millisecond)
	if currentCfg := s.currentConfig(); currentCfg != nil {
		fmt.Printf("API server started successfully on: %s:%d\n", currentCfg.Host, currentCfg.Port)
	}
	s.startTailnet(ctx)

	s.configRuntimeMu.Lock()
	currentCfg := s.currentConfig()
	s.applyPprofConfig(currentCfg)
	s.configRuntimeMu.Unlock()

	if s.hooks.OnAfterStart != nil {
		s.hooks.OnAfterStart(s)
	}

	reloadCallback := func(newCfg *config.Config) { s.applyWatcherConfigUpdate(newCfg) }

	authDir := ""
	if currentCfg := s.currentConfig(); currentCfg != nil {
		authDir = currentCfg.AuthDir
	}
	watcherWrapper, errCreate := s.watcherFactory(s.configPath, authDir, reloadCallback)
	if errCreate != nil {
		return fmt.Errorf("cliproxy: failed to create watcher: %w", errCreate)
	}
	s.setWatcher(watcherWrapper)
	s.ensureAuthUpdateQueue(ctx)
	if s.authUpdates != nil {
		watcherWrapper.SetAuthUpdateQueue(s.authUpdates)
	}
	watcherWrapper.SetConfig(s.currentSourceConfig())

	watcherCtx, watcherCancel := context.WithCancel(context.Background())
	s.cfgMu.Lock()
	s.watcherCancel = watcherCancel
	s.cfgMu.Unlock()
	if errStart := watcherWrapper.Start(watcherCtx); errStart != nil {
		return fmt.Errorf("cliproxy: failed to start watcher: %w", errStart)
	}
	log.Info("file watcher started for config and auth directory changes")
	s.configRuntimeMu.Lock()
	s.syncModelRuntime(ctx)
	s.configRuntimeMu.Unlock()

	s.registerModelRefreshCallback()
	// Follow-mode slugs resolve immediately, then on their poll interval.
	s.slugs.Start(ctx)

	select {
	case <-ctx.Done():
		log.Debug("service context cancelled, shutting down...")
		return ctx.Err()
	case errServer := <-s.serverErr:
		return errServer
	}
}

// Shutdown stops background workers and immediately closes the HTTP server.
// It ensures all resources are properly cleaned up and connections are closed.
// The shutdown is idempotent and can be called multiple times safely.
//
// Parameters:
//   - ctx: The context for controlling the shutdown timeout
//
// Returns:
//   - error: An error if shutdown fails
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var refreshErr error
	if s.coreManager != nil {
		s.shutdownRefreshWaiters.Add(1)
		errStopRefresh := s.coreManager.StopAutoRefreshContext(ctx)
		if errStopRefresh != nil {
			log.Errorf("failed to stop auth auto-refresh: %v", errStopRefresh)
			refreshErr = errStopRefresh
			if s.shutdownRefreshWaiters.Add(-1) > 0 || !s.shutdownCleanupStarted.CompareAndSwap(false, true) {
				return refreshErr
			}
		} else {
			s.shutdownRefreshWaiters.Add(-1)
		}
	}

	var shutdownErr error
	s.shutdownOnce.Do(func() {
		s.shutdownCleanupStarted.Store(true)

		s.runMu.Lock()
		runCancel := s.runCancel
		s.runMu.Unlock()
		if runCancel != nil {
			runCancel()
		}

		// Core auth auto-refresh was stopped (and drained) above.

		s.cfgMu.RLock()
		watcherCancel := s.watcherCancel
		s.cfgMu.RUnlock()
		if watcherCancel != nil {
			watcherCancel()
		}
		s.slugs.Stop()
		if watcher := s.currentWatcher(); watcher != nil {
			if err := watcher.Stop(); err != nil {
				log.Errorf("failed to stop file watcher: %v", err)
				shutdownErr = errors.Join(shutdownErr, err)
			}
		}
		if s.authQueueStop != nil {
			s.authQueueStop()
			s.authQueueStop = nil
		}

		if errShutdownPprof := s.shutdownPprof(ctx); errShutdownPprof != nil {
			log.Errorf("failed to stop pprof server: %v", errShutdownPprof)
			if shutdownErr == nil {
				shutdownErr = errShutdownPprof
			}
		}

		// no legacy clients to persist

		if s.server != nil {
			if errStop := s.server.Stop(ctx); errStop != nil {
				log.Errorf("error stopping API server: %v", errStop)
				if shutdownErr == nil {
					shutdownErr = errStop
				}
			}
		}
		if errCloseTailnet := s.tailnet.Close(ctx); errCloseTailnet != nil {
			log.Errorf("failed to stop tailscale node: %v", errCloseTailnet)
			if shutdownErr == nil {
				shutdownErr = errCloseTailnet
			}
		}

		// The HTTP server is closed above. Close the usage dispatcher so records
		// published by request goroutines that outlive it are dropped instead of
		// restarting dispatch, deliver what is already queued, then flush and
		// close the usage store.
		usage.StopDefault()
		if errWait := usage.WaitDefault(ctx); errWait != nil {
			log.Warnf("usage dispatcher did not drain before shutdown: %v", errWait)
		}
		if errCloseUsage := s.usageRuntime.Close(); errCloseUsage != nil {
			log.Errorf("failed to close usage store: %v", errCloseUsage)
		}
		s.pricing.Close()
	})
	return errors.Join(refreshErr, shutdownErr)
}

// applyUsageConfig opens, closes or reconfigures the usage store to match cfg.
func (s *Service) applyUsageConfig(cfg *config.Config) {
	if s == nil || s.usageRuntime == nil || cfg == nil {
		return
	}
	settings := usagestore.ResolveSettings(cfg, s.configPath)
	s.usageRuntime.Apply(settings, cfg.AuthDir)
	cachePath := filepath.Join(filepath.Dir(settings.Path), pricing.CacheFileName)
	s.pricing.Apply(settings.Enabled, cfg.UsageTracking.Pricing, cachePath)
}

func (s *Service) ensureAuthDir() error {
	cfg := s.currentConfig()
	authDir := ""
	if cfg != nil {
		authDir = cfg.AuthDir
	}
	info, err := os.Stat(authDir)
	if err != nil {
		if os.IsNotExist(err) {
			if mkErr := os.MkdirAll(authDir, 0o755); mkErr != nil {
				return fmt.Errorf("cliproxy: failed to create auth directory %s: %w", authDir, mkErr)
			}
			log.Infof("created missing auth directory: %s", authDir)
			return nil
		}
		return fmt.Errorf("cliproxy: error checking auth directory %s: %w", authDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("cliproxy: auth path exists but is not a directory: %s", authDir)
	}
	return nil
}

// startModelCatalogUpdaters applies the same catalog policy for SDK and CLI users.
func (s *Service) startModelCatalogUpdaters(ctx context.Context) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	proxyURL := ""
	if cfg != nil {
		registry.StartModelCatalogUpdatersWithProxyProvider(ctx, cfg.Models, s.currentProxyURL)
		proxyURL = cfg.ProxyURL
	}
	executor.StartXAIVersionUpdater(ctx, proxyURL)
}

// currentProxyURL returns the live requests.proxy-url so control-plane fetchers
// pick up hot-reloaded proxy settings.
func (s *Service) currentProxyURL() string {
	cfg := s.currentConfig()
	if cfg == nil {
		return ""
	}
	return cfg.ProxyURL
}
