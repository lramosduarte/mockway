package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/lramosduarte/mockway/internal/admin"
	"github.com/lramosduarte/mockway/internal/hurl"
	"github.com/lramosduarte/mockway/internal/openapi"
	"github.com/lramosduarte/mockway/internal/parser"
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
	case "run":
		err = runRun(args)
	case "healthcheck":
		err = runHealthcheck(args)
	case "wait":
		err = runWait(args)
	case "validate":
		err = runValidate(args)
	case "list":
		err = runList(args)
	case "import":
		err = runImport(args)
	case "export":
		err = runExport(args)
	case "docs":
		err = runDocs(args)
	case "skill":
		err = runSkill(args)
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
		var codeErr exitCodeError
		if errors.As(err, &codeErr) {
			os.Exit(codeErr.code)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`mockway — runtime HTTP mock server with Markdown scenarios, webhook chains, reverse proxy & OTEL

Usage:
  mockway serve [flags]            Start the mock/proxy server and embedded Web UI
  mockway run [flags] -- <cmd>     Start an ephemeral mockway instance for the lifetime of a command
  mockway healthcheck [flags]      Probe HTTP /_admin/ready or TCP port (distroless-friendly)
  mockway wait [flags]             Wait until mockway is ready (HTTP or TCP probe with retry)
  mockway validate [flags]         Validate all .md files and _config.yaml in a mocks source
  mockway list [flags]             List discovered default routes and scenarios
  mockway import openapi [flags]   Import an OpenAPI 3.x file/URL into Markdown mocks
  mockway import redoc [flags]     Import a Redoc HTML page/URL into Markdown mocks
  mockway import hurl [flags]      Import a Hurl (.hurl) file into Markdown mock(s) + ## Chain
  mockway export openapi [flags]   Export Markdown mocks into an OpenAPI 3.1 spec
  mockway export hurl [flags]      Export Markdown mocks (or a single route) into one .hurl file
  mockway docs [topic]             Print offline embedded docs (skill, dsl, cli, api, llms, all)
  mockway skill [print|install]    Print or install the embedded AI Agent Skill (SKILL.md)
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
		if !pathExists(d) {
			return fmt.Errorf("mocks path %q does not exist", d)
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
		if !pathExists(d) {
			return fmt.Errorf("mocks path %q does not exist", d)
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
		if !pathExists(d) {
			return fmt.Errorf("mocks path %q does not exist", d)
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
		if !pathExists(d) {
			return fmt.Errorf("mocks path %q does not exist", d)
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
	defaults := serveOptions{
		stateDBPath:     envStr("MOCKWAY_STATE_DB", ""),
		host:            envStr("MOCKWAY_HOST", "0.0.0.0"),
		port:            envInt("MOCKWAY_PORT", 4000),
		adminPort:       envInt("MOCKWAY_ADMIN_PORT", 4001),
		singlePort:      envBool("MOCKWAY_SINGLE_PORT", false),
		adminPrefix:     envStr("MOCKWAY_ADMIN_PREFIX", "/_mockway"),
		adminToken:      envStr("MOCKWAY_ADMIN_TOKEN", ""),
		noUI:            envBool("MOCKWAY_NO_UI", false),
		noAdmin:         envBool("MOCKWAY_NO_ADMIN", false),
		ephemeral:       envBool("MOCKWAY_EPHEMERAL", false),
		addrFile:        envStr("MOCKWAY_ADDR_FILE", ""),
		scenario:        envStr("MOCKWAY_SCENARIO", ""),
		fallbackProxy:   envStr("MOCKWAY_FALLBACK_PROXY", ""),
		watchFiles:      envBool("MOCKWAY_WATCH", false),
		logLevel:        envStr("MOCKWAY_LOG_LEVEL", ""),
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
	_ = fs.Parse(args)
	finalizeServeOptions(fs, opts, mocksFlag, scenarioFilesFlag)

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	inst, err := startInstance(sigCtx, *opts)
	if err != nil {
		return err
	}

	select {
	case <-sigCtx.Done():
		// Restore default OS signal handling so a second Ctrl+C forces immediate exit.
		stopSignals()
		inst.lg.Slog().Info("shutting down gracefully (press Ctrl+C again to force)",
			"component", "lifecycle",
			"event", "shutdown_start",
			"timeout", opts.shutdownTimeout.String(),
		)
	case err := <-inst.errCh:
		stopSignals()
		inst.shutdown()
		return err
	}

	inst.shutdown()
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
