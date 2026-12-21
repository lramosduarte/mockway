package inspector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lramosduarte/mockway/internal/domain"
)

func TestRingBufferFilterSSEAndJSONL(t *testing.T) {
	jsonlPath := filepath.Join(t.TempDir(), "events.jsonl")
	ins, err := New(2, 1024, jsonlPath)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = ins.Close() }()

	ch, unsub := ins.Subscribe([]string{"traffic", "audit"})
	defer unsub()

	ins.RecordTraffic(&domain.TrafficEvent{
		ID:        "evt_1",
		Type:      "traffic",
		Timestamp: time.Now().UTC(),
		TraceID:   "trace-aaa",
		Mode:      "mock",
		Layer:     "default",
		Request:   domain.HTTPMessage{Method: "GET", Path: "/one"},
		Response:  domain.HTTPMessage{Status: 200},
	})
	ins.RecordTraffic(&domain.TrafficEvent{
		ID:        "evt_2",
		Type:      "traffic",
		Timestamp: time.Now().UTC(),
		TraceID:   "trace-bbb",
		Mode:      "proxy",
		Layer:     "fallback_proxy",
		Request:   domain.HTTPMessage{Method: "POST", Path: "/two"},
		Response:  domain.HTTPMessage{Status: 502},
	})
	ins.RecordAudit(&domain.AuditEvent{
		ID:        "aud_1",
		Type:      "audit",
		Timestamp: time.Now().UTC(),
		TraceID:   "trace-bbb",
		Action:    "route.mode_changed",
		Summary:   "Switched to proxy",
	})

	// Ring buffer maxEvents = 2 => evt_1 evicted, evt_2 and aud_1 remain
	all, total := ins.ListEvents(EventFilter{Limit: 10})
	if total != 2 || len(all) != 2 {
		t.Fatalf("expected 2 events in ring buffer, got total=%d len=%d", total, len(all))
	}

	// Filter by trace_id matches both evt_2 and aud_1
	byTrace, n := ins.ListEvents(EventFilter{TraceID: "trace-bbb"})
	if n != 2 || len(byTrace) != 2 {
		t.Fatalf("expected 2 events for trace-bbb, got %d", n)
	}

	// SSE received 3 messages
	for i := 0; i < 3; i++ {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for SSE message %d", i+1)
		}
	}

	// JSONL contains all 3 events on disk even after ring buffer eviction
	raw, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("read jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSONL lines, got %d", len(lines))
	}
}

func TestDumpJSONL(t *testing.T) {
	ins, err := New(10, 1024, "")
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = ins.Close() }()

	ins.RecordTraffic(&domain.TrafficEvent{
		ID:        "evt_1",
		Type:      "traffic",
		Timestamp: time.Now().UTC(),
		Mode:      "mock",
		Layer:     "default",
		Request:   domain.HTTPMessage{Method: "POST", Path: "/pay"},
		Response:  domain.HTTPMessage{Status: 202},
	})
	ins.UpsertChainRun(&domain.ChainRun{
		ID:        "chn_1",
		Type:      "chain.run",
		EventID:   "evt_1",
		RouteID:   "pay",
		Status:    "succeeded",
		StartedAt: time.Now().UTC(),
	}, "chain.run")
	ins.UpsertChainRun(&domain.ChainRun{
		ID:        "chn_standalone",
		Type:      "chain.run",
		RouteID:   "manual",
		Status:    "succeeded",
		StartedAt: time.Now().UTC(),
	}, "chain.run")
	ins.RecordAudit(&domain.AuditEvent{
		ID:        "aud_1",
		Type:      "audit",
		Timestamp: time.Now().UTC(),
		Action:    "scenario.activated",
	})

	dumpPath := filepath.Join(t.TempDir(), "nested", "dump.jsonl")
	n, err := ins.DumpJSONL(dumpPath)
	if err != nil {
		t.Fatalf("DumpJSONL failed: %v", err)
	}
	// evt_1 (with chn_1 attached) + aud_1 + chn_standalone = 3 lines
	if n != 3 {
		t.Fatalf("DumpJSONL count = %d, want 3", n)
	}
	raw, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read dump: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("dump lines = %d, want 3", len(lines))
	}
	if !strings.Contains(lines[0], `"evt_1"`) || !strings.Contains(lines[0], `"chn_1"`) {
		t.Fatalf("first line should contain evt_1 with embedded chn_1: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"aud_1"`) {
		t.Fatalf("second line should contain aud_1: %s", lines[1])
	}
	if !strings.Contains(lines[2], `"chn_standalone"`) {
		t.Fatalf("third line should contain chn_standalone: %s", lines[2])
	}
}
