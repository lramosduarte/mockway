package openapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/parser"
)

// ExportOptions controls OpenAPI 3.1 generation from Mockway routes.
type ExportOptions struct {
	Title            string
	Version          string
	ServerURL        string
	Format           string // "yaml" (default) | "json"
	IncludeScenarios bool
	Scenario         string // optional single scenario filter
}

// ExportOpenAPI generates an OpenAPI 3.1.0 document from a LoadedMocks snapshot.
func ExportOpenAPI(loaded *parser.LoadedMocks, opts ExportOptions) ([]byte, []string, error) {
	if loaded == nil {
		return nil, nil, fmt.Errorf("loaded mocks cannot be nil")
	}
	return ExportOpenAPIFromRoutes(loaded.Defaults, loaded.Scenarios, opts)
}

// ExportOpenAPIFromRoutes generates an OpenAPI 3.1.0 document directly from default routes and scenarios.
func ExportOpenAPIFromRoutes(defaults []*domain.Route, scenarios map[string]*domain.Scenario, opts ExportOptions) ([]byte, []string, error) {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "Mockway API"
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "1.0.0"
	}
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "yaml"
	}
	if format != "yaml" && format != "json" {
		return nil, nil, fmt.Errorf("unsupported export format %q (must be yaml or json)", format)
	}

	var warnings []string
	paths := map[string]map[string]any{}

	type routeEntry struct {
		route    *domain.Route
		scenario string
	}

	var entries []routeEntry
	if opts.Scenario != "" {
		sc, ok := scenarios[opts.Scenario]
		if !ok {
			return nil, nil, fmt.Errorf("scenario %q not found", opts.Scenario)
		}
		for _, r := range sc.Routes {
			entries = append(entries, routeEntry{route: r, scenario: sc.Name})
		}
	} else {
		// Sort defaults deterministically (lowest priority first so base route defines primary contract).
		sortedDefaults := append([]*domain.Route(nil), defaults...)
		sort.Slice(sortedDefaults, func(i, j int) bool {
			if sortedDefaults[i].Priority != sortedDefaults[j].Priority {
				return sortedDefaults[i].Priority < sortedDefaults[j].Priority
			}
			return sortedDefaults[i].ID < sortedDefaults[j].ID
		})
		for _, r := range sortedDefaults {
			entries = append(entries, routeEntry{route: r})
		}
		if opts.IncludeScenarios && len(scenarios) > 0 {
			scNames := make([]string, 0, len(scenarios))
			for name := range scenarios {
				scNames = append(scNames, name)
			}
			sort.Strings(scNames)
			for _, name := range scNames {
				sc := scenarios[name]
				for _, r := range sc.Routes {
					entries = append(entries, routeEntry{route: r, scenario: name})
				}
			}
		}
	}

	for _, entry := range entries {
		r := entry.route
		if r == nil || r.Mode == domain.ModeOff {
			continue
		}

		oaPath, pathParams, hasWildcard := convertMockwayPathToOpenAPI(r.Match.Path)
		if hasWildcard {
			warnings = append(warnings, fmt.Sprintf("route %q uses wildcard path %q; mapped to %q with x-mockway-wildcard", r.ID, r.Match.Path, oaPath))
		}

		methods := expandExportMethods(r.Match.Method)
		for _, method := range methods {
			if paths[oaPath] == nil {
				paths[oaPath] = map[string]any{}
			}
			op, exists := paths[oaPath][method].(map[string]any)
			if !exists {
				op = buildOperationBase(r, pathParams, hasWildcard, entry.scenario)
				paths[oaPath][method] = op
			}
			mergeOperationDetails(op, r, entry.scenario)
		}
	}

	doc := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   title,
			"version": version,
		},
		"paths": paths,
	}
	if strings.TrimSpace(opts.ServerURL) != "" {
		doc["servers"] = []map[string]any{
			{"url": strings.TrimSpace(opts.ServerURL)},
		}
	}

	if format == "json" {
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return nil, warnings, err
		}
		return append(b, '\n'), warnings, nil
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, warnings, err
	}
	_ = enc.Close()
	return buf.Bytes(), warnings, nil
}

func expandExportMethods(m string) []string {
	u := strings.ToUpper(strings.TrimSpace(m))
	if u == "ANY" || u == "" {
		return []string{"get", "post", "put", "patch", "delete"}
	}
	return []string{strings.ToLower(u)}
}

func convertMockwayPathToOpenAPI(mockPath string) (string, []string, bool) {
	if mockPath == "" || mockPath == "/" {
		return "/", nil, false
	}
	segs := strings.Split(strings.TrimPrefix(mockPath, "/"), "/")
	var params []string
	hasWildcard := false
	for i, seg := range segs {
		if strings.HasPrefix(seg, ":") && len(seg) > 1 {
			name := seg[1:]
			segs[i] = "{" + name + "}"
			params = append(params, name)
		} else if seg == "*" {
			segs[i] = "{path}"
			params = append(params, "path")
			hasWildcard = true
		}
	}
	return "/" + strings.Join(segs, "/"), params, hasWildcard
}

func buildOperationBase(r *domain.Route, pathParams []string, hasWildcard bool, scenario string) map[string]any {
	op := map[string]any{
		"operationId": r.ID,
		"summary":     r.Name,
		"responses":   map[string]any{},
	}
	if strings.TrimSpace(r.Description) != "" {
		op["description"] = strings.TrimSpace(r.Description)
	}
	if len(r.Tags) > 0 {
		op["tags"] = append([]string(nil), r.Tags...)
	}
	if hasWildcard {
		op["x-mockway-wildcard"] = true
	}
	if r.Mode != domain.ModeMock {
		op["x-mockway-mode"] = string(r.Mode)
	}
	if scenario != "" {
		op["x-mockway-scenario"] = scenario
	}
	if len(pathParams) > 0 {
		params := make([]map[string]any, 0, len(pathParams))
		for _, p := range pathParams {
			params = append(params, map[string]any{
				"name":     p,
				"in":       "path",
				"required": true,
				"schema":   map[string]any{"type": "string"},
			})
		}
		op["parameters"] = params
	}
	return op
}

func mergeOperationDetails(op map[string]any, r *domain.Route, scenario string) {
	// Merge query and header parameters from ## Request and match.headers / match.query.
	existingParams, _ := op["parameters"].([]map[string]any)
	paramIdx := map[string]int{}
	for i, p := range existingParams {
		key := fmt.Sprintf("%v:%v", p["in"], p["name"])
		paramIdx[key] = i
	}
	addParam := func(in, name string, required bool, schema map[string]any, desc string) {
		key := in + ":" + name
		if _, exists := paramIdx[key]; exists {
			return
		}
		p := map[string]any{
			"name":   name,
			"in":     in,
			"schema": schema,
		}
		if required {
			p["required"] = true
		}
		if desc != "" {
			p["description"] = desc
		}
		paramIdx[key] = len(existingParams)
		existingParams = append(existingParams, p)
	}

	if r.Request != nil {
		for _, k := range sortedFieldKeys(r.Request.Headers) {
			rule := r.Request.Headers[k]
			addParam("header", k, rule.Required, fieldRuleToJSONSchema(rule), rule.Description)
		}
		for _, k := range sortedFieldKeys(r.Request.Query) {
			rule := r.Request.Query[k]
			addParam("query", k, rule.Required, fieldRuleToJSONSchema(rule), rule.Description)
		}
	}
	for _, k := range sortedStringKeys(r.Match.Headers) {
		val := r.Match.Headers[k]
		addParam("header", strings.ToLower(k), val == "*", map[string]any{"type": "string"}, "")
	}
	for _, k := range sortedStringKeys(r.Match.Query) {
		val := r.Match.Query[k]
		addParam("query", k, val == "*", map[string]any{"type": "string"}, "")
	}
	if len(existingParams) > 0 {
		op["parameters"] = existingParams
	}

	// Build requestBody once (prefer ## Request.body, fallback to match.body_json).
	if _, hasRB := op["requestBody"]; !hasRB {
		if r.Request != nil && len(r.Request.Body) > 0 {
			schema := buildObjectSchemaFromDotRules(r.Request.Body)
			op["requestBody"] = map[string]any{
				"required": true,
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": schema,
					},
				},
			}
		} else if len(r.Match.BodyJSON) > 0 {
			rules := map[string]domain.FieldRule{}
			for k, v := range r.Match.BodyJSON {
				rules[k] = domain.FieldRule{Type: inferTypeFromValue(v), Enum: []any{v}}
			}
			op["requestBody"] = map[string]any{
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": buildObjectSchemaFromDotRules(rules),
					},
				},
			}
		}
	}

	// Merge response entry.
	responses, _ := op["responses"].(map[string]any)
	status := r.Response.Status
	if status == 0 {
		status = 200
	}
	if r.Mode == domain.ModeWS {
		status = 101
	}
	codeStr := strconv.Itoa(status)

	ct := detectResponseContentType(r)
	exampleName := r.ID
	if scenario != "" {
		exampleName = scenario + "__" + r.ID
	}

	respObj, exists := responses[codeStr].(map[string]any)
	if !exists {
		desc := r.Name
		if desc == "" {
			desc = fmt.Sprintf("HTTP %d response", status)
		}
		if scenario != "" {
			desc = fmt.Sprintf("[%s] %s", scenario, desc)
		}
		respObj = map[string]any{
			"description": desc,
		}
		if scenario != "" {
			respObj["x-mockway-scenario"] = scenario
		}
		responses[codeStr] = respObj
	}

	if r.Response.Body != "" {
		content, _ := respObj["content"].(map[string]any)
		if content == nil {
			content = map[string]any{}
			respObj["content"] = content
		}
		mt, _ := content[ct].(map[string]any)
		if mt == nil {
			mt = map[string]any{}
			content[ct] = mt
		}

		exVal, inferredSchema := buildResponseExampleAndSchema(r.Response.Body, r.Response.BodyType, ct)
		if _, hasSchema := mt["schema"]; !hasSchema && inferredSchema != nil {
			mt["schema"] = inferredSchema
		}

		// Store single example or promote to examples map when multiple variants share status code.
		if examples, ok := mt["examples"].(map[string]any); ok {
			examples[exampleName] = map[string]any{"summary": r.Name, "value": exVal}
		} else if prevEx, hadSingle := mt["example"]; hadSingle {
			delete(mt, "example")
			mt["examples"] = map[string]any{
				"default":   map[string]any{"value": prevEx},
				exampleName: map[string]any{"summary": r.Name, "value": exVal},
			}
		} else {
			mt["example"] = exVal
		}
	}

	// Document webhook chains via x-mockway-chain extension.
	if len(r.Chain) > 0 {
		if _, hasChain := op["x-mockway-chain"]; !hasChain {
			steps := make([]map[string]any, 0, len(r.Chain))
			for _, st := range r.Chain {
				steps = append(steps, map[string]any{
					"id":     st.ID,
					"name":   st.Name,
					"method": st.Method,
					"url":    st.URL,
					"delay":  st.Delay,
				})
			}
			op["x-mockway-chain"] = steps
		}
	}
}

func detectResponseContentType(r *domain.Route) string {
	for k, v := range r.Response.Headers {
		if strings.EqualFold(k, "content-type") && strings.TrimSpace(v) != "" {
			// Strip charset parameters for OpenAPI media type keys.
			if semi := strings.IndexByte(v, ';'); semi > 0 {
				return strings.TrimSpace(v[:semi])
			}
			return strings.TrimSpace(v)
		}
	}
	if r.Mode == domain.ModeSSE {
		return "text/event-stream"
	}
	switch strings.ToLower(strings.TrimSpace(r.Response.BodyType)) {
	case "json":
		return "application/json"
	case "xml":
		return "application/xml"
	case "html":
		return "text/html"
	case "form":
		return "application/x-www-form-urlencoded"
	case "raw":
		return "application/octet-stream"
	default:
		return "text/plain"
	}
}

var unquotedTemplateRe = regexp.MustCompile(`(:\s*|,\s*|\[\s*)\{\{([^}]+)\}\}`)

func sanitizeTemplateJSON(raw string) string {
	return unquotedTemplateRe.ReplaceAllStringFunc(raw, func(match string) string {
		sub := unquotedTemplateRe.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		prefix := sub[1]
		expr := strings.ToLower(strings.TrimSpace(sub[2]))
		if strings.Contains(expr, "amount") || strings.Contains(expr, "count") || strings.Contains(expr, "random_int") || strings.Contains(expr, "unix") || strings.Contains(expr, "status") {
			return prefix + "0"
		}
		if strings.Contains(expr, "bool") || strings.Contains(expr, "enabled") || strings.Contains(expr, "active") {
			return prefix + "true"
		}
		return prefix + `"example"`
	})
}

func buildResponseExampleAndSchema(body, bodyType, ct string) (any, map[string]any) {
	if strings.EqualFold(bodyType, "json") || strings.Contains(strings.ToLower(ct), "json") {
		sanitized := sanitizeTemplateJSON(body)
		var parsed any
		if err := json.Unmarshal([]byte(sanitized), &parsed); err == nil {
			return parsed, inferSchemaFromValue(parsed)
		}
		return body, map[string]any{"type": "string", "x-mockway-template": true}
	}
	return body, map[string]any{"type": "string"}
}

func inferSchemaFromValue(v any) map[string]any {
	switch x := v.(type) {
	case nil:
		return map[string]any{"type": "null"}
	case bool:
		return map[string]any{"type": "boolean"}
	case float64:
		if x == float64(int64(x)) {
			return map[string]any{"type": "integer"}
		}
		return map[string]any{"type": "number"}
	case string:
		return map[string]any{"type": "string"}
	case []any:
		s := map[string]any{"type": "array"}
		if len(x) > 0 {
			s["items"] = inferSchemaFromValue(x[0])
		}
		return s
	case map[string]any:
		props := make(map[string]any, len(x))
		for k, val := range x {
			props[k] = inferSchemaFromValue(val)
		}
		return map[string]any{
			"type":       "object",
			"properties": props,
		}
	default:
		return map[string]any{"type": "string"}
	}
}

func inferTypeFromValue(v any) string {
	switch x := v.(type) {
	case bool:
		return "boolean"
	case int, int64:
		return "integer"
	case float64:
		if x == float64(int64(x)) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "string"
	}
}

func buildObjectSchemaFromDotRules(rules map[string]domain.FieldRule) map[string]any {
	root := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}
	reqTracker := map[string]map[string]bool{}

	for _, dotPath := range sortedFieldKeys(rules) {
		rule := rules[dotPath]
		parts := strings.Split(dotPath, ".")
		cur := root
		parentPath := ""

		for i, seg := range parts {
			isLeaf := i == len(parts)-1
			props, _ := cur["properties"].(map[string]any)
			if props == nil {
				props = map[string]any{}
				cur["properties"] = props
			}

			if isLeaf {
				existing, isMap := props[seg].(map[string]any)
				leafSchema := fieldRuleToJSONSchema(rule)
				if isMap && existing["properties"] != nil {
					// Keep nested children while preserving parent metadata.
					for k, v := range leafSchema {
						if k != "properties" {
							existing[k] = v
						}
					}
				} else {
					props[seg] = leafSchema
				}
				if rule.Required {
					if reqTracker[parentPath] == nil {
						reqTracker[parentPath] = map[string]bool{}
					}
					reqTracker[parentPath][seg] = true
				}
				break
			}

			next, ok := props[seg].(map[string]any)
			if !ok {
				next = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
				props[seg] = next
			}
			if next["properties"] == nil {
				next["properties"] = map[string]any{}
			}
			if parentPath == "" {
				parentPath = seg
			} else {
				parentPath += "." + seg
			}
			cur = next
		}
	}

	attachRequiredArrays(root, "", reqTracker)
	return root
}

func attachRequiredArrays(node map[string]any, path string, tracker map[string]map[string]bool) {
	if reqs := tracker[path]; len(reqs) > 0 {
		list := make([]string, 0, len(reqs))
		for k := range reqs {
			list = append(list, k)
		}
		sort.Strings(list)
		node["required"] = list
	}
	props, _ := node["properties"].(map[string]any)
	for k, v := range props {
		if child, ok := v.(map[string]any); ok {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			attachRequiredArrays(child, childPath, tracker)
		}
	}
}

func fieldRuleToJSONSchema(rule domain.FieldRule) map[string]any {
	s := map[string]any{}
	typ := strings.ToLower(strings.TrimSpace(rule.Type))
	if typ == "" {
		typ = "string"
	}
	if rule.Nullable {
		s["type"] = []string{typ, "null"}
	} else {
		s["type"] = typ
	}
	if len(rule.Enum) > 0 {
		s["enum"] = append([]any(nil), rule.Enum...)
	}
	if rule.Default != nil {
		s["default"] = rule.Default
	}
	if rule.Min != nil {
		s["minimum"] = *rule.Min
	}
	if rule.Max != nil {
		s["maximum"] = *rule.Max
	}
	if rule.MinLength != nil {
		s["minLength"] = *rule.MinLength
	}
	if rule.MaxLength != nil {
		s["maxLength"] = *rule.MaxLength
	}
	if rule.Pattern != "" {
		s["pattern"] = rule.Pattern
	}
	if rule.Format != "" {
		s["format"] = rule.Format
	}
	if rule.MinItems != nil {
		s["minItems"] = *rule.MinItems
	}
	if rule.MaxItems != nil {
		s["maxItems"] = *rule.MaxItems
	}
	if rule.Description != "" {
		s["description"] = rule.Description
	}
	return s
}

func sortedFieldKeys(m map[string]domain.FieldRule) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedStringKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
