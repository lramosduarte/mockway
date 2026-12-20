package openapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/parser"
)

const (
	maxRemoteSpecBytes = 20 * 1024 * 1024 // 20 MB
	remoteFetchTimeout = 30 * time.Second
)

// ImportOptions controls how OpenAPI / Redoc documents are converted into Mockway routes.
type ImportOptions struct {
	Input              string
	OutDir             string
	ValidateMode       string // warn (default) | strict | off
	ErrorStatus        int    // optional override; 0 leaves default (400)
	WithErrorScenarios bool
	BasePath           string
	FlattenDepth       int // default 4
	IncludeTags        []string
	ExcludeTags        []string
	Overwrite          bool
	DryRun             bool
}

// ImportReport summarizes generated files, skipped files, and warnings.
type ImportReport struct {
	DefaultFiles  []string `json:"default_files"`
	ScenarioFiles []string `json:"scenario_files"`
	Warnings      []string `json:"warnings,omitempty"`
	Skipped       []string `json:"skipped,omitempty"`
}

// LoadSpecSource reads a spec from a local file path or an http/https URL (30s timeout, 20 MB cap).
func LoadSpecSource(ctx context.Context, input string) ([]byte, string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, "", fmt.Errorf("input path or URL is required")
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		client := &http.Client{Timeout: remoteFetchTimeout}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmed, nil)
		if err != nil {
			return nil, trimmed, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, trimmed, fmt.Errorf("fetch %s: %w", trimmed, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, trimmed, fmt.Errorf("fetch %s: unexpected HTTP status %d", trimmed, resp.StatusCode)
		}
		limited := io.LimitReader(resp.Body, maxRemoteSpecBytes+1)
		data, err := io.ReadAll(limited)
		if err != nil {
			return nil, trimmed, fmt.Errorf("read %s: %w", trimmed, err)
		}
		if len(data) > maxRemoteSpecBytes {
			return nil, trimmed, fmt.Errorf("remote spec exceeds %d byte limit", maxRemoteSpecBytes)
		}
		return data, trimmed, nil
	}

	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		absPath = trimmed
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, absPath, fmt.Errorf("read %s: %w", trimmed, err)
	}
	return data, absPath, nil
}

// ImportOpenAPI parses an OpenAPI 3.0/3.1 YAML or JSON document and produces default routes
// and optional error scenario routes.
func ImportOpenAPI(_ context.Context, raw []byte, opts ImportOptions) (*ImportReport, []*domain.Route, map[string][]*domain.Route, error) {
	var rawDoc any
	if err := yaml.Unmarshal(raw, &rawDoc); err != nil {
		return nil, nil, nil, fmt.Errorf("parse OpenAPI document: %w", err)
	}
	doc, ok := normalizeYAMLToJSONTypes(rawDoc).(map[string]any)
	if !ok {
		return nil, nil, nil, fmt.Errorf("OpenAPI document root must be a YAML/JSON object")
	}

	version, _ := doc["openapi"].(string)
	if !strings.HasPrefix(version, "3.") {
		return nil, nil, nil, fmt.Errorf("unsupported OpenAPI version %q (only OpenAPI 3.x is supported)", version)
	}

	pathsObj, ok := doc["paths"].(map[string]any)
	if !ok || len(pathsObj) == 0 {
		return nil, nil, nil, fmt.Errorf("OpenAPI document contains no paths")
	}

	if opts.ValidateMode == "" {
		opts.ValidateMode = "warn"
	}
	if opts.FlattenDepth <= 0 {
		opts.FlattenDepth = 4
	}

	basePath := strings.TrimRight(strings.TrimSpace(opts.BasePath), "/")
	if basePath == "" {
		basePath = extractServerBasePath(doc)
	}

	report := &ImportReport{}
	var defaults []*domain.Route
	scenarios := map[string][]*domain.Route{}
	usedIDs := map[string]bool{}

	pathKeys := make([]string, 0, len(pathsObj))
	for p := range pathsObj {
		pathKeys = append(pathKeys, p)
	}
	sort.Strings(pathKeys)

	httpMethods := []string{"get", "post", "put", "patch", "delete", "head", "options"}

	for _, rawPath := range pathKeys {
		pathItem, ok := pathsObj[rawPath].(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := pathItem["$ref"].(string); ok && ref != "" {
			if resolved, found := resolveRef(ref, doc); found {
				pathItem = resolved
			}
		}
		pathLevelParams := collectParameters(pathItem["parameters"], doc)

		for _, m := range httpMethods {
			op, ok := pathItem[m].(map[string]any)
			if !ok {
				continue
			}

			opTags := toStringSlice(op["tags"])
			if !matchesTagFilters(opTags, opts.IncludeTags, opts.ExcludeTags) {
				continue
			}

			method := strings.ToUpper(m)
			mockPath := convertOpenAPIPath(basePath, rawPath)
			routeID := buildRouteID(op, method, mockPath, usedIDs)
			usedIDs[routeID] = true

			routeName := strings.TrimSpace(stringField(op, "summary"))
			if routeName == "" {
				routeName = routeID
			}
			description := strings.TrimSpace(stringField(op, "description"))

			// Merge path-level and operation-level parameters (operation overrides path).
			opParams := mergeParameters(pathLevelParams, collectParameters(op["parameters"], doc))
			reqSpec := buildRequestSpec(opParams, op["requestBody"], doc, opts)

			// Pick default response (lowest 2xx, fallback "default", fallback 200).
			responsesMap, _ := op["responses"].(map[string]any)
			defStatus, defResp := selectPrimaryResponse(responsesMap, doc)
			respSpec := buildResponseSpec(defStatus, defResp, doc, opts.FlattenDepth)

			route := &domain.Route{
				ID:          routeID,
				Name:        routeName,
				Description: description,
				Mode:        domain.ModeMock,
				Tags:        opTags,
				Match: domain.MatchConfig{
					Method: method,
					Path:   mockPath,
				},
				Request:     reqSpec,
				HasRequest:  reqSpec != nil,
				Response:    respSpec,
				HasResponse: true,
			}

			// Validate generated route before accepting it.
			cfg := domain.DefaultConfig()
			var vr parser.ValidationResult
			parser.ValidateRoute(route, &cfg, true, &vr)
			for _, w := range vr.Warnings {
				report.Warnings = append(report.Warnings, w.Error())
			}
			if vr.HasErrors() {
				for _, e := range vr.Errors {
					report.Warnings = append(report.Warnings, "skipped invalid generated route: "+e.Error())
				}
				report.Skipped = append(report.Skipped, routeID)
				continue
			}

			defaults = append(defaults, route)

			// Optional error scenarios grouped by status code (scenarios/error-<status>/<route-id>.md).
			if opts.WithErrorScenarios && len(responsesMap) > 0 {
				errCodes := sortedErrorStatusCodes(responsesMap)
				for _, code := range errCodes {
					rawResp, ok := responsesMap[strconv.Itoa(code)].(map[string]any)
					if !ok {
						continue
					}
					errRespObj := resolveMaybeRef(rawResp, doc)
					errRespSpec := buildResponseSpec(code, errRespObj, doc, opts.FlattenDepth)
					scName := fmt.Sprintf("error-%d", code)
					errRoute := &domain.Route{
						ID:          routeID,
						Name:        fmt.Sprintf("%s (HTTP %d)", routeName, code),
						Description: strings.TrimSpace(stringField(errRespObj, "description")),
						Mode:        domain.ModeMock,
						Tags:        opTags,
						Match: domain.MatchConfig{
							Method: method,
							Path:   mockPath,
						},
						Response:    errRespSpec,
						HasResponse: true,
						Layer:       domain.LayerScenario,
						Scenario:    scName,
					}
					scenarios[scName] = append(scenarios[scName], errRoute)
				}
			}
		}
	}

	return report, defaults, scenarios, nil
}

// WriteImportedRoutes serializes and writes imported routes into opts.OutDir (unless opts.DryRun).
func WriteImportedRoutes(report *ImportReport, defaults []*domain.Route, scenarios map[string][]*domain.Route, opts ImportOptions) error {
	if opts.OutDir == "" {
		return fmt.Errorf("out directory is required")
	}

	writeOne := func(relPath string, r *domain.Route, isScenario bool) error {
		fullPath := filepath.Join(opts.OutDir, relPath)
		if !opts.Overwrite {
			if _, err := os.Stat(fullPath); err == nil {
				report.Skipped = append(report.Skipped, filepath.ToSlash(relPath))
				report.Warnings = append(report.Warnings, fmt.Sprintf("file already exists (use --overwrite to replace): %s", filepath.ToSlash(relPath)))
				return nil
			}
		}
		md, err := parser.SerializeMarkdown(r)
		if err != nil {
			return fmt.Errorf("serialize %s: %w", r.ID, err)
		}
		if !opts.DryRun {
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(fullPath, []byte(md), 0o644); err != nil {
				return err
			}
		}
		if isScenario {
			report.ScenarioFiles = append(report.ScenarioFiles, filepath.ToSlash(relPath))
		} else {
			report.DefaultFiles = append(report.DefaultFiles, filepath.ToSlash(relPath))
		}
		return nil
	}

	for _, r := range defaults {
		rel := filepath.Join("default", routeFilename(r.ID)+".md")
		if err := writeOne(rel, r, false); err != nil {
			return err
		}
	}

	scNames := make([]string, 0, len(scenarios))
	for name := range scenarios {
		scNames = append(scNames, name)
	}
	sort.Strings(scNames)
	for _, scName := range scNames {
		for _, r := range scenarios[scName] {
			rel := filepath.Join("scenarios", scName, routeFilename(r.ID)+".md")
			if err := writeOne(rel, r, true); err != nil {
				return err
			}
		}
	}

	return nil
}

func extractServerBasePath(doc map[string]any) string {
	servers, ok := doc["servers"].([]any)
	if !ok || len(servers) == 0 {
		return ""
	}
	first, ok := servers[0].(map[string]any)
	if !ok {
		return ""
	}
	rawURL, _ := first["url"].(string)
	if rawURL == "" {
		return ""
	}
	if strings.HasPrefix(rawURL, "/") {
		return strings.TrimRight(rawURL, "/")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "/" {
		return ""
	}
	return p
}

var openAPIParamRe = regexp.MustCompile(`\{([a-zA-Z0-9_.-]+)\}`)

func convertOpenAPIPath(basePath, rawPath string) string {
	converted := openAPIParamRe.ReplaceAllString(rawPath, ":$1")
	if !strings.HasPrefix(converted, "/") {
		converted = "/" + converted
	}
	if basePath != "" && basePath != "/" {
		if !strings.HasPrefix(basePath, "/") {
			basePath = "/" + basePath
		}
		converted = strings.TrimRight(basePath, "/") + converted
	}
	return converted
}

var nonIDCharsRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func buildRouteID(op map[string]any, method, mockPath string, used map[string]bool) string {
	base := strings.TrimSpace(stringField(op, "operationId"))
	if base != "" {
		base = nonIDCharsRe.ReplaceAllString(base, "-")
		base = strings.Trim(base, "-._")
	}
	if base == "" {
		slug := strings.Trim(mockPath, "/")
		slug = strings.ReplaceAll(slug, ":", "by-")
		slug = nonIDCharsRe.ReplaceAllString(slug, "-")
		slug = strings.Trim(slug, "-._")
		if slug == "" {
			slug = "root"
		}
		base = strings.ToLower(method) + "-" + slug
	}
	if !used[base] {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if !used[cand] {
			return cand
		}
	}
}

func routeFilename(routeID string) string {
	safe := strings.ReplaceAll(routeID, "/", "-")
	safe = nonIDCharsRe.ReplaceAllString(safe, "-")
	safe = strings.Trim(safe, "-._")
	if safe == "" {
		return "route"
	}
	return safe
}

func collectParameters(raw any, doc map[string]any) []map[string]any {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, resolveMaybeRef(m, doc))
		}
	}
	return out
}

func mergeParameters(base, override []map[string]any) []map[string]any {
	type key struct{ in, name string }
	idx := map[key]int{}
	var out []map[string]any
	for _, p := range base {
		k := key{strings.ToLower(stringField(p, "in")), stringField(p, "name")}
		idx[k] = len(out)
		out = append(out, p)
	}
	for _, p := range override {
		k := key{strings.ToLower(stringField(p, "in")), stringField(p, "name")}
		if pos, ok := idx[k]; ok {
			out[pos] = p
		} else {
			idx[k] = len(out)
			out = append(out, p)
		}
	}
	return out
}

func buildRequestSpec(params []map[string]any, rawReqBody any, doc map[string]any, opts ImportOptions) *domain.RequestSpec {
	spec := &domain.RequestSpec{
		Validate:    opts.ValidateMode,
		ErrorStatus: opts.ErrorStatus,
		Headers:     map[string]domain.FieldRule{},
		Query:       map[string]domain.FieldRule{},
		Body:        map[string]domain.FieldRule{},
	}

	for _, p := range params {
		in := strings.ToLower(stringField(p, "in"))
		name := stringField(p, "name")
		if name == "" {
			continue
		}
		if in != "header" && in != "query" {
			continue
		}
		schema, _ := p["schema"].(map[string]any)
		rule := schemaToFieldRule(resolveSchema(schema, doc, nil))
		if req, _ := p["required"].(bool); req {
			rule.Required = true
		}
		if desc := stringField(p, "description"); desc != "" && rule.Description == "" {
			rule.Description = desc
		}
		if in == "header" {
			spec.Headers[strings.ToLower(name)] = rule
		} else {
			spec.Query[name] = rule
		}
	}

	if rbMap, ok := rawReqBody.(map[string]any); ok {
		rb := resolveMaybeRef(rbMap, doc)
		if content, ok := rb["content"].(map[string]any); ok {
			if mt := pickJSONMediaType(content); mt != nil {
				if schema, ok := mt["schema"].(map[string]any); ok {
					flattenObjectSchema("", schema, doc, opts.FlattenDepth, map[string]bool{}, spec.Body)
				}
			}
		}
	}

	if len(spec.Headers) == 0 {
		spec.Headers = nil
	}
	if len(spec.Query) == 0 {
		spec.Query = nil
	}
	if len(spec.Body) == 0 {
		spec.Body = nil
	}
	if spec.Headers == nil && spec.Query == nil && spec.Body == nil {
		return nil
	}
	return spec
}

func flattenObjectSchema(prefix string, schema map[string]any, doc map[string]any, depth int, seen map[string]bool, dst map[string]domain.FieldRule) {
	if schema == nil || depth <= 0 {
		return
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		if seen[ref] {
			return
		}
		nextSeen := copyBoolMap(seen)
		nextSeen[ref] = true
		if target, found := resolveRef(ref, doc); found {
			flattenObjectSchema(prefix, target, doc, depth, nextSeen, dst)
		}
		return
	}

	resolved := resolveSchema(schema, doc, seen)
	props, _ := resolved["properties"].(map[string]any)
	reqSet := map[string]bool{}
	for _, r := range toStringSlice(resolved["required"]) {
		reqSet[r] = true
	}

	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		propRaw, ok := props[k].(map[string]any)
		if !ok {
			continue
		}
		prop := resolveSchema(propRaw, doc, seen)
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		typ, _ := extractSchemaType(prop)
		if typ == "object" && depth > 1 {
			if subProps, ok := prop["properties"].(map[string]any); ok && len(subProps) > 0 {
				if reqSet[k] {
					// Record parent object presence if required, and also flatten its children.
					parentRule := schemaToFieldRule(prop)
					parentRule.Required = true
					dst[fullKey] = parentRule
				}
				flattenObjectSchema(fullKey, prop, doc, depth-1, seen, dst)
				continue
			}
		}
		rule := schemaToFieldRule(prop)
		if reqSet[k] {
			rule.Required = true
		}
		dst[fullKey] = rule
	}
}

func schemaToFieldRule(schema map[string]any) domain.FieldRule {
	if schema == nil {
		return domain.FieldRule{}
	}
	typ, nullable := extractSchemaType(schema)
	rule := domain.FieldRule{
		Type:        typ,
		Nullable:    nullable,
		Default:     schema["default"],
		Description: strings.TrimSpace(stringField(schema, "description")),
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		rule.Enum = enum
	}
	if minV, ok := asFloat(schema["minimum"]); ok {
		v := minV
		rule.Min = &v
	}
	if maxV, ok := asFloat(schema["maximum"]); ok {
		v := maxV
		rule.Max = &v
	}
	if minL, ok := asInt(schema["minLength"]); ok {
		v := minL
		rule.MinLength = &v
	}
	if maxL, ok := asInt(schema["maxLength"]); ok {
		v := maxL
		rule.MaxLength = &v
	}
	if pat, ok := schema["pattern"].(string); ok && pat != "" {
		if _, err := regexp.Compile(pat); err == nil {
			rule.Pattern = pat
		}
	}
	if format, ok := schema["format"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(format)) {
		case "uuid", "email", "uri", "date", "date-time":
			rule.Format = strings.ToLower(strings.TrimSpace(format))
		}
	}
	if minI, ok := asInt(schema["minItems"]); ok {
		v := minI
		rule.MinItems = &v
	}
	if maxI, ok := asInt(schema["maxItems"]); ok {
		v := maxI
		rule.MaxItems = &v
	}
	return rule
}

func selectPrimaryResponse(responses map[string]any, doc map[string]any) (int, map[string]any) {
	if len(responses) == 0 {
		return 200, nil
	}
	bestCode := 0
	var bestObj map[string]any
	for codeStr, raw := range responses {
		code, err := strconv.Atoi(codeStr)
		if err != nil || code < 200 || code >= 300 {
			continue
		}
		if bestCode == 0 || code < bestCode {
			if m, ok := raw.(map[string]any); ok {
				bestCode = code
				bestObj = resolveMaybeRef(m, doc)
			}
		}
	}
	if bestCode != 0 {
		return bestCode, bestObj
	}
	if def, ok := responses["default"].(map[string]any); ok {
		return 200, resolveMaybeRef(def, doc)
	}
	return 200, nil
}

func sortedErrorStatusCodes(responses map[string]any) []int {
	var codes []int
	for codeStr := range responses {
		code, err := strconv.Atoi(codeStr)
		if err != nil || code < 400 || code > 599 {
			continue
		}
		codes = append(codes, code)
	}
	sort.Ints(codes)
	return codes
}

func buildResponseSpec(status int, respObj map[string]any, doc map[string]any, depth int) domain.ResponseSpec {
	spec := domain.ResponseSpec{
		Status: status,
	}
	if status == 0 {
		spec.Status = 200
	}
	if respObj == nil || spec.Status == 204 {
		return spec
	}
	content, _ := respObj["content"].(map[string]any)
	if len(content) == 0 {
		return spec
	}
	if mt := pickJSONMediaType(content); mt != nil {
		ex := extractMediaTypeExample(mt, doc, depth)
		if ex != nil {
			b, err := json.MarshalIndent(ex, "", "  ")
			if err == nil {
				spec.BodyType = "json"
				spec.Body = string(b)
				spec.Headers = map[string]string{"content-type": "application/json"}
			}
		}
		return spec
	}
	// Fallback to first text/plain or other media type
	for ct, rawMT := range content {
		mt, ok := rawMT.(map[string]any)
		if !ok {
			continue
		}
		if ex := extractMediaTypeExample(mt, doc, depth); ex != nil {
			spec.BodyType = "text"
			if s, ok := ex.(string); ok {
				spec.Body = s
			} else if b, err := json.Marshal(ex); err == nil {
				spec.Body = string(b)
			}
			spec.Headers = map[string]string{"content-type": ct}
			return spec
		}
	}
	return spec
}

func pickJSONMediaType(content map[string]any) map[string]any {
	if mt, ok := content["application/json"].(map[string]any); ok {
		return mt
	}
	keys := make([]string, 0, len(content))
	for k := range content {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(strings.ToLower(k), "json") {
			if mt, ok := content[k].(map[string]any); ok {
				return mt
			}
		}
	}
	return nil
}

func extractMediaTypeExample(mt map[string]any, doc map[string]any, depth int) any {
	if ex, ok := mt["example"]; ok && ex != nil {
		return ex
	}
	if examples, ok := mt["examples"].(map[string]any); ok && len(examples) > 0 {
		keys := make([]string, 0, len(examples))
		for k := range examples {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if exObj, ok := examples[k].(map[string]any); ok {
				exObj = resolveMaybeRef(exObj, doc)
				if val, ok := exObj["value"]; ok && val != nil {
					return val
				}
			}
		}
	}
	if schema, ok := mt["schema"].(map[string]any); ok {
		return SynthesizeExample(schema, doc, depth+2, nil)
	}
	return nil
}

func resolveMaybeRef(obj map[string]any, doc map[string]any) map[string]any {
	if obj == nil {
		return nil
	}
	if ref, ok := obj["$ref"].(string); ok && ref != "" {
		if resolved, found := resolveRef(ref, doc); found {
			return resolved
		}
	}
	return obj
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func matchesTagFilters(tags, include, exclude []string) bool {
	if len(include) > 0 {
		matched := false
		for _, inc := range include {
			for _, t := range tags {
				if strings.EqualFold(t, inc) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	for _, exc := range exclude {
		for _, t := range tags {
			if strings.EqualFold(t, exc) {
				return false
			}
		}
	}
	return true
}
