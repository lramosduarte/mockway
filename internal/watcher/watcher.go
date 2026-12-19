package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Watch polls dir at interval for changes in .md and _config.yaml files and invokes onChange.
// Polling works reliably across local filesystems, Docker bind mounts, and Kubernetes ConfigMaps.
func Watch(ctx context.Context, dir string, interval time.Duration, onChange func()) {
	if dir == "" {
		return
	}
	if interval <= 0 {
		interval = time.Second
	}
	lastHash := fingerprint(dir)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cur := fingerprint(dir)
				if cur != lastHash {
					lastHash = cur
					onChange()
				}
			}
		}
	}()
}

func fingerprint(dir string) string {
	var entries []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".md") && name != "_config.yaml" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		entries = append(entries, path+"|"+info.ModTime().UTC().Format(time.RFC3339Nano)+"|"+string(rune(info.Size())))
		return nil
	})
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(sum[:])
}

// Exists reports whether dir exists on disk.
func Exists(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}
