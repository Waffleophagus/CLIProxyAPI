// Package cliproxy provides the core service implementation for the CLI Proxy API.
// It includes service lifecycle management, authentication handling, file watching,
// and integration with various AI service providers through a unified interface.
package cliproxy

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pricing"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/slugs"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/tailnet"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// Service wraps the proxy server lifecycle so external programs can embed the CLI proxy.
// It manages the complete lifecycle including authentication, file watching, HTTP server,
// and integration with various AI service providers.
type Service struct {
	// cfg holds the effective runtime configuration: the loaded configuration with
	// follow-mode slugs resolved (see internal/slugs). Runtime components read it.
	cfg *config.Config

	// sourceCfg holds the configuration as loaded from disk. It is handed to the
	// HTTP server and watcher so resolved slugs are never persisted. Nil means cfg.
	sourceCfg *config.Config

	// slugs resolves follow-mode OpenAI-compatible model aliases.
	slugs *slugs.Manager

	// usageRuntime persists usage records to SQLite (see internal/usagestore).
	usageRuntime *usagestore.Runtime
	// pricing estimates usage costs from the models.dev catalog.
	pricing *pricing.Service

	// tailnet is the embedded tailscale node; nil when tailscale is disabled.
	tailnet *tailnet.Node
	// tailscaleRestartNoted is the pending tailscale config already reported as
	// needing a restart (guarded by configRuntimeMu).
	tailscaleRestartNoted *tailnet.Settings

	// cfgMu protects concurrent access to the configuration.
	cfgMu sync.RWMutex

	// configUpdateMu serializes config updates.
	configUpdateMu sync.Mutex

	// configRuntimeMu orders side-effecting runtime application after config commits.
	configRuntimeMu        sync.Mutex
	executorRegistrationMu sync.Mutex
	authUpdateMu           sync.Mutex
	authRevisions          map[string]uint64
	authRegWaitMu          sync.Mutex
	authRegWaiters         map[string]chan struct{}
	configSequence         uint64
	// sourceGeneration counts commits of a newly loaded config (guarded by
	// configUpdateMu); slug-only commits keep it. appliedSourceGeneration is the
	// generation last pushed to the HTTP server and pprof (guarded by
	// configRuntimeMu). Generation 0 is the config the service was built with.
	sourceGeneration        uint64
	appliedSourceGeneration uint64
	appliedRoutingState     *routingRuntimeState

	// configPath is the path to the configuration file.
	configPath string

	// tokenProvider handles loading token-based clients.
	tokenProvider TokenClientProvider

	// apiKeyProvider handles loading API key-based clients.
	apiKeyProvider APIKeyClientProvider

	// watcherFactory creates file watcher instances.
	watcherFactory WatcherFactory

	// hooks provides lifecycle callbacks.
	hooks Hooks

	// serverOptions contains additional server configuration options.
	serverOptions []api.ServerOption

	// server is the HTTP API server instance.
	server *api.Server

	// pprofServer manages the optional pprof HTTP debug server.
	pprofServer *pprofServer

	// serverErr channel for server startup/shutdown errors.
	serverErr chan error

	// watcher handles file system monitoring.
	watcher *WatcherWrapper

	// watcherCancel cancels the watcher context.
	watcherCancel context.CancelFunc

	// authUpdates channel for authentication updates.
	authUpdates chan watcher.AuthUpdate

	// authQueueStop cancels the auth update queue processing.
	authQueueStop context.CancelFunc

	// authManager handles legacy authentication operations.
	authManager *sdkAuth.Manager

	// accessManager handles request authentication providers.
	accessManager *sdkaccess.Manager

	// coreManager handles core authentication and execution.
	coreManager *coreauth.Manager

	// cooldownStateStore persists runtime cooldown state when enabled.
	cooldownStateStore coreauth.CooldownStateStore

	// shutdownOnce ensures shutdown teardown runs only once.
	shutdownOnce sync.Once

	// shutdownRefreshWaiters counts concurrent Shutdown calls waiting for auto-refresh saves.
	shutdownRefreshWaiters atomic.Int32

	// shutdownCleanupStarted records whether one-time shutdown teardown has begun.
	shutdownCleanupStarted atomic.Bool

	applyPprofConfigContextFn    func(context.Context, *config.Config) bool
	updateServerClientsContextFn func(context.Context, *config.Config) bool
	runMu                        sync.Mutex
	runCancel                    context.CancelFunc
}

// SetResultPolicy sets an execution result policy on the underlying core auth manager.
func (s *Service) SetResultPolicy(policy coreauth.ResultPolicy) {
	if s == nil || s.coreManager == nil {
		return
	}
	s.coreManager.SetResultPolicy(policy)
}

// ResultPolicy returns the execution result policy configured on the core auth manager.
func (s *Service) ResultPolicy() coreauth.ResultPolicy {
	if s == nil || s.coreManager == nil {
		return nil
	}
	return s.coreManager.ResultPolicy()
}
