package parser

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lramosduarte/mockway/internal/domain"
)

type codeBlock struct {
	Lang    string
	Content string
}

type frontmatter struct {
	ID       string              `yaml:"id,omitempty"`
	Name     string              `yaml:"name,omitempty"`
	Mode     domain.RouteMode    `yaml:"mode,omitempty"`
	Priority int                 `yaml:"priority,omitempty"`
	Tags     []string            `yaml:"tags,omitempty"`
	Times    int                 `yaml:"times,omitempty"`
	TTL      string              `yaml:"ttl,omitempty"`
	Proxy    *domain.ProxyConfig `yaml:"proxy,omitempty"`
	Match    domain.MatchConfig  `yaml:"match"`
}

// ParseMarkdown parses a mockway .md document into a domain.Route.
// defaultID is used when frontmatter omits `id`.
func ParseMarkdown(raw []byte, defaultID string) (*domain.Route, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.TrimPrefix(text, "\uFEFF") // strip optional UTF-8 BOM

	fmYAML, rest, err := splitFrontmatter(text)
	if err != nil {
		return nil, err
	}

	var fm frontmatter
	if err := yaml.Unmarshal([]byte(fmYAML), &fm); err != nil {
		return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}

	route := &domain.Route{
		ID:       strings.TrimSpace(fm.ID),
		Name:     strings.TrimSpace(fm.Name),
		Mode:     fm.Mode,
		Priority: fm.Priority,
		Tags:     fm.Tags,
		Times:    fm.Times,
		TTL:      strings.TrimSpace(fm.TTL),
		Proxy:    fm.Proxy,
		Match:    fm.Match,
		Response: domain.ResponseSpec{
			Status: 200,
		},
	}

	if route.ID == "" {
		route.ID = strings.TrimSuffix(filepath.ToSlash(defaultID), ".md")
	}
	if route.Name == "" {
		route.Name = route.ID
	}
	if route.Mode == "" {
		route.Mode = domain.ModeMock
	}
	route.Match.Method = strings.ToUpper(strings.TrimSpace(route.Match.Method))
	route.Match.Path = strings.TrimSpace(route.Match.Path)

	secs := splitSections(rest)
	route.Description = strings.TrimSpace(secs.description)
	route.HasRequest = secs.hasRequest
	route.HasResponse = secs.hasResponse
	route.HasStream = secs.hasStream

	if secs.hasRequest {
		reqSpec, err := parseRequestSection(secs.request)
		if err != nil {
			return nil, fmt.Errorf("## Request: %w", err)
		}
		route.Request = reqSpec
	}

	if secs.hasResponse {
		if err := parseResponseSection(secs.response, &route.Response); err != nil {
			return nil, fmt.Errorf("## Response: %w", err)
		}
	}

	if secs.hasStream {
		streamSpec, err := parseStreamSection(secs.stream)
		if err != nil {
			return nil, fmt.Errorf("## Stream: %w", err)
		}
		route.Stream = streamSpec
	}

	if secs.chain != "" {
		steps, err := parseChainSection(secs.chain)
		if err != nil {
			return nil, fmt.Errorf("## Chain: %w", err)
		}
		route.Chain = steps
	}

	return route, nil
}

func splitFrontmatter(text string) (string, string, error) {
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", "", fmt.Errorf("missing opening frontmatter delimiter '---' on line 1")
	}
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return "", "", fmt.Errorf("unclosed frontmatter: missing closing '---'")
	}
	fm := strings.Join(lines[1:endIdx], "\n")
	rest := strings.Join(lines[endIdx+1:], "\n")
	return fm, rest, nil
}

type parsedSections struct {
	description string
	request     string
	response    string
	stream      string
	chain       string
	hasRequest  bool
	hasResponse bool
	hasStream   bool
}

func splitSections(body string) parsedSections {
	lines := strings.Split(body, "\n")
	var descLines, reqLines, respLines, streamLines, chainLines []string
	var out parsedSections
	current := "desc"
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isFenceStart(trimmed, inFence, fenceChar, fenceLen) {
			if !inFence {
				inFence = true
				fenceChar = trimmed[0]
				fenceLen = countLeading(trimmed, fenceChar)
			} else if trimmed[0] == fenceChar && countLeading(trimmed, fenceChar) >= fenceLen && strings.TrimSpace(trimmed[countLeading(trimmed, fenceChar):]) == "" {
				inFence = false
			}
		}

		if !inFence && strings.HasPrefix(trimmed, "## ") {
			heading := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
			switch heading {
			case "request":
				current = "request"
				out.hasRequest = true
				continue
			case "response":
				current = "response"
				out.hasResponse = true
				continue
			case "stream":
				current = "stream"
				out.hasStream = true
				continue
			case "chain":
				current = "chain"
				continue
			}
		}

		switch current {
		case "desc":
			descLines = append(descLines, line)
		case "request":
			reqLines = append(reqLines, line)
		case "response":
			respLines = append(respLines, line)
		case "stream":
			streamLines = append(streamLines, line)
		case "chain":
			chainLines = append(chainLines, line)
		}
	}

	out.description = strings.Join(descLines, "\n")
	out.request = strings.Join(reqLines, "\n")
	out.response = strings.Join(respLines, "\n")
	out.stream = strings.Join(streamLines, "\n")
	out.chain = strings.Join(chainLines, "\n")
	return out
}

func parseRequestSection(sec string) (*domain.RequestSpec, error) {
	blocks := extractCodeBlocks(sec)
	for _, blk := range blocks {
		lang := strings.ToLower(strings.TrimSpace(blk.Lang))
		if lang == "yaml" || lang == "yml" {
			var spec domain.RequestSpec
			if err := yaml.Unmarshal([]byte(blk.Content), &spec); err != nil {
				return nil, fmt.Errorf("invalid request contract YAML: %w", err)
			}
			spec.Validate = strings.ToLower(strings.TrimSpace(spec.Validate))
			return &spec, nil
		}
	}
	return &domain.RequestSpec{}, nil
}

func parseStreamSection(sec string) (*domain.StreamSpec, error) {
	blocks := extractCodeBlocks(sec)
	for _, blk := range blocks {
		lang := strings.ToLower(strings.TrimSpace(blk.Lang))
		if lang == "yaml" || lang == "yml" {
			var spec domain.StreamSpec
			if err := yaml.Unmarshal([]byte(blk.Content), &spec); err != nil {
				return nil, fmt.Errorf("invalid stream YAML: %w", err)
			}
			return &spec, nil
		}
	}
	return &domain.StreamSpec{}, nil
}

func parseResponseSection(sec string, resp *domain.ResponseSpec) error {
	blocks := extractCodeBlocks(sec)
	yamlParsed := false
	bodyParsed := false

	for _, blk := range blocks {
		lang := strings.ToLower(strings.TrimSpace(blk.Lang))
		if (lang == "yaml" || lang == "yml") && !yamlParsed {
			if err := yaml.Unmarshal([]byte(blk.Content), resp); err != nil {
				return fmt.Errorf("invalid response metadata YAML: %w", err)
			}
			if resp.Status == 0 {
				resp.Status = 200
			}
			yamlParsed = true
			continue
		}
		if !bodyParsed {
			if lang == "" {
				lang = "text"
			}
			resp.BodyType = lang
			resp.Body = blk.Content
			bodyParsed = true
		}
	}
	return nil
}

func parseChainSection(sec string) ([]domain.ChainStep, error) {
	lines := strings.Split(sec, "\n")
	type rawStep struct {
		title string
		lines []string
	}
	var rawSteps []rawStep
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isFenceStart(trimmed, inFence, fenceChar, fenceLen) {
			if !inFence {
				inFence = true
				fenceChar = trimmed[0]
				fenceLen = countLeading(trimmed, fenceChar)
			} else if trimmed[0] == fenceChar && countLeading(trimmed, fenceChar) >= fenceLen && strings.TrimSpace(trimmed[countLeading(trimmed, fenceChar):]) == "" {
				inFence = false
			}
		}

		if !inFence && strings.HasPrefix(trimmed, "### ") {
			title := strings.TrimSpace(strings.TrimPrefix(trimmed, "### "))
			rawSteps = append(rawSteps, rawStep{title: title})
			continue
		}
		if len(rawSteps) > 0 {
			rawSteps[len(rawSteps)-1].lines = append(rawSteps[len(rawSteps)-1].lines, line)
		}
	}

	steps := make([]domain.ChainStep, 0, len(rawSteps))
	for i, rs := range rawSteps {
		blocks := extractCodeBlocks(strings.Join(rs.lines, "\n"))
		var step domain.ChainStep
		step.Name = rs.title
		yamlParsed := false
		bodyParsed := false

		for _, blk := range blocks {
			lang := strings.ToLower(strings.TrimSpace(blk.Lang))
			if (lang == "yaml" || lang == "yml") && !yamlParsed {
				if err := yaml.Unmarshal([]byte(blk.Content), &step); err != nil {
					return nil, fmt.Errorf("step %d (%q) invalid YAML: %w", i+1, rs.title, err)
				}
				yamlParsed = true
				continue
			}
			if !bodyParsed {
				if lang == "" {
					lang = "text"
				}
				step.BodyType = lang
				step.Body = blk.Content
				bodyParsed = true
			}
		}
		if !yamlParsed {
			return nil, fmt.Errorf("step %d (%q) is missing its configuration yaml block", i+1, rs.title)
		}
		step.Method = strings.ToUpper(strings.TrimSpace(step.Method))
		step.URL = strings.TrimSpace(step.URL)
		steps = append(steps, step)
	}
	return steps, nil
}

func extractCodeBlocks(sec string) []codeBlock {
	lines := strings.Split(sec, "\n")
	var blocks []codeBlock
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	var curLang string
	var curLines []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) && countLeading(trimmed, trimmed[0]) >= 3 {
				inFence = true
				fenceChar = trimmed[0]
				fenceLen = countLeading(trimmed, fenceChar)
				curLang = strings.TrimSpace(trimmed[fenceLen:])
				if sp := strings.IndexAny(curLang, " \t"); sp >= 0 {
					curLang = curLang[:sp]
				}
				curLines = nil
				continue
			}
		} else {
			if len(trimmed) >= fenceLen && trimmed[0] == fenceChar && countLeading(trimmed, fenceChar) >= fenceLen && strings.TrimSpace(trimmed[countLeading(trimmed, fenceChar):]) == "" {
				blocks = append(blocks, codeBlock{
					Lang:    curLang,
					Content: strings.Join(curLines, "\n"),
				})
				inFence = false
				continue
			}
			curLines = append(curLines, line)
		}
	}
	return blocks
}

func isFenceStart(trimmed string, inFence bool, fenceChar byte, fenceLen int) bool {
	if !inFence {
		return (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) && countLeading(trimmed, trimmed[0]) >= 3
	}
	return len(trimmed) >= fenceLen && trimmed[0] == fenceChar && countLeading(trimmed, fenceChar) >= fenceLen
}

func countLeading(s string, ch byte) int {
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return n
}

// DefaultContentType returns the default Content-Type for a payload block language tag.
func DefaultContentType(bodyType string) string {
	switch strings.ToLower(strings.TrimSpace(bodyType)) {
	case "json":
		return "application/json; charset=utf-8"
	case "xml":
		return "application/xml; charset=utf-8"
	case "html":
		return "text/html; charset=utf-8"
	case "form":
		return "application/x-www-form-urlencoded"
	case "raw":
		return "application/octet-stream"
	default:
		return "text/plain; charset=utf-8"
	}
}

// SerializeMarkdown renders a domain.Route back into canonical mockway Markdown (.md).
func SerializeMarkdown(r *domain.Route) (string, error) {
	fm := frontmatter{
		ID:       r.ID,
		Name:     r.Name,
		Mode:     r.Mode,
		Priority: r.Priority,
		Tags:     r.Tags,
		Times:    r.Times,
		TTL:      r.TTL,
		Proxy:    r.Proxy,
		Match:    r.Match,
	}
	fmBytes, err := marshalYAML(fm)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("---\n")
	b.Write(fmBytes)
	b.WriteString("---\n")

	if strings.TrimSpace(r.Description) != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimSpace(r.Description))
		b.WriteString("\n")
	}

	if r.Request != nil && !r.Request.IsEmpty() {
		reqBytes, err := marshalYAML(r.Request)
		if err != nil {
			return "", err
		}
		if len(bytes.TrimSpace(reqBytes)) > 0 {
			b.WriteString("\n## Request\n\n```yaml\n")
			b.Write(reqBytes)
			b.WriteString("```\n")
		}
	}

	if r.Mode == domain.ModeMock || r.Response.Status != 0 || r.Response.Body != "" || r.Response.BodyFile != "" || len(r.Response.Headers) > 0 {
		b.WriteString("\n## Response\n\n")
		respMeta := r.Response
		if respMeta.Status == 0 {
			respMeta.Status = 200
		}
		metaBytes, err := marshalYAML(respMeta)
		if err != nil {
			return "", err
		}
		if len(bytes.TrimSpace(metaBytes)) > 0 {
			b.WriteString("```yaml\n")
			b.Write(metaBytes)
			b.WriteString("```\n")
		}
		if r.Response.Body != "" {
			lang := r.Response.BodyType
			if lang == "" {
				lang = "text"
			}
			fence := safeFence(r.Response.Body)
			b.WriteString("\n")
			b.WriteString(fence + lang + "\n")
			b.WriteString(r.Response.Body)
			if !strings.HasSuffix(r.Response.Body, "\n") {
				b.WriteString("\n")
			}
			b.WriteString(fence + "\n")
		}
	}

	if r.Stream != nil && !r.Stream.IsEmpty() {
		streamBytes, err := marshalYAML(r.Stream)
		if err != nil {
			return "", err
		}
		if len(bytes.TrimSpace(streamBytes)) > 0 {
			b.WriteString("\n## Stream\n\n```yaml\n")
			b.Write(streamBytes)
			b.WriteString("```\n")
		}
	}

	if len(r.Chain) > 0 {
		b.WriteString("\n## Chain\n")
		for i, step := range r.Chain {
			title := step.Name
			if title == "" {
				if step.ID != "" {
					title = fmt.Sprintf("%d. %s", i+1, step.ID)
				} else {
					title = fmt.Sprintf("%d. Step %d", i+1, i+1)
				}
			}
			b.WriteString("\n### " + title + "\n")
			stepBytes, err := marshalYAML(step)
			if err != nil {
				return "", err
			}
			b.WriteString("```yaml\n")
			b.Write(stepBytes)
			b.WriteString("```\n")
			if step.Body != "" {
				lang := step.BodyType
				if lang == "" {
					lang = "text"
				}
				fence := safeFence(step.Body)
				b.WriteString("\n")
				b.WriteString(fence + lang + "\n")
				b.WriteString(step.Body)
				if !strings.HasSuffix(step.Body, "\n") {
					b.WriteString("\n")
				}
				b.WriteString(fence + "\n")
			}
		}
	}

	return b.String(), nil
}

func marshalYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

func safeFence(content string) string {
	fence := "```"
	for strings.Contains(content, fence) {
		fence += "`"
	}
	return fence
}
