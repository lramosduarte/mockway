package inspector

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lramosduarte/mockway/internal/domain"
)

// SSEMessage represents a named Server-Sent Event broadcast to subscribers.
type SSEMessage struct {
	Event string
	Data  []byte
}

// EventFilter filters events returned by ListEvents.
type EventFilter struct {
	Type    string // "traffic" | "audit" | ""
	Method  string
	Path    string
	Layer   string
	Mode    string
	RouteID string
	TraceID string
	Status  string // "200" or "2xx"/"4xx"/"5xx"
	Limit   int
}

type storedRecord struct {
	kind    string // "traffic" | "audit"
	traffic *domain.TrafficEvent
	audit   *domain.AuditEvent
}

type subscriber struct {
	types map[string]bool // nil/empty = all
	ch    chan SSEMessage
}

// Inspector stores bounded traffic/audit events, chain runs, broadcasts SSE, and optionally writes JSONL.
type Inspector struct {
	mu           sync.RWMutex
	maxEvents    int
	maxBodyBytes int
	ring         []storedRecord
	ringHead     int
	ringLen      int
	trafficByID  map[string]*domain.TrafficEvent
	chainsByID   map[string]*domain.ChainRun
	subs         map[uint64]*subscriber
	nextSubID    uint64
	subCount     atomic.Int32

	fileMu    sync.Mutex
	jsonlFile *os.File
	hasJSONL  atomic.Bool
}

// New creates a new Inspector. If jsonlPath is non-empty, events are also appended as JSONL.
func New(maxEvents, maxBodyBytes int, jsonlPath string) (*Inspector, error) {
	if maxEvents <= 0 {
		maxEvents = 500
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = 262144
	}
	ins := &Inspector{
		maxEvents:    maxEvents,
		maxBodyBytes: maxBodyBytes,
		ring:         make([]storedRecord, maxEvents),
		trafficByID:  make(map[string]*domain.TrafficEvent, maxEvents),
		chainsByID:   map[string]*domain.ChainRun{},
		subs:         map[uint64]*subscriber{},
	}
	if strings.TrimSpace(jsonlPath) != "" {
		if err := os.MkdirAll(filepath.Dir(jsonlPath), 0o755); err != nil {
			return nil, fmt.Errorf("create jsonl directory: %w", err)
		}
		f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open jsonl log file %q: %w", jsonlPath, err)
		}
		ins.jsonlFile = f
		ins.hasJSONL.Store(true)
	}
	return ins, nil
}

// Close closes the optional JSONL file sink and active subscriber channels.
func (ins *Inspector) Close() error {
	ins.mu.Lock()
	for id, sub := range ins.subs {
		close(sub.ch)
		delete(ins.subs, id)
	}
	ins.subCount.Store(0)
	ins.mu.Unlock()

	ins.fileMu.Lock()
	defer ins.fileMu.Unlock()
	if ins.jsonlFile != nil {
		ins.hasJSONL.Store(false)
		err := ins.jsonlFile.Close()
		ins.jsonlFile = nil
		return err
	}
	return nil
}

// MaxBodyBytes returns the configured capture cap per HTTP body.
func (ins *Inspector) MaxBodyBytes() int {
	return ins.maxBodyBytes
}

// Stats returns stored event count, max events, and active running chains count.
func (ins *Inspector) Stats() (stored, maxEvents, activeChains int) {
	ins.mu.RLock()
	defer ins.mu.RUnlock()
	active := 0
	for _, c := range ins.chainsByID {
		if c.Status == "running" {
			active++
		}
	}
	return ins.ringLen, ins.maxEvents, active
}

// RecordTraffic saves a TrafficEvent, writes JSONL if enabled, and broadcasts SSE.
func (ins *Inspector) RecordTraffic(ev *domain.TrafficEvent) {
	if ev == nil {
		return
	}
	stored := *ev
	needJSONL := ins.hasJSONL.Load()
	needSSE := ins.subCount.Load() > 0

	var snapshot *domain.TrafficEvent
	if needJSONL || needSSE {
		cp := *ev
		snapshot = &cp
	}

	ins.mu.Lock()
	ins.appendRecordLocked(storedRecord{kind: "traffic", traffic: &stored})
	ins.trafficByID[stored.ID] = &stored
	ins.mu.Unlock()

	if needJSONL {
		ins.writeJSONL(snapshot)
	}
	if needSSE {
		ins.broadcast("traffic", "traffic", snapshot)
	}
}

// RecordAudit saves an AuditEvent, writes JSONL if enabled, and broadcasts SSE.
func (ins *Inspector) RecordAudit(ev *domain.AuditEvent) {
	if ev == nil {
		return
	}
	cp := *ev
	ins.mu.Lock()
	ins.appendRecordLocked(storedRecord{kind: "audit", audit: &cp})
	ins.mu.Unlock()

	if ins.hasJSONL.Load() {
		ins.writeJSONL(&cp)
	}
	if ins.subCount.Load() > 0 {
		ins.broadcast("audit", "audit", &cp)
	}
}

// UpsertChainRun stores or updates a ChainRun and emits SSE ("chain.step" or "chain.run").
func (ins *Inspector) UpsertChainRun(run *domain.ChainRun, sseEvent string) {
	if run == nil {
		return
	}
	cp := cloneChainRun(run)
	ins.mu.Lock()
	ins.chainsByID[cp.ID] = cp
	if cp.EventID != "" {
		if tev, ok := ins.trafficByID[cp.EventID]; ok {
			tev.ChainRunID = cp.ID
		}
	}
	// Cap stored chain runs to 2x maxEvents
	if len(ins.chainsByID) > ins.maxEvents*2 {
		// Evict finished chains not linked to current ring buffer
		for id, c := range ins.chainsByID {
			if c.Status != "running" {
				if _, linked := ins.trafficByID[c.EventID]; !linked {
					delete(ins.chainsByID, id)
				}
			}
		}
	}
	ins.mu.Unlock()

	if sseEvent == "chain.run" {
		ins.writeJSONL(cp)
	}
	ins.broadcast("chain", sseEvent, cp)
}

// GetEvent returns a TrafficEvent by ID with its attached ChainRun (if any).
func (ins *Inspector) GetEvent(id string) (*domain.TrafficEvent, bool) {
	ins.mu.RLock()
	defer ins.mu.RUnlock()
	ev, ok := ins.trafficByID[id]
	if !ok {
		return nil, false
	}
	cp := *ev
	if cp.ChainRunID != "" {
		if run, found := ins.chainsByID[cp.ChainRunID]; found {
			cp.ChainRun = cloneChainRun(run)
		}
	}
	return &cp, true
}

// GetChainRun returns a ChainRun by ID.
func (ins *Inspector) GetChainRun(id string) (*domain.ChainRun, bool) {
	ins.mu.RLock()
	defer ins.mu.RUnlock()
	run, ok := ins.chainsByID[id]
	if !ok {
		return nil, false
	}
	return cloneChainRun(run), true
}

// ListEvents returns matching events ordered newest-first.
func (ins *Inspector) ListEvents(f EventFilter) ([]any, int) {
	ins.mu.RLock()
	defer ins.mu.RUnlock()

	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}

	var matched []any
	for i := ins.ringLen - 1; i >= 0; i-- {
		rec := ins.ring[(ins.ringHead+i)%ins.maxEvents]
		if f.Type != "" && rec.kind != f.Type {
			continue
		}
		if rec.kind == "traffic" {
			if !matchTrafficFilter(rec.traffic, f) {
				continue
			}
			cp := *rec.traffic
			if cp.ChainRunID != "" {
				if run, ok := ins.chainsByID[cp.ChainRunID]; ok {
					cp.ChainRun = cloneChainRun(run)
				}
			}
			matched = append(matched, &cp)
		} else if rec.kind == "audit" {
			if !matchAuditFilter(rec.audit, f) {
				continue
			}
			cp := *rec.audit
			matched = append(matched, &cp)
		}
	}

	total := len(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	if matched == nil {
		matched = []any{}
	}
	return matched, total
}

// Clear empties the in-memory ring buffer (does not truncate JSONL file on disk).
func (ins *Inspector) Clear() {
	ins.mu.Lock()
	defer ins.mu.Unlock()
	for i := range ins.ring {
		ins.ring[i] = storedRecord{}
	}
	ins.ringHead = 0
	ins.ringLen = 0
	ins.trafficByID = make(map[string]*domain.TrafficEvent, ins.maxEvents)
}

// DumpJSONL snapshots all stored traffic, audit, and standalone chain runs in chronological order
// and writes them as newline-delimited JSON to path. Returns the number of lines written.
func (ins *Inspector) DumpJSONL(path string) (int, error) {
	if strings.TrimSpace(path) == "" {
		return 0, fmt.Errorf("dump path is required")
	}

	ins.mu.RLock()
	items := make([]any, 0, ins.ringLen+len(ins.chainsByID))
	linkedChains := make(map[string]bool, ins.ringLen)
	for i := 0; i < ins.ringLen; i++ {
		rec := ins.ring[(ins.ringHead+i)%ins.maxEvents]
		switch rec.kind {
		case "traffic":
			if rec.traffic == nil {
				continue
			}
			cp := *rec.traffic
			if cp.ChainRunID != "" {
				linkedChains[cp.ChainRunID] = true
				if run, ok := ins.chainsByID[cp.ChainRunID]; ok {
					cp.ChainRun = cloneChainRun(run)
				}
			}
			items = append(items, &cp)
		case "audit":
			if rec.audit == nil {
				continue
			}
			cp := *rec.audit
			items = append(items, &cp)
		}
	}
	var extraChains []*domain.ChainRun
	for id, run := range ins.chainsByID {
		if !linkedChains[id] {
			extraChains = append(extraChains, cloneChainRun(run))
		}
	}
	ins.mu.RUnlock()

	sort.Slice(extraChains, func(i, j int) bool {
		return extraChains[i].StartedAt.Before(extraChains[j].StartedAt)
	})
	for _, run := range extraChains {
		items = append(items, run)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, fmt.Errorf("create dump directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open dump file %q: %w", path, err)
	}
	written := 0
	for _, item := range items {
		b, mErr := json.Marshal(item)
		if mErr != nil {
			_ = f.Close()
			return written, fmt.Errorf("marshal event: %w", mErr)
		}
		if _, wErr := f.Write(append(b, '\n')); wErr != nil {
			_ = f.Close()
			return written, fmt.Errorf("write dump file: %w", wErr)
		}
		written++
	}
	if err := f.Close(); err != nil {
		return written, fmt.Errorf("close dump file: %w", err)
	}
	return written, nil
}

// Subscribe registers an SSE listener for the requested event categories (empty = all).
func (ins *Inspector) Subscribe(types []string) (<-chan SSEMessage, func()) {
	var typeSet map[string]bool
	if len(types) > 0 {
		typeSet = make(map[string]bool, len(types))
		for _, t := range types {
			t = strings.TrimSpace(strings.ToLower(t))
			if t != "" {
				typeSet[t] = true
			}
		}
	}

	sub := &subscriber{
		types: typeSet,
		ch:    make(chan SSEMessage, 64),
	}

	ins.mu.Lock()
	ins.nextSubID++
	id := ins.nextSubID
	ins.subs[id] = sub
	ins.subCount.Store(int32(len(ins.subs)))
	ins.mu.Unlock()

	unsub := func() {
		ins.mu.Lock()
		if s, ok := ins.subs[id]; ok {
			delete(ins.subs, id)
			close(s.ch)
			ins.subCount.Store(int32(len(ins.subs)))
		}
		ins.mu.Unlock()
	}
	return sub.ch, unsub
}

func (ins *Inspector) appendRecordLocked(rec storedRecord) {
	if ins.ringLen < ins.maxEvents {
		idx := (ins.ringHead + ins.ringLen) % ins.maxEvents
		ins.ring[idx] = rec
		ins.ringLen++
		return
	}
	evicted := ins.ring[ins.ringHead]
	if evicted.kind == "traffic" && evicted.traffic != nil {
		delete(ins.trafficByID, evicted.traffic.ID)
	}
	ins.ring[ins.ringHead] = rec
	ins.ringHead = (ins.ringHead + 1) % ins.maxEvents
}

func (ins *Inspector) broadcast(category, eventName string, payload any) {
	if ins.subCount.Load() == 0 {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	msg := SSEMessage{Event: eventName, Data: data}

	ins.mu.RLock()
	defer ins.mu.RUnlock()
	for _, sub := range ins.subs {
		if len(sub.types) > 0 && !sub.types[category] {
			continue
		}
		select {
		case sub.ch <- msg:
		default:
			// Slow consumer: drop oldest buffered message and push latest
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- msg:
			default:
			}
		}
	}
}

func (ins *Inspector) writeJSONL(v any) {
	if !ins.hasJSONL.Load() {
		return
	}
	ins.fileMu.Lock()
	defer ins.fileMu.Unlock()
	if ins.jsonlFile == nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = ins.jsonlFile.Write(append(b, '\n'))
}

func matchTrafficFilter(ev *domain.TrafficEvent, f EventFilter) bool {
	if f.Method != "" && !strings.EqualFold(ev.Request.Method, f.Method) {
		return false
	}
	if f.Path != "" && !strings.Contains(strings.ToLower(ev.Request.Path), strings.ToLower(f.Path)) {
		return false
	}
	if f.Layer != "" && !strings.EqualFold(ev.Layer, f.Layer) {
		return false
	}
	if f.Mode != "" && !strings.EqualFold(ev.Mode, f.Mode) {
		return false
	}
	if f.RouteID != "" && ev.RouteID != f.RouteID {
		return false
	}
	if f.TraceID != "" && ev.TraceID != f.TraceID {
		return false
	}
	if f.Status != "" && !matchStatus(ev.Response.Status, f.Status) {
		return false
	}
	return true
}

func matchAuditFilter(ev *domain.AuditEvent, f EventFilter) bool {
	if f.Method != "" || f.Layer != "" || f.Mode != "" || f.Status != "" {
		return false
	}
	if f.RouteID != "" && ev.TargetID != f.RouteID {
		return false
	}
	if f.TraceID != "" && ev.TraceID != f.TraceID {
		return false
	}
	if f.Path != "" && !strings.Contains(strings.ToLower(ev.Summary+" "+ev.Action), strings.ToLower(f.Path)) {
		return false
	}
	return true
}

func matchStatus(code int, rule string) bool {
	r := strings.ToLower(strings.TrimSpace(rule))
	switch r {
	case "2xx":
		return code >= 200 && code < 300
	case "3xx":
		return code >= 300 && code < 400
	case "4xx":
		return code >= 400 && code < 500
	case "5xx":
		return code >= 500 && code < 600
	default:
		want, err := strconv.Atoi(r)
		return err == nil && code == want
	}
}

func cloneChainRun(r *domain.ChainRun) *domain.ChainRun {
	if r == nil {
		return nil
	}
	cp := *r
	if r.FinishedAt != nil {
		t := *r.FinishedAt
		cp.FinishedAt = &t
	}
	if r.Steps != nil {
		cp.Steps = make([]domain.StepRun, len(r.Steps))
		for i, st := range r.Steps {
			sc := st
			if st.Request != nil {
				rq := *st.Request
				sc.Request = &rq
			}
			if st.Response != nil {
				rs := *st.Response
				sc.Response = &rs
			}
			cp.Steps[i] = sc
		}
	}
	return &cp
}
