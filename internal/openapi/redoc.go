package openapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	redocStateScriptRe = regexp.MustCompile(`(?is)<script[^>]*\bid=["']redoc-state["'][^>]*>(.*?)</script>`)
	openapiScriptRe    = regexp.MustCompile(`(?is)<script[^>]*\bid=["']openapi-spec["'][^>]*>(.*?)</script>`)
	redocStateVarRe    = regexp.MustCompile(`(?s)__redoc_state\s*=\s*`)
	redocInitRe        = regexp.MustCompile(`(?s)Redoc\.init\s*\(\s*`)
	redocTagSpecURLRe  = regexp.MustCompile(`(?is)<redoc\b[^>]*\bspec-url\s*=\s*["']([^"']+)["']`)
)

// ExtractRedocSpec extracts an OpenAPI specification (JSON or YAML bytes) from a Redoc HTML page.
// Supports embedded __redoc_state, <script id="redoc-state">, Redoc.init(specOrURL),
// <redoc spec-url="...">, and <script id="openapi-spec">.
func ExtractRedocSpec(ctx context.Context, htmlBytes []byte, sourceLocation string) ([]byte, error) {
	html := string(htmlBytes)

	// 1. <script id="redoc-state" type="application/json">...</script>
	if m := redocStateScriptRe.FindStringSubmatch(html); len(m) == 2 {
		if specBytes, err := unwrapRedocState([]byte(strings.TrimSpace(m[1]))); err == nil {
			return specBytes, nil
		}
	}

	// 2. const __redoc_state = { ... };
	if loc := redocStateVarRe.FindStringIndex(html); loc != nil {
		rawObj, err := decodeLeadingJSONValue(html[loc[1]:])
		if err == nil {
			if specBytes, err := unwrapRedocState(rawObj); err == nil {
				return specBytes, nil
			}
		}
	}

	// 3. Redoc.init(<object | 'url' | "url">, ...)
	if loc := redocInitRe.FindStringIndex(html); loc != nil {
		rest := strings.TrimSpace(html[loc[1]:])
		if strings.HasPrefix(rest, "{") {
			rawObj, err := decodeLeadingJSONValue(rest)
			if err == nil {
				return rawObj, nil
			}
		} else if strings.HasPrefix(rest, "'") || strings.HasPrefix(rest, `"`) {
			quote := rest[0]
			if end := strings.IndexByte(rest[1:], quote); end >= 0 {
				specRef := rest[1 : 1+end]
				return loadRedocReferencedSpec(ctx, specRef, sourceLocation)
			}
		}
	}

	// 4. <redoc spec-url="...">
	if m := redocTagSpecURLRe.FindStringSubmatch(html); len(m) == 2 {
		return loadRedocReferencedSpec(ctx, strings.TrimSpace(m[1]), sourceLocation)
	}

	// 5. <script type="application/json" id="openapi-spec">
	if m := openapiScriptRe.FindStringSubmatch(html); len(m) == 2 {
		trimmed := strings.TrimSpace(m[1])
		if trimmed != "" {
			return []byte(trimmed), nil
		}
	}

	return nil, fmt.Errorf("could not locate an OpenAPI spec or spec-url in Redoc HTML")
}

func unwrapRedocState(raw []byte) ([]byte, error) {
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	// If it already looks like an OpenAPI document at the top level.
	if _, hasOpenAPI := state["openapi"]; hasOpenAPI {
		return raw, nil
	}
	if specObj, ok := state["spec"].(map[string]any); ok {
		if data, ok := specObj["data"].(map[string]any); ok {
			return json.Marshal(data)
		}
		if _, hasOpenAPI := specObj["openapi"]; hasOpenAPI {
			return json.Marshal(specObj)
		}
	}
	return nil, fmt.Errorf("redoc state does not contain spec.data")
}

func decodeLeadingJSONValue(s string) ([]byte, error) {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(s)))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(raw), nil
}

func loadRedocReferencedSpec(ctx context.Context, specRef, sourceLocation string) ([]byte, error) {
	if strings.HasPrefix(specRef, "data:") {
		return decodeDataURI(specRef)
	}
	resolved := resolveRelativeRef(specRef, sourceLocation)
	raw, _, err := LoadSpecSource(ctx, resolved)
	return raw, err
}

func decodeDataURI(uri string) ([]byte, error) {
	comma := strings.IndexByte(uri, ',')
	if comma < 0 {
		return nil, fmt.Errorf("malformed data URI")
	}
	meta := uri[5:comma]
	payload := uri[comma+1:]
	if strings.Contains(meta, ";base64") {
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, fmt.Errorf("decode base64 data URI: %w", err)
		}
		return decoded, nil
	}
	unescaped, err := url.PathUnescape(payload)
	if err != nil {
		return []byte(payload), nil
	}
	return []byte(unescaped), nil
}

func resolveRelativeRef(specRef, sourceLocation string) string {
	if strings.HasPrefix(specRef, "http://") || strings.HasPrefix(specRef, "https://") {
		return specRef
	}
	if strings.HasPrefix(sourceLocation, "http://") || strings.HasPrefix(sourceLocation, "https://") {
		base, err := url.Parse(sourceLocation)
		if err == nil {
			if refURL, err := url.Parse(specRef); err == nil {
				return base.ResolveReference(refURL).String()
			}
		}
		return specRef
	}
	if filepath.IsAbs(specRef) || sourceLocation == "" {
		return specRef
	}
	return filepath.Join(filepath.Dir(sourceLocation), specRef)
}
