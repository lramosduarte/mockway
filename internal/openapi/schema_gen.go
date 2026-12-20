package openapi

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// resolveRef resolves a local JSON Pointer (#/...) within doc, guarding against cycles.
func resolveRef(ref string, doc map[string]any) (map[string]any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = doc
	for _, rawPart := range parts {
		part := strings.ReplaceAll(strings.ReplaceAll(rawPart, "~1", "/"), "~0", "~")
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[part]
			if !ok {
				return nil, false
			}
			cur = next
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
	m, ok := cur.(map[string]any)
	return m, ok
}

// resolveSchema resolves $ref and merges allOf / selects primary branch of oneOf/anyOf.
func resolveSchema(schema map[string]any, doc map[string]any, seen map[string]bool) map[string]any {
	if schema == nil {
		return nil
	}
	if seen == nil {
		seen = map[string]bool{}
	}

	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		if seen[ref] {
			return map[string]any{}
		}
		target, found := resolveRef(ref, doc)
		if !found {
			return map[string]any{}
		}
		nextSeen := copyBoolMap(seen)
		nextSeen[ref] = true
		resolved := resolveSchema(target, doc, nextSeen)
		// OpenAPI 3.1 allows sibling keywords next to $ref.
		merged := copyAnyMap(resolved)
		for k, v := range schema {
			if k == "$ref" {
				continue
			}
			merged[k] = v
		}
		return merged
	}

	out := copyAnyMap(schema)

	// Merge allOf schemas into a single object representation.
	if allOf, ok := out["allOf"].([]any); ok && len(allOf) > 0 {
		mergedProps := map[string]any{}
		if existing, ok := out["properties"].(map[string]any); ok {
			for k, v := range existing {
				mergedProps[k] = v
			}
		}
		reqSet := map[string]bool{}
		for _, r := range toStringSlice(out["required"]) {
			reqSet[r] = true
		}
		for _, item := range allOf {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			sub := resolveSchema(m, doc, seen)
			if props, ok := sub["properties"].(map[string]any); ok {
				for k, v := range props {
					mergedProps[k] = v
				}
			}
			for _, r := range toStringSlice(sub["required"]) {
				reqSet[r] = true
			}
			if _, hasType := out["type"]; !hasType && sub["type"] != nil {
				out["type"] = sub["type"]
			}
			for _, kw := range []string{"format", "pattern", "enum", "minimum", "maximum", "minLength", "maxLength", "minItems", "maxItems", "items", "example", "default"} {
				if _, exists := out[kw]; !exists && sub[kw] != nil {
					out[kw] = sub[kw]
				}
			}
		}
		if len(mergedProps) > 0 {
			out["properties"] = mergedProps
			if out["type"] == nil {
				out["type"] = "object"
			}
		}
		if len(reqSet) > 0 {
			reqList := make([]any, 0, len(reqSet))
			keys := make([]string, 0, len(reqSet))
			for k := range reqSet {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				reqList = append(reqList, k)
			}
			out["required"] = reqList
		}
	}

	// For anyOf / oneOf, pick the first non-null branch and note nullability.
	for _, key := range []string{"oneOf", "anyOf"} {
		branches, ok := out[key].([]any)
		if !ok || len(branches) == 0 {
			continue
		}
		nullable := false
		var chosen map[string]any
		for _, item := range branches {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			sub := resolveSchema(m, doc, seen)
			t, isNull := extractSchemaType(sub)
			if isNull && t == "" {
				nullable = true
				continue
			}
			if chosen == nil {
				chosen = sub
			}
		}
		if chosen != nil {
			for k, v := range chosen {
				if _, exists := out[k]; !exists {
					out[k] = v
				}
			}
		}
		if nullable {
			out["nullable"] = true
		}
	}

	return out
}

// extractSchemaType normalizes OpenAPI 3.0 (`type: string`, `nullable: true`)
// and OpenAPI 3.1 (`type: ["string", "null"]`) into (primaryType, nullable).
func extractSchemaType(schema map[string]any) (string, bool) {
	if schema == nil {
		return "", false
	}
	nullable, _ := schema["nullable"].(bool)
	switch t := schema["type"].(type) {
	case string:
		if t == "null" {
			return "", true
		}
		return t, nullable
	case []any:
		primary := ""
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if s == "null" {
				nullable = true
			} else if primary == "" {
				primary = s
			}
		}
		return primary, nullable
	default:
		if _, hasProps := schema["properties"]; hasProps {
			return "object", nullable
		}
		if _, hasItems := schema["items"]; hasItems {
			return "array", nullable
		}
		return "", nullable
	}
}

// SynthesizeExample builds a deterministic realistic value from an OpenAPI schema.
func SynthesizeExample(schema map[string]any, doc map[string]any, depth int, seen map[string]bool) any {
	if schema == nil || depth <= 0 {
		return nil
	}
	if seen == nil {
		seen = map[string]bool{}
	}
	if ref, ok := schema["$ref"].(string); ok && ref != "" {
		if seen[ref] {
			return map[string]any{}
		}
		target, found := resolveRef(ref, doc)
		if !found {
			return map[string]any{}
		}
		nextSeen := copyBoolMap(seen)
		nextSeen[ref] = true
		return SynthesizeExample(target, doc, depth-1, nextSeen)
	}

	resolved := resolveSchema(schema, doc, seen)

	if ex, ok := resolved["example"]; ok && ex != nil {
		return ex
	}
	if def, ok := resolved["default"]; ok && def != nil {
		return def
	}
	if exs, ok := resolved["examples"].([]any); ok && len(exs) > 0 && exs[0] != nil {
		return exs[0]
	}
	if enum, ok := resolved["enum"].([]any); ok && len(enum) > 0 && enum[0] != nil {
		return enum[0]
	}

	typ, _ := extractSchemaType(resolved)
	format, _ := resolved["format"].(string)

	switch typ {
	case "object":
		props, _ := resolved["properties"].(map[string]any)
		obj := make(map[string]any, len(props))
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if pm, ok := props[k].(map[string]any); ok {
				obj[k] = SynthesizeExample(pm, doc, depth-1, seen)
			}
		}
		return obj
	case "array":
		if items, ok := resolved["items"].(map[string]any); ok {
			elem := SynthesizeExample(items, doc, depth-1, seen)
			if elem != nil {
				return []any{elem}
			}
		}
		return []any{}
	case "integer":
		if minV, ok := asFloat(resolved["minimum"]); ok {
			iv := int64(minV)
			if excl, _ := resolved["exclusiveMinimum"].(bool); excl {
				iv++
			}
			return iv
		}
		if maxV, ok := asFloat(resolved["maximum"]); ok && maxV < 1 {
			return int64(maxV)
		}
		return int64(1)
	case "number":
		if minV, ok := asFloat(resolved["minimum"]); ok {
			return minV
		}
		return 1.5
	case "boolean":
		return true
	case "string":
		return sampleStringForFormat(format, resolved)
	default:
		return "string"
	}
}

func sampleStringForFormat(format string, schema map[string]any) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "uuid":
		return "550e8400-e29b-41d4-a716-446655440000"
	case "email":
		return "user@example.com"
	case "uri", "url":
		return "https://example.com/resource"
	case "date":
		return "2026-01-15"
	case "date-time":
		return "2026-01-15T12:00:00Z"
	default:
		base := "example"
		if minLen, ok := asInt(schema["minLength"]); ok && minLen > len(base) {
			base = strings.Repeat("a", minLen)
		}
		if maxLen, ok := asInt(schema["maxLength"]); ok && maxLen > 0 && len(base) > maxLen {
			base = base[:maxLen]
		}
		return base
	}
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		return 0, false
	}
}

func asInt(v any) (int, bool) {
	f, ok := asFloat(v)
	if !ok {
		return 0, false
	}
	return int(f), true
}

func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func copyAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyBoolMap(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func normalizeYAMLToJSONTypes(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLToJSONTypes(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprintf("%v", k)] = normalizeYAMLToJSONTypes(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAMLToJSONTypes(val)
		}
		return out
	default:
		return v
	}
}
