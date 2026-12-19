package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/lramosduarte/mockway/internal/admin"
	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/ui"
	"github.com/lramosduarte/mockway/internal/watcher"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "serve":
		err = runServe(args)
	case "validate":
		err = runValidate(args)
	case "list":
		err = runList(args)
	case "version", "--version", "-v":
		fmt.Println("mockway", admin.Version)
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", sub)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`mockway — runtime HTTP mock server with Markdown scenarios, webhook chains, reverse proxy & OTEL

Usage:
  mockway serve [flags]       Start the mock/proxy server and embedded Web UI
  mockway validate [flags]    Validate all .md files and _config.yaml in a mocks directory
  mockway list [flags]        List discovered default routes and scenarios
  mockway version             Print version`)
}

func runValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	mocksDir := fs.String("mocks", envStr("MOCKWAY_MOCKS_DIR", "./mocks"), "Path to mocks directory")
	strict := fs.Bool("strict", false, "Treat warnings as errors")
	_ = fs.Parse(args)

	if !watcher.Exists(*mocksDir) {
		return fmt.Errorf("mocks directory %q does not exist", *mocksDir)
	}
	loaded, err := parser.LoadDirectory(*mocksDir)
	if err != nil && !loaded.Result.HasErrors() {
		return err
	}

	for _, w := range loaded.Result.Warnings {
		fmt.Fprintln(os.Stderr, w.Error())
	}
	for _, e := range loaded.Result.Errors {
		fmt.Fprintln(os.Stderr, e.Error())
	}

	if loaded.Result.HasErrors() {
		return fmt.Errorf("validation failed with %d error(s) and %d warning(s)", len(loaded.Result.Errors), len(loaded.Result.Warnings))
	}
	if *strict && loaded.Result.HasWarnings() {
		return fmt.Errorf("strict validation failed with %d warning(s)", len(loaded.Result.Warnings))
	}

	fmt.Printf("OK: validated %d default route(s) and %d scenario(s) in %s (%d warnings)\n",
		len(loaded.Defaults), len(loaded.Scenarios), *mocksDir, len(loaded.Result.Warnings))
	return nil
}

func runList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	mocksDir := fs.String("mocks", envStr("MOCKWAY_MOCKS_DIR", "./mocks"), "Path to mocks directory")
	format := fs.String("format", "table", "Output format: table | json")
	_ = fs.Parse(args)

	if !watcher.Exists(*mocksDir) {
		return fmt.Errorf("mocks directory %q does not exist", *mocksDir)
	}
	loaded, err := parser.LoadDirectory(*mocksDir)
	if err != nil {
		return err
	}

	if *format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"defaults":  loaded.Defaults,
			"scenarios": loaded.Scenarios,
		})
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "LAYER\tID\tMETHOD\tPATH\tMODE\tSTATUS\tCHAIN\tFILE")
	for _, r := range loaded.Defaults {
		fmt.Fprintf(tw, "default\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
			r.ID, r.Match.Method, r.Match.Path, r.Mode, r.Response.Status, len(r.Chain), r.SourceFile)
	}
	scNames := make([]string, 0, len(loaded.Scenarios))
	for name := range loaded.Scenarios {
		scNames = append(scNames, name)
	}
	sort.Strings(scNames)
	for _, name := range scNames {
		for _, r := range loaded.Scenarios[name].Routes {
			fmt.Fprintf(tw, "scenario:%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
				name, r.ID, r.Match.Method, r.Match.Path, r.Mode, r.Response.Status, len(r.Chain), r.SourceFile)
		}
	}
	return tw.Flush()
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	mocksDir := fs.String("mocks", envStr("MOCKWAY_MOCKS_DIR", ""), "Mocks directory (empty = pure runtime mode)")
	host := fs.String("host", envStr("MOCKWAY_HOST", "0.0.0.0"), "Bind host")
	port := fs.Int("port", envInt("MOCKWAY_PORT", 4000), "Data Plane port (or unified port in --single-port mode)")
	adminPort := fs.Int("admin-port", envInt("MOCKWAY_ADMIN_PORT", 4001), "Control Plane port (ignored with --single-port)")
	singlePort := fs.Bool("single-port", envBool("MOCKWAY_SINGLE_PORT", false), "Serve Data Plane and Control Plane on one port")
	adminPrefix := fs.String("admin-prefix", envStr("MOCKWAY_ADMIN_PREFIX", "/_mockway"), "Control Plane prefix in --single-port mode")
	adminToken := fs.String("admin-token", envStr("MOCKWAY_ADMIN_TOKEN", ""), "Optional bearer token to protect the Admin API and UI")
	scenario := fs.String("scenario", envStr("MOCKWAY_SCENARIO", ""), "Initial global scenario to activate")
	fallbackProxy := fs.String("fallback-proxy", envStr("MOCKWAY_FALLBACK_PROXY", ""), "Global fallback proxy target URL")
	watchFiles := fs.Bool("watch", envBool("MOCKWAY_WATCH", false), "Watch mocks directory for changes")
	logLevel := fs.String("log-level", envStr("MOCKWAY_LOG_LEVEL", ""), "Log level: debug|info|warn|error")
	logFormat := fs.String("log-format", envStr("MOCKWAY_LOG_FORMAT", ""), "Log format: text|json")
	logBodies := fs.Bool("log-bodies", envBool("MOCKWAY_LOG_BODIES", false), "Include request/response bodies in stdout logs")
	logRedact := fs.Bool("log-redact", envBool("MOCKWAY_LOG_REDACT", true), "Redact sensitive headers in stdout logs")
	logFile := fs.String("log-file", envStr("MOCKWAY_LOG_FILE", ""), "Optional JSONL event log file path")
	otelEndpoint := fs.String("otel-endpoint", envStr("OTEL_EXPORTER_OTLP_ENDPOINT", ""), "Optional OTLP collector endpoint")
	otelProtocol := fs.String("otel-protocol", envStr("OTEL_EXPORTER_OTLP_PROTOCOL", ""), "OTLP protocol: http/protobuf|grpc")
	otelService := fs.String("otel-service-name", envStr("OTEL_SERVICE_NAME", ""), "OTEL service.name")
	shutdownTimeout := fs.Duration("shutdown-timeout", envDuration("MOCKWAY_SHUTDOWN_TIMEOUT", 10*time.Second), "Graceful shutdown timeout")
	_ = fs.Parse(args)

	// Load mocks directory if provided
	loaded := &parser.LoadedMocks{
		Config:    domain.DefaultConfig(),
		Scenarios: map[string]*domain.Scenario{},
	}
	if *mocksDir != "" {
		var err error
		loaded, err = parser.LoadDirectory(*mocksDir)
		if err != nil {
			return fmt.Errorf("load mocks directory %q: %w", *mocksDir, err)
		}
		if loaded.Result.HasErrors() {
			for _, e := range loaded.Result.Errors {
				fmt.Fprintln(os.Stderr, e.Error())
			}
			return fmt.Errorf("mocks validation failed with %d error(s)", len(loaded.Result.Errors))
		}
	}

	// Merge CLI/env overrides into Config
	cfg := loaded.Config
	if *fallbackProxy != "" {
		cfg.FallbackProxy.Enabled = true
		cfg.FallbackProxy.Target = *fallbackProxy
	}
	if *logLevel != "" {
		cfg.Logging.Level = *logLevel
	}
	if *logFormat != "" {
		cfg.Logging.Format = *logFormat
	}
	if *logBodies {
		cfg.Logging.IncludeBodies = true
	}
	if *logFile != "" {
		cfg.Logging.JSONLFile = *logFile
	}
	if *otelEndpoint != "" {
		cfg.Telemetry.OTLPEndpoint = *otelEndpoint
	}
	if *otelProtocol != "" {
		cfg.Telemetry.OTLPProtocol = *otelProtocol
	}
	if *otelService != "" {
		cfg.Telemetry.ServiceName = *otelService
	}

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	lg := logging.New(cfg.Logging, *logRedact, os.Stdout)
	tel, err := telemetry.Init(rootCtx, cfg.Telemetry)
	if err != nil {
		return fmt.Errorf("init telemetry: %w", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tel.Shutdown(shCtx)
	}()

	ins, err := inspector.New(cfg.Inspector.MaxEvents, cfg.Inspector.MaxBodyBytes, cfg.Logging.JSONLFile)
	if err != nil {
		return fmt.Errorf("init inspector: %w", err)
	}
	defer func() { _ = ins.Close() }()

	st := store.New(cfg, loaded.Defaults, loaded.Scenarios)
	st.SetAuditCallback(func(ev domain.AuditEvent) {
		ins.RecordAudit(&ev)
		lg.LogAudit(context.Background(), &ev)
	})
	st.StartReaper(rootCtx, 5*time.Second)

	if *scenario != "" {
		if err := st.ActivateScenario(*scenario); err != nil {
			return fmt.Errorf("activate initial scenario %q: %w", *scenario, err)
		}
	}

	chainEng := chain.New(rootCtx, 100, tel, lg, ins, st.Config)

	reloadFn := func() (*parser.LoadedMocks, error) {
		if *mocksDir == "" {
			return nil, fmt.Errorf("no --mocks directory configured")
		}
		fresh, err := parser.LoadDirectory(*mocksDir)
		if err != nil {
			return fresh, err
		}
		if fresh.Result.HasErrors() {
			return fresh, fmt.Errorf("validation failed with %d error(s)", len(fresh.Result.Errors))
		}
		// Preserve CLI fallback proxy override if set
		newCfg := fresh.Config
		if *fallbackProxy != "" {
			newCfg.FallbackProxy.Enabled = true
			newCfg.FallbackProxy.Target = *fallbackProxy
		}
		st.SwapDiskSnapshot(newCfg, fresh.Defaults, fresh.Scenarios)
		return fresh, nil
	}

	if *watchFiles && *mocksDir != "" {
		watcher.WatchWithOptions(rootCtx, *mocksDir, watcher.Options{
			Interval: 400 * time.Millisecond,
			Debounce: 150 * time.Millisecond,
		}, func(cs watcher.ChangeSet) {
			changed := cs.Files()
			fresh, err := reloadFn()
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
				lg.LogAudit(rootCtx, ev)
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
			lg.LogAudit(rootCtx, ev)
		})
	}

	dp := server.NewDataPlane(st, chainEng, ins, lg, tel)

	var servers []*http.Server
	dataAddr := fmt.Sprintf("%s:%d", *host, *port)
	adminAddr := ""

	if *singlePort {
		prefix := "/" + strings.Trim(*adminPrefix, "/")
		apiPrefix := prefix + "/api"
		adm := admin.New(rootCtx, apiPrefix, *mocksDir, st, chainEng, ins, lg, tel, reloadFn)
		adm.SetAdminToken(*adminToken)
		uiHandler := ui.Handler(prefix, apiPrefix)

		rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, apiPrefix+"/") || r.URL.Path == apiPrefix {
				adm.ServeHTTP(w, r)
				return
			}
			if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
				uiHandler.ServeHTTP(w, r)
				return
			}
			dp.ServeHTTP(w, r)
		})
		servers = append(servers, &http.Server{Addr: dataAddr, Handler: rootHandler})
		adminAddr = dataAddr + prefix
	} else {
		adm := admin.New(rootCtx, "/_admin", *mocksDir, st, chainEng, ins, lg, tel, reloadFn)
		adm.SetAdminToken(*adminToken)
		uiHandler := ui.Handler("", "/_admin")
		adminMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/_admin") {
				adm.ServeHTTP(w, r)
				return
			}
			uiHandler.ServeHTTP(w, r)
		})
		adminAddr = fmt.Sprintf("%s:%d", *host, *adminPort)
		servers = append(servers,
			&http.Server{Addr: dataAddr, Handler: dp},
			&http.Server{Addr: adminAddr, Handler: adminMux},
		)
	}

	lg.Slog().Info("mockway started",
		"component", "lifecycle",
		"event", "startup",
		"data_addr", dataAddr,
		"admin_addr", adminAddr,
		"single_port", *singlePort,
		"mocks_dir", *mocksDir,
		"default_routes", len(loaded.Defaults),
		"scenarios_count", len(loaded.Scenarios),
		"admin_auth_enabled", strings.TrimSpace(*adminToken) != "",
		"otel_enabled", tel.OTLPEnabled(),
	)

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		s := srv
		go func() {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	select {
	case <-rootCtx.Done():
		// Restore default OS signal handling so a second Ctrl+C forces immediate exit.
		stopSignals()
		lg.Slog().Info("shutting down gracefully (press Ctrl+C again to force)",
			"component", "lifecycle",
			"event", "shutdown_start",
			"timeout", shutdownTimeout.String(),
		)
	case err := <-errCh:
		stopSignals()
		return err
	}

	shCtx, cancel := context.WithTimeout(context.Background(), *shutdownTimeout)
	defer cancel()

	var srvWG sync.WaitGroup
	for _, srv := range servers {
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

	drained := chainEng.Wait(*shutdownTimeout)
	lg.Slog().Info("mockway stopped",
		"component", "lifecycle",
		"event", "shutdown",
		"active_chains_drained", drained,
	)
	return nil
}

func envStr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
