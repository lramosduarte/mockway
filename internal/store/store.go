package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/matcher"
)

var (
	// ErrNotFound indicates a requested route or scenario does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict indicates an invalid mutation (e.g. deleting a disk scenario).
	ErrConflict = errors.New("conflict")
	// ErrScenarioNotFound indicates an unknown X-Mock-Scenario header value.
	ErrScenarioNotFound = errors.New("scenario not found")
)

// ResolveResult represents the outcome of layered route resolution.
type ResolveResult struct {
	Matched  bool
	Route    *domain.Route
	Params   map[string]string
	Layer    domain.Layer
	Scenario string
}

// EffectiveRouteFilter filters routes returned by ListEffectiveRoutes.
type EffectiveRouteFilter struct {
	Layer string
	Mode  string
	Tag   string
	Query string
}

// RouteCounts summarizes effective route counts by layer.
type RouteCounts struct {
	Default        int `json:"default"`
	Scenario       int `json:"scenario"`
	Overridden     int `json:"overridden"`
	Runtime        int `json:"runtime"`
	TotalEffective int `json:"total_effective"`
}

type persistOp struct {
	fn   func(context.Context, StateBackend) error
	done chan error
}

// Store holds default, scenario, and runtime routes with thread-safe layered resolution.
type Store struct {
	mu               sync.RWMutex
	config           domain.Config
	defaults         []*domain.Route
	diskScenarios    map[string]*domain.Scenario
	runtimeScenarios map[string]*domain.Scenario
	runtimeRoutes    map[string]*domain.Route
	routeRev         map[string]uint64
	nextRev          uint64
	activeScenario   string
	onAudit          func(domain.AuditEvent)
	now              func() time.Time

	backend       StateBackend
	persistMu     sync.Mutex
	persistCh     chan persistOp
	persistClosed bool
	persistWG     sync.WaitGroup
}

// New creates a new layered Store initialized with config, defaults, and disk scenarios.
func New(cfg domain.Config, defaults []*domain.Route, diskScenarios map[string]*domain.Scenario) *Store {
	s := &Store{
		config:           cfg,
		diskScenarios:    map[string]*domain.Scenario{},
		runtimeScenarios: map[string]*domain.Scenario{},
		runtimeRoutes:    map[string]*domain.Route{},
		routeRev:         map[string]uint64{},
		now:              time.Now,
	}
	s.SwapDiskSnapshot(cfg, defaults, diskScenarios)
	return s
}

// AttachBackend loads persisted runtime state from backend and enables write-through/async persistence.
func (s *Store) AttachBackend(ctx context.Context, backend StateBackend) ([]string, error) {
	if backend == nil {
		return nil, nil
	}
	persisted, err := backend.Load(ctx)
	if err != nil {
		return nil, err
	}

	var (
		warnings           []string
		expiredRefs        []RouteRevRef
		clearStaleScenario bool
	)

	s.mu.Lock()
	now := s.now()

	for _, sc := range persisted.RuntimeScenarios {
		if sc == nil || sc.Name == "" {
			continue
		}
		if _, isDisk := s.diskScenarios[sc.Name]; isDisk {
			warnings = append(warnings, fmt.Sprintf("persisted runtime scenario %q conflicts with disk scenario; skipping", sc.Name))
			continue
		}
		s.runtimeScenarios[sc.Name] = cloneScenario(sc)
	}

	for _, pr := range persisted.RuntimeRoutes {
		if pr.Route == nil || pr.Route.ID == "" {
			continue
		}
		if pr.Rev > s.nextRev {
			s.nextRev = pr.Rev
		}
		if (pr.ExpiresAt != nil && !now.Before(*pr.ExpiresAt)) || (pr.Route.Times > 0 && pr.RemainingTimes <= 0) {
			expiredRefs = append(expiredRefs, RouteRevRef{ID: pr.Route.ID, Rev: pr.Rev})
			continue
		}
		cp := domain.CloneRoute(pr.Route)
		cp.RemainingTimes = pr.RemainingTimes
		if pr.ExpiresAt != nil {
			t := *pr.ExpiresAt
			cp.ExpiresAt = &t
		} else {
			cp.ExpiresAt = nil
		}
		s.runtimeRoutes[cp.ID] = cp
		s.routeRev[cp.ID] = pr.Rev
	}

	if persisted.FallbackProxy != nil {
		s.config.FallbackProxy = *persisted.FallbackProxy
	}

	if persisted.ActiveScenario != "" {
		if s.findScenarioLocked(persisted.ActiveScenario) != nil {
			s.activeScenario = persisted.ActiveScenario
		} else {
			warnings = append(warnings, fmt.Sprintf("persisted active scenario %q no longer exists; reset to default", persisted.ActiveScenario))
			clearStaleScenario = true
		}
	}

	s.backend = backend
	s.mu.Unlock()

	s.persistMu.Lock()
	s.persistClosed = false
	s.persistCh = make(chan persistOp, 256)
	ch := s.persistCh
	s.persistWG.Add(1)
	go s.runPersistWorker(backend, ch) // #nosec G118 -- long-lived worker drained explicitly on CloseBackend after shutdown
	s.persistMu.Unlock()

	if len(expiredRefs) > 0 {
		_ = s.persistSync(func(c context.Context, b StateBackend) error {
			return b.DeleteRuntimeRoutesByRev(c, expiredRefs)
		})
	}
	if clearStaleScenario {
		_ = s.persistSync(func(c context.Context, b StateBackend) error {
			return b.SetActiveScenario(c, "")
		})
	}

	return warnings, nil
}

// StateDBInfo reports whether a StateBackend is attached and its path.
func (s *Store) StateDBInfo() (bool, string) {
	s.mu.RLock()
	b := s.backend
	s.mu.RUnlock()
	if b == nil {
		return false, ""
	}
	return true, b.Path()
}

// CloseBackend drains all queued persistence operations and closes the attached StateBackend.
func (s *Store) CloseBackend() error {
	s.persistMu.Lock()
	if s.persistCh != nil && !s.persistClosed {
		s.persistClosed = true
		close(s.persistCh)
	}
	s.persistMu.Unlock()

	s.persistWG.Wait()

	s.mu.Lock()
	b := s.backend
	s.backend = nil
	s.mu.Unlock()

	if b != nil {
		return b.Close()
	}
	return nil
}

func (s *Store) runPersistWorker(backend StateBackend, ch <-chan persistOp) {
	defer s.persistWG.Done()
	for op := range ch {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := op.fn(ctx, backend)
		cancel()
		if op.done != nil {
			op.done <- err
		}
	}
}

func (s *Store) persistSync(fn func(context.Context, StateBackend) error) error {
	done := make(chan error, 1)
	s.persistMu.Lock()
	if s.persistCh == nil || s.persistClosed {
		s.persistMu.Unlock()
		return nil
	}
	s.persistCh <- persistOp{fn: fn, done: done}
	s.persistMu.Unlock()
	return <-done
}

func (s *Store) persistAsync(fn func(context.Context, StateBackend) error) {
	s.persistMu.Lock()
	if s.persistCh == nil || s.persistClosed {
		s.persistMu.Unlock()
		return
	}
	s.persistCh <- persistOp{fn: fn}
	s.persistMu.Unlock()
}

// SetAuditCallback registers a callback invoked on automatic expiration events.
func (s *Store) SetAuditCallback(fn func(domain.AuditEvent)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onAudit = fn
}

// Config returns a copy of the active global config.
func (s *Store) Config() domain.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config
}

// UpdateFallbackProxy updates global fallback proxy settings at runtime.
func (s *Store) UpdateFallbackProxy(p domain.ProxyConfig) domain.ProxyConfig {
	s.mu.Lock()
	if p.Timeout == "" {
		p.Timeout = s.config.FallbackProxy.Timeout
		if p.Timeout == "" {
			p.Timeout = "15s"
		}
	}
	if p.Target == "" {
		p.Target = s.config.FallbackProxy.Target
	}
	s.config.FallbackProxy = p
	saved := s.config.FallbackProxy
	s.mu.Unlock()

	cp := saved
	_ = s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.SetFallbackProxy(ctx, &cp)
	})
	return saved
}

// SwapDiskSnapshot atomically replaces disk defaults and disk scenarios without dropping runtime state.
func (s *Store) SwapDiskSnapshot(cfg domain.Config, defaults []*domain.Route, diskScenarios map[string]*domain.Scenario) {
	clearedScenario := false

	s.mu.Lock()
	s.config = cfg
	s.defaults = make([]*domain.Route, 0, len(defaults))
	for _, r := range defaults {
		cp := domain.CloneRoute(r)
		cp.Layer = domain.LayerDefault
		s.defaults = append(s.defaults, cp)
	}
	s.diskScenarios = make(map[string]*domain.Scenario, len(diskScenarios))
	for name, sc := range diskScenarios {
		cpRoutes := make([]*domain.Route, 0, len(sc.Routes))
		for _, r := range sc.Routes {
			cr := domain.CloneRoute(r)
			cr.Layer = domain.LayerScenario
			cr.Scenario = name
			cpRoutes = append(cpRoutes, cr)
		}
		s.diskScenarios[name] = &domain.Scenario{
			Name:   name,
			Source: "disk",
			Routes: cpRoutes,
		}
	}
	if s.activeScenario != "" && s.findScenarioLocked(s.activeScenario) == nil {
		s.activeScenario = ""
		clearedScenario = true
	}
	s.mu.Unlock()

	if clearedScenario {
		s.persistAsync(func(ctx context.Context, b StateBackend) error {
			return b.SetActiveScenario(ctx, "")
		})
	}
}

// StartReaper periodically evicts TTL-expired runtime routes until ctx is cancelled.
func (s *Store) StartReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.ReapExpired()
			}
		}
	}()
}

// ReapExpired removes all TTL-expired runtime routes and emits audit events.
func (s *Store) ReapExpired() {
	var expired []*domain.Route
	var expiredRefs []RouteRevRef
	var auditFn func(domain.AuditEvent)

	s.mu.Lock()
	now := s.now()
	auditFn = s.onAudit
	for id, r := range s.runtimeRoutes {
		if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
			expired = append(expired, r)
			expiredRefs = append(expiredRefs, RouteRevRef{ID: id, Rev: s.routeRev[id]})
			delete(s.runtimeRoutes, id)
			delete(s.routeRev, id)
		}
	}
	s.mu.Unlock()

	if len(expiredRefs) > 0 {
		refs := expiredRefs
		s.persistAsync(func(ctx context.Context, b StateBackend) error {
			return b.DeleteRuntimeRoutesByRev(ctx, refs)
		})
	}

	if auditFn != nil {
		for _, r := range expired {
			auditFn(domain.AuditEvent{
				ID:        domain.NewID("aud"),
				Type:      "audit",
				Timestamp: now.UTC(),
				Action:    "route.expired",
				TargetID:  r.ID,
				Actor:     "system",
				Summary:   fmt.Sprintf("Runtime route %q expired (ttl_expired)", r.ID),
				Details:   map[string]any{"reason": "ttl_expired", "ttl": r.TTL},
			})
		}
	}
}

// Resolve evaluates precedence layers top-to-bottom for req and optional headerScenario.
func (s *Store) Resolve(req *matcher.RequestData, headerScenario string) (ResolveResult, error) {
	return s.ResolveWithCheck(req, headerScenario, nil)
}

// ResolveWithCheck evaluates precedence layers and calls consumeCheck before decrementing
// a matched runtime route's RemainingTimes counter. If consumeCheck returns false, the route
// is still returned as matched without consuming a hit.
func (s *Store) ResolveWithCheck(req *matcher.RequestData, headerScenario string, consumeCheck func(*domain.Route) bool) (ResolveResult, error) {
	// Fast read-only path under RLock: scales linearly across CPU cores whenever
	// no runtime routes need TTL eviction or `times` counter mutation.
	if res, handled, err := s.resolveFastReadOnly(req, headerScenario); handled {
		return res, err
	}
	return s.resolveWriteLocked(req, headerScenario, consumeCheck)
}

func (s *Store) resolveFastReadOnly(req *matcher.RequestData, headerScenario string) (ResolveResult, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var suppressed map[string]bool

	// Check runtime routes: if any has expired TTL, fall back to write-lock eviction path.
	if len(s.runtimeRoutes) > 0 {
		now := s.now()
		var bestRT matcher.MatchResult
		foundRT := false
		for _, r := range s.runtimeRoutes {
			if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
				return ResolveResult{}, false, nil
			}
			if r.Mode == domain.ModeOff {
				if suppressed == nil {
					suppressed = make(map[string]bool, 4)
				}
				suppressed[r.ID] = true
				continue
			}
			res, ok := matcher.MatchRoute(r, req, true)
			if !ok {
				continue
			}
			if !foundRT || res.Score.BetterThan(bestRT.Score) {
				bestRT = res
				foundRT = true
			}
		}

		// Validate scenario header before returning (preserves error precedence).
		scenarioName, err := s.resolveScenarioNameLocked(headerScenario)
		if err != nil {
			return ResolveResult{}, true, err
		}

		if foundRT {
			// If this runtime route tracks `times`, fall back to write-lock path to decrement safely.
			if bestRT.Route.Times > 0 {
				return ResolveResult{}, false, nil
			}
			layer := domain.LayerRuntime
			if s.existsBelowRuntimeLocked(bestRT.Route.ID, scenarioName) {
				layer = domain.LayerOverridden
			}
			return ResolveResult{
				Matched: true,
				Route:   bestRT.Route,
				Params:  bestRT.Params,
				Layer:   layer,
			}, true, nil
		}

		// Layer 2 / 3: Scenario
		if scenarioName != "" {
			if sc := s.findScenarioLocked(scenarioName); sc != nil {
				if win, ok := matchBestSlice(sc.Routes, req, false, &suppressed); ok {
					return ResolveResult{
						Matched:  true,
						Route:    win.Route,
						Params:   win.Params,
						Layer:    domain.LayerScenario,
						Scenario: scenarioName,
					}, true, nil
				}
			}
		}

		// Layer 4: Default
		if win, ok := matchBestSlice(s.defaults, req, false, &suppressed); ok {
			return ResolveResult{
				Matched: true,
				Route:   win.Route,
				Params:  win.Params,
				Layer:   domain.LayerDefault,
			}, true, nil
		}
		return ResolveResult{Matched: false, Layer: domain.LayerNone}, true, nil
	}

	// Zero runtime routes (most common hot path): check Scenario then Default directly.
	scenarioName, err := s.resolveScenarioNameLocked(headerScenario)
	if err != nil {
		return ResolveResult{}, true, err
	}
	if scenarioName != "" {
		if sc := s.findScenarioLocked(scenarioName); sc != nil {
			if win, ok := matchBestSlice(sc.Routes, req, false, &suppressed); ok {
				return ResolveResult{
					Matched:  true,
					Route:    win.Route,
					Params:   win.Params,
					Layer:    domain.LayerScenario,
					Scenario: scenarioName,
				}, true, nil
			}
		}
	}
	if win, ok := matchBestSlice(s.defaults, req, false, &suppressed); ok {
		return ResolveResult{
			Matched: true,
			Route:   win.Route,
			Params:  win.Params,
			Layer:   domain.LayerDefault,
		}, true, nil
	}
	return ResolveResult{Matched: false, Layer: domain.LayerNone}, true, nil
}

func (s *Store) resolveScenarioNameLocked(headerScenario string) (string, error) {
	if headerScenario != "" {
		if strings.EqualFold(headerScenario, "default") {
			return "", nil
		}
		if s.findScenarioLocked(headerScenario) == nil {
			return "", fmt.Errorf("%w: %s", ErrScenarioNotFound, headerScenario)
		}
		return headerScenario, nil
	}
	return s.activeScenario, nil
}

func (s *Store) resolveWriteLocked(req *matcher.RequestData, headerScenario string, consumeCheck func(*domain.Route) bool) (ResolveResult, error) {
	var (
		pendingAudit  []domain.AuditEvent
		expiredRefs   []RouteRevRef
		timesUpdateID string
		timesNewRem   int
		timesRev      uint64
		hasTimesUpd   bool
	)
	defer func() {
		if len(expiredRefs) > 0 {
			refs := expiredRefs
			s.persistAsync(func(ctx context.Context, b StateBackend) error {
				return b.DeleteRuntimeRoutesByRev(ctx, refs)
			})
		}
		if hasTimesUpd {
			id, rem, rev := timesUpdateID, timesNewRem, timesRev
			s.persistAsync(func(ctx context.Context, b StateBackend) error {
				return b.UpdateRuntimeRouteTimes(ctx, id, rem, rev)
			})
		}
		if len(pendingAudit) > 0 {
			s.mu.RLock()
			fn := s.onAudit
			s.mu.RUnlock()
			if fn != nil {
				for _, ev := range pendingAudit {
					fn(ev)
				}
			}
		}
	}()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()

	// Evict any TTL-expired runtime entries up front so they never match.
	for id, r := range s.runtimeRoutes {
		if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
			expiredRefs = append(expiredRefs, RouteRevRef{ID: id, Rev: s.routeRev[id]})
			delete(s.runtimeRoutes, id)
			delete(s.routeRev, id)
			pendingAudit = append(pendingAudit, domain.AuditEvent{
				ID:        domain.NewID("aud"),
				Type:      "audit",
				Timestamp: now.UTC(),
				Action:    "route.expired",
				TargetID:  r.ID,
				Actor:     "system",
				Summary:   fmt.Sprintf("Runtime route %q expired (ttl_expired)", r.ID),
				Details:   map[string]any{"reason": "ttl_expired", "ttl": r.TTL},
			})
		}
	}

	// Validate per-request scenario header if provided.
	scenarioName, err := s.resolveScenarioNameLocked(headerScenario)
	if err != nil {
		return ResolveResult{}, err
	}

	var suppressed map[string]bool

	// Layer 1: Runtime
	var bestRT matcher.MatchResult
	foundRT := false
	for _, r := range s.runtimeRoutes {
		if r.Mode == domain.ModeOff {
			if suppressed == nil {
				suppressed = make(map[string]bool, 4)
			}
			suppressed[r.ID] = true
			continue
		}
		res, ok := matcher.MatchRoute(r, req, true)
		if !ok {
			continue
		}
		if !foundRT || res.Score.BetterThan(bestRT.Score) {
			bestRT = res
			foundRT = true
		}
	}
	if foundRT {
		chosen := domain.CloneRoute(bestRT.Route)
		shouldConsume := consumeCheck == nil || consumeCheck(chosen)
		if shouldConsume {
			if orig := s.runtimeRoutes[bestRT.Route.ID]; orig != nil && orig.Times > 0 {
				orig.RemainingTimes--
				chosen.RemainingTimes = orig.RemainingTimes
				timesUpdateID = orig.ID
				timesNewRem = orig.RemainingTimes
				timesRev = s.routeRev[orig.ID]
				hasTimesUpd = true
				if orig.RemainingTimes <= 0 {
					delete(s.runtimeRoutes, orig.ID)
					delete(s.routeRev, orig.ID)
					pendingAudit = append(pendingAudit, domain.AuditEvent{
						ID:        domain.NewID("aud"),
						Type:      "audit",
						Timestamp: now.UTC(),
						Action:    "route.expired",
						TargetID:  orig.ID,
						Actor:     "system",
						Summary:   fmt.Sprintf("Runtime route %q expired (times_exhausted)", orig.ID),
						Details:   map[string]any{"reason": "times_exhausted", "times": orig.Times},
					})
				}
			}
		}
		layer := domain.LayerRuntime
		if s.existsBelowRuntimeLocked(chosen.ID, scenarioName) {
			layer = domain.LayerOverridden
		}
		return ResolveResult{
			Matched: true,
			Route:   chosen,
			Params:  bestRT.Params,
			Layer:   layer,
		}, nil
	}

	// Layer 2 / 3: Scenario (per-request header or global active)
	if scenarioName != "" {
		if sc := s.findScenarioLocked(scenarioName); sc != nil {
			if win, ok := matchBestSlice(sc.Routes, req, false, &suppressed); ok {
				return ResolveResult{
					Matched:  true,
					Route:    win.Route,
					Params:   win.Params,
					Layer:    domain.LayerScenario,
					Scenario: scenarioName,
				}, nil
			}
		}
	}

	// Layer 4: Default
	if win, ok := matchBestSlice(s.defaults, req, false, &suppressed); ok {
		return ResolveResult{
			Matched: true,
			Route:   win.Route,
			Params:  win.Params,
			Layer:   domain.LayerDefault,
		}, nil
	}

	return ResolveResult{Matched: false, Layer: domain.LayerNone}, nil
}

func matchBestSlice(routes []*domain.Route, req *matcher.RequestData, isRuntime bool, suppressed *map[string]bool) (matcher.MatchResult, bool) {
	var best matcher.MatchResult
	found := false
	for _, r := range routes {
		if *suppressed != nil && (*suppressed)[r.ID] {
			continue
		}
		if r.Mode == domain.ModeOff {
			if *suppressed == nil {
				*suppressed = make(map[string]bool, 4)
			}
			(*suppressed)[r.ID] = true
			continue
		}
		res, ok := matcher.MatchRoute(r, req, isRuntime)
		if !ok {
			continue
		}
		if !found || res.Score.BetterThan(best.Score) {
			best = res
			found = true
		}
	}
	return best, found
}

// UpsertRuntimeRoute creates or replaces a route in the Runtime layer.
// Returns (storedRoute, existedBefore, err).
func (s *Store) UpsertRuntimeRoute(r *domain.Route) (*domain.Route, bool, error) {
	s.mu.Lock()
	cp := domain.CloneRoute(r)
	now := s.now().UTC()
	cp.UpdatedAt = now
	if cp.Mode == "" {
		cp.Mode = domain.ModeMock
	}
	if cp.Response.Status == 0 {
		cp.Response.Status = 200
	}
	if cp.Name == "" {
		cp.Name = cp.ID
	}
	if cp.Times > 0 {
		cp.RemainingTimes = cp.Times
	} else {
		cp.RemainingTimes = 0
	}
	if cp.TTL != "" {
		d, _, err := domain.ParseDurationRange(cp.TTL)
		if err != nil {
			s.mu.Unlock()
			return nil, false, err
		}
		exp := now.Add(d)
		cp.ExpiresAt = &exp
	} else {
		cp.ExpiresAt = nil
	}

	_, existed := s.runtimeRoutes[cp.ID]
	if !existed {
		existed = s.existsBelowRuntimeLocked(cp.ID, s.activeScenario)
	}
	s.nextRev++
	rev := s.nextRev
	s.runtimeRoutes[cp.ID] = cp
	s.routeRev[cp.ID] = rev

	out := domain.CloneRoute(cp)
	if s.existsBelowRuntimeLocked(cp.ID, s.activeScenario) {
		out.Layer = domain.LayerOverridden
	} else {
		out.Layer = domain.LayerRuntime
	}
	toPersist := domain.CloneRoute(cp)
	s.mu.Unlock()

	if err := s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.UpsertRuntimeRoute(ctx, toPersist, rev)
	}); err != nil {
		return nil, existed, err
	}
	return out, existed, nil
}

// PatchRouteMode updates only mode (and optional proxyTarget) for route id in the Runtime layer.
func (s *Store) PatchRouteMode(id string, mode domain.RouteMode, proxyTarget string) (*domain.Route, domain.RouteMode, error) {
	s.mu.Lock()
	base, _, ok := s.getEffectiveLocked(id)
	if !ok {
		s.mu.Unlock()
		return nil, "", ErrNotFound
	}
	prevMode := base.Mode
	cp := domain.CloneRoute(base)
	cp.Mode = mode
	cp.UpdatedAt = s.now().UTC()
	if proxyTarget != "" {
		if cp.Proxy == nil {
			cp.Proxy = &domain.ProxyConfig{}
		}
		cp.Proxy.Target = proxyTarget
	}
	s.nextRev++
	rev := s.nextRev
	s.runtimeRoutes[id] = cp
	s.routeRev[id] = rev

	out := domain.CloneRoute(cp)
	if s.existsBelowRuntimeLocked(id, s.activeScenario) {
		out.Layer = domain.LayerOverridden
	} else {
		out.Layer = domain.LayerRuntime
	}
	toPersist := domain.CloneRoute(cp)
	s.mu.Unlock()

	if err := s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.UpsertRuntimeRoute(ctx, toPersist, rev)
	}); err != nil {
		return nil, prevMode, err
	}
	return out, prevMode, nil
}

// RevertRuntimeRoute removes a runtime override and returns the underlying route.
func (s *Store) RevertRuntimeRoute(id string) (*domain.Route, error) {
	s.mu.Lock()
	if _, ok := s.runtimeRoutes[id]; !ok {
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	delete(s.runtimeRoutes, id)
	delete(s.routeRev, id)
	restored, _, ok := s.getEffectiveLocked(id)
	if !ok {
		s.mu.Unlock()
		_ = s.persistSync(func(ctx context.Context, b StateBackend) error {
			return b.DeleteRuntimeRoute(ctx, id)
		})
		return nil, ErrNotFound
	}
	out := domain.CloneRoute(restored)
	s.mu.Unlock()

	if err := s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.DeleteRuntimeRoute(ctx, id)
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRuntimeRoute removes id from the Runtime layer.
// Returns (revertedToLayer, err). Returns ErrConflict if id exists only on disk.
func (s *Store) DeleteRuntimeRoute(id string) (domain.Layer, error) {
	s.mu.Lock()
	if _, ok := s.runtimeRoutes[id]; !ok {
		if s.existsBelowRuntimeLocked(id, s.activeScenario) {
			s.mu.Unlock()
			return "", fmt.Errorf("%w: disk routes cannot be deleted; set mode=off instead", ErrConflict)
		}
		s.mu.Unlock()
		return "", ErrNotFound
	}
	delete(s.runtimeRoutes, id)
	delete(s.routeRev, id)
	var revertedTo domain.Layer
	if restored, _, ok := s.getEffectiveLocked(id); ok {
		revertedTo = restored.Layer
	}
	s.mu.Unlock()

	if err := s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.DeleteRuntimeRoute(ctx, id)
	}); err != nil {
		return "", err
	}
	return revertedTo, nil
}

// ResetRuntime clears all runtime routes/overrides and optionally deactivates scenario / drops runtime scenarios.
func (s *Store) ResetRuntime(deactivateScenario, includeRuntimeScenarios bool) (removedRoutes int, scenarioDeactivated bool) {
	s.mu.Lock()
	removedRoutes = len(s.runtimeRoutes)
	s.runtimeRoutes = map[string]*domain.Route{}
	s.routeRev = map[string]uint64{}
	if includeRuntimeScenarios {
		for name := range s.runtimeScenarios {
			if s.activeScenario == name {
				s.activeScenario = ""
				scenarioDeactivated = true
			}
		}
		s.runtimeScenarios = map[string]*domain.Scenario{}
	}
	if deactivateScenario && s.activeScenario != "" {
		s.activeScenario = ""
		scenarioDeactivated = true
	}
	s.mu.Unlock()

	_ = s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.ResetRuntime(ctx, deactivateScenario || scenarioDeactivated, includeRuntimeScenarios)
	})
	return removedRoutes, scenarioDeactivated
}

// GetRoute returns the active effective route and its underlying original (if overridden).
func (s *Store) GetRoute(id string) (active *domain.Route, original *domain.Route, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, orig, found := s.getEffectiveLocked(id)
	if !found {
		return nil, nil, false
	}
	return domain.CloneRoute(a), domain.CloneRoute(orig), true
}

// ListEffectiveRoutes returns all effective routes annotated with their origin layer.
func (s *Store) ListEffectiveRoutes(f EffectiveRouteFilter) ([]*domain.Route, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	merged := s.buildEffectiveMapLocked()
	var list []*domain.Route
	for _, r := range merged {
		if f.Layer != "" && string(r.Layer) != f.Layer {
			continue
		}
		if f.Mode != "" && string(r.Mode) != f.Mode {
			continue
		}
		if f.Tag != "" && !hasTag(r.Tags, f.Tag) {
			continue
		}
		if f.Query != "" {
			q := strings.ToLower(f.Query)
			if !strings.Contains(strings.ToLower(r.ID), q) &&
				!strings.Contains(strings.ToLower(r.Name), q) &&
				!strings.Contains(strings.ToLower(r.Match.Path), q) {
				continue
			}
		}
		list = append(list, domain.CloneRoute(r))
	}

	sort.Slice(list, func(i, j int) bool {
		if list[i].Match.Path != list[j].Match.Path {
			return list[i].Match.Path < list[j].Match.Path
		}
		if list[i].Priority != list[j].Priority {
			return list[i].Priority > list[j].Priority
		}
		return list[i].ID < list[j].ID
	})
	return list, s.activeScenario
}

// Counts returns effective route counts grouped by layer.
func (s *Store) Counts() RouteCounts {
	s.mu.RLock()
	defer s.mu.RUnlock()
	merged := s.buildEffectiveMapLocked()
	var c RouteCounts
	for _, r := range merged {
		switch r.Layer {
		case domain.LayerDefault:
			c.Default++
		case domain.LayerScenario:
			c.Scenario++
		case domain.LayerOverridden:
			c.Overridden++
		case domain.LayerRuntime:
			c.Runtime++
		}
		c.TotalEffective++
	}
	return c
}

// ActiveScenario returns the globally active scenario name (empty for Default).
func (s *Store) ActiveScenario() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeScenario
}

// ActivateScenario activates a named scenario globally.
func (s *Store) ActivateScenario(name string) error {
	s.mu.Lock()
	if s.findScenarioLocked(name) == nil {
		s.mu.Unlock()
		return ErrNotFound
	}
	s.activeScenario = name
	s.mu.Unlock()

	return s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.SetActiveScenario(ctx, name)
	})
}

// DeactivateScenario returns the server to Default (no global scenario).
func (s *Store) DeactivateScenario() string {
	s.mu.Lock()
	prev := s.activeScenario
	s.activeScenario = ""
	s.mu.Unlock()

	_ = s.persistSync(func(ctx context.Context, b StateBackend) error {
		return b.SetActiveScenario(ctx, "")
	})
	return prev
}

// ListScenarios returns all disk and runtime scenarios sorted by name.
func (s *Store) ListScenarios() ([]*domain.Scenario, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := map[string]*domain.Scenario{}
	for name, sc := range s.diskScenarios {
		seen[name] = cloneScenario(sc)
	}
	for name, sc := range s.runtimeScenarios {
		seen[name] = cloneScenario(sc)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*domain.Scenario, 0, len(names))
	for _, n := range names {
		out = append(out, seen[n])
	}
	return out, s.activeScenario
}

// GetScenario returns a single scenario by name.
func (s *Store) GetScenario(name string) (*domain.Scenario, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sc := s.findScenarioLocked(name)
	if sc == nil {
		return nil, false
	}
	return cloneScenario(sc), true
}

// CreateRuntimeScenario creates a scenario from current runtime routes or explicit routes.
func (s *Store) CreateRuntimeScenario(name string, fromRuntime, clearRuntime bool, explicit []*domain.Route) (*domain.Scenario, error) {
	s.mu.Lock()
	if _, existsDisk := s.diskScenarios[name]; existsDisk {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: disk scenario %q already exists", ErrConflict, name)
	}

	var routes []*domain.Route
	if fromRuntime {
		for _, r := range s.runtimeRoutes {
			cp := domain.CloneRoute(r)
			cp.Layer = domain.LayerScenario
			cp.Scenario = name
			cp.Times = 0
			cp.RemainingTimes = 0
			cp.TTL = ""
			cp.ExpiresAt = nil
			routes = append(routes, cp)
		}
		if clearRuntime {
			s.runtimeRoutes = map[string]*domain.Route{}
			s.routeRev = map[string]uint64{}
		}
	} else {
		for _, r := range explicit {
			cp := domain.CloneRoute(r)
			cp.Layer = domain.LayerScenario
			cp.Scenario = name
			routes = append(routes, cp)
		}
	}

	sort.Slice(routes, func(i, j int) bool { return routes[i].ID < routes[j].ID })
	sc := &domain.Scenario{
		Name:   name,
		Source: "runtime",
		Routes: routes,
	}
	s.runtimeScenarios[name] = sc
	out := cloneScenario(sc)
	toPersist := cloneScenario(sc)
	s.mu.Unlock()

	if err := s.persistSync(func(ctx context.Context, b StateBackend) error {
		if err := b.UpsertRuntimeScenario(ctx, toPersist); err != nil {
			return err
		}
		if fromRuntime && clearRuntime {
			return b.ResetRuntime(ctx, false, false)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRuntimeScenario removes a runtime-created scenario.
func (s *Store) DeleteRuntimeScenario(name string) error {
	s.mu.Lock()
	if _, isDisk := s.diskScenarios[name]; isDisk {
		s.mu.Unlock()
		return fmt.Errorf("%w: disk scenarios cannot be deleted", ErrConflict)
	}
	if _, ok := s.runtimeScenarios[name]; !ok {
		s.mu.Unlock()
		return ErrNotFound
	}
	delete(s.runtimeScenarios, name)
	deactivated := false
	if s.activeScenario == name {
		s.activeScenario = ""
		deactivated = true
	}
	s.mu.Unlock()

	return s.persistSync(func(ctx context.Context, b StateBackend) error {
		if err := b.DeleteRuntimeScenario(ctx, name); err != nil {
			return err
		}
		if deactivated {
			return b.SetActiveScenario(ctx, "")
		}
		return nil
	})
}

func (s *Store) findScenarioLocked(name string) *domain.Scenario {
	if sc, ok := s.runtimeScenarios[name]; ok {
		return sc
	}
	if sc, ok := s.diskScenarios[name]; ok {
		return sc
	}
	return nil
}

func (s *Store) existsBelowRuntimeLocked(id, scenarioName string) bool {
	if scenarioName != "" {
		if sc := s.findScenarioLocked(scenarioName); sc != nil {
			for _, r := range sc.Routes {
				if r.ID == id {
					return true
				}
			}
		}
	}
	for _, r := range s.defaults {
		if r.ID == id {
			return true
		}
	}
	return false
}

func (s *Store) buildEffectiveMapLocked() map[string]*domain.Route {
	now := s.now()
	out := make(map[string]*domain.Route, len(s.defaults)+len(s.runtimeRoutes))
	for _, r := range s.defaults {
		cp := domain.CloneRoute(r)
		cp.Layer = domain.LayerDefault
		out[cp.ID] = cp
	}
	if s.activeScenario != "" {
		if sc := s.findScenarioLocked(s.activeScenario); sc != nil {
			for _, r := range sc.Routes {
				cp := domain.CloneRoute(r)
				cp.Layer = domain.LayerScenario
				cp.Scenario = s.activeScenario
				out[cp.ID] = cp
			}
		}
	}
	for _, r := range s.runtimeRoutes {
		if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
			continue
		}
		cp := domain.CloneRoute(r)
		if _, hadBelow := out[cp.ID]; hadBelow {
			cp.Layer = domain.LayerOverridden
		} else {
			cp.Layer = domain.LayerRuntime
		}
		out[cp.ID] = cp
	}
	return out
}

func (s *Store) getEffectiveLocked(id string) (active *domain.Route, original *domain.Route, ok bool) {
	now := s.now()
	var base *domain.Route
	for _, r := range s.defaults {
		if r.ID == id {
			base = domain.CloneRoute(r)
			base.Layer = domain.LayerDefault
			break
		}
	}
	if s.activeScenario != "" {
		if sc := s.findScenarioLocked(s.activeScenario); sc != nil {
			for _, r := range sc.Routes {
				if r.ID == id {
					base = domain.CloneRoute(r)
					base.Layer = domain.LayerScenario
					base.Scenario = s.activeScenario
					break
				}
			}
		}
	}
	if rt, exists := s.runtimeRoutes[id]; exists && (rt.ExpiresAt == nil || now.Before(*rt.ExpiresAt)) {
		cp := domain.CloneRoute(rt)
		if base != nil {
			cp.Layer = domain.LayerOverridden
			return cp, base, true
		}
		cp.Layer = domain.LayerRuntime
		return cp, nil, true
	}
	if base != nil {
		return base, nil, true
	}
	return nil, nil, false
}

func cloneScenario(sc *domain.Scenario) *domain.Scenario {
	cp := &domain.Scenario{
		Name:   sc.Name,
		Source: sc.Source,
		Routes: make([]*domain.Route, len(sc.Routes)),
	}
	for i, r := range sc.Routes {
		cp.Routes[i] = domain.CloneRoute(r)
	}
	return cp
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if strings.EqualFold(t, want) {
			return true
		}
	}
	return false
}
