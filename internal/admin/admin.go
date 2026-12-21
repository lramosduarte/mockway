package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/lramosduarte/mockway/internal/chain"
	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/gitsync"
	"github.com/lramosduarte/mockway/internal/hurl"
	"github.com/lramosduarte/mockway/internal/inspector"
	"github.com/lramosduarte/mockway/internal/logging"
	"github.com/lramosduarte/mockway/internal/openapi"
	"github.com/lramosduarte/mockway/internal/parser"
	"github.com/lramosduarte/mockway/internal/store"
	"github.com/lramosduarte/mockway/internal/telemetry"
)

const (
	Version         = "0.5.0"
	adminCookieName = "mockway_admin_token"
)

// ReloadFunc reloads mocks from disk and swaps the store snapshot.
type ReloadFunc func() (*parser.LoadedMocks, error)

// GitSyncFunc triggers a Git repository sync and reloads the store snapshot.
type GitSyncFunc func(ctx context.Context) (changed bool, commit string, loaded *parser.LoadedMocks, err error)

// API serves the Control Plane Admin API under a configurable prefix (e.g. "/_admin" or "/_mockway/api").
type API struct {
	prefix           string
	mocksDir         string
	mocksDirs        []string
	adminToken       string
	startedAt        time.Time
	shutdownCtx      context.Context
	store            *store.Store
	chain            *chain.Engine
	ins              *inspector.Inspector
	log              *logging.Logger
	tel              *telemetry.Provider
	reloadFn         ReloadFunc
	gitSync          *gitsync.Syncer
	gitWebhookSecret string
	gitSyncFn        GitSyncFunc
	draining         atomic.Bool
}

// SetDraining marks whether the server is shutting down so GET /_admin/ready returns 503.
func (a *API) SetDraining(draining bool) {
	a.draining.Store(draining)
}

// SetMocksDirs records the full ordered list of mock directories exposed in /_admin/status.
func (a *API) SetMocksDirs(dirs []string) {
	a.mocksDirs = append([]string(nil), dirs...)
}

// SetGitSync wires optional Git repository sync metadata, manual sync trigger, and push webhook secret.
func (a *API) SetGitSync(syncer *gitsync.Syncer, webhookSecret string, fn GitSyncFunc) {
	a.gitSync = syncer
	a.gitWebhookSecret = strings.TrimSpace(webhookSecret)
	a.gitSyncFn = fn
}

// SetAdminToken configures an optional bearer/cookie token protecting all Admin API endpoints.
func (a *API) SetAdminToken(token string) {
	a.adminToken = strings.TrimSpace(token)
}

// New creates a new Admin API handler mounted at prefix.
func New(
	shutdownCtx context.Context,
	prefix string,
	mocksDir string,
	st *store.Store,
	ch *chain.Engine,
	ins *inspector.Inspector,
	lg *logging.Logger,
	tel *telemetry.Provider,
	reloadFn ReloadFunc,
) *API {
	if shutdownCtx == nil {
		shutdownCtx = context.Background()
	}
	prefix = strings.TrimRight(prefix, "/")
	return &API{
		prefix:      prefix,
		mocksDir:    mocksDir,
		startedAt:   time.Now(),
		shutdownCtx: shutdownCtx,
		store:       st,
		chain:       ch,
		ins:         ins,
		log:         lg,
		tel:         tel,
		reloadFn:    reloadFn,
	}
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Extract OTEL context for admin calls too so audit logs include trace_id/span_id
	inCtx := a.tel.Extract(r.Context(), r.Header)
	ctx, span := a.tel.Tracer().Start(inCtx, "mockway.admin", trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()
	r = r.WithContext(ctx)

	path := r.URL.Path
	if a.prefix != "" {
		if !strings.HasPrefix(path, a.prefix) {
			writeError(w, http.StatusNotFound, "not_found", "endpoint not found", nil)
			return
		}
		path = strings.TrimPrefix(path, a.prefix)
	}
	if path == "" {
		path = "/"
	}

	// Probe endpoints (/health, /ready), auth login/logout, and Git push webhook bypass standard admin token auth.
	switch {
	case path == "/health" && r.Method == http.MethodGet:
		a.handleHealth(w, r)
		return
	case path == "/ready" && r.Method == http.MethodGet:
		a.handleReady(w, r)
		return
	case path == "/auth/login" && r.Method == http.MethodPost:
		a.handleAuthLogin(w, r)
		return
	case path == "/auth/logout" && r.Method == http.MethodPost:
		a.handleAuthLogout(w, r)
		return
	case path == "/webhooks/git" && r.Method == http.MethodPost:
		a.handleGitWebhook(w, r)
		return
	}

	allowQueryToken := path == "/events/stream" && r.Method == http.MethodGet
	if !a.isAuthorized(r, allowQueryToken) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid admin token", nil)
		return
	}

	switch {
	case path == "/status" && r.Method == http.MethodGet:
		a.handleStatus(w, r)
	case path == "/config/fallback-proxy" && r.Method == http.MethodPatch:
		a.handlePatchFallbackProxy(w, r)
	case path == "/runtime/reset" && r.Method == http.MethodPost:
		a.handleRuntimeReset(w, r)
	case path == "/reload" && r.Method == http.MethodPost:
		a.handleReload(w, r)
	case path == "/git/sync" && r.Method == http.MethodPost:
		a.handleGitSync(w, r)
	case path == "/export/openapi" && r.Method == http.MethodGet:
		a.handleExportOpenAPI(w, r)
	case path == "/export/hurl" && r.Method == http.MethodGet:
		a.handleExportHurl(w, r)
	case path == "/routes" || strings.HasPrefix(path, "/routes/"):
		a.dispatchRoutes(w, r, path)
	case path == "/scenarios" || strings.HasPrefix(path, "/scenarios/"):
		a.dispatchScenarios(w, r, path)
	case path == "/events" || strings.HasPrefix(path, "/events/"):
		a.dispatchEvents(w, r, path)
	case strings.HasPrefix(path, "/chains/"):
		a.dispatchChains(w, r, path)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown admin endpoint: "+r.Method+" "+path, nil)
	}
}

func (a *API) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": Version,
	})
}

func (a *API) handleReady(w http.ResponseWriter, _ *http.Request) {
	if a.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "shutting_down",
			"version": Version,
		})
		return
	}
	_, active := a.store.ListScenarios()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ready",
		"version":         Version,
		"active_scenario": active,
	})
}

func (a *API) handleStatus(w http.ResponseWriter, _ *http.Request) {
	cfg := a.store.Config()
	counts := a.store.Counts()
	scenarios, active := a.store.ListScenarios()
	stored, maxEv, activeChains := a.ins.Stats()
	stateEnabled, statePath := a.store.StateDBInfo()

	mocksDirs := a.mocksDirs
	if len(mocksDirs) == 0 && a.mocksDir != "" {
		mocksDirs = []string{a.mocksDir}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":        Version,
		"uptime_seconds": int64(time.Since(a.startedAt).Seconds()),
		"mocks_dir":      a.mocksDir,
		"mocks_dirs":     mocksDirs,
		"auth_enabled":   a.adminToken != "",
		"git_sync":       a.gitSync.Status(),
		"state_db": map[string]any{
			"enabled": stateEnabled,
			"path":    statePath,
		},
		"active_scenario": active,
		"routes":          counts,
		"scenarios_count": len(scenarios),
		"fallback_proxy": map[string]any{
			"enabled":       cfg.FallbackProxy.Enabled,
			"target":        cfg.FallbackProxy.Target,
			"preserve_host": cfg.FallbackProxy.PreserveHost,
			"timeout":       cfg.FallbackProxy.Timeout,
		},
		"inspector": map[string]any{
			"events_stored": stored,
			"max_events":    maxEv,
			"active_chains": activeChains,
		},
	})
}

func (a *API) handlePatchFallbackProxy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled      *bool             `json:"enabled"`
		Target       *string           `json:"target"`
		PreserveHost *bool             `json:"preserve_host"`
		Timeout      *string           `json:"timeout"`
		SetHeaders   map[string]string `json:"set_headers"`
		DropHeaders  []string          `json:"drop_headers"`
	}
	if err := decodeJSON(r.Body, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}

	cur := a.store.Config().FallbackProxy
	if body.Enabled != nil {
		cur.Enabled = *body.Enabled
	}
	if body.Target != nil {
		cur.Target = strings.TrimSpace(*body.Target)
	}
	if body.PreserveHost != nil {
		cur.PreserveHost = *body.PreserveHost
	}
	if body.Timeout != nil {
		if *body.Timeout != "" {
			if _, _, err := domain.ParseDurationRange(*body.Timeout); err != nil {
				writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
				return
			}
		}
		cur.Timeout = *body.Timeout
	}
	if body.SetHeaders != nil {
		cur.SetHeaders = body.SetHeaders
	}
	if body.DropHeaders != nil {
		cur.DropHeaders = body.DropHeaders
	}

	updated := a.store.UpdateFallbackProxy(cur)
	a.audit(r, "config.fallback_updated", "fallback_proxy",
		fmt.Sprintf("Fallback proxy enabled=%v target=%q", updated.Enabled, updated.Target),
		map[string]any{"enabled": updated.Enabled, "target": updated.Target})
	writeJSON(w, http.StatusOK, updated)
}

func (a *API) handleRuntimeReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeactivateScenario      bool `json:"deactivate_scenario"`
		IncludeRuntimeScenarios bool `json:"include_runtime_scenarios"`
	}
	_ = decodeJSONOptional(r.Body, &body)

	removed, deactivated := a.store.ResetRuntime(body.DeactivateScenario, body.IncludeRuntimeScenarios)
	a.audit(r, "runtime.reset", "runtime",
		fmt.Sprintf("Reset runtime (%d routes removed, scenario_deactivated=%v)", removed, deactivated),
		map[string]any{"removed_routes": removed, "scenario_deactivated": deactivated})
	writeJSON(w, http.StatusOK, map[string]any{
		"removed_routes":       removed,
		"scenario_deactivated": deactivated,
	})
}

func (a *API) handleReload(w http.ResponseWriter, r *http.Request) {
	if a.reloadFn == nil {
		writeError(w, http.StatusBadRequest, "reload_unavailable", "reload is not configured (pure runtime mode)", nil)
		return
	}
	loaded, err := a.reloadFn()
	if err != nil {
		var details []parser.Diagnostic
		if loaded != nil {
			details = loaded.Result.Errors
		}
		writeError(w, http.StatusBadRequest, "validation_error", err.Error(), details)
		return
	}

	names := make([]string, 0, len(loaded.Scenarios))
	for name := range loaded.Scenarios {
		names = append(names, name)
	}
	a.audit(r, "mocks.reloaded", "disk",
		fmt.Sprintf("Reloaded %d default routes and %d scenarios from disk", len(loaded.Defaults), len(loaded.Scenarios)),
		map[string]any{"default_routes": len(loaded.Defaults), "scenarios": names})
	writeJSON(w, http.StatusOK, map[string]any{
		"reloaded":       true,
		"default_routes": len(loaded.Defaults),
		"scenarios":      names,
		"warnings":       loaded.Result.Warnings,
	})
}

func (a *API) handleGitSync(w http.ResponseWriter, r *http.Request) {
	if a.gitSync == nil || a.gitSyncFn == nil {
		writeError(w, http.StatusBadRequest, "git_sync_disabled", "git repository sync is not configured (--git-repo)", nil)
		return
	}
	changed, commit, loaded, err := a.gitSyncFn(r.Context())
	if err != nil {
		if loaded != nil && loaded.Result.HasErrors() {
			writeError(w, http.StatusBadRequest, "validation_error", "git sync validation failed; previous snapshot kept active", loaded.Result.Errors)
			return
		}
		writeError(w, http.StatusBadGateway, "git_sync_failed", err.Error(), nil)
		return
	}
	scNames := make([]string, 0)
	defCount := 0
	if loaded != nil {
		defCount = len(loaded.Defaults)
		for name := range loaded.Scenarios {
			scNames = append(scNames, name)
		}
		sort.Strings(scNames)
	}
	a.audit(r, "git.synced", commit,
		fmt.Sprintf("Synced Git repository (changed=%v, commit=%s, %d defaults, %d scenarios)", changed, commit, defCount, len(scNames)),
		map[string]any{"changed": changed, "commit": commit, "default_routes": defCount, "scenarios": scNames})
	writeJSON(w, http.StatusOK, map[string]any{
		"synced":         true,
		"changed":        changed,
		"commit":         commit,
		"default_routes": defCount,
		"scenarios":      scNames,
		"git_sync":       a.gitSync.Status(),
	})
}

func (a *API) handleGitWebhook(w http.ResponseWriter, r *http.Request) {
	if a.gitSync == nil || a.gitSyncFn == nil || a.gitWebhookSecret == "" {
		writeError(w, http.StatusNotFound, "not_found", "git push webhook is not enabled", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2*1024*1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}
	authorized, matchesRef := gitsync.VerifyWebhook(r, body, a.gitWebhookSecret, a.gitSync.Status().Ref)
	if !authorized {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid git webhook signature or token", nil)
		return
	}
	if !matchesRef {
		writeJSON(w, http.StatusOK, map[string]any{
			"synced":  false,
			"ignored": true,
			"reason":  "push ref does not match configured --git-ref",
		})
		return
	}

	changed, commit, loaded, err := a.gitSyncFn(r.Context())
	if err != nil {
		a.audit(r, "git.sync_failed", "webhook", fmt.Sprintf("Git webhook sync failed: %v", err), map[string]any{"error": err.Error()})
		if loaded != nil && loaded.Result.HasErrors() {
			writeError(w, http.StatusBadRequest, "validation_error", "git sync validation failed; previous snapshot kept active", loaded.Result.Errors)
			return
		}
		writeError(w, http.StatusBadGateway, "git_sync_failed", err.Error(), nil)
		return
	}
	defCount := 0
	if loaded != nil {
		defCount = len(loaded.Defaults)
	}
	a.audit(r, "git.synced", commit,
		fmt.Sprintf("Git webhook sync completed (changed=%v, commit=%s)", changed, commit),
		map[string]any{"source": "webhook", "changed": changed, "commit": commit, "default_routes": defCount})
	writeJSON(w, http.StatusOK, map[string]any{
		"synced":         true,
		"changed":        changed,
		"commit":         commit,
		"default_routes": defCount,
	})
}

// --- Routes ---

func (a *API) dispatchRoutes(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/routes" {
		switch r.Method {
		case http.MethodGet:
			a.handleListRoutes(w, r)
		case http.MethodPost:
			a.handleUpsertRoute(w, r, "")
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
		return
	}

	if path == "/routes/preview-markdown" && r.Method == http.MethodPost {
		a.handlePreviewRouteMarkdown(w, r)
		return
	}

	rest := strings.TrimPrefix(path, "/routes/")
	if rest == "" {
		writeError(w, http.StatusNotFound, "not_found", "missing route id", nil)
		return
	}

	// Support route IDs that contain slashes (e.g. "payments/create/mode")
	switch {
	case strings.HasSuffix(rest, "/mode") && r.Method == http.MethodPatch:
		id := strings.TrimSuffix(rest, "/mode")
		a.handlePatchRouteMode(w, r, id)
	case strings.HasSuffix(rest, "/revert") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(rest, "/revert")
		a.handleRevertRoute(w, r, id)
	case strings.HasSuffix(rest, "/export") && r.Method == http.MethodGet:
		id := strings.TrimSuffix(rest, "/export")
		a.handleExportRoute(w, r, id)
	case strings.HasSuffix(rest, "/trigger-chain") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(rest, "/trigger-chain")
		a.handleTriggerChain(w, r, id)
	default:
		id := rest
		switch r.Method {
		case http.MethodGet:
			a.handleGetRoute(w, r, id)
		case http.MethodPut:
			a.handleUpsertRoute(w, r, id)
		case http.MethodDelete:
			a.handleDeleteRoute(w, r, id)
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
	}
}

func (a *API) handleListRoutes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	routes, active := a.store.ListEffectiveRoutes(store.EffectiveRouteFilter{
		Layer: q.Get("layer"),
		Mode:  q.Get("mode"),
		Tag:   q.Get("tag"),
		Query: q.Get("q"),
	})

	items := make([]map[string]any, 0, len(routes))
	for _, rt := range routes {
		items = append(items, routeSummary(rt))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active_scenario": active,
		"routes":          items,
	})
}

func (a *API) handleGetRoute(w http.ResponseWriter, _ *http.Request, id string) {
	active, orig, ok := a.store.GetRoute(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("route %q not found", id), nil)
		return
	}
	md, _ := parser.SerializeMarkdown(active)
	resp := map[string]any{
		"route":    active,
		"markdown": md,
	}
	if orig != nil {
		resp["original"] = orig
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) handleUpsertRoute(w http.ResponseWriter, r *http.Request, forcedID string) {
	route, err := parseRoutePayload(r, forcedID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}

	cfg := a.store.Config()
	var vr parser.ValidationResult
	parser.ValidateRoute(route, &cfg, false, &vr)
	if vr.HasErrors() {
		writeError(w, http.StatusBadRequest, "validation_error", vr.Errors[0].Message, vr.Errors)
		return
	}

	stored, existed, err := a.store.UpsertRuntimeRoute(route)
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
		return
	}

	action := "route.created"
	status := http.StatusCreated
	if existed {
		action = "route.overridden"
		status = http.StatusOK
	}
	a.audit(r, action, stored.ID,
		fmt.Sprintf("%s %s %s (mode=%s, layer=%s)", action, stored.Match.Method, stored.Match.Path, stored.Mode, stored.Layer),
		map[string]any{"layer": stored.Layer, "mode": stored.Mode, "times": stored.Times, "ttl": stored.TTL})

	md, _ := parser.SerializeMarkdown(stored)
	writeJSON(w, status, map[string]any{
		"route":    stored,
		"markdown": md,
	})
}

func (a *API) handlePatchRouteMode(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Mode        domain.RouteMode `json:"mode"`
		ProxyTarget string           `json:"proxy_target"`
	}
	if err := decodeJSON(r.Body, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}
	switch body.Mode {
	case domain.ModeMock, domain.ModeProxy, domain.ModeOff, domain.ModeSSE, domain.ModeWS:
	default:
		writeError(w, http.StatusBadRequest, "validation_error", "mode must be mock, proxy, off, sse, or ws", nil)
		return
	}

	updated, prevMode, err := a.store.PatchRouteMode(id, body.Mode, strings.TrimSpace(body.ProxyTarget))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("route %q not found", id), nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}

	a.audit(r, "route.mode_changed", id,
		fmt.Sprintf("Mode changed from %q to %q", prevMode, body.Mode),
		map[string]any{"previous_mode": prevMode, "new_mode": body.Mode, "proxy_target": body.ProxyTarget})
	writeJSON(w, http.StatusOK, map[string]any{"route": updated})
}

func (a *API) handleRevertRoute(w http.ResponseWriter, r *http.Request, id string) {
	restored, err := a.store.RevertRuntimeRoute(id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no runtime override for route %q", id), nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	a.audit(r, "route.reverted", id, fmt.Sprintf("Reverted route %q to %s", id, restored.Layer),
		map[string]any{"restored_layer": restored.Layer})
	writeJSON(w, http.StatusOK, map[string]any{"route": restored})
}

func (a *API) handleDeleteRoute(w http.ResponseWriter, r *http.Request, id string) {
	revertedTo, err := a.store.DeleteRuntimeRoute(id)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("route %q not found", id), nil)
		case errors.Is(err, store.ErrConflict):
			writeError(w, http.StatusConflict, "conflict", err.Error(), nil)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		}
		return
	}
	a.audit(r, "route.deleted", id, fmt.Sprintf("Removed runtime route %q", id),
		map[string]any{"reverted_to": revertedTo})
	resp := map[string]any{"deleted": true, "id": id}
	if revertedTo != "" {
		resp["reverted_to"] = revertedTo
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) handleExportRoute(w http.ResponseWriter, _ *http.Request, id string) {
	rt, _, ok := a.store.GetRoute(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("route %q not found", id), nil)
		return
	}
	md, err := parser.SerializeMarkdown(rt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(md)) // #nosec G705 -- served as text/markdown with nosniff
}

func (a *API) handlePreviewRouteMarkdown(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}
	rt, err := decodeRouteJSON(raw, "")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}
	md, err := parser.SerializeMarkdown(rt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
		return
	}
	cfg := a.store.Config()
	var vr parser.ValidationResult
	parser.ValidateRoute(rt, &cfg, false, &vr)
	writeJSON(w, http.StatusOK, map[string]any{
		"markdown": md,
		"errors":   vr.Errors,
		"warnings": vr.Warnings,
	})
}

func (a *API) handleTriggerChain(w http.ResponseWriter, r *http.Request, id string) {
	rt, _, ok := a.store.GetRoute(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("route %q not found", id), nil)
		return
	}
	if len(rt.Chain) == 0 {
		writeError(w, http.StatusBadRequest, "no_chain", fmt.Sprintf("route %q has no chain steps", id), nil)
		return
	}
	var body struct {
		Req map[string]any `json:"req"`
		Res map[string]any `json:"res"`
	}
	_ = decodeJSONOptional(r.Body, &body)
	if body.Req == nil {
		body.Req = map[string]any{"body": map[string]any{}, "headers": map[string]string{}, "params": map[string]string{}, "query": map[string]string{}}
	}
	if body.Res == nil {
		body.Res = map[string]any{"status": rt.Response.Status, "body": map[string]any{}, "headers": map[string]string{}}
	}

	run := a.chain.Dispatch(r.Context(), "", rt, body.Req, body.Res, "")
	a.audit(r, "chain.triggered", id, fmt.Sprintf("Manually triggered chain for route %q", id),
		map[string]any{"chain_run_id": run.ID})
	writeJSON(w, http.StatusAccepted, map[string]any{
		"chain_run_id": run.ID,
		"route_id":     rt.ID,
		"status":       run.Status,
	})
}

// --- Scenarios ---

func (a *API) dispatchScenarios(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/scenarios" {
		switch r.Method {
		case http.MethodGet:
			a.handleListScenarios(w, r)
		case http.MethodPost:
			a.handleCreateScenario(w, r)
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
		return
	}
	if path == "/scenarios/deactivate" && r.Method == http.MethodPost {
		prev := a.store.DeactivateScenario()
		a.audit(r, "scenario.deactivated", prev, "Deactivated global scenario (returned to default)", nil)
		writeJSON(w, http.StatusOK, map[string]any{"active": "", "previous": prev})
		return
	}
	if path == "/scenarios/import" && r.Method == http.MethodPost {
		a.handleImportScenarios(w, r)
		return
	}

	rest := strings.TrimPrefix(path, "/scenarios/")
	switch {
	case strings.HasSuffix(rest, "/activate") && r.Method == http.MethodPost:
		name := strings.TrimSuffix(rest, "/activate")
		if err := a.store.ActivateScenario(name); err != nil {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scenario %q not found", name), nil)
			return
		}
		a.audit(r, "scenario.activated", name, fmt.Sprintf("Activated global scenario %q", name), nil)
		writeJSON(w, http.StatusOK, map[string]any{"active": name})
	case strings.HasSuffix(rest, "/export") && r.Method == http.MethodGet:
		name := strings.TrimSuffix(rest, "/export")
		a.handleExportScenario(w, r, name)
	default:
		name := rest
		switch r.Method {
		case http.MethodGet:
			sc, ok := a.store.GetScenario(name)
			if !ok {
				writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scenario %q not found", name), nil)
				return
			}
			writeJSON(w, http.StatusOK, sc)
		case http.MethodDelete:
			if err := a.store.DeleteRuntimeScenario(name); err != nil {
				if errors.Is(err, store.ErrConflict) {
					writeError(w, http.StatusConflict, "conflict", err.Error(), nil)
					return
				}
				writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scenario %q not found", name), nil)
				return
			}
			a.audit(r, "scenario.deleted", name, fmt.Sprintf("Deleted runtime scenario %q", name), nil)
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
	}
}

func (a *API) handleListScenarios(w http.ResponseWriter, _ *http.Request) {
	list, active := a.store.ListScenarios()
	items := make([]map[string]any, 0, len(list))
	for _, sc := range list {
		ids := make([]string, 0, len(sc.Routes))
		for _, rt := range sc.Routes {
			ids = append(ids, rt.ID)
		}
		items = append(items, map[string]any{
			"name":         sc.Name,
			"source":       sc.Source,
			"active":       sc.Name == active,
			"routes_count": len(sc.Routes),
			"route_ids":    ids,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active":    active,
		"scenarios": items,
	})
}

func (a *API) handleCreateScenario(w http.ResponseWriter, r *http.Request) {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "text/markdown") || strings.HasPrefix(ct, "text/plain") {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			writeError(w, http.StatusBadRequest, "validation_error", "query param 'name' is required when posting text/markdown", nil)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
			return
		}
		rt, err := parser.ParseMarkdown(raw, name)
		if err != nil {
			writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
			return
		}
		cfg := a.store.Config()
		var vr parser.ValidationResult
		parser.ValidateRoute(rt, &cfg, false, &vr)
		if vr.HasErrors() {
			writeError(w, http.StatusBadRequest, "validation_error", vr.Errors[0].Message, vr.Errors)
			return
		}
		sc, err := a.store.CreateRuntimeScenario(name, false, false, []*domain.Route{rt})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				writeError(w, http.StatusConflict, "conflict", err.Error(), nil)
				return
			}
			writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
			return
		}
		a.audit(r, "scenario.created", sc.Name,
			fmt.Sprintf("Created runtime scenario %q from Markdown (%d route)", sc.Name, len(sc.Routes)),
			map[string]any{"source": "markdown", "routes_count": len(sc.Routes)})
		writeJSON(w, http.StatusCreated, sc)
		return
	}

	var body struct {
		Name         string            `json:"name"`
		FromRuntime  bool              `json:"from_runtime"`
		ClearRuntime bool              `json:"clear_runtime"`
		Routes       []json.RawMessage `json:"routes"`
		Files        map[string]string `json:"files"`
		Markdown     string            `json:"markdown"`
	}
	if err := decodeJSON(r.Body, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "scenario name is required", nil)
		return
	}

	var explicit []*domain.Route
	if !body.FromRuntime {
		cfg := a.store.Config()
		for _, raw := range body.Routes {
			rt, err := decodeRouteJSON(raw, "")
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
				return
			}
			var vr parser.ValidationResult
			parser.ValidateRoute(rt, &cfg, false, &vr)
			if vr.HasErrors() {
				writeError(w, http.StatusBadRequest, "validation_error", vr.Errors[0].Message, vr.Errors)
				return
			}
			explicit = append(explicit, rt)
		}
		if len(body.Files) > 0 {
			fileNames := make([]string, 0, len(body.Files))
			for fname := range body.Files {
				fileNames = append(fileNames, fname)
			}
			sort.Strings(fileNames)
			for _, fname := range fileNames {
				rt, err := parser.ParseMarkdown([]byte(body.Files[fname]), strings.TrimSuffix(filepath.Base(fname), ".md"))
				if err != nil {
					writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("%s: %v", fname, err), nil)
					return
				}
				var vr parser.ValidationResult
				parser.ValidateRoute(rt, &cfg, false, &vr)
				if vr.HasErrors() {
					writeError(w, http.StatusBadRequest, "validation_error", vr.Errors[0].Message, vr.Errors)
					return
				}
				explicit = append(explicit, rt)
			}
		}
		if strings.TrimSpace(body.Markdown) != "" {
			rt, err := parser.ParseMarkdown([]byte(body.Markdown), body.Name)
			if err != nil {
				writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
				return
			}
			var vr parser.ValidationResult
			parser.ValidateRoute(rt, &cfg, false, &vr)
			if vr.HasErrors() {
				writeError(w, http.StatusBadRequest, "validation_error", vr.Errors[0].Message, vr.Errors)
				return
			}
			explicit = append(explicit, rt)
		}
	}

	sc, err := a.store.CreateRuntimeScenario(body.Name, body.FromRuntime, body.ClearRuntime, explicit)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "conflict", err.Error(), nil)
			return
		}
		writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
		return
	}
	a.audit(r, "scenario.created", sc.Name,
		fmt.Sprintf("Created runtime scenario %q (%d routes)", sc.Name, len(sc.Routes)),
		map[string]any{"from_runtime": body.FromRuntime, "routes_count": len(sc.Routes)})
	writeJSON(w, http.StatusCreated, sc)
}

const maxScenarioImportBytes = 20 * 1024 * 1024 // 20 MB

func (a *API) handleImportScenarios(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxScenarioImportBytes+1024*1024)
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	defaultName := strings.TrimSpace(r.URL.Query().Get("name"))
	activate := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("activate")), "true") || strings.TrimSpace(r.URL.Query().Get("activate")) == "1"

	// Map of scenarioName -> map[filename]markdownBytes
	grouped := map[string]map[string][]byte{}
	addFile := func(scName, fname string, raw []byte) {
		if grouped[scName] == nil {
			grouped[scName] = map[string][]byte{}
		}
		grouped[scName][fname] = raw
	}

	extractZIP := func(zipBytes []byte, fallbackName string) error {
		zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
		if err != nil {
			return fmt.Errorf("invalid zip archive: %w", err)
		}
		var totalRead int64
		foundMD := 0
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			clean := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
			base := filepath.Base(clean)
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || !strings.EqualFold(filepath.Ext(base), ".md") {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return fmt.Errorf("read zip entry %q: %w", clean, err)
			}
			data, err := io.ReadAll(io.LimitReader(rc, maxScenarioImportBytes-totalRead+1))
			_ = rc.Close()
			if err != nil {
				return fmt.Errorf("read zip entry %q: %w", clean, err)
			}
			totalRead += int64(len(data))
			if totalRead > maxScenarioImportBytes {
				return fmt.Errorf("zip archive exceeds maximum uncompressed size (%d bytes)", maxScenarioImportBytes)
			}
			scName := inferScenarioFromZipPath(clean, fallbackName)
			if scName == "" {
				return fmt.Errorf("cannot infer scenario name for %q: pass 'name' or structure archive as scenarios/<name>/*.md", clean)
			}
			addFile(scName, clean, data)
			foundMD++
		}
		if foundMD == 0 {
			return fmt.Errorf("zip archive contains no .md route files")
		}
		return nil
	}

	switch {
	case strings.HasPrefix(ct, "application/zip"):
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxScenarioImportBytes+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
			return
		}
		if len(raw) > maxScenarioImportBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "upload exceeds 20 MB limit", nil)
			return
		}
		if err := extractZIP(raw, defaultName); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
			return
		}
	case strings.HasPrefix(ct, "multipart/form-data"):
		if err := r.ParseMultipartForm(maxScenarioImportBytes); err != nil { // #nosec G120 -- r.Body is bounded via http.MaxBytesReader at handler entry
			writeError(w, http.StatusBadRequest, "invalid_payload", fmt.Sprintf("parse multipart form: %v", err), nil)
			return
		}
		if formName := strings.TrimSpace(r.FormValue("name")); formName != "" {
			defaultName = formName
		}
		if v := strings.TrimSpace(r.FormValue("activate")); v != "" {
			activate = strings.EqualFold(v, "true") || v == "1"
		}
		var fileHeaders []*multipart.FileHeader
		if r.MultipartForm != nil {
			for _, key := range []string{"files", "file"} {
				fileHeaders = append(fileHeaders, r.MultipartForm.File[key]...)
			}
		}
		if len(fileHeaders) == 0 {
			writeError(w, http.StatusBadRequest, "invalid_payload", "multipart upload must include at least one 'file' or 'files' field", nil)
			return
		}
		var totalUploaded int64
		for _, fh := range fileHeaders {
			rc, err := fh.Open()
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
				return
			}
			data, err := io.ReadAll(io.LimitReader(rc, maxScenarioImportBytes-totalUploaded+1))
			_ = rc.Close()
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
				return
			}
			totalUploaded += int64(len(data))
			if totalUploaded > maxScenarioImportBytes {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "upload exceeds 20 MB limit", nil)
				return
			}
			ext := strings.ToLower(filepath.Ext(fh.Filename))
			switch ext {
			case ".zip":
				fallback := defaultName
				if fallback == "" {
					fallback = strings.TrimSuffix(filepath.Base(fh.Filename), filepath.Ext(fh.Filename))
				}
				if err := extractZIP(data, fallback); err != nil {
					writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
					return
				}
			case ".md":
				scName := defaultName
				if scName == "" {
					scName = strings.TrimSuffix(filepath.Base(fh.Filename), filepath.Ext(fh.Filename))
				}
				addFile(scName, fh.Filename, data)
			default:
				writeError(w, http.StatusBadRequest, "invalid_payload", fmt.Sprintf("unsupported file %q (only .md and .zip are supported)", fh.Filename), nil)
				return
			}
		}
	default:
		writeError(w, http.StatusBadRequest, "invalid_payload", "Content-Type must be multipart/form-data or application/zip", nil)
		return
	}

	// Parse and validate every route across all scenarios atomically before mutating store.
	cfg := a.store.Config()
	scNames := make([]string, 0, len(grouped))
	for scName := range grouped {
		scNames = append(scNames, scName)
	}
	sort.Strings(scNames)

	parsedScenarios := make(map[string][]*domain.Route, len(scNames))
	for _, scName := range scNames {
		if scName == "" || strings.ContainsAny(scName, "/\\ ") {
			writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("invalid scenario name %q", scName), nil)
			return
		}
		// Reject disk scenario collisions up front for atomicity.
		if existing, ok := a.store.GetScenario(scName); ok && existing.Source == "disk" {
			writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("disk scenario %q already exists; choose a different runtime scenario name", scName), nil)
			return
		}
		filesMap := grouped[scName]
		fnames := make([]string, 0, len(filesMap))
		for f := range filesMap {
			fnames = append(fnames, f)
		}
		sort.Strings(fnames)

		seenIDs := map[string]bool{}
		var routes []*domain.Route
		for _, fname := range fnames {
			defaultID := strings.TrimSuffix(filepath.Base(fname), filepath.Ext(fname))
			rt, err := parser.ParseMarkdown(filesMap[fname], defaultID)
			if err != nil {
				writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("scenario %q (%s): %v", scName, fname, err), nil)
				return
			}
			if seenIDs[rt.ID] {
				writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("scenario %q has duplicate route id %q", scName, rt.ID), nil)
				return
			}
			seenIDs[rt.ID] = true
			var vr parser.ValidationResult
			parser.ValidateRoute(rt, &cfg, false, &vr)
			if vr.HasErrors() {
				writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("scenario %q (%s): %s", scName, fname, vr.Errors[0].Message), vr.Errors)
				return
			}
			routes = append(routes, rt)
		}
		parsedScenarios[scName] = routes
	}

	importedSummaries := make([]map[string]any, 0, len(scNames))
	for _, scName := range scNames {
		sc, err := a.store.CreateRuntimeScenario(scName, false, false, parsedScenarios[scName])
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				writeError(w, http.StatusConflict, "conflict", err.Error(), nil)
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
			return
		}
		routeIDs := make([]string, 0, len(sc.Routes))
		for _, rt := range sc.Routes {
			routeIDs = append(routeIDs, rt.ID)
		}
		importedSummaries = append(importedSummaries, map[string]any{
			"name":         sc.Name,
			"source":       sc.Source,
			"routes_count": len(sc.Routes),
			"route_ids":    routeIDs,
		})
		a.audit(r, "scenario.imported", sc.Name,
			fmt.Sprintf("Imported runtime scenario %q (%d route(s))", sc.Name, len(sc.Routes)),
			map[string]any{"routes_count": len(sc.Routes), "route_ids": routeIDs})
	}

	activeScenario := a.store.ActiveScenario()
	if activate && len(scNames) == 1 {
		if err := a.store.ActivateScenario(scNames[0]); err == nil {
			activeScenario = scNames[0]
			a.audit(r, "scenario.activated", scNames[0], fmt.Sprintf("Activated imported scenario %q", scNames[0]), nil)
		}
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"imported": importedSummaries,
		"active":   activeScenario,
	})
}

func inferScenarioFromZipPath(cleanPath, fallbackName string) string {
	parts := strings.Split(strings.Trim(cleanPath, "/"), "/")
	// Expected export layout: scenarios/<scenario-name>/<file>.md
	if len(parts) >= 3 && strings.EqualFold(parts[0], "scenarios") {
		return parts[1]
	}
	// If archive has a single top-level folder <scenario-name>/<file>.md and no explicit override:
	if fallbackName == "" && len(parts) >= 2 && !strings.EqualFold(parts[0], "default") {
		return parts[0]
	}
	return fallbackName
}

// --- Events & SSE ---

func (a *API) dispatchEvents(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/events" {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			limit, _ := strconv.Atoi(q.Get("limit"))
			events, total := a.ins.ListEvents(inspector.EventFilter{
				Type:    q.Get("type"),
				Method:  q.Get("method"),
				Path:    q.Get("path"),
				Layer:   q.Get("layer"),
				Mode:    q.Get("mode"),
				RouteID: q.Get("route_id"),
				TraceID: q.Get("trace_id"),
				Status:  q.Get("status"),
				Limit:   limit,
			})
			writeJSON(w, http.StatusOK, map[string]any{"total": total, "events": events})
		case http.MethodDelete:
			a.ins.Clear()
			a.audit(r, "events.cleared", "inspector", "Cleared in-memory inspector events", nil)
			writeJSON(w, http.StatusOK, map[string]any{"cleared": true})
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
		return
	}

	if path == "/events/stream" && r.Method == http.MethodGet {
		a.handleEventsStream(w, r)
		return
	}

	rest := strings.TrimPrefix(path, "/events/")
	if strings.HasSuffix(rest, "/promote") && r.Method == http.MethodPost {
		eventID := strings.TrimSuffix(rest, "/promote")
		a.handlePromoteEvent(w, r, eventID)
		return
	}
	if r.Method == http.MethodGet {
		ev, ok := a.ins.GetEvent(rest)
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("event %q not found", rest), nil)
			return
		}
		writeJSON(w, http.StatusOK, ev)
		return
	}
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
}

func (a *API) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "streaming not supported", nil)
		return
	}

	var types []string
	if rawTypes := strings.TrimSpace(r.URL.Query().Get("types")); rawTypes != "" {
		types = strings.Split(rawTypes, ",")
	}
	ch, unsub := a.ins.Subscribe(types)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "event: ping\ndata: {\"ok\":true}\n\n")
	flusher.Flush()

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.shutdownCtx.Done():
			return
		case <-pingTicker.C:
			_, _ = fmt.Fprintf(w, "event: ping\ndata: {\"ts\":%d}\n\n", time.Now().UTC().Unix())
			flusher.Flush()
		case msg, open := <-ch:
			if !open {
				return
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", msg.Event, msg.Data)
			flusher.Flush()
		}
	}
}

var strippedPromoteHeaders = map[string]bool{
	"content-length":    true,
	"date":              true,
	"transfer-encoding": true,
	"connection":        true,
	"keep-alive":        true,
	"server":            true,
}

func (a *API) handlePromoteEvent(w http.ResponseWriter, r *http.Request, eventID string) {
	ev, ok := a.ins.GetEvent(eventID)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("event %q not found", eventID), nil)
		return
	}

	var opts struct {
		ID   string   `json:"id"`
		Name string   `json:"name"`
		Path string   `json:"path"`
		Tags []string `json:"tags"`
	}
	_ = decodeJSONOptional(r.Body, &opts)

	routePath := opts.Path
	if routePath == "" {
		routePath = ev.Request.Path
	}
	routeID := strings.TrimSpace(opts.ID)
	if routeID == "" {
		clean := strings.Trim(strings.ReplaceAll(strings.ToLower(routePath), "/", "-"), "-")
		clean = strings.ReplaceAll(clean, ":", "")
		if clean == "" {
			clean = "root"
		}
		routeID = fmt.Sprintf("rec-%s-%s", strings.ToLower(ev.Request.Method), clean)
	}
	routeName := strings.TrimSpace(opts.Name)
	if routeName == "" {
		routeName = fmt.Sprintf("Recorded %s %s", ev.Request.Method, routePath)
	}

	headers := map[string]string{}
	bodyType := "text"
	for k, v := range ev.Response.Headers {
		lk := strings.ToLower(k)
		if strippedPromoteHeaders[lk] || strings.HasPrefix(lk, "x-mockway-") {
			continue
		}
		headers[lk] = v
		if lk == "content-type" {
			lv := strings.ToLower(v)
			switch {
			case strings.Contains(lv, "json"):
				bodyType = "json"
			case strings.Contains(lv, "xml"):
				bodyType = "xml"
			case strings.Contains(lv, "html"):
				bodyType = "html"
			}
		}
	}

	rt := &domain.Route{
		ID:   routeID,
		Name: routeName,
		Mode: domain.ModeMock,
		Tags: opts.Tags,
		Match: domain.MatchConfig{
			Method: ev.Request.Method,
			Path:   routePath,
		},
		Response: domain.ResponseSpec{
			Status:   ev.Response.Status,
			Headers:  headers,
			BodyType: bodyType,
			Body:     ev.Response.Body,
		},
	}

	cfg := a.store.Config()
	var vr parser.ValidationResult
	parser.ValidateRoute(rt, &cfg, false, &vr)
	if vr.HasErrors() {
		writeError(w, http.StatusBadRequest, "validation_error", vr.Errors[0].Message, vr.Errors)
		return
	}

	stored, _, err := a.store.UpsertRuntimeRoute(rt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
		return
	}

	a.audit(r, "route.promoted", stored.ID,
		fmt.Sprintf("Promoted event %s (%s %s) to runtime mock %q", eventID, ev.Request.Method, routePath, stored.ID),
		map[string]any{"event_id": eventID})

	md, _ := parser.SerializeMarkdown(stored)
	writeJSON(w, http.StatusCreated, map[string]any{"route": stored, "markdown": md})
}

// --- Chains ---

func (a *API) dispatchChains(w http.ResponseWriter, r *http.Request, path string) {
	rest := strings.TrimPrefix(path, "/chains/")
	if rest == "wait" && r.Method == http.MethodPost {
		a.handleChainsWait(w, r)
		return
	}
	if strings.HasSuffix(rest, "/replay") && r.Method == http.MethodPost {
		runID := strings.TrimSuffix(rest, "/replay")
		oldRun, ok := a.ins.GetChainRun(runID)
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("chain run %q not found", runID), nil)
			return
		}
		rt, _, ok := a.store.GetRoute(oldRun.RouteID)
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("route %q not found", oldRun.RouteID), nil)
			return
		}

		var body struct {
			FromStep      string `json:"from_step"`
			FromStepIndex int    `json:"from_step_index"`
			SkipDelay     bool   `json:"skip_delay"`
		}
		if err := decodeJSONOptional(r.Body, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
			return
		}

		newRun, err := a.chain.DispatchReplay(r.Context(), oldRun, rt, chain.ReplayOptions{
			FromStep:      body.FromStep,
			FromStepIndex: body.FromStepIndex,
			SkipDelay:     body.SkipDelay,
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, "validation_error", err.Error(), nil)
			return
		}

		summary := fmt.Sprintf("Replayed chain %s for route %q", oldRun.ID, rt.ID)
		if newRun.ReplayedFromStep != "" {
			summary = fmt.Sprintf("Partially replayed chain %s from step %q for route %q", oldRun.ID, newRun.ReplayedFromStep, rt.ID)
		}
		auditDetails := map[string]any{
			"replayed_from": oldRun.ID,
			"route_id":      rt.ID,
		}
		if newRun.ReplayedFromStep != "" {
			auditDetails["replayed_from_step"] = newRun.ReplayedFromStep
		}
		if body.SkipDelay {
			auditDetails["skip_delay"] = true
		}
		a.audit(r, "chain.replayed", newRun.ID, summary, auditDetails)

		resp := map[string]any{
			"chain_run_id":  newRun.ID,
			"replayed_from": oldRun.ID,
			"route_id":      rt.ID,
			"status":        newRun.Status,
		}
		if newRun.ReplayedFromStep != "" {
			resp["replayed_from_step"] = newRun.ReplayedFromStep
		}
		writeJSON(w, http.StatusAccepted, resp)
		return
	}
	if r.Method == http.MethodGet {
		run, ok := a.ins.GetChainRun(rest)
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("chain run %q not found", rest), nil)
			return
		}
		writeJSON(w, http.StatusOK, run)
		return
	}
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
}

func (a *API) handleChainsWait(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Timeout string `json:"timeout"`
		ChainID string `json:"chain_id"`
		EventID string `json:"event_id"`
	}
	if err := decodeJSONOptional(r.Body, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}

	q := r.URL.Query()
	timeoutRaw := strings.TrimSpace(body.Timeout)
	if v := strings.TrimSpace(q.Get("timeout")); v != "" {
		timeoutRaw = v
	}
	chainID := strings.TrimSpace(body.ChainID)
	if v := strings.TrimSpace(q.Get("chain_id")); v != "" {
		chainID = v
	}
	eventID := strings.TrimSpace(body.EventID)
	if v := strings.TrimSpace(q.Get("event_id")); v != "" {
		eventID = v
	}

	if chainID != "" && eventID != "" {
		writeError(w, http.StatusBadRequest, "validation_error", "chain_id and event_id are mutually exclusive", nil)
		return
	}

	timeout := 10 * time.Second
	if timeoutRaw != "" {
		d, err := time.ParseDuration(timeoutRaw)
		if err != nil || d <= 0 || d > 5*time.Minute {
			writeError(w, http.StatusBadRequest, "validation_error", "timeout must be a valid positive duration <= 5m", nil)
			return
		}
		timeout = d
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	var drained bool
	switch {
	case chainID != "":
		drained = a.chain.WaitRun(ctx, chainID)
	case eventID != "":
		drained = a.chain.WaitEvent(ctx, eventID)
	default:
		drained = a.chain.WaitIdle(ctx)
	}

	resp := map[string]any{
		"drained":       drained,
		"active_chains": a.chain.ActiveCount(),
		"elapsed_ms":    time.Since(start).Milliseconds(),
	}
	if !drained {
		writeJSON(w, http.StatusRequestTimeout, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Helpers ---

func (a *API) audit(r *http.Request, action, targetID, summary string, details map[string]any) {
	ctx := context.Background()
	actor := "system"
	if r != nil {
		ctx = r.Context()
		actor = strings.TrimSpace(r.Header.Get("X-Actor"))
		if actor == "" {
			actor = r.RemoteAddr
		}
	}
	traceID, spanID := telemetry.TraceIDs(ctx)
	ev := &domain.AuditEvent{
		ID:        domain.NewID("aud"),
		Type:      "audit",
		Timestamp: time.Now().UTC(),
		TraceID:   traceID,
		SpanID:    spanID,
		Action:    action,
		TargetID:  targetID,
		Actor:     actor,
		Summary:   summary,
		Details:   details,
	}
	if a.ins != nil {
		a.ins.RecordAudit(ev)
	}
	if a.log != nil {
		a.log.LogAudit(ctx, ev)
	}
}

func parseRoutePayload(r *http.Request, forcedID string) (*domain.Route, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/markdown") || strings.HasPrefix(strings.TrimSpace(string(raw)), "---") {
		defaultID := forcedID
		if defaultID == "" {
			defaultID = domain.NewID("rt")
		}
		rt, err := parser.ParseMarkdown(raw, defaultID)
		if err != nil {
			return nil, err
		}
		if forcedID != "" {
			rt.ID = forcedID
		}
		return rt, nil
	}
	return decodeRouteJSON(raw, forcedID)
}

func decodeRouteJSON(raw []byte, forcedID string) (*domain.Route, error) {
	// Support ergonomic JSON where response.body or chain[].body may be an object/array OR string.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	var rt domain.Route
	// Normalize body fields before unmarshaling into domain.Route
	if respRaw, ok := envelope["response"]; ok {
		normalized, err := normalizeBodyField(respRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid response: %w", err)
		}
		envelope["response"] = normalized
	}
	if chainRaw, ok := envelope["chain"]; ok {
		var steps []json.RawMessage
		if err := json.Unmarshal(chainRaw, &steps); err == nil {
			for i, st := range steps {
				if norm, err := normalizeBodyField(st); err == nil {
					steps[i] = norm
				}
			}
			if b, err := json.Marshal(steps); err == nil {
				envelope["chain"] = b
			}
		}
	}

	rebuilt, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rebuilt, &rt); err != nil {
		return nil, err
	}

	if forcedID != "" {
		rt.ID = forcedID
	}
	if rt.ID == "" {
		rt.ID = domain.NewID("rt")
	}
	if rt.Name == "" {
		rt.Name = rt.ID
	}
	if rt.Mode == "" {
		rt.Mode = domain.ModeMock
	}
	rt.Match.Method = strings.ToUpper(strings.TrimSpace(rt.Match.Method))
	rt.Match.Path = strings.TrimSpace(rt.Match.Path)
	if rt.Response.Status == 0 {
		rt.Response.Status = http.StatusOK
	}
	for i := range rt.Chain {
		rt.Chain[i].Method = strings.ToUpper(strings.TrimSpace(rt.Chain[i].Method))
	}
	return &rt, nil
}

func normalizeBodyField(raw json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw, err
	}
	bodyRaw, ok := m["body"]
	if !ok || len(bodyRaw) == 0 {
		return raw, nil
	}
	trimmed := strings.TrimSpace(string(bodyRaw))
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		// Pretty-compact object/array into string and default body_type to json
		strBytes, err := json.Marshal(trimmed)
		if err != nil {
			return raw, err
		}
		m["body"] = strBytes
		if _, hasType := m["body_type"]; !hasType {
			m["body_type"] = json.RawMessage(`"json"`)
		}
		return json.Marshal(m)
	}
	return raw, nil
}

func (a *API) handleExportOpenAPI(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "yaml"
	}
	if format != "yaml" && format != "json" {
		writeError(w, http.StatusBadRequest, "invalid_query", "format must be 'yaml' or 'json'", nil)
		return
	}
	includeScenarios := true
	if raw := strings.TrimSpace(q.Get("include_scenarios")); raw != "" {
		includeScenarios = !strings.EqualFold(raw, "false") && raw != "0"
	}
	scenario := strings.TrimSpace(q.Get("scenario"))
	title := strings.TrimSpace(q.Get("title"))
	if title == "" {
		title = "Mockway API"
	}

	routes, _ := a.store.ListEffectiveRoutes(store.EffectiveRouteFilter{})
	scList, _ := a.store.ListScenarios()
	scMap := make(map[string]*domain.Scenario, len(scList))
	for _, sc := range scList {
		scMap[sc.Name] = sc
	}

	data, _, err := openapi.ExportOpenAPIFromRoutes(routes, scMap, openapi.ExportOptions{
		Title:            title,
		Version:          Version,
		Format:           format,
		IncludeScenarios: includeScenarios,
		Scenario:         scenario,
	})
	if err != nil {
		if scenario != "" && strings.Contains(err.Error(), "not found") {
			writeError(w, http.StatusNotFound, "not_found", err.Error(), nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "export_error", err.Error(), nil)
		return
	}

	if format == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (a *API) handleExportHurl(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	routeID := strings.TrimSpace(q.Get("route"))
	baseURL := strings.TrimSpace(q.Get("base_url"))
	if baseURL == "" {
		baseURL = "{{base_url}}"
	}
	scenario := strings.TrimSpace(q.Get("scenario"))
	includeChains := true
	if raw := strings.TrimSpace(q.Get("include_chains")); raw != "" {
		includeChains = !strings.EqualFold(raw, "false") && raw != "0"
	}

	var routes []*domain.Route
	if scenario != "" {
		sc, ok := a.store.GetScenario(scenario)
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scenario %q not found", scenario), nil)
			return
		}
		routes = sc.Routes
	} else {
		routes, _ = a.store.ListEffectiveRoutes(store.EffectiveRouteFilter{})
	}

	data, _, err := hurl.ExportHurl(routes, hurl.ExportOptions{
		BaseURL:       baseURL,
		RouteID:       routeID,
		Scenario:      scenario,
		IncludeChains: includeChains,
	})
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			writeError(w, http.StatusNotFound, "not_found", err.Error(), nil)
			return
		}
		writeError(w, http.StatusBadRequest, "export_error", err.Error(), nil)
		return
	}

	filename := "mockway.hurl"
	if routeID != "" {
		filename = strings.ReplaceAll(routeID, "/", "-") + ".hurl"
	} else if scenario != "" {
		filename = scenario + ".hurl"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data) // #nosec G705 -- served as text/plain attachment with nosniff
}

func routeSummary(rt *domain.Route) map[string]any {
	hasReq := rt.Request != nil && !rt.Request.IsEmpty()
	validateMode := ""
	if hasReq {
		validateMode = rt.Request.EffectiveValidate()
	}
	return map[string]any{
		"id":                   rt.ID,
		"name":                 rt.Name,
		"layer":                rt.Layer,
		"scenario":             rt.Scenario,
		"mode":                 rt.Mode,
		"priority":             rt.Priority,
		"tags":                 rt.Tags,
		"match":                rt.Match,
		"response_status":      rt.Response.Status,
		"response_delay":       rt.Response.Delay,
		"has_request_contract": hasReq,
		"validate_mode":        validateMode,
		"has_stream":           rt.Stream != nil && !rt.Stream.IsEmpty(),
		"has_chain":            len(rt.Chain) > 0,
		"chain_steps":          len(rt.Chain),
		"has_proxy":            rt.Proxy != nil && rt.Proxy.Target != "",
		"times":                rt.Times,
		"remaining_times":      rt.RemainingTimes,
		"ttl":                  rt.TTL,
		"expires_at":           rt.ExpiresAt,
		"source_file":          rt.SourceFile,
	}
}

func decodeJSON(r io.Reader, dst any) error {
	if r == nil {
		return fmt.Errorf("empty request body")
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("empty request body")
	}
	return json.Unmarshal(raw, dst)
}

func decodeJSONOptional(r io.Reader, dst any) error {
	if r == nil {
		return nil
	}
	raw, err := io.ReadAll(r)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code, msg string, details any) {
	errObj := map[string]any{
		"code":    code,
		"message": msg,
	}
	if details != nil {
		errObj["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": errObj})
}

// --- Auth & Scenario Bundle Export ---

func (a *API) isAuthorized(r *http.Request, allowQueryToken bool) bool {
	if a.adminToken == "" {
		return true
	}
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); authz != "" {
		if len(authz) > 7 && strings.EqualFold(authz[:7], "bearer ") {
			if constantTimeEqual(strings.TrimSpace(authz[7:]), a.adminToken) {
				return true
			}
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("X-Admin-Token")); tok != "" {
		if constantTimeEqual(tok, a.adminToken) {
			return true
		}
	}
	if c, err := r.Cookie(adminCookieName); err == nil && c.Value != "" {
		if constantTimeEqual(c.Value, a.adminToken) {
			return true
		}
	}
	if allowQueryToken {
		if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
			if constantTimeEqual(qTok, a.adminToken) {
				return true
			}
		}
	}
	return false
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (a *API) adminCookiePath() string {
	if a.prefix == "" {
		return "/"
	}
	return a.prefix
}

func (a *API) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if a.adminToken == "" {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "auth_enabled": false})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r.Body, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload", err.Error(), nil)
		return
	}
	if !constantTimeEqual(strings.TrimSpace(body.Token), a.adminToken) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid admin token", nil)
		return
	}
	// #nosec G124 -- Secure is set dynamically for HTTPS; mockway also serves local HTTP dev sessions
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    a.adminToken,
		Path:     a.adminCookiePath(),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "auth_enabled": true})
}

func (a *API) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// #nosec G124 -- Secure is set dynamically for HTTPS; mockway also serves local HTTP dev sessions
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     a.adminCookiePath(),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false, "auth_enabled": a.adminToken != ""})
}

func (a *API) handleExportScenario(w http.ResponseWriter, r *http.Request, name string) {
	sc, ok := a.store.GetScenario(name)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scenario %q not found", name), nil)
		return
	}

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	accept := strings.ToLower(r.Header.Get("Accept"))
	wantZip := format == "zip" || (format == "" && strings.Contains(accept, "application/zip"))

	if format != "" && format != "json" && format != "zip" {
		writeError(w, http.StatusBadRequest, "validation_error", "unsupported export format (expected json or zip)", nil)
		return
	}

	type exportedFile struct {
		relPath string
		content string
		modTime time.Time
	}

	used := map[string]int{}
	entries := make([]exportedFile, 0, len(sc.Routes))
	for _, rt := range sc.Routes {
		md, err := parser.SerializeMarkdown(rt)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
			return
		}
		rel := scenarioRouteRelPath(sc.Name, rt)
		rel = deduplicateRelPath(rel, used)
		mt := rt.UpdatedAt
		if mt.IsZero() {
			mt = time.Now().UTC()
		}
		entries = append(entries, exportedFile{relPath: rel, content: md, modTime: mt})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].relPath < entries[j].relPath
	})

	if !wantZip {
		files := make(map[string]string, len(entries))
		for _, e := range entries {
			files[e.relPath] = e.content
		}
		writeJSON(w, http.StatusOK, map[string]any{"scenario": sc.Name, "files": files})
		return
	}

	safeScenario := sanitizePathSegment(sc.Name)
	if safeScenario == "" {
		safeScenario = "scenario"
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:     "scenarios/" + safeScenario + "/" + e.relPath,
			Method:   zip.Deflate,
			Modified: e.modTime.UTC(),
		}
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
			return
		}
		if _, err := fw.Write([]byte(e.content)); err != nil {
			_ = zw.Close()
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
			return
		}
	}
	if err := zw.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.zip"`, safeScenario))
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func scenarioRouteRelPath(scenarioName string, rt *domain.Route) string {
	// If this route originated from scenarios/<scenarioName>/..., preserve its clean relative subpath.
	if sf := filepath.ToSlash(strings.TrimSpace(rt.SourceFile)); sf != "" {
		prefix := "scenarios/" + scenarioName + "/"
		if strings.HasPrefix(sf, prefix) {
			trimmed := strings.TrimPrefix(sf, prefix)
			if clean := sanitizeRelPath(trimmed); clean != "" {
				return clean
			}
		}
	}
	base := sanitizePathSegment(strings.ReplaceAll(rt.ID, "/", "-"))
	if base == "" {
		base = "route"
	}
	return base + ".md"
}

func sanitizeRelPath(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		seg := sanitizePathSegment(part)
		if seg == "" {
			continue
		}
		clean = append(clean, seg)
	}
	if len(clean) == 0 {
		return ""
	}
	out := strings.Join(clean, "/")
	if !strings.HasSuffix(strings.ToLower(out), ".md") {
		out += ".md"
	}
	return out
}

func sanitizePathSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}

func deduplicateRelPath(rel string, used map[string]int) string {
	if used[rel] == 0 {
		used[rel] = 1
		return rel
	}
	ext := filepath.Ext(rel)
	base := strings.TrimSuffix(rel, ext)
	for n := used[rel] + 1; ; n++ {
		cand := fmt.Sprintf("%s-%d%s", base, n, ext)
		if used[cand] == 0 {
			used[rel] = n
			used[cand] = 1
			return cand
		}
	}
}
