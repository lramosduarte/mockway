package validator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/matcher"
)

const maxValidatorRegexCache = 4096

var (
	validatorRegexCache     sync.Map // string -> *regexp.Regexp
	validatorRegexCacheSize atomic.Int64
)

func compileValidatorRegex(pattern string) (*regexp.Regexp, error) {
	if cached, ok := validatorRegexCache.Load(pattern); ok {
		return cached.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	if validatorRegexCacheSize.Load() < maxValidatorRegexCache {
		if _, loaded := validatorRegexCache.LoadOrStore(pattern, re); !loaded {
			validatorRegexCacheSize.Add(1)
		}
	}
	return re, nil
}

// ValidateRequest evaluates an incoming HTTP request against a route's ## Request contract.
// Returns nil when spec is nil or validation mode is "off".
func ValidateRequest(spec *domain.RequestSpec, headers, query map[string]string, bodyBytes []byte) *domain.RequestValidationResult {
	if spec == nil {
		return nil
	}
	mode := spec.EffectiveValidate()
	if mode == "off" {
		return nil
	}

	var violations []domain.ValidationViolation

	// 1. Validate headers (case-insensitive; avoid copying map when keys are already lowercase)
	if len(spec.Headers) > 0 {
		lowerHeaders := ensureLowerHeaders(headers)
		startIdx := len(violations)
		for field, rule := range spec.Headers {
			key := field
			if !isASCIIAllLower(field) {
				key = strings.ToLower(field)
			}
			val, exists := lowerHeaders[key]
			violations = append(violations, validateStringParam("headers", field, val, exists, rule)...)
		}
		sortViolationsRange(violations, startIdx)
	}

	// 2. Validate query params (case-sensitive)
	if len(spec.Query) > 0 {
		startIdx := len(violations)
		for field, rule := range spec.Query {
			val, exists := query[field]
			violations = append(violations, validateStringParam("query", field, val, exists, rule)...)
		}
		sortViolationsRange(violations, startIdx)
	}

	// 3. Validate JSON body fields (dot-notation supported)
	if len(spec.Body) > 0 {
		startIdx := len(violations)
		trimmed := bytes.TrimSpace(bodyBytes)
		if len(trimmed) == 0 {
			for field, rule := range spec.Body {
				if rule.Required {
					violations = append(violations, domain.ValidationViolation{
						In:      "body",
						Field:   field,
						Rule:    "required",
						Message: "field is required",
					})
				}
			}
		} else {
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.UseNumber()
			var raw any
			if err := dec.Decode(&raw); err != nil {
				violations = append(violations, domain.ValidationViolation{
					In:      "body",
					Field:   "$",
					Rule:    "json",
					Message: fmt.Sprintf("request body must be valid JSON: %v", err),
				})
			} else if rootMap, ok := raw.(map[string]any); !ok {
				violations = append(violations, domain.ValidationViolation{
					In:      "body",
					Field:   "$",
					Rule:    "json",
					Message: "request body must be a JSON object",
				})
			} else {
				for field, rule := range spec.Body {
					val, found := matcher.LookupJSONPath(rootMap, field)
					violations = append(violations, validateBodyValue(field, val, found, rule)...)
				}
			}
		}
		sortViolationsRange(violations, startIdx)
	}

	return &domain.RequestValidationResult{
		Mode:       mode,
		Valid:      len(violations) == 0,
		Violations: violations,
	}
}

func isASCIIAllLower(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return false
		}
	}
	return true
}

func ensureLowerHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return headers
	}
	allLower := true
	for k := range headers {
		if !isASCIIAllLower(k) {
			allLower = false
			break
		}
	}
	if allLower {
		return headers
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		out[strings.ToLower(k)] = v
	}
	return out
}

func sortViolationsRange(violations []domain.ValidationViolation, start int) {
	if len(violations)-start <= 1 {
		return
	}
	sub := violations[start:]
	sort.SliceStable(sub, func(i, j int) bool {
		return sub[i].Field < sub[j].Field
	})
}

func validateStringParam(in, field, raw string, exists bool, rule domain.FieldRule) []domain.ValidationViolation {
	if !exists || raw == "" {
		if rule.Required {
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "required",
				Message: "field is required",
			}}
		}
		return nil
	}

	typ := strings.ToLower(strings.TrimSpace(rule.Type))
	var typedVal any = raw

	switch typ {
	case "", "string":
		// already string
	case "integer":
		if strings.ContainsAny(raw, ".eE") {
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "type",
				Message: fmt.Sprintf("expected integer, got %q", raw),
			}}
		}
		iv, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "type",
				Message: fmt.Sprintf("expected integer, got %q", raw),
			}}
		}
		typedVal = iv
	case "number":
		fv, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "type",
				Message: fmt.Sprintf("expected number, got %q", raw),
			}}
		}
		typedVal = fv
	case "boolean":
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true":
			typedVal = true
		case "false":
			typedVal = false
		default:
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "type",
				Message: fmt.Sprintf("expected boolean ('true' or 'false'), got %q", raw),
			}}
		}
	case "array":
		var arr []any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&arr); err != nil {
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "type",
				Message: fmt.Sprintf("expected JSON array, got %q", raw),
			}}
		}
		typedVal = arr
	case "object":
		var obj map[string]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&obj); err != nil {
			return []domain.ValidationViolation{{
				In:      in,
				Field:   field,
				Rule:    "type",
				Message: fmt.Sprintf("expected JSON object, got %q", raw),
			}}
		}
		typedVal = obj
	}

	return validateConstraints(in, field, typedVal, rule)
}

func validateBodyValue(field string, val any, found bool, rule domain.FieldRule) []domain.ValidationViolation {
	if !found {
		if rule.Required {
			return []domain.ValidationViolation{{
				In:      "body",
				Field:   field,
				Rule:    "required",
				Message: "field is required",
			}}
		}
		return nil
	}
	if val == nil {
		if rule.Nullable {
			return nil
		}
		return []domain.ValidationViolation{{
			In:      "body",
			Field:   field,
			Rule:    "nullable",
			Message: "value cannot be null",
		}}
	}

	typ := strings.ToLower(strings.TrimSpace(rule.Type))
	if typ != "" && !matchesJSONType(val, typ) {
		return []domain.ValidationViolation{{
			In:      "body",
			Field:   field,
			Rule:    "type",
			Message: fmt.Sprintf("expected type %s, got %s", typ, describeJSONType(val)),
		}}
	}

	return validateConstraints("body", field, val, rule)
}

func validateConstraints(in, field string, val any, rule domain.FieldRule) []domain.ValidationViolation {
	var out []domain.ValidationViolation

	if len(rule.Enum) > 0 && !inEnum(val, rule.Enum) {
		out = append(out, domain.ValidationViolation{
			In:      in,
			Field:   field,
			Rule:    "enum",
			Message: fmt.Sprintf("value must be one of %v", rule.Enum),
		})
	}

	if num, ok := asFloat64(val); ok {
		if rule.Min != nil && num < *rule.Min {
			out = append(out, domain.ValidationViolation{
				In:      in,
				Field:   field,
				Rule:    "min",
				Message: fmt.Sprintf("must be >= %v", *rule.Min),
			})
		}
		if rule.Max != nil && num > *rule.Max {
			out = append(out, domain.ValidationViolation{
				In:      in,
				Field:   field,
				Rule:    "max",
				Message: fmt.Sprintf("must be <= %v", *rule.Max),
			})
		}
	}

	if s, ok := val.(string); ok {
		runeLen := utf8.RuneCountInString(s)
		if rule.MinLength != nil && runeLen < *rule.MinLength {
			out = append(out, domain.ValidationViolation{
				In:      in,
				Field:   field,
				Rule:    "min_length",
				Message: fmt.Sprintf("length must be >= %d", *rule.MinLength),
			})
		}
		if rule.MaxLength != nil && runeLen > *rule.MaxLength {
			out = append(out, domain.ValidationViolation{
				In:      in,
				Field:   field,
				Rule:    "max_length",
				Message: fmt.Sprintf("length must be <= %d", *rule.MaxLength),
			})
		}
		if rule.Pattern != "" {
			if re, err := compileValidatorRegex(rule.Pattern); err == nil && !re.MatchString(s) {
				out = append(out, domain.ValidationViolation{
					In:      in,
					Field:   field,
					Rule:    "pattern",
					Message: fmt.Sprintf("must match pattern %q", rule.Pattern),
				})
			}
		}
		if rule.Format != "" {
			if !matchesFormat(s, rule.Format) {
				out = append(out, domain.ValidationViolation{
					In:      in,
					Field:   field,
					Rule:    "format",
					Message: fmt.Sprintf("must be a valid %s", strings.ToLower(strings.TrimSpace(rule.Format))),
				})
			}
		}
	}

	if arr, ok := val.([]any); ok {
		if rule.MinItems != nil && len(arr) < *rule.MinItems {
			out = append(out, domain.ValidationViolation{
				In:      in,
				Field:   field,
				Rule:    "min_items",
				Message: fmt.Sprintf("must contain at least %d items", *rule.MinItems),
			})
		}
		if rule.MaxItems != nil && len(arr) > *rule.MaxItems {
			out = append(out, domain.ValidationViolation{
				In:      in,
				Field:   field,
				Rule:    "max_items",
				Message: fmt.Sprintf("must contain at most %d items", *rule.MaxItems),
			})
		}
	}

	return out
}

func matchesJSONType(val any, want string) bool {
	switch want {
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "integer":
		switch n := val.(type) {
		case json.Number:
			s := n.String()
			if strings.ContainsAny(s, ".eE") {
				return false
			}
			_, err := strconv.ParseInt(s, 10, 64)
			return err == nil
		case int, int64, int32:
			return true
		default:
			return false
		}
	case "number":
		_, ok := asFloat64(val)
		return ok
	default:
		return true
	}
}

func describeJSONType(val any) string {
	switch n := val.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case json.Number:
		s := n.String()
		if !strings.ContainsAny(s, ".eE") {
			if _, err := strconv.ParseInt(s, 10, 64); err == nil {
				return "integer"
			}
		}
		return "number"
	case int, int64, int32:
		return "integer"
	case float64, float32:
		return "number"
	default:
		return fmt.Sprintf("%T", val)
	}
}

func asFloat64(val any) (float64, bool) {
	switch n := val.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	default:
		return 0, false
	}
}

func inEnum(val any, allowed []any) bool {
	if vs, ok := val.(string); ok {
		for _, item := range allowed {
			if is, ok := item.(string); ok && vs == is {
				return true
			}
		}
		return false
	}
	vf, valIsNum := asFloat64(val)
	for _, item := range allowed {
		if valIsNum {
			if af, ok := asFloat64(item); ok {
				if vf == af {
					return true
				}
				continue
			}
		}
		if reflect.DeepEqual(val, item) {
			return true
		}
	}
	return false
}

func matchesFormat(s, format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "uuid":
		_, err := uuid.Parse(s)
		return err == nil
	case "email":
		if strings.ContainsAny(s, " \t\r\n") {
			return false
		}
		addr, err := mail.ParseAddress(s)
		if err != nil || addr.Address != s {
			return false
		}
		at := strings.LastIndexByte(s, '@')
		if at <= 0 || at >= len(s)-1 {
			return false
		}
		domainPart := s[at+1:]
		return strings.Contains(domainPart, ".") && !strings.HasPrefix(domainPart, ".") && !strings.HasSuffix(domainPart, ".")
	case "uri":
		u, err := url.ParseRequestURI(s)
		if err != nil || u.Scheme == "" {
			return false
		}
		if strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https") {
			return u.Host != ""
		}
		return true
	case "date":
		_, err := time.Parse("2006-01-02", s)
		return err == nil
	case "date-time":
		if _, err := time.Parse(time.RFC3339, s); err == nil {
			return true
		}
		_, err := time.Parse(time.RFC3339Nano, s)
		return err == nil
	default:
		return true
	}
}
