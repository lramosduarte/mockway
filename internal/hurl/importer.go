package hurl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/parser"
)

// ImportOptions controls how a .hurl file is converted into Mockway Markdown routes.
type ImportOptions struct {
	OutDir       string
	RouteID      string // optional override for the generated route ID in chain mode
	Mode         string // "chain" (default: entry 1 = route, entries 2..N = ## Chain) | "routes" (1 route per entry)
	ValidateMode string // "warn" (default) | "strict" | "off"
	ErrorStatus  int
	Overwrite    bool
	DryRun       bool
}

// ImportReport summarizes the result of importing a .hurl file.
type ImportReport struct {
	DefaultFiles []string `json:"default_files"`
	Warnings     []string `json:"warnings,omitempty"`
	Skipped      []string `json:"skipped,omitempty"`
}

var (
	nonRouteIDRe  = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	nonStepIDRe   = regexp.MustCompile(`[^a-zA-Z0-9_]+`)
	hurlVarRe     = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)
	jsonpathCapRe = regexp.MustCompile(`(?i)^jsonpath\s+"([^"]+)"`)
	headerCapRe   = regexp.MustCompile(`(?i)^header\s+"([^"]+)"`)
)

// ImportHurl converts a single .hurl file into one chained route (mode="chain")
// or multiple standalone routes (mode="routes").
func ImportHurl(raw []byte, opts ImportOptions) (*ImportReport, []*domain.Route, error) {
	hf, err := Parse(raw)
	if err != nil {
		return nil, nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "chain"
	}
	if mode != "chain" && mode != "routes" {
		return nil, nil, fmt.Errorf("unsupported hurl import mode %q (must be 'chain' or 'routes')", mode)
	}
	if opts.ValidateMode == "" {
		opts.ValidateMode = "warn"
	}

	report := &ImportReport{}
	var routes []*domain.Route

	if mode == "routes" {
		usedIDs := map[string]bool{}
		for i, entry := range hf.Entries {
			idHint := ""
			if i == 0 && opts.RouteID != "" {
				idHint = opts.RouteID
			}
			rt := buildRouteFromEntry(entry, idHint, usedIDs, opts)
			usedIDs[rt.ID] = true
			if validateImportedRoute(rt, report) {
				routes = append(routes, rt)
			}
		}
		return report, routes, nil
	}

	// Default "chain" mode: Entry #1 is the mocked endpoint, Entries #2..N become ## Chain steps.
	usedIDs := map[string]bool{}
	primary := buildRouteFromEntry(hf.Entries[0], opts.RouteID, usedIDs, opts)

	// Track captures from Entry #1 (mapped to res.*) and subsequent chain steps (mapped to steps.<id>.*).
	captureMap := map[string]string{}
	if hf.Entries[0].Response != nil {
		recordCaptures(captureMap, "res", hf.Entries[0].Response.Captures)
	}

	usedStepIDs := map[string]bool{}
	for idx := 1; idx < len(hf.Entries); idx++ {
		entry := hf.Entries[idx]
		step := buildChainStepFromEntry(entry, idx, usedStepIDs, captureMap)
		usedStepIDs[step.ID] = true
		primary.Chain = append(primary.Chain, step)
		if entry.Response != nil {
			recordCaptures(captureMap, "steps."+step.ID, entry.Response.Captures)
		}
	}

	if validateImportedRoute(primary, report) {
		routes = append(routes, primary)
	}
	return report, routes, nil
}

// WriteImportedRoutes serializes imported routes into opts.OutDir/default/<id>.md.
func WriteImportedRoutes(report *ImportReport, routes []*domain.Route, opts ImportOptions) error {
	if strings.TrimSpace(opts.OutDir) == "" {
		return fmt.Errorf("out directory is required")
	}
	for _, r := range routes {
		rel := filepath.Join("default", safeFilename(r.ID)+".md")
		full := filepath.Join(opts.OutDir, rel)
		if !opts.Overwrite {
			if _, err := os.Stat(full); err == nil {
				report.Skipped = append(report.Skipped, filepath.ToSlash(rel))
				report.Warnings = append(report.Warnings, fmt.Sprintf("file already exists (use --overwrite to replace): %s", filepath.ToSlash(rel)))
				continue
			}
		}
		md, err := parser.SerializeMarkdown(r)
		if err != nil {
			return fmt.Errorf("serialize %s: %w", r.ID, err)
		}
		if !opts.DryRun {
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(full, []byte(md), 0o644); err != nil {
				return err
			}
		}
		report.DefaultFiles = append(report.DefaultFiles, filepath.ToSlash(rel))
	}
	return nil
}

func buildRouteFromEntry(entry Entry, idHint string, usedIDs map[string]bool, opts ImportOptions) *domain.Route {
	reqPath, urlQuery := extractPathAndQuery(entry.URL)
	name := ""
	desc := ""
	if len(entry.Comments) > 0 {
		name = entry.Comments[0]
		if len(entry.Comments) > 1 {
			desc = strings.Join(entry.Comments[1:], "\n")
		}
	}

	id := sanitizeRouteID(idHint)
	if id == "" {
		id = deriveRouteID(entry.Method, reqPath, usedIDs)
	}
	if name == "" {
		name = id
	}

	reqSpec := buildRequestContractFromEntry(entry, urlQuery, opts)
	respSpec := buildResponseSpecFromEntry(entry)

	return &domain.Route{
		ID:          id,
		Name:        name,
		Description: desc,
		Mode:        domain.ModeMock,
		Match: domain.MatchConfig{
			Method: entry.Method,
			Path:   reqPath,
		},
		Request:     reqSpec,
		HasRequest:  reqSpec != nil,
		Response:    respSpec,
		HasResponse: true,
	}
}

func buildRequestContractFromEntry(entry Entry, urlQuery map[string]string, opts ImportOptions) *domain.RequestSpec {
	spec := &domain.RequestSpec{
		Validate:    opts.ValidateMode,
		ErrorStatus: opts.ErrorStatus,
		Headers:     map[string]domain.FieldRule{},
		Query:       map[string]domain.FieldRule{},
		Body:        map[string]domain.FieldRule{},
	}

	// Non-volatile request headers become header contract rules.
	skipHeaders := map[string]bool{
		"host": true, "content-length": true, "user-agent": true,
		"accept": true, "accept-encoding": true, "connection": true, "content-type": true,
	}
	for _, h := range entry.Headers {
		lk := strings.ToLower(strings.TrimSpace(h.Key))
		if lk == "" || skipHeaders[lk] {
			continue
		}
		spec.Headers[lk] = domain.FieldRule{
			Type:     "string",
			Required: true,
		}
	}

	for k, v := range urlQuery {
		spec.Query[k] = inferRuleFromString(v, true)
	}
	for _, q := range entry.Query {
		spec.Query[q.Key] = inferRuleFromString(q.Value, true)
	}

	// If request body is a JSON object, infer dot-notation FieldRules.
	trimmedBody := strings.TrimSpace(entry.Body)
	if trimmedBody != "" && strings.HasPrefix(trimmedBody, "{") {
		dec := json.NewDecoder(bytes.NewReader([]byte(trimmedBody)))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			if obj, ok := parsed.(map[string]any); ok {
				inferBodyRules("", obj, 4, spec.Body)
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

func buildResponseSpecFromEntry(entry Entry) domain.ResponseSpec {
	spec := domain.ResponseSpec{Status: 200}
	if entry.Response == nil {
		return spec
	}
	if entry.Response.Status > 0 {
		spec.Status = entry.Response.Status
	}
	if len(entry.Response.Headers) > 0 {
		spec.Headers = map[string]string{}
		for _, h := range entry.Response.Headers {
			spec.Headers[strings.ToLower(h.Key)] = h.Value
		}
	}
	if delay, ok := entry.Options["delay"]; ok {
		if normalized := normalizeHurlDuration(delay); normalized != "" {
			spec.Delay = normalized
		}
	}
	body := strings.TrimSpace(entry.Response.Body)
	if body != "" {
		spec.Body = body
		spec.BodyType = detectBodyType(body, spec.Headers)
	}
	return spec
}

func buildChainStepFromEntry(entry Entry, stepNum int, usedStepIDs map[string]bool, captureMap map[string]string) domain.ChainStep {
	stepName := fmt.Sprintf("%s %s", entry.Method, entry.URL)
	stepID := fmt.Sprintf("step_%d", stepNum)
	if len(entry.Comments) > 0 {
		stepName = entry.Comments[0]
		if cand := sanitizeStepID(entry.Comments[0]); cand != "" && !usedStepIDs[cand] {
			stepID = cand
		}
	}
	for usedStepIDs[stepID] {
		stepNum++
		stepID = fmt.Sprintf("step_%d", stepNum)
	}

	step := domain.ChainStep{
		ID:     stepID,
		Name:   stepName,
		Method: entry.Method,
		URL:    rewriteHurlVars(entry.URL, captureMap),
	}

	// Map Hurl [Options] to ChainStep fields.
	if delay, ok := entry.Options["delay"]; ok {
		step.Delay = normalizeHurlDuration(delay)
	}
	if retryStr, ok := entry.Options["retry"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(retryStr)); err == nil && n > 0 {
			step.Retries = n
		}
	}
	if ri, ok := entry.Options["retry-interval"]; ok {
		step.RetryBackoff = normalizeHurlDuration(ri)
	}
	if mt, ok := entry.Options["max-time"]; ok {
		step.Timeout = normalizeHurlDuration(mt)
	}

	if entry.BasicAuth != nil {
		step.Auth = &domain.AuthConfig{
			Type:     "basic",
			Username: rewriteHurlVars(entry.BasicAuth.Username, captureMap),
			Password: rewriteHurlVars(entry.BasicAuth.Password, captureMap),
		}
	}

	if len(entry.Query) > 0 {
		step.Query = map[string]string{}
		for _, q := range entry.Query {
			step.Query[q.Key] = rewriteHurlVars(q.Value, captureMap)
		}
	}

	if len(entry.Headers) > 0 {
		step.Headers = map[string]string{}
		for _, h := range entry.Headers {
			lk := strings.ToLower(strings.TrimSpace(h.Key))
			val := rewriteHurlVars(h.Value, captureMap)
			if lk == "authorization" && step.Auth == nil && strings.HasPrefix(strings.ToLower(val), "bearer ") {
				step.Auth = &domain.AuthConfig{
					Type:  "bearer",
					Token: strings.TrimSpace(val[len("bearer "):]),
				}
				continue
			}
			step.Headers[h.Key] = val
		}
		if len(step.Headers) == 0 {
			step.Headers = nil
		}
	}

	if body := strings.TrimSpace(entry.Body); body != "" {
		step.Body = rewriteHurlVars(body, captureMap)
		step.BodyType = detectBodyType(step.Body, step.Headers)
	}

	return step
}

func recordCaptures(captureMap map[string]string, prefix string, captures []Capture) {
	for _, c := range captures {
		q := strings.TrimSpace(c.Query)
		if m := jsonpathCapRe.FindStringSubmatch(q); len(m) == 2 {
			jp := strings.TrimPrefix(m[1], "$.")
			jp = strings.TrimPrefix(jp, "$")
			jp = strings.TrimPrefix(jp, ".")
			if jp != "" {
				captureMap[c.Name] = prefix + ".body." + jp
			}
			continue
		}
		if m := headerCapRe.FindStringSubmatch(q); len(m) == 2 {
			captureMap[c.Name] = prefix + ".headers." + strings.ToLower(m[1])
			continue
		}
		if strings.EqualFold(q, "status") {
			captureMap[c.Name] = prefix + ".status"
		}
	}
}

func rewriteHurlVars(input string, captureMap map[string]string) string {
	return hurlVarRe.ReplaceAllStringFunc(input, func(match string) string {
		sub := hurlVarRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		name := sub[1]
		// Preserve native mockway namespaces if already present.
		if strings.HasPrefix(name, "req.") || strings.HasPrefix(name, "res.") ||
			strings.HasPrefix(name, "steps.") || strings.HasPrefix(name, "env.") ||
			strings.HasPrefix(name, "trace.") {
			return "{{" + name + "}}"
		}
		if mapped, ok := captureMap[name]; ok {
			return "{{" + mapped + "}}"
		}
		return "{{env." + name + "}}"
	})
}

func extractPathAndQuery(rawURL string) (string, map[string]string) {
	cleaned := strings.TrimSpace(rawURL)
	// Strip leading {{base_url}} or similar template host prefix.
	if strings.HasPrefix(cleaned, "{{") {
		if closeIdx := strings.Index(cleaned, "}}"); closeIdx > 0 {
			rest := cleaned[closeIdx+2:]
			if strings.HasPrefix(rest, "/") {
				cleaned = rest
			}
		}
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		if !strings.HasPrefix(cleaned, "/") {
			return "/" + cleaned, nil
		}
		return cleaned, nil
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	var q map[string]string
	if len(u.Query()) > 0 {
		q = map[string]string{}
		for k, vals := range u.Query() {
			if len(vals) > 0 {
				q[k] = vals[0]
			}
		}
	}
	return p, q
}

func inferBodyRules(prefix string, obj map[string]any, depth int, dst map[string]domain.FieldRule) {
	if depth <= 0 {
		return
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		val := obj[k]
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		switch v := val.(type) {
		case nil:
			dst[fullKey] = domain.FieldRule{Nullable: true}
		case map[string]any:
			if depth > 1 && len(v) > 0 {
				inferBodyRules(fullKey, v, depth-1, dst)
			} else {
				dst[fullKey] = domain.FieldRule{Type: "object", Required: true}
			}
		case []any:
			dst[fullKey] = domain.FieldRule{Type: "array", Required: true}
		case bool:
			dst[fullKey] = domain.FieldRule{Type: "boolean", Required: true}
		case json.Number:
			s := v.String()
			if !strings.ContainsAny(s, ".eE") {
				if _, err := strconv.ParseInt(s, 10, 64); err == nil {
					dst[fullKey] = domain.FieldRule{Type: "integer", Required: true}
					continue
				}
			}
			dst[fullKey] = domain.FieldRule{Type: "number", Required: true}
		case string:
			dst[fullKey] = inferRuleFromString(v, true)
		}
	}
}

func inferRuleFromString(s string, required bool) domain.FieldRule {
	rule := domain.FieldRule{Type: "string", Required: required}
	if strings.Contains(s, "{{") {
		return rule
	}
	if _, err := uuid.Parse(s); err == nil {
		rule.Format = "uuid"
		return rule
	}
	if _, err := time.Parse("2006-01-02", s); err == nil {
		rule.Format = "date"
		return rule
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		rule.Format = "date-time"
		return rule
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.ParseRequestURI(s); err == nil && u.Host != "" {
			rule.Format = "uri"
			return rule
		}
	}
	if strings.Contains(s, "@") && !strings.ContainsAny(s, " \t") {
		if addr, err := mail.ParseAddress(s); err == nil && addr.Address == s {
			at := strings.LastIndexByte(s, '@')
			if at > 0 && strings.Contains(s[at+1:], ".") {
				rule.Format = "email"
				return rule
			}
		}
	}
	return rule
}

func detectBodyType(body string, headers map[string]string) string {
	for k, v := range headers {
		if strings.EqualFold(k, "content-type") {
			lv := strings.ToLower(v)
			switch {
			case strings.Contains(lv, "json"):
				return "json"
			case strings.Contains(lv, "xml"):
				return "xml"
			case strings.Contains(lv, "html"):
				return "html"
			case strings.Contains(lv, "form-urlencoded"):
				return "form"
			}
		}
	}
	trimmed := strings.TrimSpace(body)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return "json"
	}
	if strings.HasPrefix(trimmed, "<") {
		return "xml"
	}
	return "text"
}

func normalizeHurlDuration(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if _, _, err := domain.ParseDurationRange(s); err == nil {
		return s
	}
	// Bare integer in Hurl options (e.g. `delay: 500` -> milliseconds).
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return fmt.Sprintf("%dms", n)
	}
	return ""
}

func validateImportedRoute(rt *domain.Route, report *ImportReport) bool {
	cfg := domain.DefaultConfig()
	var vr parser.ValidationResult
	parser.ValidateRoute(rt, &cfg, true, &vr)
	for _, w := range vr.Warnings {
		report.Warnings = append(report.Warnings, w.Error())
	}
	if vr.HasErrors() {
		for _, e := range vr.Errors {
			report.Warnings = append(report.Warnings, "skipped invalid generated route: "+e.Error())
		}
		report.Skipped = append(report.Skipped, rt.ID)
		return false
	}
	return true
}

func sanitizeRouteID(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = nonRouteIDRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-._")
}

func deriveRouteID(method, reqPath string, used map[string]bool) string {
	slug := strings.Trim(reqPath, "/")
	slug = strings.ReplaceAll(slug, ":", "by-")
	slug = nonRouteIDRe.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-._")
	if slug == "" {
		slug = "root"
	}
	base := strings.ToLower(method) + "-" + slug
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

func sanitizeStepID(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	s = nonStepIDRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if s == "" {
		return ""
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "step_" + s
	}
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "_")
	}
	return s
}

func safeFilename(routeID string) string {
	safe := strings.ReplaceAll(routeID, "/", "-")
	safe = nonRouteIDRe.ReplaceAllString(safe, "-")
	safe = strings.Trim(safe, "-._")
	if safe == "" {
		return "route"
	}
	return safe
}
