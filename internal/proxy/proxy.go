package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/telemetry"
	"github.com/lramosduarte/mockway/internal/template"
)

const proxyHopHeader = "X-Mockway-Proxy-Hop"
const maxProxyHops = 3

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailers",
	"Transfer-Encoding",
	"Upgrade",
}

// Result contains the captured upstream outcome of a proxied HTTP request.
type Result struct {
	UpstreamURL string
	Status      int
	Headers     map[string]string
	Body        string
	BodyBytes   int
	Truncated   bool
	Error       string
}

// Forward proxies r to proxyCfg.Target, propagating OTEL W3C trace headers and capturing
// a bounded copy of the upstream response for the Inspector.
func Forward(
	w http.ResponseWriter,
	r *http.Request,
	bodyBytes []byte,
	proxyCfg domain.ProxyConfig,
	tplCtx *template.Context,
	tel *telemetry.Provider,
	propagateTrace bool,
	maxBodyBytes int,
	extraResponseHeaders map[string]string,
) Result {
	// Loop protection
	hop := 0
	if rawHop := r.Header.Get(proxyHopHeader); rawHop != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(rawHop)); err == nil {
			hop = n
		}
	}
	if hop >= maxProxyHops {
		return writeProxyJSONError(w, http.StatusLoopDetected, "proxy_loop_detected",
			fmt.Sprintf("proxy hop limit (%d) exceeded", maxProxyHops), "")
	}

	targetStr := strings.TrimSpace(proxyCfg.Target)
	if targetStr == "" {
		return writeProxyJSONError(w, http.StatusBadGateway, "proxy_target_missing",
			"no upstream proxy target configured for route or fallback_proxy", "")
	}
	targetURL, err := url.Parse(targetStr)
	if err != nil || targetURL.Scheme == "" || targetURL.Host == "" {
		return writeProxyJSONError(w, http.StatusBadGateway, "invalid_proxy_target",
			fmt.Sprintf("invalid proxy target %q", targetStr), targetStr)
	}

	timeout := 15 * time.Second
	if proxyCfg.Timeout != "" {
		if d, _, err := domain.ParseDurationRange(proxyCfg.Timeout); err == nil && d > 0 {
			timeout = d
		}
	}

	// Open child OTEL client span for upstream call
	proxyCtx, span := tel.Tracer().Start(r.Context(), "mockway.proxy",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("server.address", targetURL.Host),
		),
	)
	defer span.End()

	proxyCtx, cancel := context.WithTimeout(proxyCtx, timeout)
	defer cancel()

	// Build drop header lookup
	dropSet := make(map[string]bool, len(proxyCfg.DropHeaders))
	for _, h := range proxyCfg.DropHeaders {
		dropSet[strings.ToLower(strings.TrimSpace(h))] = true
	}

	var captured Result
	captured.Headers = map[string]string{}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			outPath := pr.In.URL.Path

			if proxyCfg.StripPrefix != "" && strings.HasPrefix(outPath, proxyCfg.StripPrefix) {
				outPath = strings.TrimPrefix(outPath, proxyCfg.StripPrefix)
				if !strings.HasPrefix(outPath, "/") {
					outPath = "/" + outPath
				}
			} else if proxyCfg.RewritePath != "" {
				outPath = template.Render(proxyCfg.RewritePath, tplCtx)
				if !strings.HasPrefix(outPath, "/") {
					outPath = "/" + outPath
				}
			}

			// Combine target base path (if any) with rewritten path
			basePath := strings.TrimRight(targetURL.Path, "/")
			if basePath != "" && !strings.HasPrefix(outPath, basePath+"/") && outPath != basePath {
				pr.Out.URL.Path = basePath + outPath
			} else {
				pr.Out.URL.Path = outPath
			}
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery

			if proxyCfg.PreserveHost {
				pr.Out.Host = pr.In.Host
			} else {
				pr.Out.Host = targetURL.Host
			}

			// Strip RFC 7230 hop-by-hop headers
			for _, h := range hopByHopHeaders {
				pr.Out.Header.Del(h)
			}

			// Inject OTEL W3C trace headers from child proxy span
			if propagateTrace {
				tel.Inject(proxyCtx, pr.Out.Header)
			}

			// Apply drop_headers (case-insensitive)
			for k := range pr.Out.Header {
				if dropSet[strings.ToLower(k)] {
					pr.Out.Header.Del(k)
				}
			}

			// Apply set_headers (template rendered)
			for k, v := range proxyCfg.SetHeaders {
				pr.Out.Header.Set(k, template.Render(v, tplCtx))
			}

			pr.Out.Header.Set(proxyHopHeader, strconv.Itoa(hop+1))
			pr.Out.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			pr.Out.ContentLength = int64(len(bodyBytes))
			pr.Out = pr.Out.WithContext(proxyCtx)

			captured.UpstreamURL = pr.Out.URL.String()
			span.SetAttributes(attribute.String("url.full", captured.UpstreamURL))
		},
		ModifyResponse: func(resp *http.Response) error {
			captured.Status = resp.StatusCode
			for k, vals := range resp.Header {
				captured.Headers[strings.ToLower(k)] = strings.Join(vals, ", ")
			}
			for k, v := range extraResponseHeaders {
				resp.Header.Set(k, v)
			}

			// Read and buffer response body up to maxBodyBytes while streaming full body to client
			var buf bytes.Buffer
			if resp.Body != nil {
				full, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil {
					return readErr
				}
				captured.BodyBytes = len(full)
				if maxBodyBytes > 0 && len(full) > maxBodyBytes {
					buf.Write(full[:maxBodyBytes])
					captured.Truncated = true
				} else {
					buf.Write(full)
				}
				captured.Body = buf.String()
				resp.Body = io.NopCloser(bytes.NewReader(full))
			}

			span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
			if resp.StatusCode >= 500 {
				span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, proxyErr error) {
			status := http.StatusBadGateway
			code := "upstream_error"
			var netErr net.Error
			if errors.Is(proxyErr, context.DeadlineExceeded) || (errors.As(proxyErr, &netErr) && netErr.Timeout()) {
				status = http.StatusGatewayTimeout
				code = "upstream_timeout"
			}
			span.RecordError(proxyErr)
			span.SetStatus(codes.Error, proxyErr.Error())
			span.SetAttributes(attribute.Int("http.response.status_code", status))
			captured = writeProxyJSONError(rw, status, code, proxyErr.Error(), captured.UpstreamURL)
		},
	}

	rp.ServeHTTP(w, r)
	return captured
}

func writeProxyJSONError(w http.ResponseWriter, status int, code, msg, upstream string) Result {
	payload, _ := json.Marshal(map[string]any{
		"error":   code,
		"message": msg,
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
	return Result{
		UpstreamURL: upstream,
		Status:      status,
		Headers:     map[string]string{"content-type": "application/json; charset=utf-8"},
		Body:        string(payload),
		BodyBytes:   len(payload),
		Error:       msg,
	}
}
