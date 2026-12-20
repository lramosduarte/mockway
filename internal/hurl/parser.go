package hurl

import (
	"fmt"
	"strconv"
	"strings"
)

// File represents a parsed .hurl document containing one or more sequential entries.
type File struct {
	Entries []Entry
}

// Entry represents a single request/response pair inside a .hurl file.
type Entry struct {
	Comments   []string
	Method     string
	URL        string
	Headers    []Header
	Query      []Header
	Form       []Header
	Options    map[string]string
	BasicAuth  *BasicAuth
	Body       string
	Response   *Response
	LineNumber int
}

// Header represents an ordered key-value pair (header, query param, or form param).
type Header struct {
	Key   string
	Value string
}

// BasicAuth represents Hurl's [BasicAuth] section.
type BasicAuth struct {
	Username string
	Password string
}

// Response represents the optional HTTP response block of a Hurl entry.
type Response struct {
	Version  string
	Status   int // 0 means wildcard (*)
	Headers  []Header
	Captures []Capture
	Asserts  []string
	Body     string
}

// Capture represents one line in a Hurl [Captures] section (e.g. `token: jsonpath "$.access_token"`).
type Capture struct {
	Name  string
	Query string
}

var validHurlMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true,
	"DELETE": true, "CONNECT": true, "OPTIONS": true, "TRACE": true, "PATCH": true,
}

// Parse parses a .hurl file into structured sequential entries.
func Parse(raw []byte) (*File, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\uFEFF")
	lines := strings.Split(text, "\n")

	out := &File{}
	var pendingComments []string
	var cur *Entry
	inResponse := false
	section := "" // "", "query", "form", "options", "basicauth", "captures", "asserts", "other"
	inBody := false
	inTripleBacktick := false
	var bodyLines []string

	flushBody := func() {
		if cur == nil || !inBody {
			return
		}
		joined := strings.TrimSpace(strings.Join(bodyLines, "\n"))
		if inResponse && cur.Response != nil {
			cur.Response.Body = joined
		} else {
			cur.Body = joined
		}
		inBody = false
		bodyLines = nil
	}

	flushEntry := func() {
		if cur == nil {
			return
		}
		flushBody()
		out.Entries = append(out.Entries, *cur)
		cur = nil
		inResponse = false
		section = ""
	}

	for idx, rawLine := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(rawLine)

		// Multiline backtick body inside request or response.
		if inTripleBacktick {
			if strings.HasPrefix(trimmed, "```") {
				inTripleBacktick = false
				flushBody()
				continue
			}
			bodyLines = append(bodyLines, rawLine)
			continue
		}

		// Inside an unquoted body (JSON/XML/raw): stop on response header line or next request entry.
		if inBody {
			if !inResponse && isResponseLine(trimmed) {
				flushBody()
				// fall through to parse HTTP response line
			} else if inResponse && isRequestLine(trimmed) {
				flushEntry()
				// fall through to parse new request line
			} else if inResponse && strings.HasPrefix(trimmed, "#") && len(bodyLines) > 0 && isCompleteBody(strings.Join(bodyLines, "\n")) {
				// Comment starting the next entry after a complete response body.
				flushEntry()
				pendingComments = append(pendingComments, strings.TrimSpace(strings.TrimPrefix(trimmed, "#")))
				continue
			} else {
				bodyLines = append(bodyLines, rawLine)
				continue
			}
		}

		if trimmed == "" {
			continue
		}

		// Full-line comments
		if strings.HasPrefix(trimmed, "#") {
			c := strings.TrimSpace(strings.TrimPrefix(trimmed, "#"))
			if cur == nil || (inResponse && section == "" && cur.Response != nil) {
				if cur != nil {
					flushEntry()
				}
				if c != "" {
					pendingComments = append(pendingComments, c)
				}
			}
			continue
		}

		// Request line starts a new entry.
		if isRequestLine(trimmed) {
			flushEntry()
			method, target := splitRequestLine(trimmed)
			cur = &Entry{
				Comments:   append([]string(nil), pendingComments...),
				Method:     method,
				URL:        target,
				Options:    map[string]string{},
				LineNumber: lineNum,
			}
			pendingComments = nil
			inResponse = false
			section = ""
			continue
		}

		if cur == nil {
			return nil, fmt.Errorf("line %d: expected HTTP method and URL, got %q", lineNum, trimmed)
		}

		// Response line transitions current entry to response phase.
		if !inResponse && isResponseLine(trimmed) {
			ver, status, err := parseResponseLine(trimmed)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNum, err)
			}
			cur.Response = &Response{
				Version: ver,
				Status:  status,
			}
			inResponse = true
			section = ""
			continue
		}

		// Section header: [QueryStringParams], [Options], [Captures], [Asserts], ...
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			secName := strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			switch secName {
			case "querystringparams", "query":
				section = "query"
			case "formparams", "form":
				section = "form"
			case "options":
				section = "options"
			case "basicauth":
				section = "basicauth"
			case "captures":
				section = "captures"
			case "asserts":
				section = "asserts"
			default:
				section = "other"
			}
			continue
		}

		// Multiline backtick body delimiter
		if strings.HasPrefix(trimmed, "```") {
			section = ""
			inBody = true
			inTripleBacktick = true
			bodyLines = nil
			continue
		}

		// Body starts directly with JSON object/array or XML tag
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "<") {
			section = ""
			inBody = true
			bodyLines = []string{rawLine}
			continue
		}

		// Section-specific entries
		switch section {
		case "query":
			if k, v, ok := splitKV(stripTrailingComment(trimmed)); ok {
				cur.Query = append(cur.Query, Header{Key: k, Value: v})
			}
			continue
		case "form":
			if k, v, ok := splitKV(stripTrailingComment(trimmed)); ok {
				cur.Form = append(cur.Form, Header{Key: k, Value: v})
			}
			continue
		case "options":
			if k, v, ok := splitKV(stripTrailingComment(trimmed)); ok {
				cur.Options[strings.ToLower(k)] = v
			}
			continue
		case "basicauth":
			if k, v, ok := splitKV(stripTrailingComment(trimmed)); ok {
				cur.BasicAuth = &BasicAuth{Username: k, Password: v}
			}
			continue
		case "captures":
			if inResponse && cur.Response != nil {
				if k, v, ok := splitKV(stripTrailingComment(trimmed)); ok {
					cur.Response.Captures = append(cur.Response.Captures, Capture{Name: k, Query: v})
				}
			}
			continue
		case "asserts":
			if inResponse && cur.Response != nil {
				cur.Response.Asserts = append(cur.Response.Asserts, stripTrailingComment(trimmed))
			}
			continue
		case "other":
			continue
		}

		// Default header line (`Key: Value`)
		if k, v, ok := splitKV(trimmed); ok {
			if inResponse && cur.Response != nil {
				cur.Response.Headers = append(cur.Response.Headers, Header{Key: k, Value: v})
			} else {
				cur.Headers = append(cur.Headers, Header{Key: k, Value: v})
			}
			continue
		}

		// Plain text body fallback
		inBody = true
		bodyLines = []string{rawLine}
	}

	flushEntry()

	if len(out.Entries) == 0 {
		return nil, fmt.Errorf("hurl file contains no HTTP entries")
	}
	return out, nil
}

func isRequestLine(trimmed string) bool {
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return false
	}
	if !validHurlMethods[strings.ToUpper(fields[0])] {
		return false
	}
	u := fields[1]
	return strings.HasPrefix(u, "http://") ||
		strings.HasPrefix(u, "https://") ||
		strings.HasPrefix(u, "/") ||
		strings.HasPrefix(u, "{{")
}

func splitRequestLine(trimmed string) (string, string) {
	fields := strings.Fields(trimmed)
	method := strings.ToUpper(fields[0])
	target := fields[1]
	return method, target
}

func isResponseLine(trimmed string) bool {
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return false
	}
	head := strings.ToUpper(fields[0])
	if head != "HTTP" && !strings.HasPrefix(head, "HTTP/") {
		return false
	}
	if fields[1] == "*" {
		return true
	}
	n, err := strconv.Atoi(fields[1])
	return err == nil && n >= 100 && n <= 599
}

func parseResponseLine(trimmed string) (string, int, error) {
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return "", 0, fmt.Errorf("invalid HTTP response line %q", trimmed)
	}
	ver := fields[0]
	if fields[1] == "*" {
		return ver, 0, nil
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil || code < 100 || code > 599 {
		return "", 0, fmt.Errorf("invalid HTTP status code %q", fields[1])
	}
	return ver, code, nil
}

func splitKV(line string) (string, string, bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	key := strings.TrimSpace(line[:idx])
	if key == "" || strings.ContainsAny(key, " \t") {
		return "", "", false
	}
	val := strings.TrimSpace(line[idx+1:])
	return key, val, true
}

func stripTrailingComment(s string) string {
	inQuotes := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuotes {
			escaped = true
			continue
		}
		if c == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func isCompleteBody(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		return true
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		return true
	}
	if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") {
		return true
	}
	return false
}
