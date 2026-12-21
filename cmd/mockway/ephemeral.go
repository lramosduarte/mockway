package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lramosduarte/mockway/internal/admin"
	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/gitsync"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/state"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/ui"
	"github.com/lramosduarte/mockway/internal/watcher"
)

// exitCodeError signals that main should exit with a specific code without printing an extra error line.
type exitCodeError struct {
	code int
}

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

// BoundAddresses describes the resolved listener addresses after net.Listen succeeds.
type BoundAddresses struct {
	DataAddr  string `json:"data_addr"`
	DataPort  int    `json:"data_port"`
	DataURL   string `json:"data_url"`
	AdminAddr string `json:"admin_addr,omitempty"`
	AdminPort int    `json:"admin_port,omitempty"`
	AdminURL  string `json:"admin_url,omitempty"`
	HealthURL string `json:"health_url,omitempty"`
	ReadyURL  string `json:"ready_url,omitempty"`
}

type serveOptions struct {
	mocksDirs        []string
	scenarioFiles    []string
	gitRepo          string
	gitRef           string
	gitPath          string
	gitCacheDir      string
	gitToken         string
	gitTokenFile     string
	gitUsername      string
	gitSSHKeyFile    string
	gitSSHKey        string
	gitSSHPassphrase string
	gitSSHKnownHosts string
	gitSSHInsecure   bool
	gitPoll          time.Duration
	gitWebhookSecret string
	stateDBPath      string
	host             string
	port             int
	adminPort        int
	singlePort       bool
	adminPrefix      string
	adminToken       string
	noUI             bool
	noAdmin          bool
	ephemeral        bool
	addrFile         string
	scenario         string
	fallbackProxy    string
	watchFiles       bool
	logLevel         string
	logFormat        string
	logBodies        bool
	logRedact        bool
	logFile          string
	otelEndpoint     string
	otelProtocol     string
	otelService      string
	shutdownTimeout  time.Duration
}

type runningInstance struct {
	addrs     BoundAddresses
	servers   []*http.Server
	errCh     chan error
	adm       *admin.API
	dp        *server.DataPlane
	chainEng  *chain.Engine
	st        *store.Store
	ins       *inspector.Inspector
	lg        *logging.Logger
	tel       *telemetry.Provider
	gitSyncer *gitsync.Syncer
	cancel    context.CancelFunc
	opts      serveOptions
	stopOnce  sync.Once
}

func bindServeFlags(fs *flag.FlagSet, defaults serveOptions) (*serveOptions, *multiPathFlag, *multiPathFlag) {
	opts := defaults
	var mocksFlag multiPathFlag
	var scenarioFilesFlag multiPathFlag

	fs.Var(&mocksFlag, "mocks", "Mocks source(s): structured dir, flat dir, single .md, or .zip (repeatable; later overrides earlier)")
	fs.Var(&scenarioFilesFlag, "scenario-file", "Standalone scenario source(s): .md file, flat dir, or .zip bundle (repeatable)")
	fs.StringVar(&opts.gitRepo, "git-repo", envStr("MOCKWAY_GIT_REPO", ""), "Optional Git repository URL (public or private) synced as base mocks source")
	fs.StringVar(&opts.gitRef, "git-ref", envStr("MOCKWAY_GIT_REF", ""), "Optional Git branch or tag to track (empty = default branch)")
	fs.StringVar(&opts.gitPath, "git-path", envStr("MOCKWAY_GIT_PATH", ""), "Optional subdirectory inside Git repo containing default/ and scenarios/")
	fs.StringVar(&opts.gitCacheDir, "git-cache-dir", envStr("MOCKWAY_GIT_CACHE_DIR", ""), "Optional local cache dir for Git sync working tree")
	fs.StringVar(&opts.gitToken, "git-token", envStr("MOCKWAY_GIT_TOKEN", ""), "Optional HTTPS token (PAT / Deploy Token) for private Git repo")
	fs.StringVar(&opts.gitTokenFile, "git-token-file", envStr("MOCKWAY_GIT_TOKEN_FILE", ""), "Optional file containing HTTPS Git token")
	fs.StringVar(&opts.gitUsername, "git-username", envStr("MOCKWAY_GIT_USERNAME", "x-access-token"), "HTTPS username paired with --git-token")
	fs.StringVar(&opts.gitSSHKeyFile, "git-ssh-key-file", envStr("MOCKWAY_GIT_SSH_KEY_FILE", ""), "Optional SSH private key file (Deploy Key) for private git@ repos")
	fs.StringVar(&opts.gitSSHKey, "git-ssh-key", envStr("MOCKWAY_GIT_SSH_KEY", ""), "Optional inline PEM SSH private key")
	fs.StringVar(&opts.gitSSHPassphrase, "git-ssh-passphrase", envStr("MOCKWAY_GIT_SSH_PASSPHRASE", ""), "Optional passphrase for encrypted SSH key")
	fs.StringVar(&opts.gitSSHKnownHosts, "git-ssh-known-hosts", envStr("MOCKWAY_GIT_SSH_KNOWN_HOSTS", ""), "Optional known_hosts file path for SSH host key verification")
	fs.BoolVar(&opts.gitSSHInsecure, "git-ssh-insecure-ignore-host-key", envBool("MOCKWAY_GIT_SSH_INSECURE_IGNORE_HOST_KEY", false), "Skip SSH host key verification when known_hosts is not set")
	fs.DurationVar(&opts.gitPoll, "git-poll", envDuration("MOCKWAY_GIT_POLL", 0), "Optional Git polling interval (e.g. 60s; 0 = boot + manual/webhook only)")
	fs.StringVar(&opts.gitWebhookSecret, "git-webhook-secret", envStr("MOCKWAY_GIT_WEBHOOK_SECRET", ""), "Dedicated secret enabling POST /_admin/webhooks/git (GitHub/GitLab push webhook)")
	fs.StringVar(&opts.stateDBPath, "state-db", defaults.stateDBPath, "Optional SQLite file path to persist runtime state across restarts")
	fs.StringVar(&opts.host, "host", defaults.host, "Bind host")
	fs.IntVar(&opts.port, "port", defaults.port, "Data Plane port (0 = ephemeral OS port; unified port in --single-port mode)")
	fs.IntVar(&opts.adminPort, "admin-port", defaults.adminPort, "Control Plane port (0 = ephemeral OS port; ignored with --single-port or --no-admin)")
	fs.BoolVar(&opts.singlePort, "single-port", defaults.singlePort, "Serve Data Plane and Control Plane on one port")
	fs.StringVar(&opts.adminPrefix, "admin-prefix", defaults.adminPrefix, "Control Plane prefix in --single-port mode")
	fs.StringVar(&opts.adminToken, "admin-token", defaults.adminToken, "Optional bearer token to protect the Admin API and UI")
	fs.BoolVar(&opts.noUI, "no-ui", defaults.noUI, "Disable the embedded Web UI while keeping the Admin API active")
	fs.BoolVar(&opts.noAdmin, "no-admin", defaults.noAdmin, "Disable the entire Control Plane (implies --no-ui)")
	fs.BoolVar(&opts.ephemeral, "ephemeral", defaults.ephemeral, "Operational CI/ephemeral profile (--no-ui, --log-level warn, no watch/state-db; never alters scenario behavior)")
	fs.BoolVar(&opts.ephemeral, "ci", defaults.ephemeral, "Alias for --ephemeral")
	fs.StringVar(&opts.addrFile, "addr-file", defaults.addrFile, "Optional JSON file path where resolved bound addresses are written on startup")
	fs.StringVar(&opts.scenario, "scenario", defaults.scenario, "Initial global scenario to activate")
	fs.StringVar(&opts.fallbackProxy, "fallback-proxy", defaults.fallbackProxy, "Global fallback proxy target URL")
	fs.BoolVar(&opts.watchFiles, "watch", defaults.watchFiles, "Watch mocks directory for changes")
	fs.StringVar(&opts.logLevel, "log-level", defaults.logLevel, "Log level: debug|info|warn|error")
	fs.StringVar(&opts.logFormat, "log-format", defaults.logFormat, "Log format: text|json")
	fs.BoolVar(&opts.logBodies, "log-bodies", defaults.logBodies, "Include request/response bodies in stdout logs")
	fs.BoolVar(&opts.logRedact, "log-redact", defaults.logRedact, "Redact sensitive headers in stdout logs")
	fs.StringVar(&opts.logFile, "log-file", defaults.logFile, "Optional JSONL event log file path")
	fs.StringVar(&opts.otelEndpoint, "otel-endpoint", defaults.otelEndpoint, "Optional OTLP collector endpoint")
	fs.StringVar(&opts.otelProtocol, "otel-protocol", defaults.otelProtocol, "OTLP protocol: http/protobuf|grpc")
	fs.StringVar(&opts.otelService, "otel-service-name", defaults.otelService, "OTEL service.name")
	fs.DurationVar(&opts.shutdownTimeout, "shutdown-timeout", defaults.shutdownTimeout, "Graceful shutdown timeout")

	return &opts, &mocksFlag, &scenarioFilesFlag
}

func finalizeServeOptions(fs *flag.FlagSet, opts *serveOptions, mocksFlag, scenarioFilesFlag *multiPathFlag) {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	opts.mocksDirs = resolveMocksDirs(*mocksFlag, envStr("MOCKWAY_MOCKS_DIR", ""))
	opts.scenarioFiles = resolveMocksDirs(*scenarioFilesFlag, envStr("MOCKWAY_SCENARIO_FILE", ""))

	if opts.ephemeral {
		if !explicit["no-ui"] && strings.TrimSpace(os.Getenv("MOCKWAY_NO_UI")) == "" {
			opts.noUI = true
		}
		if !explicit["log-level"] && strings.TrimSpace(os.Getenv("MOCKWAY_LOG_LEVEL")) == "" {
			opts.logLevel = "warn"
		}
		if !explicit["watch"] && strings.TrimSpace(os.Getenv("MOCKWAY_WATCH")) == "" {
			opts.watchFiles = false
		}
		if !explicit["state-db"] && strings.TrimSpace(os.Getenv("MOCKWAY_STATE_DB")) == "" {
			opts.stateDBPath = ""
		}
	}
	if opts.noAdmin {
		opts.noUI = true
	}
}

func startInstance(parentCtx context.Context, opts serveOptions) (*runningInstance, error) {
	ctx, cancel := context.WithCancel(parentCtx)
	cleanupOnErr := func() {
		cancel()
	}

	var gitSyncer *gitsync.Syncer
	if strings.TrimSpace(opts.gitRepo) != "" {
		var err error
		gitSyncer, err = gitsync.New(gitsync.Config{
			RepoURL:               opts.gitRepo,
			Ref:                   opts.gitRef,
			SubPath:               opts.gitPath,
			CacheDir:              opts.gitCacheDir,
			Token:                 opts.gitToken,
			TokenFile:             opts.gitTokenFile,
			Username:              opts.gitUsername,
			SSHKey:                opts.gitSSHKey,
			SSHKeyFile:            opts.gitSSHKeyFile,
			SSHPassphrase:         opts.gitSSHPassphrase,
			KnownHostsFile:        opts.gitSSHKnownHosts,
			InsecureIgnoreHostKey: opts.gitSSHInsecure,
			PollInterval:          opts.gitPoll,
		})
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("init git sync: %w", err)
		}
		if _, _, err := gitSyncer.Sync(ctx); err != nil {
			_ = gitSyncer.Close()
			cleanupOnErr()
			return nil, fmt.Errorf("initial git sync: %w", err)
		}
	}

	effectiveDirs := func() []string {
		var dirs []string
		if gitSyncer != nil {
			if gd := gitSyncer.MocksDir(); gd != "" {
				dirs = append(dirs, gd)
			}
		}
		dirs = append(dirs, opts.mocksDirs...)
		return dirs
	}

	loaded := &parser.LoadedMocks{
		Config:    domain.DefaultConfig(),
		Scenarios: map[string]*domain.Scenario{},
	}
	var scenarioFileNames []string
	initDirs := effectiveDirs()
	if len(initDirs) > 0 || len(opts.scenarioFiles) > 0 {
		var err error
		loaded, scenarioFileNames, err = parser.LoadSources(initDirs, opts.scenarioFiles)
		if err != nil {
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("load mocks sources: %w", err)
		}
		if loaded.Result.HasErrors() {
			for _, e := range loaded.Result.Errors {
				fmt.Fprintln(os.Stderr, e.Error())
			}
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("mocks validation failed with %d error(s)", len(loaded.Result.Errors))
		}
	}

	cfg := loaded.Config
	if opts.fallbackProxy != "" {
		cfg.FallbackProxy.Enabled = true
		cfg.FallbackProxy.Target = opts.fallbackProxy
	}
	if opts.logLevel != "" {
		cfg.Logging.Level = opts.logLevel
	}
	if opts.logFormat != "" {
		cfg.Logging.Format = opts.logFormat
	}
	if opts.logBodies {
		cfg.Logging.IncludeBodies = true
	}
	if opts.logFile != "" {
		cfg.Logging.JSONLFile = opts.logFile
	}
	if opts.otelEndpoint != "" {
		cfg.Telemetry.OTLPEndpoint = opts.otelEndpoint
	}
	if opts.otelProtocol != "" {
		cfg.Telemetry.OTLPProtocol = opts.otelProtocol
	}
	if opts.otelService != "" {
		cfg.Telemetry.ServiceName = opts.otelService
	}

	lg := logging.New(cfg.Logging, opts.logRedact, os.Stdout)
	tel, err := telemetry.Init(ctx, cfg.Telemetry)
	if err != nil {
		if gitSyncer != nil {
			_ = gitSyncer.Close()
		}
		cleanupOnErr()
		return nil, fmt.Errorf("init telemetry: %w", err)
	}

	ins, err := inspector.New(cfg.Inspector.MaxEvents, cfg.Inspector.MaxBodyBytes, cfg.Logging.JSONLFile)
	if err != nil {
		_ = tel.Shutdown(context.Background())
		if gitSyncer != nil {
			_ = gitSyncer.Close()
		}
		cleanupOnErr()
		return nil, fmt.Errorf("init inspector: %w", err)
	}

	st := store.New(cfg, loaded.Defaults, loaded.Scenarios)
	st.SetAuditCallback(func(ev domain.AuditEvent) {
		ins.RecordAudit(&ev)
		lg.LogAudit(context.Background(), &ev)
	})

	if strings.TrimSpace(opts.stateDBPath) != "" {
		backend, err := state.OpenSQLite(opts.stateDBPath)
		if err != nil {
			_ = ins.Close()
			_ = tel.Shutdown(context.Background())
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("open state db %q: %w", opts.stateDBPath, err)
		}
		warnings, err := st.AttachBackend(ctx, backend)
		if err != nil {
			_ = backend.Close()
			_ = ins.Close()
			_ = tel.Shutdown(context.Background())
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("load state db %q: %w", opts.stateDBPath, err)
		}
		for _, w := range warnings {
			lg.Slog().Warn(w, "component", "loader", "state_db", opts.stateDBPath)
		}
		if opts.fallbackProxy != "" {
			st.UpdateFallbackProxy(cfg.FallbackProxy)
		}
	}

	st.StartReaper(ctx, 5*time.Second)

	// Scenario activation: explicit --scenario wins; otherwise auto-activate if --scenario-file loaded exactly 1 scenario.
	initialScenario := strings.TrimSpace(opts.scenario)
	if initialScenario == "" && len(scenarioFileNames) == 1 {
		initialScenario = scenarioFileNames[0]
	}
	if initialScenario != "" {
		if err := st.ActivateScenario(initialScenario); err != nil {
			_ = st.CloseBackend()
			_ = ins.Close()
			_ = tel.Shutdown(context.Background())
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("activate initial scenario %q: %w", initialScenario, err)
		}
	}

	chainEng := chain.New(ctx, 100, tel, lg, ins, st.Config)

	reloadDiskOnlyFn := func() (*parser.LoadedMocks, error) {
		dirs := effectiveDirs()
		if len(dirs) == 0 && len(opts.scenarioFiles) == 0 {
			return nil, fmt.Errorf("no --mocks directory, --scenario-file, or --git-repo configured")
		}
		fresh, _, err := parser.LoadSources(dirs, opts.scenarioFiles)
		if err != nil {
			return fresh, err
		}
		if fresh.Result.HasErrors() {
			return fresh, fmt.Errorf("validation failed with %d error(s)", len(fresh.Result.Errors))
		}
		newCfg := fresh.Config
		if opts.fallbackProxy != "" {
			newCfg.FallbackProxy.Enabled = true
			newCfg.FallbackProxy.Target = opts.fallbackProxy
		}
		st.SwapDiskSnapshot(newCfg, fresh.Defaults, fresh.Scenarios)
		return fresh, nil
	}

	gitSyncAndReloadFn := func(syncCtx context.Context) (bool, string, *parser.LoadedMocks, error) {
		if gitSyncer == nil {
			return false, "", nil, fmt.Errorf("git sync is not configured")
		}
		changed, commit, err := gitSyncer.Sync(syncCtx)
		if err != nil {
			return false, commit, nil, err
		}
		fresh, rErr := reloadDiskOnlyFn()
		return changed, commit, fresh, rErr
	}

	reloadFn := func() (*parser.LoadedMocks, error) {
		if gitSyncer != nil {
			if _, _, err := gitSyncer.Sync(ctx); err != nil {
				return nil, fmt.Errorf("git sync failed: %w", err)
			}
		}
		return reloadDiskOnlyFn()
	}

	if gitSyncer != nil && opts.gitPoll > 0 {
		gitSyncer.StartPolling(ctx, func(commit string, syncErr error) {
			if syncErr != nil {
				lg.Slog().Error("git poll sync failed (keeping previous snapshot)",
					"component", "loader",
					"error", syncErr.Error(),
				)
				ev := &domain.AuditEvent{
					ID:        domain.NewID("aud"),
					Type:      "audit",
					Timestamp: time.Now().UTC(),
					Action:    "git.sync_failed",
					TargetID:  "git",
					Actor:     "git-poll",
					Summary:   fmt.Sprintf("Git poll sync failed: %v", syncErr),
					Details:   map[string]any{"source": "poll", "error": syncErr.Error()},
				}
				ins.RecordAudit(ev)
				lg.LogAudit(ctx, ev)
				return
			}
			fresh, rErr := reloadDiskOnlyFn()
			if rErr != nil {
				lg.Slog().Error("git poll reload validation failed (keeping previous snapshot)",
					"component", "loader",
					"commit", commit,
					"error", rErr.Error(),
				)
				ev := &domain.AuditEvent{
					ID:        domain.NewID("aud"),
					Type:      "audit",
					Timestamp: time.Now().UTC(),
					Action:    "git.sync_failed",
					TargetID:  commit,
					Actor:     "git-poll",
					Summary:   fmt.Sprintf("Git poll reload failed: %v", rErr),
					Details:   map[string]any{"source": "poll", "commit": commit, "error": rErr.Error()},
				}
				ins.RecordAudit(ev)
				lg.LogAudit(ctx, ev)
				return
			}
			lg.Slog().Info("synced mocks from git repository",
				"component", "loader",
				"commit", commit,
				"default_routes", len(fresh.Defaults),
				"scenarios_count", len(fresh.Scenarios),
			)
			ev := &domain.AuditEvent{
				ID:        domain.NewID("aud"),
				Type:      "audit",
				Timestamp: time.Now().UTC(),
				Action:    "git.synced",
				TargetID:  commit,
				Actor:     "git-poll",
				Summary:   fmt.Sprintf("Synced Git commit %s (%d default routes, %d scenarios)", commit, len(fresh.Defaults), len(fresh.Scenarios)),
				Details:   map[string]any{"source": "poll", "commit": commit, "default_routes": len(fresh.Defaults), "scenarios_count": len(fresh.Scenarios)},
			}
			ins.RecordAudit(ev)
			lg.LogAudit(ctx, ev)
		})
	}

	if opts.watchFiles {
		var watchDirs []string
		for _, d := range opts.mocksDirs {
			if watcher.Exists(d) {
				watchDirs = append(watchDirs, d)
			}
		}
		if len(watchDirs) > 0 {
			watcher.WatchDirs(ctx, watchDirs, watcher.Options{
				Interval: 400 * time.Millisecond,
				Debounce: 150 * time.Millisecond,
			}, func(cs watcher.ChangeSet) {
				changed := cs.Files()
				fresh, err := reloadDiskOnlyFn()
				if err != nil {
					lg.Slog().Error("hot-reload failed (keeping previous snapshot)",
						"component", "loader",
						"changed_files", changed,
						"error", err.Error(),
					)
					ev := &domain.AuditEvent{
						ID:        domain.NewID("aud"),
						Type:      "audit",
						Timestamp: time.Now().UTC(),
						Action:    "mocks.reload_failed",
						TargetID:  "disk",
						Actor:     "watcher",
						Summary:   fmt.Sprintf("Hot-reload failed: %v", err),
						Details:   map[string]any{"source": "watch", "changed_files": changed, "error": err.Error()},
					}
					ins.RecordAudit(ev)
					lg.LogAudit(ctx, ev)
					return
				}
				scNames := make([]string, 0, len(fresh.Scenarios))
				for name := range fresh.Scenarios {
					scNames = append(scNames, name)
				}
				sort.Strings(scNames)
				lg.Slog().Info("hot-reloaded mocks from disk",
					"component", "loader",
					"changed_files", changed,
					"default_routes", len(fresh.Defaults),
					"scenarios_count", len(fresh.Scenarios),
				)
				ev := &domain.AuditEvent{
					ID:        domain.NewID("aud"),
					Type:      "audit",
					Timestamp: time.Now().UTC(),
					Action:    "mocks.reloaded",
					TargetID:  "disk",
					Actor:     "watcher",
					Summary:   fmt.Sprintf("Hot-reloaded %d default routes and %d scenarios (%d file(s) changed)", len(fresh.Defaults), len(fresh.Scenarios), len(changed)),
					Details: map[string]any{
						"source":         "watch",
						"changed_files":  changed,
						"default_routes": len(fresh.Defaults),
						"scenarios":      scNames,
					},
				}
				ins.RecordAudit(ev)
				lg.LogAudit(ctx, ev)
			})
		}
	}

	dp := server.NewDataPlane(st, chainEng, ins, lg, tel)
	dp.SetShutdownContext(ctx)

	dataListenAddr := net.JoinHostPort(opts.host, strconv.Itoa(opts.port))
	dataLn, err := net.Listen("tcp", dataListenAddr)
	if err != nil {
		_ = st.CloseBackend()
		_ = ins.Close()
		_ = tel.Shutdown(context.Background())
		if gitSyncer != nil {
			_ = gitSyncer.Close()
		}
		cleanupOnErr()
		return nil, fmt.Errorf("listen data plane on %s: %w", dataListenAddr, err)
	}

	dataTCP := dataLn.Addr().(*net.TCPAddr)
	dataConnect := connectHostPort(dataTCP)
	addrs := BoundAddresses{
		DataAddr: dataLn.Addr().String(),
		DataPort: dataTCP.Port,
		DataURL:  "http://" + dataConnect,
	}

	type listenerServer struct {
		ln  net.Listener
		srv *http.Server
	}
	var pairs []listenerServer
	var adm *admin.API
	mocksDirDisplay := strings.Join(opts.mocksDirs, string(os.PathListSeparator))

	switch {
	case opts.noAdmin:
		pairs = append(pairs, listenerServer{
			ln:  dataLn,
			srv: &http.Server{Handler: dp, ReadHeaderTimeout: 10 * time.Second},
		})

	case opts.singlePort:
		prefix := "/" + strings.Trim(opts.adminPrefix, "/")
		apiPrefix := prefix + "/api"
		adm = admin.New(ctx, apiPrefix, mocksDirDisplay, st, chainEng, ins, lg, tel, reloadFn)
		adm.SetMocksDirs(opts.mocksDirs)
		adm.SetAdminToken(opts.adminToken)
		if gitSyncer != nil {
			adm.SetGitSync(gitSyncer, opts.gitWebhookSecret, gitSyncAndReloadFn)
		}
		var uiHandler http.Handler
		if !opts.noUI {
			uiHandler = ui.Handler(prefix, apiPrefix)
		}

		rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, apiPrefix+"/") || r.URL.Path == apiPrefix {
				adm.ServeHTTP(w, r)
				return
			}
			if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
				if uiHandler != nil {
					uiHandler.ServeHTTP(w, r)
				} else {
					http.NotFound(w, r)
				}
				return
			}
			dp.ServeHTTP(w, r)
		})
		pairs = append(pairs, listenerServer{
			ln:  dataLn,
			srv: &http.Server{Handler: rootHandler, ReadHeaderTimeout: 10 * time.Second},
		})
		addrs.AdminAddr = addrs.DataAddr + prefix
		addrs.AdminPort = addrs.DataPort
		addrs.AdminURL = "http://" + dataConnect + apiPrefix
		addrs.HealthURL = addrs.AdminURL + "/health"
		addrs.ReadyURL = addrs.AdminURL + "/ready"

	default:
		adminListenAddr := net.JoinHostPort(opts.host, strconv.Itoa(opts.adminPort))
		adminLn, err := net.Listen("tcp", adminListenAddr)
		if err != nil {
			_ = dataLn.Close()
			_ = st.CloseBackend()
			_ = ins.Close()
			_ = tel.Shutdown(context.Background())
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("listen admin plane on %s: %w", adminListenAddr, err)
		}

		adm = admin.New(ctx, "/_admin", mocksDirDisplay, st, chainEng, ins, lg, tel, reloadFn)
		adm.SetMocksDirs(opts.mocksDirs)
		adm.SetAdminToken(opts.adminToken)
		if gitSyncer != nil {
			adm.SetGitSync(gitSyncer, opts.gitWebhookSecret, gitSyncAndReloadFn)
		}
		var uiHandler http.Handler
		if !opts.noUI {
			uiHandler = ui.Handler("", "/_admin")
		}
		adminMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/_admin") {
				adm.ServeHTTP(w, r)
				return
			}
			if uiHandler != nil {
				uiHandler.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		})

		adminTCP := adminLn.Addr().(*net.TCPAddr)
		adminConnect := connectHostPort(adminTCP)
		addrs.AdminAddr = adminLn.Addr().String()
		addrs.AdminPort = adminTCP.Port
		addrs.AdminURL = "http://" + adminConnect + "/_admin"
		addrs.HealthURL = addrs.AdminURL + "/health"
		addrs.ReadyURL = addrs.AdminURL + "/ready"

		pairs = append(pairs,
			listenerServer{ln: dataLn, srv: &http.Server{Handler: dp, ReadHeaderTimeout: 10 * time.Second}},
			listenerServer{ln: adminLn, srv: &http.Server{Handler: adminMux, ReadHeaderTimeout: 10 * time.Second}},
		)
	}

	if strings.TrimSpace(opts.addrFile) != "" {
		if err := writeAddrFile(opts.addrFile, addrs); err != nil {
			for _, p := range pairs {
				_ = p.ln.Close()
			}
			_ = st.CloseBackend()
			_ = ins.Close()
			_ = tel.Shutdown(context.Background())
			if gitSyncer != nil {
				_ = gitSyncer.Close()
			}
			cleanupOnErr()
			return nil, fmt.Errorf("write addr file %q: %w", opts.addrFile, err)
		}
	}

	servers := make([]*http.Server, 0, len(pairs))
	errCh := make(chan error, len(pairs))
	for _, pair := range pairs {
		p := pair
		servers = append(servers, p.srv)
		go func() {
			if err := p.srv.Serve(p.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	lg.Slog().Info("mockway started",
		"component", "lifecycle",
		"event", "startup",
		"data_addr", addrs.DataAddr,
		"data_url", addrs.DataURL,
		"admin_addr", addrs.AdminAddr,
		"admin_url", addrs.AdminURL,
		"single_port", opts.singlePort,
		"no_ui", opts.noUI,
		"no_admin", opts.noAdmin,
		"ephemeral", opts.ephemeral,
		"active_scenario", initialScenario,
		"mocks_dirs", opts.mocksDirs,
		"scenario_files", opts.scenarioFiles,
		"git_sync_enabled", gitSyncer != nil,
		"default_routes", len(loaded.Defaults),
		"scenarios_count", len(loaded.Scenarios),
		"admin_auth_enabled", strings.TrimSpace(opts.adminToken) != "",
		"otel_enabled", tel.OTLPEnabled(),
	)

	return &runningInstance{
		addrs:     addrs,
		servers:   servers,
		errCh:     errCh,
		adm:       adm,
		dp:        dp,
		chainEng:  chainEng,
		st:        st,
		ins:       ins,
		lg:        lg,
		tel:       tel,
		gitSyncer: gitSyncer,
		cancel:    cancel,
		opts:      opts,
	}, nil
}

func (inst *runningInstance) shutdown() {
	inst.stopOnce.Do(func() {
		if inst.adm != nil {
			inst.adm.SetDraining(true)
		}
		if strings.TrimSpace(inst.opts.addrFile) != "" {
			_ = os.Remove(inst.opts.addrFile)
		}
		inst.cancel()

		timeout := inst.opts.shutdownTimeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		shCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		var srvWG sync.WaitGroup
		for _, srv := range inst.servers {
			s := srv
			srvWG.Add(1)
			go func() {
				defer srvWG.Done()
				if err := s.Shutdown(shCtx); err != nil {
					_ = s.Close()
				}
			}()
		}
		srvWG.Wait()

		streamsDrained := inst.dp.WaitStreams(timeout)
		drained := inst.chainEng.Wait(timeout)
		if err := inst.st.CloseBackend(); err != nil {
			inst.lg.Slog().Error("failed to close state db cleanly", "component", "lifecycle", "error", err.Error())
		}

		telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer telCancel()
		_ = inst.tel.Shutdown(telCtx)
		_ = inst.ins.Close()
		if inst.gitSyncer != nil {
			_ = inst.gitSyncer.Close()
		}

		inst.lg.Slog().Info("mockway stopped",
			"component", "lifecycle",
			"event", "shutdown",
			"active_streams_drained", streamsDrained,
			"active_chains_drained", drained,
		)
	})
}

func connectHostPort(addr *net.TCPAddr) string {
	host := addr.IP.String()
	if addr.IP == nil || addr.IP.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(addr.Port))
}

func writeAddrFile(path string, addrs BoundAddresses) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(addrs, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func runRun(args []string) error {
	flagArgs, cmdArgs := splitAtDoubleDash(args)

	fs := flag.NewFlagSet("run", flag.ExitOnError)
	defaults := serveOptions{
		stateDBPath:     envStr("MOCKWAY_STATE_DB", ""),
		host:            envStr("MOCKWAY_HOST", "127.0.0.1"),
		port:            envInt("MOCKWAY_PORT", 0),
		adminPort:       envInt("MOCKWAY_ADMIN_PORT", 0),
		singlePort:      envBool("MOCKWAY_SINGLE_PORT", false),
		adminPrefix:     envStr("MOCKWAY_ADMIN_PREFIX", "/_mockway"),
		adminToken:      envStr("MOCKWAY_ADMIN_TOKEN", ""),
		noUI:            envBool("MOCKWAY_NO_UI", true),
		noAdmin:         envBool("MOCKWAY_NO_ADMIN", false),
		ephemeral:       envBool("MOCKWAY_EPHEMERAL", false),
		addrFile:        envStr("MOCKWAY_ADDR_FILE", ""),
		scenario:        envStr("MOCKWAY_SCENARIO", ""),
		fallbackProxy:   envStr("MOCKWAY_FALLBACK_PROXY", ""),
		watchFiles:      envBool("MOCKWAY_WATCH", false),
		logLevel:        envStr("MOCKWAY_LOG_LEVEL", "warn"),
		logFormat:       envStr("MOCKWAY_LOG_FORMAT", ""),
		logBodies:       envBool("MOCKWAY_LOG_BODIES", false),
		logRedact:       envBool("MOCKWAY_LOG_REDACT", true),
		logFile:         envStr("MOCKWAY_LOG_FILE", ""),
		otelEndpoint:    envStr("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		otelProtocol:    envStr("OTEL_EXPORTER_OTLP_PROTOCOL", ""),
		otelService:     envStr("OTEL_SERVICE_NAME", ""),
		shutdownTimeout: envDuration("MOCKWAY_SHUTDOWN_TIMEOUT", 10*time.Second),
	}
	opts, mocksFlag, scenarioFilesFlag := bindServeFlags(fs, defaults)
	dumpEvents := fs.String("dump-events", "", "Always write captured Inspector events to this JSONL file on exit")
	dumpEventsOnFail := fs.String("dump-events-on-fail", "", "Write captured Inspector events to this JSONL file if the command exits non-zero")
	_ = fs.Parse(flagArgs)
	finalizeServeOptions(fs, opts, mocksFlag, scenarioFilesFlag)

	if len(cmdArgs) == 0 {
		cmdArgs = fs.Args()
	}
	if len(cmdArgs) == 0 {
		return fmt.Errorf("usage: mockway run [flags] -- <command> [args...]")
	}

	rootCtx := context.Background()
	inst, err := startInstance(rootCtx, *opts)
	if err != nil {
		return err
	}

	// #nosec G204,G702 -- mockway run intentionally executes the user-specified command after `--`.
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = buildChildEnv(os.Environ(), inst.addrs)

	if err := cmd.Start(); err != nil {
		inst.shutdown()
		return fmt.Errorf("start command %q: %w", cmdArgs[0], err)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var cmdErr error
	select {
	case cmdErr = <-waitCh:
	case sig := <-sigCh:
		if cmd.Process != nil {
			_ = cmd.Process.Signal(sig)
		}
		cmdErr = <-waitCh
	case srvErr := <-inst.errCh:
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		<-waitCh
		inst.shutdown()
		return srvErr
	}

	exitCode := 0
	if cmdErr != nil {
		var exitErr *exec.ExitError
		if errors.As(cmdErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			inst.shutdown()
			return cmdErr
		}
	}

	// Dump Inspector events BEFORE shutdown closes the inspector.
	if p := strings.TrimSpace(*dumpEvents); p != "" {
		if _, dErr := inst.ins.DumpJSONL(p); dErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to dump events to %s: %v\n", p, dErr)
		}
	}
	if exitCode != 0 {
		if p := strings.TrimSpace(*dumpEventsOnFail); p != "" && p != strings.TrimSpace(*dumpEvents) {
			if _, dErr := inst.ins.DumpJSONL(p); dErr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to dump events on failure to %s: %v\n", p, dErr)
			}
		}
	}

	inst.shutdown()
	if exitCode != 0 {
		return exitCodeError{code: exitCode}
	}
	return nil
}

func splitAtDoubleDash(args []string) ([]string, []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func buildChildEnv(base []string, addrs BoundAddresses) []string {
	overrides := map[string]string{
		"MOCKWAY_URL":  addrs.DataURL,
		"MOCKWAY_PORT": strconv.Itoa(addrs.DataPort),
	}
	if addrs.AdminURL != "" {
		overrides["MOCKWAY_ADMIN_URL"] = addrs.AdminURL
		overrides["MOCKWAY_ADMIN_PORT"] = strconv.Itoa(addrs.AdminPort)
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
			if addrs.AdminURL == "" && (k == "MOCKWAY_ADMIN_URL" || k == "MOCKWAY_ADMIN_PORT") {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ExitOnError)
	targetURL := fs.String("url", "", "HTTP probe URL (default: http://127.0.0.1:<admin-port>/_admin/ready)")
	tcpAddr := fs.String("tcp", "", "TCP host:port to dial instead of HTTP (useful with --no-admin)")
	timeout := fs.Duration("timeout", 2*time.Second, "Probe timeout")
	_ = fs.Parse(args)

	if strings.TrimSpace(*targetURL) != "" && strings.TrimSpace(*tcpAddr) != "" {
		return fmt.Errorf("--url and --tcp are mutually exclusive")
	}
	if strings.TrimSpace(*targetURL) == "" && strings.TrimSpace(*tcpAddr) == "" {
		adminPort := envInt("MOCKWAY_ADMIN_PORT", 4001)
		*targetURL = fmt.Sprintf("http://127.0.0.1:%d/_admin/ready", adminPort)
	}
	return probeOnce(context.Background(), strings.TrimSpace(*targetURL), strings.TrimSpace(*tcpAddr), *timeout)
}

func runWait(args []string) error {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	targetURL := fs.String("url", "", "HTTP probe URL (default: http://127.0.0.1:<admin-port>/_admin/ready)")
	tcpAddr := fs.String("tcp", "", "TCP host:port to dial instead of HTTP (useful with --no-admin)")
	timeout := fs.Duration("timeout", 15*time.Second, "Maximum total time to wait for readiness")
	interval := fs.Duration("interval", 100*time.Millisecond, "Retry interval between probe attempts")
	_ = fs.Parse(args)

	if strings.TrimSpace(*targetURL) != "" && strings.TrimSpace(*tcpAddr) != "" {
		return fmt.Errorf("--url and --tcp are mutually exclusive")
	}
	if strings.TrimSpace(*targetURL) == "" && strings.TrimSpace(*tcpAddr) == "" {
		adminPort := envInt("MOCKWAY_ADMIN_PORT", 4001)
		*targetURL = fmt.Sprintf("http://127.0.0.1:%d/_admin/ready", adminPort)
	}
	if *interval <= 0 {
		*interval = 100 * time.Millisecond
	}
	if *timeout <= 0 {
		*timeout = 15 * time.Second
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var lastErr error
	attemptTimeout := *timeout
	if attemptTimeout > 2*time.Second {
		attemptTimeout = 2 * time.Second
	}

	for {
		lastErr = probeOnce(ctx, strings.TrimSpace(*targetURL), strings.TrimSpace(*tcpAddr), attemptTimeout)
		if lastErr == nil {
			return nil
		}
		timer := time.NewTimer(*interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("timed out waiting for mockway after %s (last error: %v)", timeout.String(), lastErr)
		case <-timer.C:
		}
	}
}

func probeOnce(parentCtx context.Context, targetURL, tcpAddr string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	if tcpAddr != "" {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", tcpAddr)
		if err != nil {
			return fmt.Errorf("tcp dial %s: %w", tcpAddr, err)
		}
		_ = conn.Close()
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("build probe request %q: %w", targetURL, err)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("probe %s: %w", targetURL, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("probe %s returned HTTP %d", targetURL, resp.StatusCode)
	}
	return nil
}

func pathExists(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}
