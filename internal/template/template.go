package template

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Context holds all runtime variables available to template interpolation.
type Context struct {
	Req   map[string]any
	Res   map[string]any
	Steps map[string]any
	Msg   map[string]any
	Trace map[string]any
	Env   map[string]string
	Now   func() time.Time
}

var knownHelpers = map[string]bool{
	"uuid":       true,
	"random_id":  true,
	"random_int": true,
	"now":        true,
	"now_unix":   true,
	"now_offset": true,
	"default":    true,
	"url_encode": true,
	"base64":     true,
}

// Validate checks template syntax (balanced braces and known helpers/roots).
func Validate(input string) error {
	for i := 0; i < len(input); i++ {
		if input[i] == '\\' && i+2 < len(input) && input[i+1] == '{' && input[i+2] == '{' {
			i += 2
			continue
		}
		if i+1 < len(input) && input[i] == '{' && input[i+1] == '{' {
			end := strings.Index(input[i+2:], "}}")
			if end < 0 {
				return fmt.Errorf("unclosed template expression starting at offset %d", i)
			}
			expr := strings.TrimSpace(input[i+2 : i+2+end])
			if expr == "" {
				return fmt.Errorf("empty template expression at offset %d", i)
			}
			if err := validateExpr(expr); err != nil {
				return err
			}
			i = i + 2 + end + 1
		}
	}
	return nil
}

func validateExpr(expr string) error {
	tokens, err := tokenize(expr)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("empty template expression")
	}
	head := tokens[0]
	if knownHelpers[head] {
		switch head {
		case "random_int":
			if len(tokens) != 3 {
				return fmt.Errorf("random_int expects 2 arguments (min max)")
			}
			if _, err := strconv.Atoi(tokens[1]); err != nil {
				return fmt.Errorf("random_int min must be integer: %w", err)
			}
			if _, err := strconv.Atoi(tokens[2]); err != nil {
				return fmt.Errorf("random_int max must be integer: %w", err)
			}
		case "now_offset":
			if len(tokens) != 2 {
				return fmt.Errorf("now_offset expects 1 duration argument")
			}
			if _, err := time.ParseDuration(unquote(tokens[1])); err != nil {
				return fmt.Errorf("now_offset invalid duration %q: %w", tokens[1], err)
			}
		case "default":
			if len(tokens) < 3 {
				return fmt.Errorf("default expects at least 2 arguments")
			}
		case "url_encode", "base64":
			if len(tokens) != 2 {
				return fmt.Errorf("%s expects 1 argument", head)
			}
		}
		return nil
	}
	if len(tokens) == 1 && isValidPathRoot(head) {
		return nil
	}
	return fmt.Errorf("unknown template helper or variable %q", head)
}

func isValidPathRoot(path string) bool {
	parts := strings.SplitN(path, ".", 2)
	switch parts[0] {
	case "req", "res", "steps", "msg", "trace", "env":
		return true
	default:
		return false
	}
}

// Render renders a plain text template (headers, URLs, XML, text, etc.).
func Render(input string, ctx *Context) string {
	return render(input, ctx, false)
}

// RenderJSON renders a JSON template with JSON-aware quoting & escaping rules.
func RenderJSON(input string, ctx *Context) string {
	return render(input, ctx, true)
}

func render(input string, ctx *Context, jsonMode bool) string {
	if !strings.Contains(input, "{{") {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))

	inQuotes := false
	escaped := false

	for i := 0; i < len(input); i++ {
		ch := input[i]
		if ch == '\\' && i+2 < len(input) && input[i+1] == '{' && input[i+2] == '{' {
			b.WriteString("{{")
			i += 2
			escaped = false
			continue
		}

		if i+1 < len(input) && ch == '{' && input[i+1] == '{' {
			end := strings.Index(input[i+2:], "}}")
			if end >= 0 {
				expr := strings.TrimSpace(input[i+2 : i+2+end])
				val := evalExpr(expr, ctx)
				b.WriteString(formatValue(val, jsonMode, inQuotes))
				i = i + 2 + end + 1
				escaped = false
				continue
			}
		}

		if jsonMode {
			if ch == '"' && !escaped {
				inQuotes = !inQuotes
			}
			if ch == '\\' && !escaped {
				escaped = true
			} else {
				escaped = false
			}
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func evalExpr(expr string, ctx *Context) any {
	tokens, err := tokenize(expr)
	if err != nil || len(tokens) == 0 {
		return nil
	}
	nowFn := time.Now
	if ctx != nil && ctx.Now != nil {
		nowFn = ctx.Now
	}

	switch tokens[0] {
	case "uuid":
		return uuid.NewString()
	case "random_id":
		return randomAlphaNum(12)
	case "random_int":
		if len(tokens) != 3 {
			return 0
		}
		minV, _ := strconv.Atoi(tokens[1])
		maxV, _ := strconv.Atoi(tokens[2])
		if maxV <= minV {
			return minV
		}
		n, err := rand.Int(rand.Reader, big.NewInt(int64(maxV-minV+1)))
		if err != nil {
			return minV
		}
		return minV + int(n.Int64())
	case "now":
		return nowFn().UTC().Format(time.RFC3339)
	case "now_unix":
		return nowFn().UTC().Unix()
	case "now_offset":
		if len(tokens) != 2 {
			return nowFn().UTC().Format(time.RFC3339)
		}
		d, err := time.ParseDuration(unquote(tokens[1]))
		if err != nil {
			return nowFn().UTC().Format(time.RFC3339)
		}
		return nowFn().UTC().Add(d).Format(time.RFC3339)
	case "default":
		for _, arg := range tokens[1:] {
			v := resolveArg(arg, ctx)
			if !isEmpty(v) {
				return v
			}
		}
		return ""
	case "url_encode":
		if len(tokens) != 2 {
			return ""
		}
		return url.QueryEscape(toString(resolveArg(tokens[1], ctx)))
	case "base64":
		if len(tokens) != 2 {
			return ""
		}
		return base64.StdEncoding.EncodeToString([]byte(toString(resolveArg(tokens[1], ctx))))
	default:
		return resolvePath(tokens[0], ctx)
	}
}

func resolveArg(tok string, ctx *Context) any {
	if isQuoted(tok) {
		return unquote(tok)
	}
	if isValidPathRoot(tok) {
		return resolvePath(tok, ctx)
	}
	if i, err := strconv.ParseInt(tok, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(tok, 64); err == nil {
		return f
	}
	if tok == "true" {
		return true
	}
	if tok == "false" {
		return false
	}
	return tok
}

func resolvePath(path string, ctx *Context) any {
	if ctx == nil {
		return nil
	}
	parts := strings.Split(path, ".")
	if len(parts) == 0 {
		return nil
	}
	var cur any
	switch parts[0] {
	case "req":
		cur = ctx.Req
	case "res":
		cur = ctx.Res
	case "steps":
		cur = ctx.Steps
	case "msg":
		cur = ctx.Msg
	case "trace":
		cur = ctx.Trace
	case "env":
		if len(parts) < 2 {
			return ""
		}
		key := strings.Join(parts[1:], ".")
		if ctx.Env != nil {
			if v, ok := ctx.Env[key]; ok {
				return v
			}
		}
		return os.Getenv(key)
	default:
		return nil
	}
	return walk(cur, parts[1:])
}

func walk(cur any, parts []string) any {
	for i, part := range parts {
		if cur == nil {
			return nil
		}
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[part]
			if !ok {
				// case-insensitive fallback for headers map
				v, ok = node[strings.ToLower(part)]
				if !ok {
					return nil
				}
			}
			cur = v
		case map[string]string:
			// Remaining segments may contain hyphens or dots if key is flat
			rem := strings.Join(parts[i:], ".")
			if v, ok := node[rem]; ok {
				return v
			}
			if v, ok := node[strings.ToLower(rem)]; ok {
				return v
			}
			if v, ok := node[part]; ok {
				cur = v
				continue
			}
			if v, ok := node[strings.ToLower(part)]; ok {
				cur = v
				continue
			}
			return nil
		case []any:
			idx, err := strconv.Atoi(part)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil
			}
			cur = node[idx]
		default:
			return nil
		}
	}
	return cur
}

func formatValue(val any, jsonMode bool, inQuotes bool) string {
	if !jsonMode {
		return toString(val)
	}
	if inQuotes {
		if val == nil {
			return ""
		}
		s := toString(val)
		if isSafeJSONString(s) {
			return s
		}
		raw, err := json.Marshal(s)
		if err != nil || len(raw) < 2 {
			return ""
		}
		// Strip surrounding quotes produced by json.Marshal since we are already inside quotes.
		return string(raw[1 : len(raw)-1])
	}
	if val == nil {
		return "null"
	}
	switch v := val.(type) {
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	case string:
		if isSafeJSONString(v) {
			return `"` + v + `"`
		}
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return "null"
	}
	return string(raw)
}

func isSafeJSONString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' || c >= 0x80 {
			return false
		}
	}
	return true
}

func toString(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

func isEmpty(val any) bool {
	if val == nil {
		return true
	}
	if s, ok := val.(string); ok {
		return s == ""
	}
	return false
}

// tokenize splits a template expression respecting quoted strings (including \"...\").
func tokenize(expr string) ([]string, error) {
	// Fast path for single-token expressions (e.g. req.params.id, now, random_id)
	if !strings.ContainsAny(expr, " \t\"'\\") {
		if expr == "" {
			return nil, nil
		}
		return []string{expr}, nil
	}
	// Normalize escaped quotes \" used inside JSON string literals.
	norm := strings.ReplaceAll(expr, `\"`, `"`)
	var tokens []string
	var cur strings.Builder
	inQuote := byte(0)

	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if inQuote != 0 {
			cur.WriteByte(c)
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			cur.WriteByte(c)
			continue
		}
		if c == ' ' || c == '\t' {
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if inQuote != 0 {
		return nil, fmt.Errorf("unterminated string in template %q", expr)
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

func isQuoted(s string) bool {
	return len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\''))
}

func unquote(s string) string {
	if isQuoted(s) {
		return s[1 : len(s)-1]
	}
	return s
}

const alphaNum = "abcdefghijklmnopqrstuvwxyz0123456789"

func randomAlphaNum(n int) string {
	if n <= 0 {
		return ""
	}
	var stackBuf [32]byte
	var raw []byte
	if n <= len(stackBuf) {
		raw = stackBuf[:n]
	} else {
		raw = make([]byte, n)
	}
	if _, err := rand.Read(raw); err != nil {
		for i := range raw {
			raw[i] = '0'
		}
		return string(raw)
	}
	for i := range raw {
		raw[i] = alphaNum[int(raw[i])%len(alphaNum)]
	}
	return string(raw)
}
