package matcher

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/expr"
)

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
	method := strings.ToUpper(strings.TrimSpace(route.Match.Method))
	if method != "ANY" && method != strings.ToUpper(req.Method) {
		return MatchResult{}, false
	}

	params, hasWild, staticSegs, totalSegs, ok := matchPath(route.Match.Path, req.Path)
	if !ok {
		return MatchResult{}, false
	}

	// Headers (case-insensitive keys)
	for k, rule := range route.Match.Headers {
		val, exists := req.Headers[strings.ToLower(k)]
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
	if strings.TrimSpace(route.Match.When) != "" {
		whenCount = 1
		env := BuildExprEnv(req, params)
		matched, err := expr.EvalString(route.Match.When, env)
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

// BuildExprEnv builds the expression/template `req` map from RequestData and path params.
func BuildExprEnv(req *RequestData, params map[string]string) map[string]any {
	body := req.BodyJSON
	if body == nil {
		body = map[string]any{}
	}
	headers := req.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	query := req.Query
	if query == nil {
		query = map[string]string{}
	}
	if params == nil {
		params = map[string]string{}
	}
	envMap := req.Env
	if envMap == nil {
		envMap = map[string]string{}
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
		"env": envMap,
	}
}

func normalizePath(p string) string {
	if p == "" {
		return "/"
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	if p == "" {
		return "/"
	}
	return p
}

func splitPath(p string) []string {
	n := normalizePath(p)
	if n == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(n, "/"), "/")
}

func matchPath(pattern, actual string) (params map[string]string, hasWildcard bool, staticSegs, totalSegs int, ok bool) {
	patSegs := splitPath(pattern)
	actSegs := splitPath(actual)
	params = map[string]string{}

	if len(patSegs) == 0 {
		return params, false, 0, 0, len(actSegs) == 0
	}

	lastIsWildcard := patSegs[len(patSegs)-1] == "*"
	if lastIsWildcard {
		hasWildcard = true
		prefix := patSegs[:len(patSegs)-1]
		if len(actSegs) < len(prefix) {
			return nil, false, 0, 0, false
		}
		for i, seg := range prefix {
			if strings.HasPrefix(seg, ":") && len(seg) > 1 {
				params[seg[1:]] = actSegs[i]
			} else if seg == actSegs[i] {
				staticSegs++
			} else {
				return nil, false, 0, 0, false
			}
		}
		params["*"] = strings.Join(actSegs[len(prefix):], "/")
		return params, true, staticSegs, len(prefix), true
	}

	if len(patSegs) != len(actSegs) {
		return nil, false, 0, 0, false
	}
	for i, seg := range patSegs {
		if strings.HasPrefix(seg, ":") && len(seg) > 1 {
			if actSegs[i] == "" {
				return nil, false, 0, 0, false
			}
			params[seg[1:]] = actSegs[i]
		} else if seg == actSegs[i] {
			staticSegs++
		} else {
			return nil, false, 0, 0, false
		}
	}
	return params, false, staticSegs, len(patSegs), true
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
		re, err := regexp.Compile(rule[2 : len(rule)-1])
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
