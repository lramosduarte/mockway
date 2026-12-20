package matcher

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/expr"
)

const maxRegexCache = 4096

var (
	regexCache     sync.Map // string -> *regexp.Regexp
	regexCacheSize atomic.Int64

	emptyAnyMap = map[string]any{}
	emptyStrMap = map[string]string{}
)

func compileCachedRegex(pattern string) (*regexp.Regexp, error) {
	if cached, ok := regexCache.Load(pattern); ok {
		return cached.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	if regexCacheSize.Load() < maxRegexCache {
		if _, loaded := regexCache.LoadOrStore(pattern, re); !loaded {
			regexCacheSize.Add(1)
		}
	}
	return re, nil
}

// RequestData holds the normalized parts of an incoming HTTP request used for matching.
type RequestData struct {
	Method   string
	Path     string
	Query    map[string]string
	Headers  map[string]string // lowercase keys
	BodyJSON map[string]any
	BodyRaw  string
	Env      map[string]string
}

// MatchScore captures deterministic tie-breaking metrics per specs/02-layers-and-scenarios.md.
type MatchScore struct {
	Priority       int
	HasWildcard    bool
	StaticSegments int
	TotalSegments  int
	ExtraMatchers  int
	IsRuntime      bool
	UpdatedAt      time.Time
	RouteID        string
}

// BetterThan reports whether s wins over other within the same precedence layer.
func (s MatchScore) BetterThan(other MatchScore) bool {
	if s.Priority != other.Priority {
		return s.Priority > other.Priority
	}
	if s.HasWildcard != other.HasWildcard {
		return !s.HasWildcard
	}
	if s.StaticSegments != other.StaticSegments {
		return s.StaticSegments > other.StaticSegments
	}
	if s.TotalSegments != other.TotalSegments {
		return s.TotalSegments > other.TotalSegments
	}
	if s.ExtraMatchers != other.ExtraMatchers {
		return s.ExtraMatchers > other.ExtraMatchers
	}
	if s.IsRuntime {
		if !s.UpdatedAt.Equal(other.UpdatedAt) {
			return s.UpdatedAt.After(other.UpdatedAt)
		}
	}
	return s.RouteID < other.RouteID
}

// MatchResult contains a winning route match and its extracted path parameters.
type MatchResult struct {
	Route  *domain.Route
	Params map[string]string
	Score  MatchScore
}

// MatchRoute checks whether route matches req, returning extracted path params and score.
func MatchRoute(route *domain.Route, req *RequestData, isRuntime bool) (MatchResult, bool) {
	if route == nil || req == nil {
		return MatchResult{}, false
	}
	method := strings.TrimSpace(route.Match.Method)
	if !strings.EqualFold(method, "ANY") && !strings.EqualFold(method, req.Method) {
		return MatchResult{}, false
	}

	params, hasWild, staticSegs, totalSegs, ok := matchPath(route.Match.Path, req.Path)
	if !ok {
		return MatchResult{}, false
	}

	// Headers (case-insensitive keys)
	for k, rule := range route.Match.Headers {
		val, exists := lookupHeaderLower(req.Headers, k)
		if !matchValueRule(val, exists, rule) {
			return MatchResult{}, false
		}
	}

	// Query (case-sensitive keys)
	for k, rule := range route.Match.Query {
		val, exists := req.Query[k]
		if !matchValueRule(val, exists, rule) {
			return MatchResult{}, false
		}
	}

	// BodyJSON exact dot-notation shorthand
	if len(route.Match.BodyJSON) > 0 {
		if req.BodyJSON == nil {
			return MatchResult{}, false
		}
		for dotPath, want := range route.Match.BodyJSON {
			got, found := LookupJSONPath(req.BodyJSON, dotPath)
			if !found || !jsonValuesEqual(got, want) {
				return MatchResult{}, false
			}
		}
	}

	// Conditional expression `match.when`
	whenCount := 0
	if when := strings.TrimSpace(route.Match.When); when != "" {
		whenCount = 1
		if req.Env == nil && strings.Contains(when, "env") {
			req.Env = loadOSEnvMap()
		}
		env := BuildExprEnv(req, params)
		matched, err := expr.EvalString(when, env)
		if err != nil || !matched {
			return MatchResult{}, false
		}
	}

	score := MatchScore{
		Priority:       route.Priority,
		HasWildcard:    hasWild,
		StaticSegments: staticSegs,
		TotalSegments:  totalSegs,
		ExtraMatchers:  len(route.Match.Headers) + len(route.Match.Query) + len(route.Match.BodyJSON) + whenCount,
		IsRuntime:      isRuntime,
		UpdatedAt:      route.UpdatedAt,
		RouteID:        route.ID,
	}

	return MatchResult{
		Route:  route,
		Params: params,
		Score:  score,
	}, true
}

func lookupHeaderLower(headers map[string]string, key string) (string, bool) {
	if headers == nil {
		return "", false
	}
	if isLowerASCII(key) {
		v, ok := headers[key]
		return v, ok
	}
	v, ok := headers[strings.ToLower(key)]
	return v, ok
}

func isLowerASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return false
		}
	}
	return true
}

func loadOSEnvMap() map[string]string {
	entries := os.Environ()
	out := make(map[string]string, len(entries))
	for _, kv := range entries {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			out[kv[:idx]] = kv[idx+1:]
		}
	}
	return out
}

// BuildExprEnv builds the expression/template `req` map from RequestData and path params.
func BuildExprEnv(req *RequestData, params map[string]string) map[string]any {
	body := req.BodyJSON
	if body == nil {
		body = emptyAnyMap
	}
	headers := req.Headers
	if headers == nil {
		headers = emptyStrMap
	}
	query := req.Query
	if query == nil {
		query = emptyStrMap
	}
	if params == nil {
		params = emptyStrMap
	}
	envMap := req.Env
	if envMap == nil {
		envMap = emptyStrMap
	}
	return map[string]any{
		"req": map[string]any{
			"method":   req.Method,
			"path":     req.Path,
			"params":   params,
			"query":    query,
			"headers":  headers,
			"body":     body,
			"body_raw": req.BodyRaw,
		},
		"res":   emptyAnyMap,
		"steps": emptyAnyMap,
		"env":   envMap,
	}
}

func normalizePath(p string) string {
	if p == "" {
		return "/"
	}
	for len(p) > 1 && p[len(p)-1] == '/' {
		p = p[:len(p)-1]
	}
	if p == "" {
		return "/"
	}
	return p
}

func nextSegment(s string, pos int) (seg string, nextPos int, hasMore bool) {
	if pos >= len(s) {
		return "", pos, false
	}
	idx := strings.IndexByte(s[pos:], '/')
	if idx < 0 {
		return s[pos:], len(s), true
	}
	return s[pos : pos+idx], pos + idx + 1, true
}

func matchPath(pattern, actual string) (params map[string]string, hasWildcard bool, staticSegs, totalSegs int, ok bool) {
	pat := normalizePath(pattern)
	act := normalizePath(actual)

	if pat == "/" {
		return nil, false, 0, 0, act == "/"
	}
	if act == "/" {
		// Pattern is non-root; only "/*" can match root with empty wildcard remainder
		if pat == "/*" {
			return map[string]string{"*": ""}, true, 0, 0, true
		}
		return nil, false, 0, 0, false
	}

	// Strip leading '/' once
	if pat[0] == '/' {
		pat = pat[1:]
	}
	if act[0] == '/' {
		act = act[1:]
	}

	// Fast literal check when pattern has no ':' or '*'
	if strings.IndexByte(pat, ':') < 0 && strings.IndexByte(pat, '*') < 0 {
		if pat != act {
			return nil, false, 0, 0, false
		}
		segs := strings.Count(pat, "/") + 1
		return nil, false, segs, segs, true
	}

	pPos, aPos := 0, 0
	// Two-phase zero-alloc match: first verify match & count params, only allocate params map on actual match!
	paramCount := 0
	for {
		pSeg, pNext, pOk := nextSegment(pat, pPos)
		if !pOk {
			if aPos < len(act) {
				return nil, false, 0, 0, false
			}
			break
		}
		if pSeg == "*" && pNext >= len(pat) {
			hasWildcard = true
			paramCount++
			break
		}
		aSeg, aNext, aOk := nextSegment(act, aPos)
		if !aOk {
			return nil, false, 0, 0, false
		}
		if len(pSeg) > 1 && pSeg[0] == ':' {
			if aSeg == "" {
				return nil, false, 0, 0, false
			}
			paramCount++
		} else if pSeg == aSeg {
			staticSegs++
		} else {
			return nil, false, 0, 0, false
		}
		totalSegs++
		pPos = pNext
		aPos = aNext
	}

	if paramCount == 0 {
		return nil, hasWildcard, staticSegs, totalSegs, true
	}

	// Matched! Now extract params into a pre-sized map.
	params = make(map[string]string, paramCount)
	pPos, aPos = 0, 0
	for {
		pSeg, pNext, pOk := nextSegment(pat, pPos)
		if !pOk {
			break
		}
		if pSeg == "*" && pNext >= len(pat) {
			if aPos < len(act) {
				params["*"] = act[aPos:]
			} else {
				params["*"] = ""
			}
			break
		}
		aSeg, aNext, _ := nextSegment(act, aPos)
		if len(pSeg) > 1 && pSeg[0] == ':' {
			params[pSeg[1:]] = aSeg
		}
		pPos = pNext
		aPos = aNext
	}
	return params, hasWildcard, staticSegs, totalSegs, true
}

func matchValueRule(actual string, exists bool, rule string) bool {
	if rule == "*" {
		return exists && actual != ""
	}
	if strings.HasPrefix(rule, "!") {
		forbidden := rule[1:]
		return !exists || actual != forbidden
	}
	if strings.HasPrefix(rule, "~/") && strings.HasSuffix(rule, "/") && len(rule) > 3 {
		if !exists {
			return false
		}
		re, err := compileCachedRegex(rule[2 : len(rule)-1])
		if err != nil {
			return false
		}
		return re.MatchString(actual)
	}
	return exists && actual == rule
}

// LookupJSONPath resolves a dot-notation path (including numeric array indexes) in a JSON object.
func LookupJSONPath(root map[string]any, dotPath string) (any, bool) {
	parts := strings.Split(dotPath, ".")
	var cur any = root
	for _, part := range parts {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[part]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			idx, err := strconv.Atoi(part)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

func jsonValuesEqual(a, b any) bool {
	if af, okA := toFloat(a); okA {
		if bf, okB := toFloat(b); okB {
			return af == bf
		}
	}
	if reflect.DeepEqual(a, b) {
		return true
	}
	return fmt.Sprintf("%v", a) == fmt.Sprintf("%v", b)
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	default:
		return 0, false
	}
}
