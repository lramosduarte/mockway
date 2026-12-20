package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ChangeSet describes which watched files were added, modified, or removed since the last reload.
type ChangeSet struct {
	Added    []string
	Modified []string
	Removed  []string
}

// Empty reports whether no tracked files changed.
func (c ChangeSet) Empty() bool {
	return len(c.Added) == 0 && len(c.Modified) == 0 && len(c.Removed) == 0
}

// Files returns a sorted list of all changed relative file paths.
func (c ChangeSet) Files() []string {
	out := make([]string, 0, len(c.Added)+len(c.Modified)+len(c.Removed))
	out = append(out, c.Added...)
	out = append(out, c.Modified...)
	out = append(out, c.Removed...)
	sort.Strings(out)
	return out
}

// Options configures polling interval and debounce settling time for WatchWithOptions.
type Options struct {
	Interval time.Duration
	Debounce time.Duration
}

// Watch polls dir at interval for changes and invokes onChange once changes settle.
func Watch(ctx context.Context, dir string, interval time.Duration, onChange func()) {
	if onChange == nil {
		return
	}
	WatchWithOptions(ctx, dir, Options{
		Interval: interval,
		Debounce: 150 * time.Millisecond,
	}, func(_ ChangeSet) {
		onChange()
	})
}

// WatchWithOptions monitors a single dir for changes in .md, _config.yaml/_config.yml, and body_file assets
// under default/ and scenarios/, ignoring hidden and editor temporary files.
// Content-based SHA-256 hashing + debounce works reliably across local filesystems, Docker bind mounts,
// and Kubernetes ConfigMaps regardless of filesystem mtime granularity.
func WatchWithOptions(ctx context.Context, dir string, opts Options, onChange func(ChangeSet)) {
	if strings.TrimSpace(dir) == "" || onChange == nil {
		return
	}
	WatchDirs(ctx, []string{dir}, opts, onChange)
}

// WatchDirs monitors multiple mock directories simultaneously and triggers onChange when any file changes.
func WatchDirs(ctx context.Context, dirs []string, opts Options, onChange func(ChangeSet)) {
	var cleanDirs []string
	for _, d := range dirs {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			cleanDirs = append(cleanDirs, trimmed)
		}
	}
	if len(cleanDirs) == 0 || onChange == nil {
		return
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 400 * time.Millisecond
	}
	debounce := opts.Debounce
	if debounce < 0 {
		debounce = 0
	}

	committed := snapshotDirs(cleanDirs)
	var pending map[string]string
	var pendingSince time.Time

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				cur := snapshotDirs(cleanDirs)

				if pending == nil {
					if mapsEqual(committed, cur) {
						continue
					}
					if debounce == 0 {
						diff := diffSnapshots(committed, cur)
						committed = cur
						if !diff.Empty() {
							onChange(diff)
						}
						continue
					}
					pending = cur
					pendingSince = now
					continue
				}

				if !mapsEqual(pending, cur) {
					// Directory changed again while debouncing: reset settle timer unless reverted back.
					if mapsEqual(committed, cur) {
						pending = nil
						continue
					}
					pending = cur
					pendingSince = now
					continue
				}

				if now.Sub(pendingSince) >= debounce {
					diff := diffSnapshots(committed, pending)
					committed = pending
					pending = nil
					if !diff.Empty() {
						onChange(diff)
					}
				}
			}
		}
	}()
}

func snapshotDirs(dirs []string) map[string]string {
	if len(dirs) == 1 {
		return snapshot(dirs[0])
	}
	combined := map[string]string{}
	for _, dir := range dirs {
		base := filepath.Base(dir)
		for rel, hash := range snapshot(dir) {
			combined[base+"/"+rel] = hash
		}
	}
	return combined
}

func snapshot(dir string) map[string]string {
	files := map[string]string{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != dir && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if isIgnoredFile(name) {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !isWatchedPath(rel, name) {
			return nil
		}
		hash, err := hashFile(path)
		if err != nil {
			return nil
		}
		files[rel] = hash
		return nil
	})
	return files
}

func isIgnoredFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, "~"),
		strings.HasSuffix(lower, ".swp"),
		strings.HasSuffix(lower, ".swo"),
		strings.HasSuffix(lower, ".tmp"),
		strings.HasSuffix(lower, ".bak"),
		strings.HasPrefix(name, "#") && strings.HasSuffix(name, "#"):
		return true
	}
	return false
}

func isWatchedPath(rel, name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".md") {
		return true
	}
	if rel == "_config.yaml" || rel == "_config.yml" {
		return true
	}
	// Watch body_file assets inside default/ and scenarios/ (e.g. .json, .xml, .txt)
	if strings.HasPrefix(rel, "default/") || strings.HasPrefix(rel, "scenarios/") {
		return true
	}
	return false
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func diffSnapshots(prev, cur map[string]string) ChangeSet {
	var cs ChangeSet
	for k, v := range cur {
		old, existed := prev[k]
		if !existed {
			cs.Added = append(cs.Added, k)
		} else if old != v {
			cs.Modified = append(cs.Modified, k)
		}
	}
	for k := range prev {
		if _, ok := cur[k]; !ok {
			cs.Removed = append(cs.Removed, k)
		}
	}
	sort.Strings(cs.Added)
	sort.Strings(cs.Modified)
	sort.Strings(cs.Removed)
	return cs
}

// Exists reports whether dir exists on disk.
func Exists(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}
