package watcher

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestWatchDetectsAddModifyRemoveAndNewSubdirs(t *testing.T) {
	dir := t.TempDir()
	defDir := filepath.Join(dir, "default")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initialFile := filepath.Join(defDir, "ping.md")
	if err := os.WriteFile(initialFile, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	changes := make(chan ChangeSet, 10)
	WatchWithOptions(ctx, dir, Options{
		Interval: 25 * time.Millisecond,
		Debounce: 40 * time.Millisecond,
	}, func(cs ChangeSet) {
		changes <- cs
	})

	waitChange := func(label string) ChangeSet {
		t.Helper()
		select {
		case cs := <-changes:
			return cs
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s change", label)
			return ChangeSet{}
		}
	}

	// 1. Modify existing file with identical length (tests content hash vs size/mtime)
	if err := os.WriteFile(initialFile, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	cs := waitChange("modify")
	if !reflect.DeepEqual(cs.Modified, []string{"default/ping.md"}) {
		t.Fatalf("Modified = %v, want [default/ping.md]", cs.Modified)
	}

	// 2. Add file in a brand-new scenario subdirectory + body_file asset
	scDir := filepath.Join(dir, "scenarios", "outage")
	if err := os.MkdirAll(scDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scDir, "down.md"), []byte("err"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scDir, "body.json"), []byte(`{"ok":false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cs = waitChange("add")
	if !reflect.DeepEqual(cs.Added, []string{"scenarios/outage/body.json", "scenarios/outage/down.md"}) {
		t.Fatalf("Added = %v, want body.json and down.md", cs.Added)
	}

	// 3. Remove file
	if err := os.Remove(initialFile); err != nil {
		t.Fatal(err)
	}
	cs = waitChange("remove")
	if !reflect.DeepEqual(cs.Removed, []string{"default/ping.md"}) {
		t.Fatalf("Removed = %v, want [default/ping.md]", cs.Removed)
	}
}

func TestWatchIgnoresHiddenAndEditorTempFiles(t *testing.T) {
	dir := t.TempDir()
	defDir := filepath.Join(dir, "default")
	_ = os.MkdirAll(defDir, 0o755)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	calls := 0
	WatchWithOptions(ctx, dir, Options{
		Interval: 20 * time.Millisecond,
		Debounce: 25 * time.Millisecond,
	}, func(_ ChangeSet) {
		mu.Lock()
		calls++
		mu.Unlock()
	})

	// Write ignored files
	_ = os.WriteFile(filepath.Join(defDir, ".hidden.md"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(defDir, "route.md.swp"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(defDir, "route.md~"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(defDir, "route.tmp"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref"), 0o644)

	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("expected 0 callbacks for ignored files, got %d", calls)
	}
}

func TestWatchDebouncesBurstWritesIntoSingleReload(t *testing.T) {
	dir := t.TempDir()
	defDir := filepath.Join(dir, "default")
	_ = os.MkdirAll(defDir, 0o755)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	changes := make(chan ChangeSet, 10)
	WatchWithOptions(ctx, dir, Options{
		Interval: 25 * time.Millisecond,
		Debounce: 120 * time.Millisecond,
	}, func(cs ChangeSet) {
		changes <- cs
	})

	// Rapid burst of writes spaced shorter than debounce window
	for i := 0; i < 4; i++ {
		_ = os.WriteFile(filepath.Join(defDir, "a.md"), []byte("version-"+string(rune('0'+i))), 0o644)
		time.Sleep(35 * time.Millisecond)
	}

	select {
	case cs := <-changes:
		if !reflect.DeepEqual(cs.Added, []string{"default/a.md"}) {
			t.Fatalf("expected single coalesced add of default/a.md, got %+v", cs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for debounced change")
	}

	// Ensure no duplicate callback fires afterwards
	select {
	case extra := <-changes:
		t.Fatalf("unexpected extra callback after debounce: %+v", extra)
	case <-time.After(180 * time.Millisecond):
	}
}

func TestExists(t *testing.T) {
	dir := t.TempDir()
	if !Exists(dir) {
		t.Fatal("expected temp dir to exist")
	}
	if Exists("") || Exists(filepath.Join(dir, "missing")) {
		t.Fatal("expected missing/empty dir to return false")
	}
	f := filepath.Join(dir, "file.txt")
	_ = os.WriteFile(f, []byte("hi"), 0o644)
	if Exists(f) {
		t.Fatal("expected regular file to return false for Exists")
	}
}
