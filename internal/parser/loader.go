package parser

import (
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/expr"
	"github.com/lramosduarte/mockway/internal/template"
)

const (
	maxZipFileBytes  int64 = 16 << 20 // 16 MiB per file
	maxZipTotalBytes int64 = 64 << 20 // 64 MiB total uncompressed
)

var (
	routeIDRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]*$`)
	scenarioRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	stepIDRe     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	validMethods = map[string]bool{
		"GET": true, "POST": true, "PUT": true, "PATCH": true,
		"DELETE": true, "HEAD": true, "OPTIONS": true, "ANY": true,
	}
	validChainMethods = map[string]bool{
		"GET": true, "POST": true, "PUT": true, "PATCH": true,
		"DELETE": true, "HEAD": true,
	}
)

// Diagnostic represents a validation error or warning for a specific file/field.
type Diagnostic struct {
	File     string `json:"file,omitempty"`
	RouteID  string `json:"route_id,omitempty"`
	Field    string `json:"field,omitempty"`
	Message  string `json:"message"`
	Severity string `json:"severity"` // "error" | "warning"
}

func (d Diagnostic) Error() string {
	loc := d.File
	if loc == "" {
		loc = d.RouteID
	}
	if d.Field != "" {
		return fmt.Sprintf("[%s] %s (%s): %s", d.Severity, loc, d.Field, d.Message)
	}
	return fmt.Sprintf("[%s] %s: %s", d.Severity, loc, d.Message)
}

// ValidationResult collects blocking errors and non-blocking warnings.
type ValidationResult struct {
	Errors   []Diagnostic `json:"errors,omitempty"`
	Warnings []Diagnostic `json:"warnings,omitempty"`
}

func (v *ValidationResult) AddError(file, routeID, field, msg string) {
	v.Errors = append(v.Errors, Diagnostic{File: file, RouteID: routeID, Field: field, Message: msg, Severity: "error"})
}

func (v *ValidationResult) AddWarning(file, routeID, field, msg string) {
	v.Warnings = append(v.Warnings, Diagnostic{File: file, RouteID: routeID, Field: field, Message: msg, Severity: "warning"})
}

func (v *ValidationResult) HasErrors() bool   { return len(v.Errors) > 0 }
func (v *ValidationResult) HasWarnings() bool { return len(v.Warnings) > 0 }

// LoadedMocks contains everything parsed from a mocks/ directory.
type LoadedMocks struct {
	Config    domain.Config
	Defaults  []*domain.Route
	Scenarios map[string]*domain.Scenario
	Result    ValidationResult
}

// LoadConfig loads _config.yaml from mocksDir (returning defaults if absent).
func LoadConfig(mocksDir string) (domain.Config, error) {
	cfg := domain.DefaultConfig()
	if mocksDir == "" {
		return cfg, nil
	}
	path := filepath.Join(mocksDir, "_config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Bypass.Header == "" {
		cfg.Bypass.Header = "X-Mock-Bypass"
	}
	if cfg.ScenarioHeader == "" {
		cfg.ScenarioHeader = "X-Mock-Scenario"
	}
	if cfg.Inspector.MaxEvents <= 0 {
		cfg.Inspector.MaxEvents = 500
	}
	if cfg.Inspector.MaxBodyBytes <= 0 {
		cfg.Inspector.MaxBodyBytes = 262144
	}
	if cfg.FallbackProxy.Timeout == "" {
		cfg.FallbackProxy.Timeout = "15s"
	}
	if cfg.AuthPresets == nil {
		cfg.AuthPresets = map[string]domain.AuthConfig{}
	}
	return cfg, nil
}

// LoadDirectory loads and validates _config.yaml, default/, and scenarios/ from a single mocksDir.
func LoadDirectory(mocksDir string) (*LoadedMocks, error) {
	if strings.TrimSpace(mocksDir) == "" {
		return &LoadedMocks{
			Config:    domain.DefaultConfig(),
			Scenarios: map[string]*domain.Scenario{},
		}, nil
	}
	return LoadDirectories([]string{mocksDir})
}

// LoadDirectories loads and merges multiple mocks sources left-to-right.
// Each source may be a structured mocks directory (default/ and/or scenarios/), a flat directory
// of .md files (loaded as default routes), a single .md file, or a .zip bundle.
// Later sources override earlier ones when routes share the same ID (both in default/
// and within matching scenarios/<name>/), and _config.yaml files are merged incrementally.
// Duplicate route IDs within the SAME source remain validation errors.
func LoadDirectories(dirs []string) (*LoadedMocks, error) {
	loaded, _, err := LoadSources(dirs, nil)
	return loaded, err
}

// LoadSources loads and merges base mocks sources (dirs/files/zips) plus standalone scenario-file
// sources (.md file, flat dir, or .zip bundle). It returns the merged LoadedMocks and the sorted
// distinct scenario names introduced by scenarioFiles.
func LoadSources(dirs []string, scenarioFiles []string) (*LoadedMocks, []string, error) {
	out := &LoadedMocks{
		Config:    domain.DefaultConfig(),
		Scenarios: map[string]*domain.Scenario{},
	}

	var cleanDirs []string
	for _, d := range dirs {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			cleanDirs = append(cleanDirs, trimmed)
		}
	}
	var cleanScenarioFiles []string
	for _, sf := range scenarioFiles {
		if trimmed := strings.TrimSpace(sf); trimmed != "" {
			cleanScenarioFiles = append(cleanScenarioFiles, trimmed)
		}
	}
	if len(cleanDirs) == 0 && len(cleanScenarioFiles) == 0 {
		return out, nil, nil
	}

	type sourceEntry struct {
		path       string
		info       os.FileInfo
		zipEntries map[string][]byte
	}

	readSource := func(src string) (sourceEntry, error) {
		info, err := os.Stat(src)
		if err != nil {
			return sourceEntry{}, fmt.Errorf("stat %q: %w", src, err)
		}
		entry := sourceEntry{path: src, info: info}
		if !info.IsDir() && strings.EqualFold(filepath.Ext(src), ".zip") {
			zEntries, zErr := readZipEntries(src)
			if zErr != nil {
				return sourceEntry{}, zErr
			}
			entry.zipEntries = zEntries
		}
		return entry, nil
	}

	mockSources := make([]sourceEntry, 0, len(cleanDirs))
	for _, d := range cleanDirs {
		se, err := readSource(d)
		if err != nil {
			return out, nil, err
		}
		mockSources = append(mockSources, se)
	}
	scSources := make([]sourceEntry, 0, len(cleanScenarioFiles))
	for _, sf := range cleanScenarioFiles {
		se, err := readSource(sf)
		if err != nil {
			return out, nil, err
		}
		scSources = append(scSources, se)
	}

	// 1. Merge _config.yaml files left-to-right so routes validate against final merged config (e.g. auth_presets).
	cfg := domain.DefaultConfig()
	for _, se := range mockSources {
		var raw []byte
		var cfgPath string
		if se.info.IsDir() {
			cfgPath = filepath.Join(se.path, "_config.yaml")
			b, err := os.ReadFile(cfgPath)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				out.Result.AddError(cfgPath, "", "_config.yaml", fmt.Sprintf("read %s: %v", cfgPath, err))
				return out, nil, fmt.Errorf("read %s: %w", cfgPath, err)
			}
			raw = b
		} else if se.zipEntries != nil {
			b, ok := se.zipEntries["_config.yaml"]
			if !ok {
				continue
			}
			cfgPath = se.path + ":_config.yaml"
			raw = b
		} else {
			continue
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			out.Result.AddError(cfgPath, "", "_config.yaml", fmt.Sprintf("parse %s: %v", cfgPath, err))
			return out, nil, fmt.Errorf("parse %s: %w", cfgPath, err)
		}
	}
	normalizeConfigDefaults(&cfg)
	out.Config = cfg

	// 2. Load and merge default/ and scenarios/ left-to-right from mocks sources.
	defaultByID := map[string]*domain.Route{}
	defaultOrder := []string{}
	scenarioByName := map[string]map[string]*domain.Route{}

	addDefaults := func(routes []*domain.Route) {
		for _, r := range routes {
			if _, exists := defaultByID[r.ID]; !exists {
				defaultOrder = append(defaultOrder, r.ID)
			}
			defaultByID[r.ID] = r
		}
	}
	addScenarioRoutes := func(name string, routes []*domain.Route) {
		if scenarioByName[name] == nil {
			scenarioByName[name] = map[string]*domain.Route{}
		}
		for _, r := range routes {
			scenarioByName[name][r.ID] = r
		}
	}

	for _, se := range mockSources {
		switch {
		case se.info.IsDir():
			defaultDir := filepath.Join(se.path, "default")
			scenariosDir := filepath.Join(se.path, "scenarios")
			hasDefault := isDir(defaultDir)
			hasScenarios := isDir(scenariosDir)

			if hasDefault || hasScenarios {
				if hasDefault {
					addDefaults(loadRoutesTree(defaultDir, se.path, domain.LayerDefault, "", &cfg, &out.Result))
				}
				if hasScenarios {
					loadScenariosSubdir(scenariosDir, se.path, &cfg, &out.Result, addScenarioRoutes)
				}
			} else {
				// Flat directory: load all .md files directly as default routes.
				addDefaults(loadRoutesTree(se.path, se.path, domain.LayerDefault, "", &cfg, &out.Result))
			}

		case strings.EqualFold(filepath.Ext(se.path), ".md"):
			if rt := loadSingleRouteFile(se.path, filepath.Base(se.path), filepath.Base(se.path), domain.LayerDefault, "", &cfg, &out.Result); rt != nil {
				addDefaults([]*domain.Route{rt})
			}

		case se.zipEntries != nil:
			defRoutes, scMap := loadRoutesFromZip(se.path, se.zipEntries, false, &cfg, &out.Result)
			addDefaults(defRoutes)
			for name, routes := range scMap {
				addScenarioRoutes(name, routes)
			}

		default:
			return out, nil, fmt.Errorf("unsupported mocks source %q (expected directory, .md file, or .zip archive)", se.path)
		}
	}

	// 3. Load and merge standalone --scenario-file sources.
	scFileNamesSet := map[string]bool{}
	recordScenarioFile := func(name string, routes []*domain.Route) {
		scFileNamesSet[name] = true
		addScenarioRoutes(name, routes)
	}

	for _, se := range scSources {
		switch {
		case se.info.IsDir():
			scenariosDir := filepath.Join(se.path, "scenarios")
			if isDir(scenariosDir) {
				loadScenariosSubdir(scenariosDir, se.path, &cfg, &out.Result, recordScenarioFile)
			} else {
				name := deriveScenarioName(filepath.Base(se.path))
				if !scenarioRe.MatchString(name) {
					out.Result.AddError(se.path, "", "scenario", fmt.Sprintf("invalid derived scenario name %q from %q", name, se.path))
					continue
				}
				routes := loadRoutesTree(se.path, filepath.Dir(se.path), domain.LayerScenario, name, &cfg, &out.Result)
				recordScenarioFile(name, routes)
			}

		case strings.EqualFold(filepath.Ext(se.path), ".md"):
			base := strings.TrimSuffix(filepath.Base(se.path), filepath.Ext(se.path))
			name := deriveScenarioName(base)
			if !scenarioRe.MatchString(name) {
				out.Result.AddError(se.path, "", "scenario", fmt.Sprintf("invalid derived scenario name %q from %q", name, se.path))
				continue
			}
			rel := filepath.ToSlash(filepath.Join("scenarios", name, filepath.Base(se.path)))
			if rt := loadSingleRouteFile(se.path, rel, filepath.Base(se.path), domain.LayerScenario, name, &cfg, &out.Result); rt != nil {
				recordScenarioFile(name, []*domain.Route{rt})
			}

		case se.zipEntries != nil:
			_, scMap := loadRoutesFromZip(se.path, se.zipEntries, true, &cfg, &out.Result)
			for name, routes := range scMap {
				recordScenarioFile(name, routes)
			}

		default:
			return out, nil, fmt.Errorf("unsupported scenario file %q (expected directory, .md file, or .zip archive)", se.path)
		}
	}

	out.Defaults = make([]*domain.Route, 0, len(defaultOrder))
	for _, id := range defaultOrder {
		out.Defaults = append(out.Defaults, defaultByID[id])
	}

	for name, rMap := range scenarioByName {
		ids := make([]string, 0, len(rMap))
		for id := range rMap {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		routes := make([]*domain.Route, 0, len(ids))
		for _, id := range ids {
			routes = append(routes, rMap[id])
		}
		out.Scenarios[name] = &domain.Scenario{
			Name:   name,
			Source: "disk",
			Routes: routes,
		}
	}

	loadedScenarioNames := make([]string, 0, len(scFileNamesSet))
	for name := range scFileNamesSet {
		loadedScenarioNames = append(loadedScenarioNames, name)
	}
	sort.Strings(loadedScenarioNames)

	return out, loadedScenarioNames, nil
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func loadScenariosSubdir(
	scenariosDir, mocksRoot string,
	cfg *domain.Config,
	res *ValidationResult,
	onScenario func(name string, routes []*domain.Route),
) {
	entries, err := os.ReadDir(scenariosDir)
	if err != nil {
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if !scenarioRe.MatchString(name) {
			res.AddError(filepath.Join("scenarios", name), "", "scenario", fmt.Sprintf("invalid scenario name %q", name))
			continue
		}
		scDir := filepath.Join(scenariosDir, name)
		routes := loadRoutesTree(scDir, mocksRoot, domain.LayerScenario, name, cfg, res)
		onScenario(name, routes)
	}
}

func loadSingleRouteFile(
	fullPath, sourceFile, fallbackRel string,
	layer domain.Layer,
	scenario string,
	cfg *domain.Config,
	res *ValidationResult,
) *domain.Route {
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		res.AddError(sourceFile, "", "", fmt.Sprintf("read file: %v", err))
		return nil
	}
	route, err := ParseMarkdown(raw, fallbackRel)
	if err != nil {
		res.AddError(sourceFile, "", "", err.Error())
		return nil
	}
	route.SourceFile = sourceFile
	route.Layer = layer
	route.Scenario = scenario

	if route.Response.BodyFile != "" && route.Response.Body == "" {
		bfPath := filepath.Join(filepath.Dir(fullPath), route.Response.BodyFile)
		bfBytes, err := os.ReadFile(bfPath)
		if err != nil {
			res.AddError(sourceFile, route.ID, "response.body_file", fmt.Sprintf("cannot read body_file %q: %v", route.Response.BodyFile, err))
		} else {
			route.Response.Body = string(bfBytes)
		}
	}
	ValidateRoute(route, cfg, layer == domain.LayerDefault, res)
	return route
}

func readZipEntries(zipPath string) (map[string][]byte, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open zip %q: %w", zipPath, err)
	}
	defer func() { _ = zr.Close() }()

	entries := make(map[string][]byte)
	var totalBytes int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		cleaned := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		cleaned = strings.TrimPrefix(cleaned, "./")
		if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/../") {
			return nil, fmt.Errorf("zip %q contains unsafe path %q", zipPath, f.Name)
		}
		if strings.HasPrefix(cleaned, "__MACOSX/") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open zip entry %q in %q: %w", f.Name, zipPath, err)
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxZipFileBytes+1))
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("read zip entry %q in %q: %w", f.Name, zipPath, err)
		}
		if int64(len(data)) > maxZipFileBytes {
			return nil, fmt.Errorf("zip entry %q exceeds %d bytes limit", f.Name, maxZipFileBytes)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxZipTotalBytes {
			return nil, fmt.Errorf("zip %q exceeds %d bytes total uncompressed limit", zipPath, maxZipTotalBytes)
		}
		entries[cleaned] = data
	}
	return entries, nil
}

func loadRoutesFromZip(
	zipPath string,
	entries map[string][]byte,
	asScenarioSource bool,
	cfg *domain.Config,
	res *ValidationResult,
) ([]*domain.Route, map[string][]*domain.Route) {
	var mdPaths []string
	for name := range entries {
		if !strings.EqualFold(path.Ext(name), ".md") {
			continue
		}
		if isIgnoredZipMarkdown(name) {
			continue
		}
		mdPaths = append(mdPaths, name)
	}
	sort.Strings(mdPaths)

	hasStructured := false
	hasStructuredScenarios := false
	for _, p := range mdPaths {
		if strings.HasPrefix(p, "default/") {
			hasStructured = true
		}
		if strings.HasPrefix(p, "scenarios/") {
			hasStructured = true
			hasStructuredScenarios = true
		}
	}

	var defaults []*domain.Route
	seenDefault := map[string]string{}
	scenarios := map[string][]*domain.Route{}
	seenByScenario := map[string]map[string]string{}

	parseZipMD := func(entryPath, fallbackRel string, layer domain.Layer, scName string) *domain.Route {
		rt, err := ParseMarkdown(entries[entryPath], fallbackRel)
		if err != nil {
			res.AddError(entryPath, "", "", err.Error())
			return nil
		}
		rt.SourceFile = entryPath
		rt.Layer = layer
		rt.Scenario = scName
		if rt.Response.BodyFile != "" && rt.Response.Body == "" {
			bfKey := path.Clean(path.Join(path.Dir(entryPath), rt.Response.BodyFile))
			if bfBytes, ok := entries[bfKey]; ok {
				rt.Response.Body = string(bfBytes)
			} else {
				res.AddError(entryPath, rt.ID, "response.body_file", fmt.Sprintf("cannot read body_file %q in zip %q", rt.Response.BodyFile, zipPath))
			}
		}
		ValidateRoute(rt, cfg, layer == domain.LayerDefault, res)
		return rt
	}

	if asScenarioSource {
		if hasStructuredScenarios {
			for _, p := range mdPaths {
				if !strings.HasPrefix(p, "scenarios/") {
					continue
				}
				rest := strings.TrimPrefix(p, "scenarios/")
				slash := strings.IndexByte(rest, '/')
				if slash <= 0 {
					continue
				}
				scName := rest[:slash]
				relToSc := rest[slash+1:]
				if !scenarioRe.MatchString(scName) {
					res.AddError(p, "", "scenario", fmt.Sprintf("invalid scenario name %q", scName))
					continue
				}
				rt := parseZipMD(p, relToSc, domain.LayerScenario, scName)
				if rt == nil {
					continue
				}
				if seenByScenario[scName] == nil {
					seenByScenario[scName] = map[string]string{}
				}
				if prev, dup := seenByScenario[scName][rt.ID]; dup {
					res.AddError(p, rt.ID, "id", fmt.Sprintf("duplicate route id %q in scenario %q (already defined in %s)", rt.ID, scName, prev))
					continue
				}
				seenByScenario[scName][rt.ID] = p
				scenarios[scName] = append(scenarios[scName], rt)
			}
			return nil, scenarios
		}

		// Flat zip passed to --scenario-file: derive scenario name from zip filename.
		base := strings.TrimSuffix(filepath.Base(zipPath), filepath.Ext(zipPath))
		scName := deriveScenarioName(base)
		if !scenarioRe.MatchString(scName) {
			res.AddError(zipPath, "", "scenario", fmt.Sprintf("invalid derived scenario name %q from %q", scName, zipPath))
			return nil, scenarios
		}
		seenByScenario[scName] = map[string]string{}
		for _, p := range mdPaths {
			rt := parseZipMD(p, p, domain.LayerScenario, scName)
			if rt == nil {
				continue
			}
			if prev, dup := seenByScenario[scName][rt.ID]; dup {
				res.AddError(p, rt.ID, "id", fmt.Sprintf("duplicate route id %q in scenario %q (already defined in %s)", rt.ID, scName, prev))
				continue
			}
			seenByScenario[scName][rt.ID] = p
			scenarios[scName] = append(scenarios[scName], rt)
		}
		return nil, scenarios
	}

	// Loaded via --mocks <bundle.zip>
	for _, p := range mdPaths {
		if hasStructured {
			switch {
			case strings.HasPrefix(p, "default/"):
				rel := strings.TrimPrefix(p, "default/")
				rt := parseZipMD(p, rel, domain.LayerDefault, "")
				if rt == nil {
					continue
				}
				if prev, dup := seenDefault[rt.ID]; dup {
					res.AddError(p, rt.ID, "id", fmt.Sprintf("duplicate route id %q (already defined in %s)", rt.ID, prev))
					continue
				}
				seenDefault[rt.ID] = p
				defaults = append(defaults, rt)
			case strings.HasPrefix(p, "scenarios/"):
				rest := strings.TrimPrefix(p, "scenarios/")
				slash := strings.IndexByte(rest, '/')
				if slash <= 0 {
					continue
				}
				scName := rest[:slash]
				rel := rest[slash+1:]
				if !scenarioRe.MatchString(scName) {
					res.AddError(p, "", "scenario", fmt.Sprintf("invalid scenario name %q", scName))
					continue
				}
				rt := parseZipMD(p, rel, domain.LayerScenario, scName)
				if rt == nil {
					continue
				}
				if seenByScenario[scName] == nil {
					seenByScenario[scName] = map[string]string{}
				}
				if prev, dup := seenByScenario[scName][rt.ID]; dup {
					res.AddError(p, rt.ID, "id", fmt.Sprintf("duplicate route id %q in scenario %q (already defined in %s)", rt.ID, scName, prev))
					continue
				}
				seenByScenario[scName][rt.ID] = p
				scenarios[scName] = append(scenarios[scName], rt)
			}
			continue
		}
		// Flat zip: load all .md entries as default routes.
		rt := parseZipMD(p, p, domain.LayerDefault, "")
		if rt == nil {
			continue
		}
		if prev, dup := seenDefault[rt.ID]; dup {
			res.AddError(p, rt.ID, "id", fmt.Sprintf("duplicate route id %q (already defined in %s)", rt.ID, prev))
			continue
		}
		seenDefault[rt.ID] = p
		defaults = append(defaults, rt)
	}
	return defaults, scenarios
}

func isIgnoredZipMarkdown(p string) bool {
	parts := strings.Split(p, "/")
	for _, seg := range parts {
		if strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

func deriveScenarioName(raw string) string {
	raw = strings.TrimSpace(raw)
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "._-")
}

func normalizeConfigDefaults(cfg *domain.Config) {
	if cfg.Bypass.Header == "" {
		cfg.Bypass.Header = "X-Mock-Bypass"
	}
	if cfg.ScenarioHeader == "" {
		cfg.ScenarioHeader = "X-Mock-Scenario"
	}
	if cfg.Inspector.MaxEvents <= 0 {
		cfg.Inspector.MaxEvents = 500
	}
	if cfg.Inspector.MaxBodyBytes <= 0 {
		cfg.Inspector.MaxBodyBytes = 262144
	}
	if cfg.FallbackProxy.Timeout == "" {
		cfg.FallbackProxy.Timeout = "15s"
	}
	if cfg.AuthPresets == nil {
		cfg.AuthPresets = map[string]domain.AuthConfig{}
	}
}

func loadRoutesTree(rootDir, mocksRoot string, layer domain.Layer, scenario string, cfg *domain.Config, res *ValidationResult) []*domain.Route {
	var files []string
	_ = filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != rootDir && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			return nil
		}
		if strings.EqualFold(filepath.Ext(name), ".md") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)

	seenIDs := map[string]string{}
	var routes []*domain.Route

	for _, fullPath := range files {
		relToMocks, _ := filepath.Rel(mocksRoot, fullPath)
		relToRoot, _ := filepath.Rel(rootDir, fullPath)
		relToMocks = filepath.ToSlash(relToMocks)
		relToRoot = filepath.ToSlash(relToRoot)

		raw, err := os.ReadFile(fullPath)
		if err != nil {
			res.AddError(relToMocks, "", "", fmt.Sprintf("read file: %v", err))
			continue
		}
		route, err := ParseMarkdown(raw, relToRoot)
		if err != nil {
			res.AddError(relToMocks, "", "", err.Error())
			continue
		}
		route.SourceFile = relToMocks
		route.Layer = layer
		route.Scenario = scenario

		// Load response.body_file relative to the .md file if specified
		if route.Response.BodyFile != "" && route.Response.Body == "" {
			bfPath := filepath.Join(filepath.Dir(fullPath), route.Response.BodyFile)
			bfBytes, err := os.ReadFile(bfPath)
			if err != nil {
				res.AddError(relToMocks, route.ID, "response.body_file", fmt.Sprintf("cannot read body_file %q: %v", route.Response.BodyFile, err))
			} else {
				route.Response.Body = string(bfBytes)
			}
		}

		if prev, dup := seenIDs[route.ID]; dup {
			res.AddError(relToMocks, route.ID, "id", fmt.Sprintf("duplicate route id %q (already defined in %s)", route.ID, prev))
			continue
		}
		seenIDs[route.ID] = relToMocks

		ValidateRoute(route, cfg, layer == domain.LayerDefault, res)
		routes = append(routes, route)
	}

	return routes
}

// ValidateRoute validates a single domain.Route against specs/03-markdown-dsl.md Section 9.
func ValidateRoute(r *domain.Route, cfg *domain.Config, isStaticDefault bool, res *ValidationResult) {
	file := r.SourceFile
	if file == "" {
		file = r.ID
	}

	if r.ID == "" || !routeIDRe.MatchString(r.ID) {
		res.AddError(file, r.ID, "id", fmt.Sprintf("invalid route id %q", r.ID))
	}

	switch r.Mode {
	case domain.ModeMock, domain.ModeProxy, domain.ModeOff, domain.ModeSSE, domain.ModeWS:
	default:
		res.AddError(file, r.ID, "mode", fmt.Sprintf("invalid mode %q (must be mock, proxy, off, sse, or ws)", r.Mode))
	}

	if !validMethods[strings.ToUpper(r.Match.Method)] {
		res.AddError(file, r.ID, "match.method", fmt.Sprintf("invalid or missing method %q", r.Match.Method))
	}

	if r.Match.Path == "" || !strings.HasPrefix(r.Match.Path, "/") {
		res.AddError(file, r.ID, "match.path", fmt.Sprintf("match.path %q must start with '/'", r.Match.Path))
	} else {
		segs := strings.Split(strings.TrimPrefix(r.Match.Path, "/"), "/")
		for i, seg := range segs {
			if strings.Contains(seg, "*") && (seg != "*" || i != len(segs)-1) {
				res.AddError(file, r.ID, "match.path", fmt.Sprintf("wildcard '*' is only allowed as the final path segment in %q", r.Match.Path))
			}
		}
	}

	validateMatcherMap(file, r.ID, "match.headers", r.Match.Headers, res)
	validateMatcherMap(file, r.ID, "match.query", r.Match.Query, res)

	if r.Match.When != "" {
		if _, err := expr.Compile(r.Match.When); err != nil {
			res.AddError(file, r.ID, "match.when", err.Error())
		}
	}

	if r.Times < 0 {
		res.AddError(file, r.ID, "times", "times must be >= 0")
	}
	if r.TTL != "" {
		if _, _, err := domain.ParseDurationRange(r.TTL); err != nil {
			res.AddError(file, r.ID, "ttl", err.Error())
		}
	}
	if isStaticDefault && (r.Times > 0 || r.TTL != "") {
		res.AddWarning(file, r.ID, "times/ttl", "times/ttl in static default/ route is normally intended for runtime overrides")
	}

	// Proxy validation
	if r.Mode == domain.ModeProxy {
		hasTarget := (r.Proxy != nil && strings.TrimSpace(r.Proxy.Target) != "") ||
			(cfg != nil && strings.TrimSpace(cfg.FallbackProxy.Target) != "")
		if !hasTarget {
			res.AddError(file, r.ID, "proxy.target", "mode=proxy requires proxy.target or global fallback_proxy.target")
		}
	}
	if r.Proxy != nil {
		if r.Proxy.StripPrefix != "" && r.Proxy.RewritePath != "" {
			res.AddError(file, r.ID, "proxy", "strip_prefix and rewrite_path are mutually exclusive")
		}
		if r.Proxy.Timeout != "" {
			if _, _, err := domain.ParseDurationRange(r.Proxy.Timeout); err != nil {
				res.AddError(file, r.ID, "proxy.timeout", err.Error())
			}
		}
		if err := template.Validate(r.Proxy.RewritePath); err != nil {
			res.AddError(file, r.ID, "proxy.rewrite_path", err.Error())
		}
		for k, v := range r.Proxy.SetHeaders {
			if err := template.Validate(v); err != nil {
				res.AddError(file, r.ID, "proxy.set_headers."+k, err.Error())
			}
		}
	}

	// Request contract validation (## Request)
	if r.Request != nil {
		validateRequestSpec(file, r.ID, r.Request, res)
	}

	// Response validation
	if r.Mode == domain.ModeMock && !r.HasResponse && r.Response.Body == "" && r.Response.BodyFile == "" && r.Response.Status == 200 && len(r.Response.Headers) == 0 && r.SourceFile != "" {
		res.AddWarning(file, r.ID, "response", "mode=mock route has no '## Response' section (will default to 200 OK with empty body)")
	}
	if r.Response.Status != 0 && (r.Response.Status < 100 || r.Response.Status > 599) {
		res.AddError(file, r.ID, "response.status", fmt.Sprintf("status %d must be between 100 and 599", r.Response.Status))
	}
	if r.Response.Delay != "" {
		if _, _, err := domain.ParseDurationRange(r.Response.Delay); err != nil {
			res.AddError(file, r.ID, "response.delay", err.Error())
		}
	}
	for k, v := range r.Response.Headers {
		if err := template.Validate(v); err != nil {
			res.AddError(file, r.ID, "response.headers."+k, err.Error())
		}
	}
	if strings.ToLower(r.Response.BodyType) != "raw" {
		if err := template.Validate(r.Response.Body); err != nil {
			res.AddError(file, r.ID, "response.body", err.Error())
		}
	}

	// Stream validation (## Stream for mode: sse / mode: ws)
	if r.Mode == domain.ModeSSE || r.Mode == domain.ModeWS {
		if r.Stream == nil || r.Stream.IsEmpty() {
			res.AddWarning(file, r.ID, "stream", fmt.Sprintf("mode=%s route has no '## Stream' section", r.Mode))
		}
		if len(r.Chain) > 0 {
			res.AddWarning(file, r.ID, "chain", fmt.Sprintf("## Chain is not dispatched for mode=%s routes in v0.3", r.Mode))
		}
	}
	if r.Stream != nil {
		validateStreamSpec(file, r.ID, r.Stream, res)
	}

	// Chain validation
	declaredSteps := map[string]bool{}
	for i, step := range r.Chain {
		prefix := fmt.Sprintf("chain[%d]", i+1)
		if step.ID != "" {
			if !stepIDRe.MatchString(step.ID) {
				res.AddError(file, r.ID, prefix+".id", fmt.Sprintf("invalid step id %q", step.ID))
			} else if declaredSteps[step.ID] {
				res.AddError(file, r.ID, prefix+".id", fmt.Sprintf("duplicate step id %q", step.ID))
			}
		}
		if !validChainMethods[strings.ToUpper(step.Method)] {
			res.AddError(file, r.ID, prefix+".method", fmt.Sprintf("invalid or missing method %q", step.Method))
		}
		if strings.TrimSpace(step.URL) == "" {
			res.AddError(file, r.ID, prefix+".url", "url is required")
		} else if err := template.Validate(step.URL); err != nil {
			res.AddError(file, r.ID, prefix+".url", err.Error())
		}
		if step.Delay != "" {
			if _, _, err := domain.ParseDurationRange(step.Delay); err != nil {
				res.AddError(file, r.ID, prefix+".delay", err.Error())
			}
		}
		if step.Timeout != "" {
			if _, _, err := domain.ParseDurationRange(step.Timeout); err != nil {
				res.AddError(file, r.ID, prefix+".timeout", err.Error())
			}
		}
		if step.RetryBackoff != "" {
			if _, _, err := domain.ParseDurationRange(step.RetryBackoff); err != nil {
				res.AddError(file, r.ID, prefix+".retry_backoff", err.Error())
			}
		}
		if step.Retries < 0 {
			res.AddError(file, r.ID, prefix+".retries", "retries must be >= 0")
		}
		if step.When != "" {
			if _, err := expr.Compile(step.When); err != nil {
				res.AddError(file, r.ID, prefix+".when", err.Error())
			} else {
				checkStepRefs(file, r.ID, prefix+".when", step.When, declaredSteps, res)
			}
		}
		for k, v := range step.Headers {
			if err := template.Validate(v); err != nil {
				res.AddError(file, r.ID, prefix+".headers."+k, err.Error())
			}
		}
		for k, v := range step.Query {
			if err := template.Validate(v); err != nil {
				res.AddError(file, r.ID, prefix+".query."+k, err.Error())
			}
		}
		if strings.ToLower(step.BodyType) != "raw" {
			if err := template.Validate(step.Body); err != nil {
				res.AddError(file, r.ID, prefix+".body", err.Error())
			}
		}
		if step.Auth != nil && step.Auth.Type != "" && step.Auth.Type != "none" {
			validateAuth(file, r.ID, prefix+".auth", step.Auth, cfg, res)
		}

		declaredSteps[fmt.Sprintf("%d", i+1)] = true
		if step.ID != "" {
			declaredSteps[step.ID] = true
		}
	}
}

func validateMatcherMap(file, routeID, field string, m map[string]string, res *ValidationResult) {
	for k, v := range m {
		if strings.HasPrefix(v, "~/") && strings.HasSuffix(v, "/") && len(v) > 3 {
			pattern := v[2 : len(v)-1]
			if _, err := regexp.Compile(pattern); err != nil {
				res.AddError(file, routeID, field+"."+k, fmt.Sprintf("invalid regex %q: %v", pattern, err))
			}
		}
	}
}

func validateAuth(file, routeID, field string, a *domain.AuthConfig, cfg *domain.Config, res *ValidationResult) {
	switch strings.ToLower(a.Type) {
	case "none", "":
	case "bearer":
		if err := template.Validate(a.Token); err != nil {
			res.AddError(file, routeID, field+".token", err.Error())
		}
	case "basic":
		if err := template.Validate(a.Username); err != nil {
			res.AddError(file, routeID, field+".username", err.Error())
		}
		if err := template.Validate(a.Password); err != nil {
			res.AddError(file, routeID, field+".password", err.Error())
		}
	case "api-key":
		if a.Header == "" && a.Query == "" {
			res.AddError(file, routeID, field, "api-key auth requires either header or query")
		}
		if err := template.Validate(a.Value); err != nil {
			res.AddError(file, routeID, field+".value", err.Error())
		}
	case "hmac-sha256":
		if a.Header == "" {
			res.AddError(file, routeID, field+".header", "hmac-sha256 auth requires header")
		}
		if err := template.Validate(a.Secret); err != nil {
			res.AddError(file, routeID, field+".secret", err.Error())
		}
	case "preset":
		if cfg == nil {
			res.AddError(file, routeID, field+".name", fmt.Sprintf("auth preset %q not found", a.Name))
			return
		}
		if _, ok := cfg.AuthPresets[a.Name]; !ok {
			res.AddError(file, routeID, field+".name", fmt.Sprintf("auth preset %q is not defined in _config.yaml", a.Name))
		}
	default:
		res.AddError(file, routeID, field+".type", fmt.Sprintf("unknown auth type %q", a.Type))
	}
}

var stepRefRe = regexp.MustCompile(`\bsteps\.([a-zA-Z0-9_]+)\b`)

var (
	validRequestTypes = map[string]bool{
		"": true, "string": true, "integer": true, "number": true,
		"boolean": true, "array": true, "object": true,
	}
	validRequestFormats = map[string]bool{
		"": true, "uuid": true, "email": true, "uri": true,
		"date": true, "date-time": true,
	}
)

func validateRequestSpec(file, routeID string, spec *domain.RequestSpec, res *ValidationResult) {
	if spec == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(spec.Validate)) {
	case "", "strict", "warn", "off":
	default:
		res.AddError(file, routeID, "request.validate", fmt.Sprintf("invalid validate mode %q (must be strict, warn, or off)", spec.Validate))
	}
	if spec.ErrorStatus != 0 && (spec.ErrorStatus < 400 || spec.ErrorStatus > 599) {
		res.AddError(file, routeID, "request.error_status", fmt.Sprintf("error_status %d must be between 400 and 599", spec.ErrorStatus))
	}

	validateFieldRuleMap(file, routeID, "request.headers", spec.Headers, res)
	validateFieldRuleMap(file, routeID, "request.query", spec.Query, res)
	validateFieldRuleMap(file, routeID, "request.body", spec.Body, res)
}

func validateFieldRuleMap(file, routeID, prefix string, rules map[string]domain.FieldRule, res *ValidationResult) {
	keys := make([]string, 0, len(rules))
	for k := range rules {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		rule := rules[k]
		field := prefix + "." + k
		typ := strings.ToLower(strings.TrimSpace(rule.Type))
		if !validRequestTypes[typ] {
			res.AddError(file, routeID, field+".type", fmt.Sprintf("unsupported field type %q", rule.Type))
		}
		format := strings.ToLower(strings.TrimSpace(rule.Format))
		if !validRequestFormats[format] {
			res.AddError(file, routeID, field+".format", fmt.Sprintf("unsupported format %q", rule.Format))
		}
		if rule.Pattern != "" {
			if _, err := regexp.Compile(rule.Pattern); err != nil {
				res.AddError(file, routeID, field+".pattern", fmt.Sprintf("invalid regex %q: %v", rule.Pattern, err))
			}
		}
		if rule.Min != nil && rule.Max != nil && *rule.Min > *rule.Max {
			res.AddError(file, routeID, field, fmt.Sprintf("min (%v) cannot be greater than max (%v)", *rule.Min, *rule.Max))
		}
		if rule.MinLength != nil && *rule.MinLength < 0 {
			res.AddError(file, routeID, field+".min_length", "min_length must be >= 0")
		}
		if rule.MaxLength != nil && *rule.MaxLength < 0 {
			res.AddError(file, routeID, field+".max_length", "max_length must be >= 0")
		}
		if rule.MinLength != nil && rule.MaxLength != nil && *rule.MinLength > *rule.MaxLength {
			res.AddError(file, routeID, field, fmt.Sprintf("min_length (%d) cannot be greater than max_length (%d)", *rule.MinLength, *rule.MaxLength))
		}
		if rule.MinItems != nil && *rule.MinItems < 0 {
			res.AddError(file, routeID, field+".min_items", "min_items must be >= 0")
		}
		if rule.MaxItems != nil && *rule.MaxItems < 0 {
			res.AddError(file, routeID, field+".max_items", "max_items must be >= 0")
		}
		if rule.MinItems != nil && rule.MaxItems != nil && *rule.MinItems > *rule.MaxItems {
			res.AddError(file, routeID, field, fmt.Sprintf("min_items (%d) cannot be greater than max_items (%d)", *rule.MinItems, *rule.MaxItems))
		}

		// Non-blocking warnings for constraints mismatched with declared type.
		if typ != "" {
			if (rule.Min != nil || rule.Max != nil) && typ != "integer" && typ != "number" {
				res.AddWarning(file, routeID, field, fmt.Sprintf("min/max constraints are ignored for type %q", typ))
			}
			if (rule.MinLength != nil || rule.MaxLength != nil || rule.Pattern != "" || format != "") && typ != "string" {
				res.AddWarning(file, routeID, field, fmt.Sprintf("string constraints (min_length/max_length/pattern/format) are ignored for type %q", typ))
			}
			if (rule.MinItems != nil || rule.MaxItems != nil) && typ != "array" {
				res.AddWarning(file, routeID, field, fmt.Sprintf("min_items/max_items constraints are ignored for type %q", typ))
			}
		}
	}
}

func validateStreamSpec(file, routeID string, spec *domain.StreamSpec, res *ValidationResult) {
	if spec == nil {
		return
	}
	if spec.Heartbeat != "" {
		if _, _, err := domain.ParseDurationRange(spec.Heartbeat); err != nil {
			res.AddError(file, routeID, "stream.heartbeat", err.Error())
		}
	}
	if spec.CloseAfter != "" {
		if _, _, err := domain.ParseDurationRange(spec.CloseAfter); err != nil {
			res.AddError(file, routeID, "stream.close_after", err.Error())
		}
	}
	if spec.CloseCode != 0 && (spec.CloseCode < 1000 || spec.CloseCode > 4999) {
		res.AddError(file, routeID, "stream.close_code", fmt.Sprintf("close_code %d must be between 1000 and 4999", spec.CloseCode))
	}

	for i, ev := range spec.Events {
		prefix := fmt.Sprintf("stream.events[%d]", i)
		if ev.Delay != "" {
			if _, _, err := domain.ParseDurationRange(ev.Delay); err != nil {
				res.AddError(file, routeID, prefix+".delay", err.Error())
			}
		}
		if ev.When != "" {
			if _, err := expr.Compile(ev.When); err != nil {
				res.AddError(file, routeID, prefix+".when", err.Error())
			}
		}
		switch strings.ToLower(strings.TrimSpace(ev.Type)) {
		case "", "json", "text":
		default:
			res.AddError(file, routeID, prefix+".type", fmt.Sprintf("unsupported SSE event type %q (must be json or text)", ev.Type))
		}
		if err := template.Validate(ev.Event); err != nil {
			res.AddError(file, routeID, prefix+".event", err.Error())
		}
		if err := template.Validate(ev.ID); err != nil {
			res.AddError(file, routeID, prefix+".id", err.Error())
		}
		if s, ok := ev.Data.(string); ok {
			if err := template.Validate(s); err != nil {
				res.AddError(file, routeID, prefix+".data", err.Error())
			}
		}
	}

	for i, msg := range spec.OnConnect {
		prefix := fmt.Sprintf("stream.on_connect[%d]", i)
		if msg.Delay != "" {
			if _, _, err := domain.ParseDurationRange(msg.Delay); err != nil {
				res.AddError(file, routeID, prefix+".delay", err.Error())
			}
		}
		switch strings.ToLower(strings.TrimSpace(msg.Type)) {
		case "", "text", "json", "binary":
		default:
			res.AddError(file, routeID, prefix+".type", fmt.Sprintf("unsupported WebSocket message type %q (must be text, json, or binary)", msg.Type))
		}
		if s, ok := msg.Data.(string); ok {
			if err := template.Validate(s); err != nil {
				res.AddError(file, routeID, prefix+".data", err.Error())
			}
		}
	}

	for i, rule := range spec.OnMessage {
		prefix := fmt.Sprintf("stream.on_message[%d]", i)
		if rule.When != "" {
			if _, err := expr.Compile(rule.When); err != nil {
				res.AddError(file, routeID, prefix+".when", err.Error())
			}
		}
		if rule.Delay != "" {
			if _, _, err := domain.ParseDurationRange(rule.Delay); err != nil {
				res.AddError(file, routeID, prefix+".delay", err.Error())
			}
		}
		switch strings.ToLower(strings.TrimSpace(rule.Type)) {
		case "", "text", "json", "binary":
		default:
			res.AddError(file, routeID, prefix+".type", fmt.Sprintf("unsupported WebSocket message type %q (must be text, json, or binary)", rule.Type))
		}
		if s, ok := rule.Data.(string); ok {
			if err := template.Validate(s); err != nil {
				res.AddError(file, routeID, prefix+".data", err.Error())
			}
		}
	}
}

func checkStepRefs(file, routeID, field, text string, declared map[string]bool, res *ValidationResult) {
	matches := stepRefRe.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		ref := m[1]
		if !declared[ref] {
			res.AddWarning(file, routeID, field, fmt.Sprintf("references steps.%s before it is declared", ref))
		}
	}
}
