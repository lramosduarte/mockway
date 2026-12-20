package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/expr"
	"github.com/lramosduarte/mockway/internal/matcher"
	"github.com/lramosduarte/mockway/internal/template"
)

func (dp *DataPlane) handleWS(
	w http.ResponseWriter,
	r *http.Request,
	route *domain.Route,
	reqData *matcher.RequestData,
	params map[string]string,
	traceID, spanID string,
	extraRespHeaders map[string]string,
	ev *domain.TrafficEvent,
	start time.Time,
	span trace.Span,
) {
	dp.activeStreams.Add(1)
	defer dp.activeStreams.Done()

	ctx := r.Context()
	ev.Mode = "ws"

	spec := route.Stream
	if spec == nil {
		spec = &domain.StreamSpec{}
	}

	reqEnv := matcher.BuildExprEnv(reqData, params)
	reqObj, _ := reqEnv["req"].(map[string]any)
	baseTplCtx := &template.Context{
		Req:   reqObj,
		Trace: map[string]any{"id": traceID, "span_id": spanID},
		Env:   reqData.Env,
	}

	respHeaders := map[string]string{}
	for k, v := range route.Response.Headers {
		rendered := template.Render(v, baseTplCtx)
		w.Header().Set(k, rendered)
		respHeaders[strings.ToLower(k)] = rendered
	}
	for k, v := range extraRespHeaders {
		w.Header().Set(k, v)
		respHeaders[strings.ToLower(k)] = v
	}

	acceptOpts := &websocket.AcceptOptions{
		Subprotocols:       spec.Subprotocols,
		InsecureSkipVerify: true,
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		ev.Error = fmt.Sprintf("websocket upgrade failed: %v", err)
		ev.Response = domain.HTTPMessage{
			Status:  http.StatusBadRequest,
			Headers: respHeaders,
		}
		ev.LatencyMs = time.Since(start).Milliseconds()
		dp.finalize(ctx, ev, span)
		return
	}

	maxCap := 0
	if dp.ins != nil {
		maxCap = dp.ins.MaxBodyBytes()
	}
	if maxCap > 0 {
		conn.SetReadLimit(int64(maxCap))
	}

	if dp.log != nil {
		dp.log.Slog().InfoContext(ctx, "stream open",
			"component", "traffic",
			"event_id", ev.ID,
			"trace_id", traceID,
			"span_id", spanID,
			"mode", "ws",
			"route_id", route.ID,
			"path", r.URL.Path,
		)
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	var (
		writeMu      sync.Mutex
		transcriptMu sync.Mutex
		transcript   = &boundedTranscript{maxBytes: maxCap}
		framesIn     atomic.Int64
		framesOut    atomic.Int64
		closeCode    atomic.Int64
		closeOnce    sync.Once
		wsWG         sync.WaitGroup
	)
	closeCode.Store(int64(websocket.StatusNormalClosure))

	closeConn := func(code websocket.StatusCode, reason string) {
		closeOnce.Do(func() {
			closeCode.Store(int64(code))
			_ = conn.Close(code, reason)
		})
	}
	defer closeConn(websocket.StatusNormalClosure, "")

	appendTranscript := func(dir, kind, payload string) {
		transcriptMu.Lock()
		transcript.WriteString(fmt.Sprintf("%s [%s] %s\n", dir, kind, payload))
		transcriptMu.Unlock()
	}

	writeFrame := func(msgType websocket.MessageType, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, wCancel := context.WithTimeout(streamCtx, 5*time.Second)
		defer wCancel()
		if err := conn.Write(wCtx, msgType, payload); err != nil {
			return err
		}
		framesOut.Add(1)
		kind := "text"
		if msgType == websocket.MessageBinary {
			kind = "binary"
		}
		appendTranscript("<-", kind, string(payload))
		return nil
	}

	// Monitor server shutdown and optional close_after timer.
	wsWG.Add(1)
	go func() {
		defer wsWG.Done()
		var closeAfterCh <-chan time.Time
		if spec.CloseAfter != "" {
			if d, err := domain.SampleDuration(spec.CloseAfter); err == nil && d > 0 {
				t := time.NewTimer(d)
				defer t.Stop()
				closeAfterCh = t.C
			}
		}
		select {
		case <-dp.getShutdownContext().Done():
			closeConn(websocket.StatusGoingAway, "server shutting down")
			cancelStream()
		case <-closeAfterCh:
			code := websocket.StatusNormalClosure
			if spec.CloseCode >= 1000 && spec.CloseCode <= 4999 {
				code = websocket.StatusCode(spec.CloseCode)
			}
			closeConn(code, spec.CloseReason)
			cancelStream()
		case <-streamCtx.Done():
		}
	}()

	// Optional WebSocket Ping heartbeat.
	if spec.Heartbeat != "" {
		if d, err := domain.SampleDuration(spec.Heartbeat); err == nil && d > 0 {
			wsWG.Add(1)
			go func() {
				defer wsWG.Done()
				ticker := time.NewTicker(d)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						pCtx, pCancel := context.WithTimeout(streamCtx, 5*time.Second)
						err := conn.Ping(pCtx)
						pCancel()
						if err != nil {
							cancelStream()
							return
						}
					case <-streamCtx.Done():
						return
					}
				}
			}()
		}
	}

	// Optional on_connect outbound frames.
	if len(spec.OnConnect) > 0 {
		wsWG.Add(1)
		go func() {
			defer wsWG.Done()
			for _, msg := range spec.OnConnect {
				if msg.Delay != "" {
					if d, err := domain.SampleDuration(msg.Delay); err == nil && d > 0 {
						t := time.NewTimer(d)
						select {
						case <-t.C:
						case <-streamCtx.Done():
							t.Stop()
							return
						}
					}
				}
				payload := renderStreamPayload(msg.Data, msg.Type, baseTplCtx)
				mt := websocket.MessageText
				if strings.EqualFold(msg.Type, "binary") {
					mt = websocket.MessageBinary
				}
				if err := writeFrame(mt, []byte(payload)); err != nil {
					return
				}
			}
		}()
	}

	// Main read loop: continuously drains control frames and evaluates on_message rules.
	for {
		msgType, data, err := conn.Read(streamCtx)
		if err != nil {
			var cs websocket.CloseError
			if errors.As(err, &cs) {
				closeCode.Store(int64(cs.Code))
			} else if status := websocket.CloseStatus(err); status != -1 {
				closeCode.Store(int64(status))
			}
			break
		}

		framesIn.Add(1)
		kind := "text"
		if msgType == websocket.MessageBinary {
			kind = "binary"
		}
		rawStr := string(data)
		appendTranscript("->", kind, rawStr)

		var parsedBody any = map[string]any{}
		if msgType == websocket.MessageText && len(data) > 0 {
			var tmp any
			if json.Unmarshal(data, &tmp) == nil {
				parsedBody = tmp
			}
		}

		msgMap := map[string]any{
			"raw":  rawStr,
			"type": kind,
			"body": parsedBody,
		}
		exprEnv := map[string]any{
			"req":   reqObj,
			"msg":   msgMap,
			"trace": map[string]any{"id": traceID, "span_id": spanID},
			"env":   reqData.Env,
		}
		msgTplCtx := &template.Context{
			Req:   reqObj,
			Msg:   msgMap,
			Trace: map[string]any{"id": traceID, "span_id": spanID},
			Env:   reqData.Env,
		}

		for _, rule := range spec.OnMessage {
			if strings.TrimSpace(rule.When) != "" {
				matched, err := expr.EvalString(rule.When, exprEnv)
				if err != nil || !matched {
					continue
				}
			}
			if rule.Delay != "" {
				if d, err := domain.SampleDuration(rule.Delay); err == nil && d > 0 {
					t := time.NewTimer(d)
					select {
					case <-t.C:
					case <-streamCtx.Done():
						t.Stop()
						goto done
					}
				}
			}
			if rule.Echo {
				if err := writeFrame(msgType, data); err != nil {
					goto done
				}
			} else {
				payload := renderStreamPayload(rule.Data, rule.Type, msgTplCtx)
				outType := websocket.MessageText
				if strings.EqualFold(rule.Type, "binary") {
					outType = websocket.MessageBinary
				}
				if err := writeFrame(outType, []byte(payload)); err != nil {
					goto done
				}
			}
			break
		}
	}

done:
	cancelStream()
	wsWG.Wait()

	transcriptMu.Lock()
	bodyText := transcript.String()
	bodyBytes := transcript.totalBytes
	truncated := transcript.truncated
	transcriptMu.Unlock()

	span.SetAttributes(
		attribute.Int64("mockway.ws.frames_in", framesIn.Load()),
		attribute.Int64("mockway.ws.frames_out", framesOut.Load()),
		attribute.Int64("mockway.ws.close_code", closeCode.Load()),
	)
	ev.Response = domain.HTTPMessage{
		Status:    http.StatusSwitchingProtocols,
		Headers:   respHeaders,
		Body:      bodyText,
		BodyBytes: bodyBytes,
		Truncated: truncated,
	}
	ev.LatencyMs = time.Since(start).Milliseconds()
	dp.finalize(ctx, ev, span)
}
