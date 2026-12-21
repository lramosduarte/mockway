package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartInstancePortZeroNoUINoAdminAddrFileAndProbes(t *testing.T) {
	tmp := t.TempDir()
	routeFile := filepath.Join(tmp, "ping.md")
	if err := os.WriteFile(routeFile, []byte("---\nid: ping\nmatch:\n  method: GET\n  path: /v1/ping\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"ok\":true}\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scFile := filepath.Join(tmp, "outage.md")
	if err := os.WriteFile(scFile, []byte("---\nid: ping\nmatch:\n  method: GET\n  path: /v1/ping\n---\n## Response\n```yaml\nstatus: 503\n```\n```json\n{\"error\":\"outage\"}\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. --no-ui with --port 0, --admin-port 0, --addr-file, and auto-activated --scenario-file
	addrFile := filepath.Join(tmp, "addrs.json")
	inst, err := startInstance(context.Background(), serveOptions{
		mocksDirs:       []string{routeFile},
		scenarioFiles:   []string{scFile},
		host:            "127.0.0.1",
		port:            0,
		adminPort:       0,
		noUI:            true,
		adminToken:      "tok-123",
		addrFile:        addrFile,
		logLevel:        "error",
		shutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("startInstance(--no-ui): %v", err)
	}

	if inst.addrs.DataPort == 0 || inst.addrs.AdminPort == 0 {
		t.Fatalf("expected non-zero ephemeral ports, got %+v", inst.addrs)
	}

	// Verify --addr-file was written with resolved addresses
	rawAddr, err := os.ReadFile(addrFile)
	if err != nil {
		t.Fatalf("read addr file: %v", err)
	}
	var parsedAddr BoundAddresses
	if err := json.Unmarshal(rawAddr, &parsedAddr); err != nil {
		t.Fatalf("unmarshal addr file: %v", err)
	}
	if parsedAddr.DataURL != inst.addrs.DataURL || parsedAddr.ReadyURL != inst.addrs.ReadyURL {
		t.Fatalf("addr file mismatch: %+v vs %+v", parsedAddr, inst.addrs)
	}

	// Data Plane serves auto-activated scenario (503) immediately without polling
	resp, err := http.Get(inst.addrs.DataURL + "/v1/ping")
	if err != nil {
		t.Fatalf("GET /v1/ping: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected auto-activated outage scenario 503, got %d", resp.StatusCode)
	}

	// UI root returns 404 when --no-ui is enabled
	uiBase := strings.TrimSuffix(inst.addrs.AdminURL, "/_admin")
	uiResp, err := http.Get(uiBase + "/")
	if err != nil {
		t.Fatalf("GET UI root: %v", err)
	}
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled UI, got %d", uiResp.StatusCode)
	}

	// healthcheck & wait succeed against unauthenticated /_admin/ready even with --admin-token
	if err := runHealthcheck([]string{"--url", inst.addrs.ReadyURL, "--timeout", "2s"}); err != nil {
		t.Fatalf("runHealthcheck(/ready): %v", err)
	}
	if err := runWait([]string{"--url", inst.addrs.HealthURL, "--timeout", "2s", "--interval", "20ms"}); err != nil {
		t.Fatalf("runWait(/health): %v", err)
	}

	inst.shutdown()

	// --addr-file must be removed on clean shutdown
	if _, err := os.Stat(addrFile); !os.IsNotExist(err) {
		t.Fatalf("expected addr file to be removed on shutdown, stat err=%v", err)
	}

	// 2. --no-admin mode: no admin port bound, TCP healthcheck works, Data Plane owns /*
	instNoAdmin, err := startInstance(context.Background(), serveOptions{
		mocksDirs:       []string{routeFile},
		host:            "127.0.0.1",
		port:            0,
		noAdmin:         true,
		noUI:            true,
		logLevel:        "error",
		shutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("startInstance(--no-admin): %v", err)
	}
	defer instNoAdmin.shutdown()

	if instNoAdmin.addrs.AdminURL != "" || instNoAdmin.addrs.AdminPort != 0 {
		t.Fatalf("expected no admin listener in --no-admin mode, got %+v", instNoAdmin.addrs)
	}
	if err := runHealthcheck([]string{"--tcp", instNoAdmin.addrs.DataAddr, "--timeout", "2s"}); err != nil {
		t.Fatalf("runHealthcheck(--tcp) failed: %v", err)
	}
	resp2, err := http.Get(instNoAdmin.addrs.DataURL + "/v1/ping")
	if err != nil {
		t.Fatalf("GET /v1/ping (--no-admin): %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 in --no-admin mode, got %d", resp2.StatusCode)
	}
}

func TestRunCommandEnvExitCodeAndDumpEventsOnFail(t *testing.T) {
	tmp := t.TempDir()
	routeFile := filepath.Join(tmp, "hello.md")
	if err := os.WriteFile(routeFile, []byte("---\nid: hello\nmatch:\n  method: GET\n  path: /hello\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"msg\":\"hi\"}\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Use `sh -c` with a tiny Go helper or python/sh? Let's stay portable and test via `sh` with `go` or curl?
	// Even better: invoke `go test` or standard POSIX `sh` using our own helper sub-test?
	// Wait: using `os.Args[0]` with `-test.run=TestRunChildHelper` works 100% in pure Go with zero shell/curl dependency!
	dumpSuccess := filepath.Join(tmp, "should-not-exist.jsonl")
	err := runRun([]string{
		"--mocks", routeFile,
		"--dump-events-on-fail", dumpSuccess,
		"--",
		os.Args[0], "-test.run=^TestRunChildHelper$",
	})
	if err != nil {
		t.Fatalf("runRun success case failed: %v", err)
	}
	if _, statErr := os.Stat(dumpSuccess); !os.IsNotExist(statErr) {
		t.Fatalf("expected --dump-events-on-fail NOT to create file on exit 0")
	}

	// Failing child: exit code 7 propagated + --dump-events-on-fail writes traffic JSONL even with --no-admin!
	t.Setenv("MOCKWAY_TEST_CHILD_FAIL", "1")
	dumpFail := filepath.Join(tmp, "fail-events.jsonl")
	err = runRun([]string{
		"--mocks", routeFile,
		"--no-admin",
		"--dump-events-on-fail", dumpFail,
		"--",
		os.Args[0], "-test.run=^TestRunChildHelper$",
	})
	var codeErr exitCodeError
	if !errors.As(err, &codeErr) || codeErr.code != 7 {
		t.Fatalf("expected exitCodeError{code: 7}, got %v", err)
	}

	raw, readErr := os.ReadFile(dumpFail)
	if readErr != nil {
		t.Fatalf("expected dump file on failure: %v", readErr)
	}
	if !strings.Contains(string(raw), `"/hello"`) {
		t.Fatalf("expected dumped JSONL to contain /hello traffic event, got: %s", string(raw))
	}
}

// TestRunChildHelper is invoked as a subprocess by TestRunCommandEnvExitCodeAndDumpEventsOnFail.
func TestRunChildHelper(t *testing.T) {
	baseURL := os.Getenv("MOCKWAY_URL")
	if baseURL == "" {
		return // Normal `go test` invocation; skip.
	}
	resp, err := http.Get(baseURL + "/hello")
	if err != nil {
		t.Fatalf("child GET %s/hello failed: %v", baseURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"hi"`) {
		t.Fatalf("unexpected child response: status=%d body=%s", resp.StatusCode, string(body))
	}

	if os.Getenv("MOCKWAY_TEST_CHILD_FAIL") == "1" {
		if os.Getenv("MOCKWAY_ADMIN_URL") != "" {
			t.Fatalf("expected MOCKWAY_ADMIN_URL to be omitted under --no-admin, got %q", os.Getenv("MOCKWAY_ADMIN_URL"))
		}
		os.Exit(7)
	}

	// In default run mode (admin enabled), verify MOCKWAY_ADMIN_URL works
	adminURL := os.Getenv("MOCKWAY_ADMIN_URL")
	if adminURL == "" {
		t.Fatal("expected MOCKWAY_ADMIN_URL to be injected")
	}
	r2, err := http.Get(adminURL + "/ready")
	if err != nil {
		t.Fatalf("child GET %s/ready failed: %v", adminURL, err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /ready, got %d", r2.StatusCode)
	}
}

func TestEphemeralProfileDefaultsAndExplicitOverrides(t *testing.T) {
	// Ensure ambient env vars do not interfere
	t.Setenv("MOCKWAY_NO_UI", "")
	t.Setenv("MOCKWAY_LOG_LEVEL", "")
	t.Setenv("MOCKWAY_WATCH", "")
	t.Setenv("MOCKWAY_STATE_DB", "")

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	defaults := serveOptions{
		host:        "0.0.0.0",
		port:        4000,
		adminPort:   4001,
		watchFiles:  true,
		stateDBPath: "/tmp/should-be-cleared.db",
	}
	opts, mFlag, scFlag := bindServeFlags(fs, defaults)
	if err := fs.Parse([]string{"--ci"}); err != nil {
		t.Fatalf("parse --ci: %v", err)
	}
	finalizeServeOptions(fs, opts, mFlag, scFlag)
	if !opts.noUI || opts.logLevel != "warn" || opts.watchFiles || opts.stateDBPath != "" {
		t.Fatalf("unexpected --ci defaults: %+v", *opts)
	}

	// Explicit overrides take precedence over --ephemeral
	fs2 := flag.NewFlagSet("serve", flag.ContinueOnError)
	opts2, mFlag2, scFlag2 := bindServeFlags(fs2, defaults)
	if err := fs2.Parse([]string{"--ephemeral", "--log-level", "debug", "--no-ui=false"}); err != nil {
		t.Fatalf("parse --ephemeral with overrides: %v", err)
	}
	finalizeServeOptions(fs2, opts2, mFlag2, scFlag2)
	if opts2.noUI || opts2.logLevel != "debug" {
		t.Fatalf("expected explicit flags to override --ephemeral, got noUI=%v logLevel=%q", opts2.noUI, opts2.logLevel)
	}
}
