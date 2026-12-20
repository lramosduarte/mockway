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
	"github.com/lramosduarte/mockway/internal/hurl"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/openapi"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/server"
	"github.com/lramosduarte/mockway/internal/state"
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
	case "import":
		err = runImport(args)
	case "export":
		err = runExport(args)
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
  mockway serve [flags]            Start the mock/proxy server and embedded Web UI
  mockway validate [flags]         Validate all .md files and _config.yaml in a mocks directory
  mockway list [flags]             List discovered default routes and scenarios
  mockway import openapi [flags]   Import an OpenAPI 3.x file/URL into Markdown mocks
  mockway import redoc [flags]     Import a Redoc HTML page/URL into Markdown mocks
  mockway import hurl [flags]      Import a Hurl (.hurl) file into Markdown mock(s) + ## Chain
  mockway export openapi [flags]   Export Markdown mocks into an OpenAPI 3.1 spec
  mockway export hurl [flags]      Export Markdown mocks (or a single route) into one .hurl file
  mockway version                  Print version`)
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

func runImport(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: mockway import <openapi|redoc|hurl> --input <path-or-url> --out <mocks-dir>")
	}
	kind := strings.ToLower(strings.TrimSpace(args[0]))
	if kind == "hurl" {
		return runImportHurl(args[1:])
	}
	if kind != "openapi" && kind != "redoc" {
		return fmt.Errorf("unknown import source %q (expected 'openapi', 'redoc', or 'hurl')", kind)
	}

	fs := flag.NewFlagSet("import "+kind, flag.ExitOnError)
	input := fs.String("input", "", "Path or http/https URL to OpenAPI spec or Redoc HTML")
	outDir := fs.String("out", "./mocks", "Target mocks directory")
	validateMode := fs.String("validate", "warn", "Default ## Request validate mode: warn | strict | off")
	errorStatus := fs.Int("error-status", 0, "Optional HTTP error status for strict validation (default 400)")
	withErrors := fs.Bool("with-error-scenarios", false, "Generate 4xx/5xx error scenarios under scenarios/error-<status>/")
	basePath := fs.String("base-path", "", "Override base path prefix (defaults to servers[0].url path)")
	flattenDepth := fs.Int("flatten-depth", 4, "Maximum nesting depth when flattening JSON body rules")
	includeTags := fs.String("include-tags", "", "Comma-separated OpenAPI tags to include")
	excludeTags := fs.String("exclude-tags", "", "Comma-separated OpenAPI tags to exclude")
	overwrite := fs.Bool("overwrite", false, "Overwrite existing .md files")
	dryRun := fs.Bool("dry-run", false, "Preview generated files without writing to disk")
	_ = fs.Parse(args[1:])

	if strings.TrimSpace(*input) == "" {
		return fmt.Errorf("--input is required")
	}

	ctx := context.Background()
	raw, sourceLoc, err := openapi.LoadSpecSource(ctx, *input)
	if err != nil {
		return err
	}
	if kind == "redoc" {
		raw, err = openapi.ExtractRedocSpec(ctx, raw, sourceLoc)
		if err != nil {
			return fmt.Errorf("extract spec from Redoc HTML: %w", err)
		}
	}

	opts := openapi.ImportOptions{
		Input:              *input,
		OutDir:             *outDir,
		ValidateMode:       *validateMode,
		ErrorStatus:        *errorStatus,
		WithErrorScenarios: *withErrors,
		BasePath:           *basePath,
		FlattenDepth:       *flattenDepth,
		IncludeTags:        splitCSV(*includeTags),
		ExcludeTags:        splitCSV(*excludeTags),
		Overwrite:          *overwrite,
		DryRun:             *dryRun,
	}

	report, defaults, scenarios, err := openapi.ImportOpenAPI(ctx, raw, opts)
	if err != nil {
		return err
	}
	if err := openapi.WriteImportedRoutes(report, defaults, scenarios, opts); err != nil {
		return err
	}

	for _, w := range report.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	prefix := "Imported"
	if *dryRun {
		prefix = "[dry-run] Would import"
	}
	fmt.Printf("%s %d default route(s) and %d scenario route(s) into %s (skipped: %d)\n",
		prefix, len(report.DefaultFiles), len(report.ScenarioFiles), *outDir, len(report.Skipped))
	return nil
}

func runExport(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: mockway export <openapi|hurl> --mocks <mocks-dir> [--out <file>]")
	}
	kind := strings.ToLower(strings.TrimSpace(args[0]))
	if kind == "hurl" {
		return runExportHurl(args[1:])
	}
	if kind != "openapi" {
		return fmt.Errorf("unknown export target %q (expected 'openapi' or 'hurl')", kind)
	}

	fs := flag.NewFlagSet("export openapi", flag.ExitOnError)
	mocksDir := fs.String("mocks", envStr("MOCKWAY_MOCKS_DIR", "./mocks"), "Path to mocks directory")
	outFile := fs.String("out", "", "Output file path (empty = stdout)")
	format := fs.String("format", "yaml", "Output format: yaml | json")
	title := fs.String("title", "Mockway API", "OpenAPI info.title")
	version := fs.String("version", "1.0.0", "OpenAPI info.version")
	serverURL := fs.String("server-url", "", "Optional OpenAPI servers[0].url")
	includeScenarios := fs.Bool("include-scenarios", false, "Include scenarios/ responses in the exported spec")
	scenario := fs.String("scenario", "", "Export only a specific scenario")
	_ = fs.Parse(args[1:])

	if !watcher.Exists(*mocksDir) {
		return fmt.Errorf("mocks directory %q does not exist", *mocksDir)
	}
	loaded, err := parser.LoadDirectory(*mocksDir)
	if err != nil {
		return err
	}

	data, warnings, err := openapi.ExportOpenAPI(loaded, openapi.ExportOptions{
		Title:            *title,
		Version:          *version,
		ServerURL:        *serverURL,
		Format:           *format,
		IncludeScenarios: *includeScenarios,
		Scenario:         *scenario,
	})
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}

	if strings.TrimSpace(*outFile) == "" {
		_, err = os.Stdout.Write(data)
		return err
	}
	if err := os.WriteFile(*outFile, data, 0o644); err != nil {
		return err
	}
	fmt.Printf("Exported OpenAPI 3.1 (%s) to %s\n", *format, *outFile)
	return nil
}

func runImportHurl(args []string) error {
	fs := flag.NewFlagSet("import hurl", flag.ExitOnError)
	input := fs.String("input", "", "Path or http/https URL to a .hurl file")
	outDir := fs.String("out", "./mocks", "Target mocks directory")
	mode := fs.String("mode", "chain", "Import mode: chain (entry 1 = route, entries 2..N = ## Chain) | routes (1 route per entry)")
	routeID := fs.String("route-id", "", "Optional route ID override (for chain mode or first route)")
	validateMode := fs.String("validate", "warn", "Default ## Request validate mode: warn | strict | off")
	errorStatus := fs.Int("error-status", 0, "Optional HTTP error status for strict validation (default 400)")
	overwrite := fs.Bool("overwrite", false, "Overwrite existing .md files")
	dryRun := fs.Bool("dry-run", false, "Preview generated files without writing to disk")
	_ = fs.Parse(args)

	if strings.TrimSpace(*input) == "" {
		return fmt.Errorf("--input is required")
	}

	raw, _, err := openapi.LoadSpecSource(context.Background(), *input)
	if err != nil {
		return err
	}

	opts := hurl.ImportOptions{
		OutDir:       *outDir,
		RouteID:      *routeID,
		Mode:         *mode,
		ValidateMode: *validateMode,
		ErrorStatus:  *errorStatus,
		Overwrite:    *overwrite,
		DryRun:       *dryRun,
	}

	report, routes, err := hurl.ImportHurl(raw, opts)
	if err != nil {
		return err
	}
	if err := hurl.WriteImportedRoutes(report, routes, opts); err != nil {
		return err
	}

	for _, w := range report.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	prefix := "Imported"
	if *dryRun {
		prefix = "[dry-run] Would import"
	}
	fmt.Printf("%s %d route(s) from Hurl (%s mode) into %s (skipped: %d)\n",
		prefix, len(report.DefaultFiles), *mode, *outDir, len(report.Skipped))
	return nil
}

func runExportHurl(args []string) error {
	fs := flag.NewFlagSet("export hurl", flag.ExitOnError)
	mocksDir := fs.String("mocks", envStr("MOCKWAY_MOCKS_DIR", "./mocks"), "Path to mocks directory")
	outFile := fs.String("out", "", "Output .hurl file path (empty = stdout)")
	routeID := fs.String("route", "", "Optional single route ID to export")
	baseURL := fs.String("base-url", "{{base_url}}", "Base URL prefix for trigger requests (e.g. http://localhost:4000)")
	scenario := fs.String("scenario", "", "Optional scenario to export instead of defaults")
	includeChains := fs.Bool("include-chains", true, "Include ## Chain steps as sequential entries")
	_ = fs.Parse(args)

	if !watcher.Exists(*mocksDir) {
		return fmt.Errorf("mocks directory %q does not exist", *mocksDir)
	}
	loaded, err := parser.LoadDirectory(*mocksDir)
	if err != nil {
		return err
	}

	routes := loaded.Defaults
	if strings.TrimSpace(*scenario) != "" {
		sc, ok := loaded.Scenarios[*scenario]
		if !ok {
			return fmt.Errorf("scenario %q not found", *scenario)
		}
		routes = sc.Routes
	}

	data, warnings, err := hurl.ExportHurl(routes, hurl.ExportOptions{
		BaseURL:       *baseURL,
		RouteID:       strings.TrimSpace(*routeID),
		Scenario:      strings.TrimSpace(*scenario),
		IncludeChains: *includeChains,
	})
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}

	if strings.TrimSpace(*outFile) == "" {
		_, err = os.Stdout.Write(data)
		return err
	}
	if err := os.WriteFile(*outFile, data, 0o644); err != nil {
		return err
	}
	fmt.Printf("Exported Hurl file to %s\n", *outFile)
	return nil
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	mocksDir := fs.String("mocks", envStr("MOCKWAY_MOCKS_DIR", ""), "Mocks directory (empty = pure runtime mode)")
	stateDBPath := fs.String("state-db", envStr("MOCKWAY_STATE_DB", ""), "Optional SQLite file path to persist runtime state across restarts")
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

	if strings.TrimSpace(*stateDBPath) != "" {
		backend, err := state.OpenSQLite(*stateDBPath)
		if err != nil {
			return fmt.Errorf("open state db %q: %w", *stateDBPath, err)
		}
		warnings, err := st.AttachBackend(rootCtx, backend)
		if err != nil {
			_ = backend.Close()
			return fmt.Errorf("load state db %q: %w", *stateDBPath, err)
		}
		for _, w := range warnings {
			lg.Slog().Warn(w, "component", "loader", "state_db", *stateDBPath)
		}
		// Explicit CLI --fallback-proxy flag overrides persisted state and updates DB.
		if *fallbackProxy != "" {
			st.UpdateFallbackProxy(cfg.FallbackProxy)
		}
	}

	st.StartReaper(rootCtx, 5*time.Second)

	if *scenario != "" {
		if err := st.ActivateScenario(*scenario); err != nil {
			_ = st.CloseBackend()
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
	dp.SetShutdownContext(rootCtx)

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
		servers = append(servers, &http.Server{
			Addr:              dataAddr,
			Handler:           rootHandler,
			ReadHeaderTimeout: 10 * time.Second,
		})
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
			&http.Server{Addr: dataAddr, Handler: dp, ReadHeaderTimeout: 10 * time.Second},
			&http.Server{Addr: adminAddr, Handler: adminMux, ReadHeaderTimeout: 10 * time.Second},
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

	streamsDrained := dp.WaitStreams(*shutdownTimeout)
	drained := chainEng.Wait(*shutdownTimeout)
	if err := st.CloseBackend(); err != nil {
		lg.Slog().Error("failed to close state db cleanly", "component", "lifecycle", "error", err.Error())
	}
	lg.Slog().Info("mockway stopped",
		"component", "lifecycle",
		"event", "shutdown",
		"active_streams_drained", streamsDrained,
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
