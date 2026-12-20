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
	"github.com/lramosduarte/mockway/internal/gitsync"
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
	var mocksDirs multiPathFlag
	fs.Var(&mocksDirs, "mocks", "Path(s) to mocks directory (repeatable; later overrides earlier)")
	strict := fs.Bool("strict", false, "Treat warnings as errors")
	_ = fs.Parse(args)

	dirs := resolveMocksDirs(mocksDirs, envStr("MOCKWAY_MOCKS_DIR", "./mocks"))
	for _, d := range dirs {
		if !watcher.Exists(d) {
			return fmt.Errorf("mocks directory %q does not exist", d)
		}
	}
	loaded, err := parser.LoadDirectories(dirs)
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
		len(loaded.Defaults), len(loaded.Scenarios), strings.Join(dirs, ", "), len(loaded.Result.Warnings))
	return nil
}

func runList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	var mocksDirs multiPathFlag
	fs.Var(&mocksDirs, "mocks", "Path(s) to mocks directory (repeatable; later overrides earlier)")
	format := fs.String("format", "table", "Output format: table | json")
	_ = fs.Parse(args)

	dirs := resolveMocksDirs(mocksDirs, envStr("MOCKWAY_MOCKS_DIR", "./mocks"))
	for _, d := range dirs {
		if !watcher.Exists(d) {
			return fmt.Errorf("mocks directory %q does not exist", d)
		}
	}
	loaded, err := parser.LoadDirectories(dirs)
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
	var mocksFlag multiPathFlag
	fs.Var(&mocksFlag, "mocks", "Path to mocks directory (repeatable; later overrides earlier)")
	outFile := fs.String("out", "", "Output file path (empty = stdout)")
	format := fs.String("format", "yaml", "Output format: yaml | json")
	title := fs.String("title", "Mockway API", "OpenAPI info.title")
	version := fs.String("version", "1.0.0", "OpenAPI info.version")
	serverURL := fs.String("server-url", "", "Optional OpenAPI servers[0].url")
	includeScenarios := fs.Bool("include-scenarios", false, "Include scenarios/ responses in the exported spec")
	scenario := fs.String("scenario", "", "Export only a specific scenario")
	_ = fs.Parse(args[1:])

	dirs := resolveMocksDirs(mocksFlag, envStr("MOCKWAY_MOCKS_DIR", "./mocks"))
	for _, d := range dirs {
		if !watcher.Exists(d) {
			return fmt.Errorf("mocks directory %q does not exist", d)
		}
	}
	loaded, err := parser.LoadDirectories(dirs)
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
	var mocksFlag multiPathFlag
	fs.Var(&mocksFlag, "mocks", "Path to mocks directory (repeatable; later overrides earlier)")
	outFile := fs.String("out", "", "Output .hurl file path (empty = stdout)")
	routeID := fs.String("route", "", "Optional single route ID to export")
	baseURL := fs.String("base-url", "{{base_url}}", "Base URL prefix for trigger requests (e.g. http://localhost:4000)")
	scenario := fs.String("scenario", "", "Optional scenario to export instead of defaults")
	includeChains := fs.Bool("include-chains", true, "Include ## Chain steps as sequential entries")
	_ = fs.Parse(args)

	dirs := resolveMocksDirs(mocksFlag, envStr("MOCKWAY_MOCKS_DIR", "./mocks"))
	for _, d := range dirs {
		if !watcher.Exists(d) {
			return fmt.Errorf("mocks directory %q does not exist", d)
		}
	}
	loaded, err := parser.LoadDirectories(dirs)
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
	var mocksFlag multiPathFlag
	fs.Var(&mocksFlag, "mocks", "Mocks directory (repeatable; later overrides earlier; empty = pure runtime mode)")
	gitRepo := fs.String("git-repo", envStr("MOCKWAY_GIT_REPO", ""), "Optional Git repository URL (public or private) synced as base mocks source")
	gitRef := fs.String("git-ref", envStr("MOCKWAY_GIT_REF", ""), "Optional Git branch or tag to track (empty = default branch)")
	gitPath := fs.String("git-path", envStr("MOCKWAY_GIT_PATH", ""), "Optional subdirectory inside Git repo containing default/ and scenarios/")
	gitCacheDir := fs.String("git-cache-dir", envStr("MOCKWAY_GIT_CACHE_DIR", ""), "Optional local cache dir for Git sync working tree")
	gitToken := fs.String("git-token", envStr("MOCKWAY_GIT_TOKEN", ""), "Optional HTTPS token (PAT / Deploy Token) for private Git repo")
	gitTokenFile := fs.String("git-token-file", envStr("MOCKWAY_GIT_TOKEN_FILE", ""), "Optional file containing HTTPS Git token")
	gitUsername := fs.String("git-username", envStr("MOCKWAY_GIT_USERNAME", "x-access-token"), "HTTPS username paired with --git-token")
	gitSSHKeyFile := fs.String("git-ssh-key-file", envStr("MOCKWAY_GIT_SSH_KEY_FILE", ""), "Optional SSH private key file (Deploy Key) for private git@ repos")
	gitSSHKey := fs.String("git-ssh-key", envStr("MOCKWAY_GIT_SSH_KEY", ""), "Optional inline PEM SSH private key")
	gitSSHPassphrase := fs.String("git-ssh-passphrase", envStr("MOCKWAY_GIT_SSH_PASSPHRASE", ""), "Optional passphrase for encrypted SSH key")
	gitSSHKnownHosts := fs.String("git-ssh-known-hosts", envStr("MOCKWAY_GIT_SSH_KNOWN_HOSTS", ""), "Optional known_hosts file path for SSH host key verification")
	gitSSHInsecure := fs.Bool("git-ssh-insecure-ignore-host-key", envBool("MOCKWAY_GIT_SSH_INSECURE_IGNORE_HOST_KEY", false), "Skip SSH host key verification when known_hosts is not set")
	gitPoll := fs.Duration("git-poll", envDuration("MOCKWAY_GIT_POLL", 0), "Optional Git polling interval (e.g. 60s; 0 = boot + manual/webhook only)")
	gitWebhookSecret := fs.String("git-webhook-secret", envStr("MOCKWAY_GIT_WEBHOOK_SECRET", ""), "Dedicated secret enabling POST /_admin/webhooks/git (GitHub/GitLab push webhook)")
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

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	localMocksDirs := resolveMocksDirs(mocksFlag, envStr("MOCKWAY_MOCKS_DIR", ""))

	var gitSyncer *gitsync.Syncer
	if strings.TrimSpace(*gitRepo) != "" {
		var err error
		gitSyncer, err = gitsync.New(gitsync.Config{
			RepoURL:               *gitRepo,
			Ref:                   *gitRef,
			SubPath:               *gitPath,
			CacheDir:              *gitCacheDir,
			Token:                 *gitToken,
			TokenFile:             *gitTokenFile,
			Username:              *gitUsername,
			SSHKey:                *gitSSHKey,
			SSHKeyFile:            *gitSSHKeyFile,
			SSHPassphrase:         *gitSSHPassphrase,
			KnownHostsFile:        *gitSSHKnownHosts,
			InsecureIgnoreHostKey: *gitSSHInsecure,
			PollInterval:          *gitPoll,
		})
		if err != nil {
			return fmt.Errorf("init git sync: %w", err)
		}
		defer func() { _ = gitSyncer.Close() }()
		if _, _, err := gitSyncer.Sync(rootCtx); err != nil {
			return fmt.Errorf("initial git sync: %w", err)
		}
	}

	effectiveDirs := func() []string {
		var dirs []string
		if gitSyncer != nil {
			if gd := gitSyncer.MocksDir(); gd != "" {
				dirs = append(dirs, gd)
			}
		}
		dirs = append(dirs, localMocksDirs...)
		return dirs
	}

	// Load mocks directories (Git base + local --mocks overlays) if provided
	loaded := &parser.LoadedMocks{
		Config:    domain.DefaultConfig(),
		Scenarios: map[string]*domain.Scenario{},
	}
	initDirs := effectiveDirs()
	if len(initDirs) > 0 {
		var err error
		loaded, err = parser.LoadDirectories(initDirs)
		if err != nil {
			return fmt.Errorf("load mocks directories %v: %w", initDirs, err)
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

	reloadDiskOnlyFn := func() (*parser.LoadedMocks, error) {
		dirs := effectiveDirs()
		if len(dirs) == 0 {
			return nil, fmt.Errorf("no --mocks directory or --git-repo configured")
		}
		fresh, err := parser.LoadDirectories(dirs)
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

	gitSyncAndReloadFn := func(ctx context.Context) (bool, string, *parser.LoadedMocks, error) {
		if gitSyncer == nil {
			return false, "", nil, fmt.Errorf("git sync is not configured")
		}
		changed, commit, err := gitSyncer.Sync(ctx)
		if err != nil {
			return false, commit, nil, err
		}
		fresh, rErr := reloadDiskOnlyFn()
		return changed, commit, fresh, rErr
	}

	reloadFn := func() (*parser.LoadedMocks, error) {
		if gitSyncer != nil {
			if _, _, err := gitSyncer.Sync(rootCtx); err != nil {
				return nil, fmt.Errorf("git sync failed: %w", err)
			}
		}
		return reloadDiskOnlyFn()
	}

	if gitSyncer != nil && *gitPoll > 0 {
		gitSyncer.StartPolling(rootCtx, func(commit string, syncErr error) {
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
				lg.LogAudit(rootCtx, ev)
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
				lg.LogAudit(rootCtx, ev)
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
			lg.LogAudit(rootCtx, ev)
		})
	}

	if *watchFiles && len(localMocksDirs) > 0 {
		watcher.WatchDirs(rootCtx, localMocksDirs, watcher.Options{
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

	mocksDirDisplay := strings.Join(localMocksDirs, string(os.PathListSeparator))
	if *singlePort {
		prefix := "/" + strings.Trim(*adminPrefix, "/")
		apiPrefix := prefix + "/api"
		adm := admin.New(rootCtx, apiPrefix, mocksDirDisplay, st, chainEng, ins, lg, tel, reloadFn)
		adm.SetMocksDirs(localMocksDirs)
		adm.SetAdminToken(*adminToken)
		if gitSyncer != nil {
			adm.SetGitSync(gitSyncer, *gitWebhookSecret, gitSyncAndReloadFn)
		}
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
		adm := admin.New(rootCtx, "/_admin", mocksDirDisplay, st, chainEng, ins, lg, tel, reloadFn)
		adm.SetMocksDirs(localMocksDirs)
		adm.SetAdminToken(*adminToken)
		if gitSyncer != nil {
			adm.SetGitSync(gitSyncer, *gitWebhookSecret, gitSyncAndReloadFn)
		}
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
		"mocks_dirs", localMocksDirs,
		"git_sync_enabled", gitSyncer != nil,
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

type multiPathFlag []string

func (m *multiPathFlag) String() string {
	return strings.Join(*m, string(os.PathListSeparator))
}

func (m *multiPathFlag) Set(val string) error {
	for _, part := range strings.Split(val, string(os.PathListSeparator)) {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*m = append(*m, trimmed)
		}
	}
	return nil
}

func resolveMocksDirs(flagVals multiPathFlag, envFallback string) []string {
	if len(flagVals) > 0 {
		return append([]string(nil), flagVals...)
	}
	if strings.TrimSpace(envFallback) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(envFallback, string(os.PathListSeparator)) {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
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
