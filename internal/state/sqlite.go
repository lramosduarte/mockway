package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lramosduarte/mockway/internal/domain"
	"github.com/lramosduarte/mockway/internal/store"
)

const schemaVersion = 1

// SQLiteBackend implements store.StateBackend using pure-Go modernc.org/sqlite (CGO_ENABLED=0).
type SQLiteBackend struct {
	db   *sql.DB
	path string
}

// OpenSQLite opens (creating parent directories if needed) and migrates a SQLite state database.
func OpenSQLite(path string) (*SQLiteBackend, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("sqlite state db path cannot be empty")
	}
	if trimmed != ":memory:" && !strings.HasPrefix(trimmed, "file:") {
		if dir := filepath.Dir(trimmed); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create state-db directory %q: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", trimmed)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", trimmed, err)
	}
	// Single connection eliminates SQLITE_BUSY contention inside the process while WAL keeps readers fast.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply sqlite pragma %q: %w", p, err)
		}
	}

	if err := migrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &SQLiteBackend{db: db, path: trimmed}, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	var userVer int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&userVer); err != nil {
		return fmt.Errorf("read sqlite user_version: %w", err)
	}
	if userVer >= schemaVersion {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS runtime_routes (
			id TEXT PRIMARY KEY,
			rev INTEGER NOT NULL,
			route_json TEXT NOT NULL,
			times INTEGER NOT NULL,
			remaining_times INTEGER NOT NULL,
			expires_at TEXT,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS runtime_scenarios (
			name TEXT PRIMARY KEY,
			routes_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS app_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		fmt.Sprintf("PRAGMA user_version = %d;", schemaVersion),
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate sqlite schema: %w", err)
		}
	}
	return tx.Commit()
}

// Path returns the configured database path.
func (b *SQLiteBackend) Path() string {
	return b.path
}

// Load restores all persisted runtime routes, runtime scenarios, and global app state.
func (b *SQLiteBackend) Load(ctx context.Context) (store.PersistedState, error) {
	var out store.PersistedState

	// 1. Runtime routes
	rows, err := b.db.QueryContext(ctx, `SELECT id, rev, route_json, times, remaining_times, expires_at FROM runtime_routes ORDER BY id`)
	if err != nil {
		return out, fmt.Errorf("load runtime_routes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id             string
			rev            int64
			routeJSON      string
			times          int
			remainingTimes int
			expiresAt      sql.NullString
		)
		if err := rows.Scan(&id, &rev, &routeJSON, &times, &remainingTimes, &expiresAt); err != nil {
			return out, fmt.Errorf("scan runtime_routes: %w", err)
		}
		var rt domain.Route
		if err := json.Unmarshal([]byte(routeJSON), &rt); err != nil {
			return out, fmt.Errorf("unmarshal runtime route %q: %w", id, err)
		}
		rt.Times = times
		rt.RemainingTimes = remainingTimes
		var expPtr *time.Time
		if expiresAt.Valid && strings.TrimSpace(expiresAt.String) != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, expiresAt.String); err == nil {
				expPtr = &parsed
				rt.ExpiresAt = &parsed
			}
		} else {
			rt.ExpiresAt = nil
		}
		out.RuntimeRoutes = append(out.RuntimeRoutes, store.PersistedRuntimeRoute{
			Route:          &rt,
			Rev:            uint64(rev),
			RemainingTimes: remainingTimes,
			ExpiresAt:      expPtr,
		})
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// 2. Runtime scenarios
	scRows, err := b.db.QueryContext(ctx, `SELECT name, routes_json FROM runtime_scenarios ORDER BY name`)
	if err != nil {
		return out, fmt.Errorf("load runtime_scenarios: %w", err)
	}
	defer scRows.Close()

	for scRows.Next() {
		var name, routesJSON string
		if err := scRows.Scan(&name, &routesJSON); err != nil {
			return out, fmt.Errorf("scan runtime_scenarios: %w", err)
		}
		var routes []*domain.Route
		if err := json.Unmarshal([]byte(routesJSON), &routes); err != nil {
			return out, fmt.Errorf("unmarshal runtime scenario %q: %w", name, err)
		}
		out.RuntimeScenarios = append(out.RuntimeScenarios, &domain.Scenario{
			Name:   name,
			Source: "runtime",
			Routes: routes,
		})
	}
	if err := scRows.Err(); err != nil {
		return out, err
	}

	// 3. Global app_state
	stRows, err := b.db.QueryContext(ctx, `SELECT key, value FROM app_state`)
	if err != nil {
		return out, fmt.Errorf("load app_state: %w", err)
	}
	defer stRows.Close()

	for stRows.Next() {
		var k, v string
		if err := stRows.Scan(&k, &v); err != nil {
			return out, fmt.Errorf("scan app_state: %w", err)
		}
		switch k {
		case "active_scenario":
			out.ActiveScenario = v
		case "fallback_proxy":
			if strings.TrimSpace(v) != "" {
				var pc domain.ProxyConfig
				if err := json.Unmarshal([]byte(v), &pc); err == nil {
					out.FallbackProxy = &pc
				}
			}
		}
	}
	return out, stRows.Err()
}

// UpsertRuntimeRoute persists a runtime route and its revision.
func (b *SQLiteBackend) UpsertRuntimeRoute(ctx context.Context, r *domain.Route, rev uint64) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var exp sql.NullString
	if r.ExpiresAt != nil {
		exp = sql.NullString{String: r.ExpiresAt.UTC().Format(time.RFC3339Nano), Valid: true}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = b.db.ExecContext(ctx, `
		INSERT INTO runtime_routes (id, rev, route_json, times, remaining_times, expires_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			rev = excluded.rev,
			route_json = excluded.route_json,
			times = excluded.times,
			remaining_times = excluded.remaining_times,
			expires_at = excluded.expires_at,
			updated_at = excluded.updated_at
		WHERE excluded.rev >= runtime_routes.rev
	`, r.ID, int64(rev), string(raw), r.Times, r.RemainingTimes, exp, now)
	return err
}

// UpdateRuntimeRouteTimes updates remaining_times (or deletes the row when exhausted) only if rev matches.
func (b *SQLiteBackend) UpdateRuntimeRouteTimes(ctx context.Context, id string, remaining int, rev uint64) error {
	if remaining <= 0 {
		_, err := b.db.ExecContext(ctx, `DELETE FROM runtime_routes WHERE id = ? AND rev = ?`, id, int64(rev))
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := b.db.ExecContext(ctx, `UPDATE runtime_routes SET remaining_times = ?, updated_at = ? WHERE id = ? AND rev = ?`, remaining, now, id, int64(rev))
	return err
}

// DeleteRuntimeRoute unconditionally deletes a runtime route by id.
func (b *SQLiteBackend) DeleteRuntimeRoute(ctx context.Context, id string) error {
	_, err := b.db.ExecContext(ctx, `DELETE FROM runtime_routes WHERE id = ?`, id)
	return err
}

// DeleteRuntimeRoutesByRev deletes expired routes only when their stored rev still matches.
func (b *SQLiteBackend) DeleteRuntimeRoutesByRev(ctx context.Context, items []store.RouteRevRef) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM runtime_routes WHERE id = ? AND rev = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, it := range items {
		if _, err := stmt.ExecContext(ctx, it.ID, int64(it.Rev)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ResetRuntime clears runtime routes and optionally runtime scenarios / active scenario atomically.
func (b *SQLiteBackend) ResetRuntime(ctx context.Context, deactivateScenario, includeRuntimeScenarios bool) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_routes`); err != nil {
		return err
	}
	if includeRuntimeScenarios {
		if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_scenarios`); err != nil {
			return err
		}
	}
	if deactivateScenario {
		if _, err := tx.ExecContext(ctx, `DELETE FROM app_state WHERE key = 'active_scenario'`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpsertRuntimeScenario persists a runtime scenario.
func (b *SQLiteBackend) UpsertRuntimeScenario(ctx context.Context, sc *domain.Scenario) error {
	raw, err := json.Marshal(sc.Routes)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = b.db.ExecContext(ctx, `
		INSERT INTO runtime_scenarios (name, routes_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			routes_json = excluded.routes_json,
			updated_at = excluded.updated_at
	`, sc.Name, string(raw), now)
	return err
}

// DeleteRuntimeScenario removes a runtime scenario by name.
func (b *SQLiteBackend) DeleteRuntimeScenario(ctx context.Context, name string) error {
	_, err := b.db.ExecContext(ctx, `DELETE FROM runtime_scenarios WHERE name = ?`, name)
	return err
}

// SetActiveScenario persists or clears the active scenario name.
func (b *SQLiteBackend) SetActiveScenario(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		_, err := b.db.ExecContext(ctx, `DELETE FROM app_state WHERE key = 'active_scenario'`)
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := b.db.ExecContext(ctx, `
		INSERT INTO app_state (key, value, updated_at)
		VALUES ('active_scenario', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, name, now)
	return err
}

// SetFallbackProxy persists or clears the runtime fallback proxy override.
func (b *SQLiteBackend) SetFallbackProxy(ctx context.Context, p *domain.ProxyConfig) error {
	if p == nil {
		_, err := b.db.ExecContext(ctx, `DELETE FROM app_state WHERE key = 'fallback_proxy'`)
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = b.db.ExecContext(ctx, `
		INSERT INTO app_state (key, value, updated_at)
		VALUES ('fallback_proxy', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, string(raw), now)
	return err
}

// Close closes the SQLite database connection cleanly.
func (b *SQLiteBackend) Close() error {
	if b == nil || b.db == nil {
		return nil
	}
	return b.db.Close()
}
