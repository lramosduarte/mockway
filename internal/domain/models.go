package domain

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// RouteMode defines how a matched route behaves.
type RouteMode string

const (
	ModeMock  RouteMode = "mock"
	ModeProxy RouteMode = "proxy"
	ModeOff   RouteMode = "off"
	ModeSSE   RouteMode = "sse"
	ModeWS    RouteMode = "ws"
)

// Layer identifies which precedence layer supplied a route.
type Layer string

const (
	LayerDefault       Layer = "default"
	LayerScenario      Layer = "scenario"
	LayerOverridden    Layer = "overridden"
	LayerRuntime       Layer = "runtime"
	LayerFallbackProxy Layer = "fallback_proxy"
	LayerNone          Layer = "none"
)

// Route is the canonical representation of a mock or proxy rule.
type Route struct {
	ID             string       `json:"id" yaml:"id,omitempty"`
	Name           string       `json:"name" yaml:"name,omitempty"`
	Description    string       `json:"description,omitempty" yaml:"-"`
	Mode           RouteMode    `json:"mode" yaml:"mode,omitempty"`
	Priority       int          `json:"priority" yaml:"priority,omitempty"`
	Tags           []string     `json:"tags,omitempty" yaml:"tags,omitempty"`
	Times          int          `json:"times,omitempty" yaml:"times,omitempty"`
	RemainingTimes int          `json:"remaining_times,omitempty" yaml:"-"`
	TTL            string       `json:"ttl,omitempty" yaml:"ttl,omitempty"`
	ExpiresAt      *time.Time   `json:"expires_at,omitempty" yaml:"-"`
	Proxy          *ProxyConfig `json:"proxy,omitempty" yaml:"proxy,omitempty"`
	Match          MatchConfig  `json:"match" yaml:"match"`
	Request        *RequestSpec `json:"request,omitempty" yaml:"-"`
	HasRequest     bool         `json:"-" yaml:"-"`
	Response       ResponseSpec `json:"response" yaml:"-"`
	HasResponse    bool         `json:"-" yaml:"-"`
	Stream         *StreamSpec  `json:"stream,omitempty" yaml:"-"`
	HasStream      bool         `json:"-" yaml:"-"`
	Chain          []ChainStep  `json:"chain,omitempty" yaml:"-"`
	SourceFile     string       `json:"source_file,omitempty" yaml:"-"`
	Layer          Layer        `json:"layer,omitempty" yaml:"-"`
	Scenario       string       `json:"scenario,omitempty" yaml:"-"`
	UpdatedAt      time.Time    `json:"updated_at,omitempty" yaml:"-"`
}

// MatchConfig defines request matching rules for a route.
type MatchConfig struct {
	Method   string            `json:"method" yaml:"method"`
	Path     string            `json:"path" yaml:"path"`
	Headers  map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Query    map[string]string `json:"query,omitempty" yaml:"query,omitempty"`
	BodyJSON map[string]any    `json:"body_json,omitempty" yaml:"body_json,omitempty"`
	When     string            `json:"when,omitempty" yaml:"when,omitempty"`
}

// ProxyConfig configures upstream forwarding for a route or global fallback.
type ProxyConfig struct {
	Enabled      bool              `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Target       string            `json:"target,omitempty" yaml:"target,omitempty"`
	StripPrefix  string            `json:"strip_prefix,omitempty" yaml:"strip_prefix,omitempty"`
	RewritePath  string            `json:"rewrite_path,omitempty" yaml:"rewrite_path,omitempty"`
	PreserveHost bool              `json:"preserve_host,omitempty" yaml:"preserve_host,omitempty"`
	Timeout      string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	SetHeaders   map[string]string `json:"set_headers,omitempty" yaml:"set_headers,omitempty"`
	DropHeaders  []string          `json:"drop_headers,omitempty" yaml:"drop_headers,omitempty"`
}

// RequestSpec defines optional contract validation rules from a ## Request section.
type RequestSpec struct {
	Validate    string               `json:"validate,omitempty" yaml:"validate,omitempty"`         // strict | warn | off (default: warn)
	ErrorStatus int                  `json:"error_status,omitempty" yaml:"error_status,omitempty"` // default: 400
	Headers     map[string]FieldRule `json:"headers,omitempty" yaml:"headers,omitempty"`
	Query       map[string]FieldRule `json:"query,omitempty" yaml:"query,omitempty"`
	Body        map[string]FieldRule `json:"body,omitempty" yaml:"body,omitempty"`
}

// EffectiveValidate returns the normalized validation mode ("warn" when omitted).
func (r *RequestSpec) EffectiveValidate() string {
	if r == nil {
		return "off"
	}
	v := strings.ToLower(strings.TrimSpace(r.Validate))
	if v == "" {
		return "warn"
	}
	return v
}

// EffectiveErrorStatus returns the HTTP status code used for strict validation failures (default 400).
func (r *RequestSpec) EffectiveErrorStatus() int {
	if r == nil || r.ErrorStatus == 0 {
		return 400
	}
	return r.ErrorStatus
}

// IsEmpty reports whether the RequestSpec has no configured rules or settings.
func (r *RequestSpec) IsEmpty() bool {
	if r == nil {
		return true
	}
	return strings.TrimSpace(r.Validate) == "" &&
		r.ErrorStatus == 0 &&
		len(r.Headers) == 0 &&
		len(r.Query) == 0 &&
		len(r.Body) == 0
}

// FieldRule defines validation constraints for a single header, query, or JSON body field.
type FieldRule struct {
	Type        string   `json:"type,omitempty" yaml:"type,omitempty"`
	Required    bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Nullable    bool     `json:"nullable,omitempty" yaml:"nullable,omitempty"`
	Enum        []any    `json:"enum,omitempty" yaml:"enum,omitempty"`
	Default     any      `json:"default,omitempty" yaml:"default,omitempty"`
	Min         *float64 `json:"min,omitempty" yaml:"min,omitempty"`
	Max         *float64 `json:"max,omitempty" yaml:"max,omitempty"`
	MinLength   *int     `json:"min_length,omitempty" yaml:"min_length,omitempty"`
	MaxLength   *int     `json:"max_length,omitempty" yaml:"max_length,omitempty"`
	Pattern     string   `json:"pattern,omitempty" yaml:"pattern,omitempty"`
	Format      string   `json:"format,omitempty" yaml:"format,omitempty"`
	MinItems    *int     `json:"min_items,omitempty" yaml:"min_items,omitempty"`
	MaxItems    *int     `json:"max_items,omitempty" yaml:"max_items,omitempty"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
}

// ValidationViolation describes a single failed ## Request contract rule.
type ValidationViolation struct {
	In      string `json:"in"` // "headers" | "query" | "body"
	Field   string `json:"field"`
	Rule    string `json:"rule"` // required|nullable|type|enum|min|max|min_length|max_length|pattern|format|min_items|max_items|json
	Message string `json:"message"`
}

// RequestValidationResult summarizes runtime contract validation for a Data Plane request.
type RequestValidationResult struct {
	Mode       string                `json:"mode"`
	Valid      bool                  `json:"valid"`
	Violations []ValidationViolation `json:"violations,omitempty"`
}

// ResponseSpec defines the HTTP response returned by a mock route.
type ResponseSpec struct {
	Status   int               `json:"status" yaml:"status,omitempty"`
	Delay    string            `json:"delay,omitempty" yaml:"delay,omitempty"`
	Headers  map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	BodyFile string            `json:"body_file,omitempty" yaml:"body_file,omitempty"`
	BodyType string            `json:"body_type,omitempty" yaml:"-"`
	Body     string            `json:"body,omitempty" yaml:"-"`
}

// StreamSpec configures mocked Server-Sent Events (mode: sse) or WebSocket (mode: ws) routes.
type StreamSpec struct {
	Heartbeat    string          `json:"heartbeat,omitempty" yaml:"heartbeat,omitempty"`
	Loop         bool            `json:"loop,omitempty" yaml:"loop,omitempty"`
	CloseAfter   string          `json:"close_after,omitempty" yaml:"close_after,omitempty"`
	Subprotocols []string        `json:"subprotocols,omitempty" yaml:"subprotocols,omitempty"`
	CloseCode    int             `json:"close_code,omitempty" yaml:"close_code,omitempty"`
	CloseReason  string          `json:"close_reason,omitempty" yaml:"close_reason,omitempty"`
	Events       []StreamEvent   `json:"events,omitempty" yaml:"events,omitempty"`         // SSE
	OnConnect    []WSMessageSpec `json:"on_connect,omitempty" yaml:"on_connect,omitempty"` // WS
	OnMessage    []WSMessageRule `json:"on_message,omitempty" yaml:"on_message,omitempty"` // WS
}

// IsEmpty reports whether StreamSpec has no configured fields.
func (s *StreamSpec) IsEmpty() bool {
	if s == nil {
		return true
	}
	return strings.TrimSpace(s.Heartbeat) == "" &&
		!s.Loop &&
		strings.TrimSpace(s.CloseAfter) == "" &&
		len(s.Subprotocols) == 0 &&
		s.CloseCode == 0 &&
		strings.TrimSpace(s.CloseReason) == "" &&
		len(s.Events) == 0 &&
		len(s.OnConnect) == 0 &&
		len(s.OnMessage) == 0
}

// StreamEvent defines a single Server-Sent Event frame emitted by a mode: sse route.
type StreamEvent struct {
	Event string `json:"event,omitempty" yaml:"event,omitempty"`
	ID    string `json:"id,omitempty" yaml:"id,omitempty"`
	Retry int    `json:"retry,omitempty" yaml:"retry,omitempty"`
	Delay string `json:"delay,omitempty" yaml:"delay,omitempty"`
	When  string `json:"when,omitempty" yaml:"when,omitempty"`
	Type  string `json:"type,omitempty" yaml:"type,omitempty"` // "json" | "text"
	Data  any    `json:"data,omitempty" yaml:"data,omitempty"`
}

// WSMessageSpec defines an outbound WebSocket frame sent on connection open.
type WSMessageSpec struct {
	Delay string `json:"delay,omitempty" yaml:"delay,omitempty"`
	Type  string `json:"type,omitempty" yaml:"type,omitempty"` // "text" | "json" | "binary"
	Data  any    `json:"data,omitempty" yaml:"data,omitempty"`
}

// WSMessageRule defines a conditional outbound response to an incoming WebSocket frame.
type WSMessageRule struct {
	When  string `json:"when,omitempty" yaml:"when,omitempty"`
	Delay string `json:"delay,omitempty" yaml:"delay,omitempty"`
	Echo  bool   `json:"echo,omitempty" yaml:"echo,omitempty"`
	Type  string `json:"type,omitempty" yaml:"type,omitempty"` // "text" | "json" | "binary"
	Data  any    `json:"data,omitempty" yaml:"data,omitempty"`
}

// AuthConfig configures authentication on a Chain step or reusable preset.
type AuthConfig struct {
	Type     string `json:"type,omitempty" yaml:"type,omitempty"`
	Token    string `json:"token,omitempty" yaml:"token,omitempty"`
	Username string `json:"username,omitempty" yaml:"username,omitempty"`
	Password string `json:"password,omitempty" yaml:"password,omitempty"`
	Header   string `json:"header,omitempty" yaml:"header,omitempty"`
	Query    string `json:"query,omitempty" yaml:"query,omitempty"`
	Value    string `json:"value,omitempty" yaml:"value,omitempty"`
	Secret   string `json:"secret,omitempty" yaml:"secret,omitempty"`
	Prefix   string `json:"prefix,omitempty" yaml:"prefix,omitempty"`
	Encoding string `json:"encoding,omitempty" yaml:"encoding,omitempty"`
	Name     string `json:"name,omitempty" yaml:"name,omitempty"`
}

// ChainStep defines one sequential asynchronous HTTP request in a chain.
type ChainStep struct {
	ID              string            `json:"id,omitempty" yaml:"id,omitempty"`
	Name            string            `json:"name,omitempty" yaml:"-"`
	Delay           string            `json:"delay,omitempty" yaml:"delay,omitempty"`
	When            string            `json:"when,omitempty" yaml:"when,omitempty"`
	Method          string            `json:"method" yaml:"method"`
	URL             string            `json:"url" yaml:"url"`
	Timeout         string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Retries         int               `json:"retries,omitempty" yaml:"retries,omitempty"`
	RetryBackoff    string            `json:"retry_backoff,omitempty" yaml:"retry_backoff,omitempty"`
	RetryOn         []string          `json:"retry_on,omitempty" yaml:"retry_on,omitempty"`
	ContinueOnError bool              `json:"continue_on_error,omitempty" yaml:"continue_on_error,omitempty"`
	Auth            *AuthConfig       `json:"auth,omitempty" yaml:"auth,omitempty"`
	Headers         map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	Query           map[string]string `json:"query,omitempty" yaml:"query,omitempty"`
	PropagateTrace  *bool             `json:"propagate_trace,omitempty" yaml:"propagate_trace,omitempty"`
	BodyType        string            `json:"body_type,omitempty" yaml:"-"`
	Body            string            `json:"body,omitempty" yaml:"-"`
}

// ShouldPropagateTrace reports whether W3C trace headers should be injected (default true).
func (s ChainStep) ShouldPropagateTrace() bool {
	if s.PropagateTrace == nil {
		return true
	}
	return *s.PropagateTrace
}

// Scenario groups a named set of routes that override or extend default routes.
type Scenario struct {
	Name   string   `json:"name"`
	Source string   `json:"source"` // "disk" | "runtime"
	Routes []*Route `json:"routes"`
}

// BypassConfig configures request-level bypass to upstream proxy.
type BypassConfig struct {
	Header string `json:"header" yaml:"header"`
}

// InspectorConfig bounds memory usage of the live traffic inspector.
type InspectorConfig struct {
	MaxEvents    int `json:"max_events" yaml:"max_events"`
	MaxBodyBytes int `json:"max_body_bytes" yaml:"max_body_bytes"`
}

// LoggingConfig configures structured logging and optional JSONL sink.
type LoggingConfig struct {
	Level         string   `json:"level" yaml:"level"`
	Format        string   `json:"format" yaml:"format"`
	IncludeBodies bool     `json:"include_bodies" yaml:"include_bodies"`
	RedactHeaders []string `json:"redact_headers" yaml:"redact_headers"`
	JSONLFile     string   `json:"jsonl_file" yaml:"jsonl_file"`
}

// TelemetryConfig configures OpenTelemetry tracing and propagation.
type TelemetryConfig struct {
	ServiceName         string `json:"service_name" yaml:"service_name"`
	PropagateTrace      *bool  `json:"propagate_trace,omitempty" yaml:"propagate_trace,omitempty"`
	ResponseTraceHeader *bool  `json:"response_trace_header,omitempty" yaml:"response_trace_header,omitempty"`
	OTLPEndpoint        string `json:"otlp_endpoint" yaml:"otlp_endpoint"`
	OTLPProtocol        string `json:"otlp_protocol" yaml:"otlp_protocol"`
}

// ShouldPropagateTrace returns true unless explicitly disabled.
func (t TelemetryConfig) ShouldPropagateTrace() bool {
	if t.PropagateTrace == nil {
		return true
	}
	return *t.PropagateTrace
}

// ShouldIncludeResponseTraceHeader returns true unless explicitly disabled.
func (t TelemetryConfig) ShouldIncludeResponseTraceHeader() bool {
	if t.ResponseTraceHeader == nil {
		return true
	}
	return *t.ResponseTraceHeader
}

// Config represents global settings loaded from _config.yaml and CLI/env overrides.
type Config struct {
	FallbackProxy  ProxyConfig           `json:"fallback_proxy" yaml:"fallback_proxy"`
	Bypass         BypassConfig          `json:"bypass" yaml:"bypass"`
	ScenarioHeader string                `json:"scenario_header" yaml:"scenario_header"`
	AuthPresets    map[string]AuthConfig `json:"auth_presets,omitempty" yaml:"auth_presets,omitempty"`
	Inspector      InspectorConfig       `json:"inspector" yaml:"inspector"`
	Logging        LoggingConfig         `json:"logging" yaml:"logging"`
	Telemetry      TelemetryConfig       `json:"telemetry" yaml:"telemetry"`
}

// DefaultConfig returns sensible baseline defaults matching specs/03-markdown-dsl.md.
func DefaultConfig() Config {
	prop := true
	respHdr := true
	return Config{
		FallbackProxy: ProxyConfig{
			Enabled: false,
			Timeout: "15s",
		},
		Bypass: BypassConfig{
			Header: "X-Mock-Bypass",
		},
		ScenarioHeader: "X-Mock-Scenario",
		AuthPresets:    map[string]AuthConfig{},
		Inspector: InspectorConfig{
			MaxEvents:    500,
			MaxBodyBytes: 262144,
		},
		Logging: LoggingConfig{
			Level:         "info",
			Format:        "text",
			IncludeBodies: false,
			RedactHeaders: []string{
				"authorization",
				"proxy-authorization",
				"cookie",
				"set-cookie",
				"x-api-key",
				"x-admin-token",
			},
		},
		Telemetry: TelemetryConfig{
			ServiceName:         "mockway",
			PropagateTrace:      &prop,
			ResponseTraceHeader: &respHdr,
			OTLPProtocol:        "http/protobuf",
		},
	}
}

// HTTPMessage captures serialized HTTP request or response details for inspector events.
type HTTPMessage struct {
	Method     string            `json:"method,omitempty"`
	Path       string            `json:"path,omitempty"`
	URL        string            `json:"url,omitempty"`
	Query      string            `json:"query,omitempty"`
	RemoteAddr string            `json:"remote_addr,omitempty"`
	Status     int               `json:"status,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	BodyBytes  int               `json:"body_bytes,omitempty"`
	Truncated  bool              `json:"truncated,omitempty"`
}

// TrafficEvent records a Data Plane HTTP request and response.
type TrafficEvent struct {
	ID           string                   `json:"id"`
	Type         string                   `json:"type"` // "traffic"
	Timestamp    time.Time                `json:"timestamp"`
	RequestID    string                   `json:"request_id"`
	TraceID      string                   `json:"trace_id,omitempty"`
	SpanID       string                   `json:"span_id,omitempty"`
	ParentSpanID string                   `json:"parent_span_id,omitempty"`
	Mode         string                   `json:"mode"`
	Layer        string                   `json:"layer"`
	Scenario     string                   `json:"scenario,omitempty"`
	RouteID      string                   `json:"route_id,omitempty"`
	RouteName    string                   `json:"route_name,omitempty"`
	UpstreamURL  string                   `json:"upstream_url,omitempty"`
	LatencyMs    int64                    `json:"latency_ms"`
	Request      HTTPMessage              `json:"request"`
	Response     HTTPMessage              `json:"response"`
	Validation   *RequestValidationResult `json:"validation,omitempty"`
	ChainRunID   string                   `json:"chain_run_id,omitempty"`
	ChainRun     *ChainRun                `json:"chain_run,omitempty"`
	Error        string                   `json:"error,omitempty"`
}

// StepRun records the execution result of a single Chain step.
type StepRun struct {
	Index     int          `json:"index"`
	ID        string       `json:"id"`
	SpanID    string       `json:"span_id,omitempty"`
	Name      string       `json:"name"`
	Status    string       `json:"status"` // pending|waiting_delay|running|succeeded|failed|skipped|cancelled
	DelayMs   int64        `json:"delay_ms,omitempty"`
	Attempts  int          `json:"attempts,omitempty"`
	LatencyMs int64        `json:"latency_ms,omitempty"`
	Request   *HTTPMessage `json:"request,omitempty"`
	Response  *HTTPMessage `json:"response,omitempty"`
	Error     string       `json:"error,omitempty"`
}

// ChainRun records an entire asynchronous webhook chain execution.
type ChainRun struct {
	ID               string         `json:"id"`
	Type             string         `json:"type"` // "chain.run"
	EventID          string         `json:"event_id,omitempty"`
	TraceID          string         `json:"trace_id,omitempty"`
	SpanID           string         `json:"span_id,omitempty"`
	RouteID          string         `json:"route_id"`
	Status           string         `json:"status"` // running|succeeded|failed|cancelled
	StartedAt        time.Time      `json:"started_at"`
	FinishedAt       *time.Time     `json:"finished_at,omitempty"`
	ReplayedFrom     string         `json:"replayed_from,omitempty"`
	ReplayedFromStep string         `json:"replayed_from_step,omitempty"`
	Steps            []StepRun      `json:"steps"`
	TriggerReq       map[string]any `json:"-"`
	TriggerRes       map[string]any `json:"-"`
}

// AuditEvent records an administrative mutation, reload, or automatic expiration.
type AuditEvent struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"` // "audit"
	Timestamp time.Time      `json:"timestamp"`
	TraceID   string         `json:"trace_id,omitempty"`
	SpanID    string         `json:"span_id,omitempty"`
	Action    string         `json:"action"`
	TargetID  string         `json:"target_id,omitempty"`
	Actor     string         `json:"actor,omitempty"`
	Summary   string         `json:"summary"`
	Details   map[string]any `json:"details,omitempty"`
}

// ParseDurationRange parses a fixed Go duration ("150ms") or uniform range ("100ms..400ms").
func ParseDurationRange(raw string) (time.Duration, time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, nil
	}
	if strings.Contains(s, "..") {
		parts := strings.Split(s, "..")
		if len(parts) != 2 {
			return 0, 0, fmt.Errorf("invalid duration range %q", raw)
		}
		minD, err := time.ParseDuration(strings.TrimSpace(parts[0]))
		if err != nil {
			return 0, 0, fmt.Errorf("invalid min duration in %q: %w", raw, err)
		}
		maxD, err := time.ParseDuration(strings.TrimSpace(parts[1]))
		if err != nil {
			return 0, 0, fmt.Errorf("invalid max duration in %q: %w", raw, err)
		}
		if minD < 0 || maxD < 0 || minD > maxD {
			return 0, 0, fmt.Errorf("invalid duration bounds in %q", raw)
		}
		return minD, maxD, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d < 0 {
		return 0, 0, fmt.Errorf("duration must be non-negative: %q", raw)
	}
	return d, d, nil
}

// SampleDuration returns a concrete duration for a fixed value or range.
func SampleDuration(raw string) (time.Duration, error) {
	minD, maxD, err := ParseDurationRange(raw)
	if err != nil || minD == maxD {
		return minD, err
	}
	diff := maxD - minD
	n, err := rand.Int(rand.Reader, big.NewInt(int64(diff)+1))
	if err != nil {
		return minD, nil
	}
	return minD + time.Duration(n.Int64()), nil
}

// NewID generates a prefixed random identifier (e.g. evt_..., chn_..., aud_...).
func NewID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UTC().UnixMilli(), hex.EncodeToString(b[:]))
}

// CloneRoute makes a deep copy of a Route so callers never mutate shared store state.
func CloneRoute(r *Route) *Route {
	if r == nil {
		return nil
	}
	cp := *r
	if r.Tags != nil {
		cp.Tags = append([]string(nil), r.Tags...)
	}
	if r.ExpiresAt != nil {
		t := *r.ExpiresAt
		cp.ExpiresAt = &t
	}
	if r.Proxy != nil {
		p := *r.Proxy
		if r.Proxy.SetHeaders != nil {
			p.SetHeaders = cloneStringMap(r.Proxy.SetHeaders)
		}
		if r.Proxy.DropHeaders != nil {
			p.DropHeaders = append([]string(nil), r.Proxy.DropHeaders...)
		}
		cp.Proxy = &p
	}
	cp.Match.Headers = cloneStringMap(r.Match.Headers)
	cp.Match.Query = cloneStringMap(r.Match.Query)
	if r.Match.BodyJSON != nil {
		cp.Match.BodyJSON = make(map[string]any, len(r.Match.BodyJSON))
		for k, v := range r.Match.BodyJSON {
			cp.Match.BodyJSON[k] = v
		}
	}
	if r.Request != nil {
		cp.Request = cloneRequestSpec(r.Request)
	}
	cp.Response.Headers = cloneStringMap(r.Response.Headers)
	if r.Stream != nil {
		cp.Stream = cloneStreamSpec(r.Stream)
	}
	if r.Chain != nil {
		cp.Chain = make([]ChainStep, len(r.Chain))
		for i, st := range r.Chain {
			sc := st
			if st.RetryOn != nil {
				sc.RetryOn = append([]string(nil), st.RetryOn...)
			}
			if st.Auth != nil {
				a := *st.Auth
				sc.Auth = &a
			}
			sc.Headers = cloneStringMap(st.Headers)
			sc.Query = cloneStringMap(st.Query)
			if st.PropagateTrace != nil {
				b := *st.PropagateTrace
				sc.PropagateTrace = &b
			}
			cp.Chain[i] = sc
		}
	}
	return &cp
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneRequestSpec(req *RequestSpec) *RequestSpec {
	if req == nil {
		return nil
	}
	cp := &RequestSpec{
		Validate:    req.Validate,
		ErrorStatus: req.ErrorStatus,
		Headers:     cloneFieldRuleMap(req.Headers),
		Query:       cloneFieldRuleMap(req.Query),
		Body:        cloneFieldRuleMap(req.Body),
	}
	return cp
}

func cloneFieldRuleMap(m map[string]FieldRule) map[string]FieldRule {
	if m == nil {
		return nil
	}
	out := make(map[string]FieldRule, len(m))
	for k, v := range m {
		rc := v
		if v.Enum != nil {
			rc.Enum = append([]any(nil), v.Enum...)
		}
		if v.Min != nil {
			f := *v.Min
			rc.Min = &f
		}
		if v.Max != nil {
			f := *v.Max
			rc.Max = &f
		}
		if v.MinLength != nil {
			n := *v.MinLength
			rc.MinLength = &n
		}
		if v.MaxLength != nil {
			n := *v.MaxLength
			rc.MaxLength = &n
		}
		if v.MinItems != nil {
			n := *v.MinItems
			rc.MinItems = &n
		}
		if v.MaxItems != nil {
			n := *v.MaxItems
			rc.MaxItems = &n
		}
		out[k] = rc
	}
	return out
}

func cloneStreamSpec(s *StreamSpec) *StreamSpec {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Subprotocols != nil {
		cp.Subprotocols = append([]string(nil), s.Subprotocols...)
	}
	if s.Events != nil {
		cp.Events = append([]StreamEvent(nil), s.Events...)
	}
	if s.OnConnect != nil {
		cp.OnConnect = append([]WSMessageSpec(nil), s.OnConnect...)
	}
	if s.OnMessage != nil {
		cp.OnMessage = append([]WSMessageRule(nil), s.OnMessage...)
	}
	return &cp
}
