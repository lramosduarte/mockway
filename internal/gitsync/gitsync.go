package gitsync

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	defaultSyncTimeout = 30 * time.Second
	maxArchiveBytes    = 100 * 1024 * 1024 // 100 MB safety cap
)

// Config configures synchronization of mocks from a public or private Git repository.
type Config struct {
	RepoURL               string
	Ref                   string // branch or tag; empty = repository default branch
	SubPath               string // optional subdirectory inside repo (e.g. "mocks")
	CacheDir              string // optional local cache dir; empty = managed temp dir
	Token                 string // HTTPS PAT / Fine-Grained Token / Deploy Token
	TokenFile             string // optional path to file containing token
	Username              string // HTTPS username (default "x-access-token")
	SSHKey                string // inline PEM private key
	SSHKeyFile            string // path to PEM private key (Deploy Key)
	SSHPassphrase         string // optional passphrase for encrypted SSH key
	KnownHostsFile        string // optional known_hosts file path for strict host checking
	InsecureIgnoreHostKey bool   // allow skipping host key check when KnownHostsFile is empty
	PollInterval          time.Duration
	Timeout               time.Duration
	// ArchiveBaseURL overrides the archive endpoint for testing HTTP archive sync.
	ArchiveBaseURL string
}

// Status summarizes the current Git sync state for /_admin/status and the Web UI.
type Status struct {
	Enabled      bool       `json:"enabled"`
	Repo         string     `json:"repo"`
	Ref          string     `json:"ref"`
	SubPath      string     `json:"sub_path"`
	Commit       string     `json:"commit"`
	Transport    string     `json:"transport"`
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
}

// Syncer synchronizes a Git repository into a local working directory in pure Go (CGO_ENABLED=0).
type Syncer struct {
	cfg        Config
	cacheRoot  string
	managedTmp bool

	syncMu sync.Mutex // serializes Sync calls

	mu           sync.RWMutex
	activeDir    string
	commit       string
	etag         string
	transportTyp string
	lastSyncedAt *time.Time
	lastError    string
	slot         int
}

// New creates a new Git Syncer. Call Sync(ctx) to perform the initial fetch.
func New(cfg Config) (*Syncer, error) {
	cfg.RepoURL = strings.TrimSpace(cfg.RepoURL)
	if cfg.RepoURL == "" {
		return nil, fmt.Errorf("git repo URL is required")
	}
	cfg.Ref = strings.TrimSpace(cfg.Ref)
	cfg.SubPath = strings.Trim(strings.TrimSpace(cfg.SubPath), "/")
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultSyncTimeout
	}
	if cfg.Username == "" {
		cfg.Username = "x-access-token"
	}

	cacheRoot := strings.TrimSpace(cfg.CacheDir)
	managedTmp := false
	if cacheRoot == "" {
		tmp, err := os.MkdirTemp("", "mockway-gitsync-*")
		if err != nil {
			return nil, fmt.Errorf("create git cache dir: %w", err)
		}
		cacheRoot = tmp
		managedTmp = true
	} else if err := os.MkdirAll(cacheRoot, 0o750); err != nil {
		return nil, fmt.Errorf("create git cache dir %q: %w", cacheRoot, err)
	}

	return &Syncer{
		cfg:        cfg,
		cacheRoot:  cacheRoot,
		managedTmp: managedTmp,
	}, nil
}

// Close removes the managed temporary cache directory (no-op if CacheDir was user-supplied).
func (s *Syncer) Close() error {
	if s != nil && s.managedTmp && s.cacheRoot != "" {
		return os.RemoveAll(s.cacheRoot)
	}
	return nil
}

// MocksDir returns the active local directory path (including optional SubPath) ready for parser.LoadDirectories.
func (s *Syncer) MocksDir() string {
	s.mu.RLock()
	dir := s.activeDir
	s.mu.RUnlock()
	if dir == "" {
		return ""
	}
	if s.cfg.SubPath != "" {
		return filepath.Join(dir, filepath.FromSlash(s.cfg.SubPath))
	}
	return dir
}

// Status returns a sanitized snapshot of the sync state (never exposing tokens or credentials).
func (s *Syncer) Status() Status {
	if s == nil {
		return Status{Enabled: false}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ts *time.Time
	if s.lastSyncedAt != nil {
		t := *s.lastSyncedAt
		ts = &t
	}
	return Status{
		Enabled:      true,
		Repo:         sanitizeRepoURL(s.cfg.RepoURL),
		Ref:          s.cfg.Ref,
		SubPath:      s.cfg.SubPath,
		Commit:       s.commit,
		Transport:    s.transportTyp,
		LastSyncedAt: ts,
		LastError:    s.lastError,
	}
}

// Sync fetches the latest commit from the remote repository.
// Returns changed=true when a new commit/archive was checked out into a fresh active directory.
func (s *Syncer) Sync(ctx context.Context) (bool, string, error) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	syncCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	// If ArchiveBaseURL is explicitly set (or repo already fell back to http-archive), use HTTP archive directly.
	if s.cfg.ArchiveBaseURL != "" || s.currentTransport() == "http-archive" {
		changed, commit, err := s.syncHTTPArchive(syncCtx)
		s.recordSyncResult(changed, commit, "http-archive", err)
		return changed, commit, err
	}

	changed, commit, err := s.syncGoGit(syncCtx)
	if err != nil && shouldFallbackToHTTPArchive(s.cfg.RepoURL, err) {
		if aChanged, aCommit, aErr := s.syncHTTPArchive(syncCtx); aErr == nil {
			s.recordSyncResult(aChanged, aCommit, "http-archive", nil)
			return aChanged, aCommit, nil
		}
	}
	s.recordSyncResult(changed, commit, "git", err)
	return changed, commit, err
}

// StartPolling periodically calls Sync and invokes onChanged when the repository changes or errors.
func (s *Syncer) StartPolling(ctx context.Context, onChanged func(commit string, err error)) {
	if s == nil || s.cfg.PollInterval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(s.cfg.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				changed, commit, err := s.Sync(ctx)
				if err != nil {
					if onChanged != nil {
						onChanged(commit, err)
					}
					continue
				}
				if changed && onChanged != nil {
					onChanged(commit, nil)
				}
			}
		}
	}()
}

func (s *Syncer) currentTransport() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.transportTyp
}

func (s *Syncer) recordSyncResult(changed bool, commit, transportTyp string, err error) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.lastError = err.Error()
		return
	}
	s.lastError = ""
	s.lastSyncedAt = &now
	s.transportTyp = transportTyp
	if commit != "" {
		s.commit = commit
	}
	_ = changed
}

func (s *Syncer) syncGoGit(ctx context.Context) (bool, string, error) {
	auth, err := s.buildAuth()
	if err != nil {
		return false, "", err
	}

	// Fast-path: check remote HEAD / ref via ls-remote without downloading packfiles.
	remoteHash, resolvedRef, err := s.lookupRemoteHash(ctx, auth)
	if err != nil {
		return false, "", err
	}

	s.mu.RLock()
	prevCommit := s.commit
	prevDir := s.activeDir
	s.mu.RUnlock()

	if remoteHash != "" && remoteHash == prevCommit && prevDir != "" {
		return false, prevCommit, nil
	}

	nextDir := s.nextSlotDir()
	_ = os.RemoveAll(nextDir)

	cloneOpts := &git.CloneOptions{
		URL:          s.cfg.RepoURL,
		Auth:         auth,
		Depth:        1,
		SingleBranch: true,
	}
	if resolvedRef != "" {
		cloneOpts.ReferenceName = resolvedRef
	} else if s.cfg.Ref != "" {
		cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(s.cfg.Ref)
	}

	repo, err := git.PlainCloneContext(ctx, nextDir, false, cloneOpts)
	if err != nil && s.cfg.Ref != "" && resolvedRef == "" {
		// Retry as tag reference if branch clone failed.
		_ = os.RemoveAll(nextDir)
		cloneOpts.ReferenceName = plumbing.NewTagReferenceName(s.cfg.Ref)
		repo, err = git.PlainCloneContext(ctx, nextDir, false, cloneOpts)
	}
	if err != nil {
		_ = os.RemoveAll(nextDir)
		return false, "", fmt.Errorf("git clone %s: %w", sanitizeRepoURL(s.cfg.RepoURL), err)
	}

	head, err := repo.Head()
	if err != nil {
		_ = os.RemoveAll(nextDir)
		return false, "", fmt.Errorf("read cloned HEAD: %w", err)
	}
	commitSHA := head.Hash().String()

	s.swapActiveDir(nextDir, commitSHA, "")
	return true, commitSHA, nil
}

func (s *Syncer) lookupRemoteHash(ctx context.Context, auth transport.AuthMethod) (string, plumbing.ReferenceName, error) {
	rem := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: "origin",
		URLs: []string{s.cfg.RepoURL},
	})
	refs, err := rem.ListContext(ctx, &git.ListOptions{Auth: auth})
	if err != nil {
		return "", "", fmt.Errorf("git ls-remote %s: %w", sanitizeRepoURL(s.cfg.RepoURL), err)
	}

	if s.cfg.Ref == "" {
		var headTarget plumbing.ReferenceName
		for _, r := range refs {
			if r.Name() == plumbing.HEAD {
				if r.Type() == plumbing.SymbolicReference {
					headTarget = r.Target()
				} else {
					return r.Hash().String(), "", nil
				}
			}
		}
		if headTarget != "" {
			for _, r := range refs {
				if r.Name() == headTarget {
					return r.Hash().String(), headTarget, nil
				}
			}
		}
		return "", "", nil
	}

	wantBranch := plumbing.NewBranchReferenceName(s.cfg.Ref)
	wantTag := plumbing.NewTagReferenceName(s.cfg.Ref)
	wantExact := plumbing.ReferenceName(s.cfg.Ref)

	for _, r := range refs {
		switch r.Name() {
		case wantBranch, wantTag, wantExact:
			return r.Hash().String(), r.Name(), nil
		}
	}
	return "", "", fmt.Errorf("ref %q not found in remote %s", s.cfg.Ref, sanitizeRepoURL(s.cfg.RepoURL))
}

func (s *Syncer) buildAuth() (transport.AuthMethod, error) {
	// 1. SSH key authentication (Deploy Key)
	keyBytes, err := s.resolveSSHKey()
	if err != nil {
		return nil, err
	}
	if len(keyBytes) > 0 {
		pk, err := gitssh.NewPublicKeys("git", keyBytes, s.cfg.SSHPassphrase)
		if err != nil {
			return nil, fmt.Errorf("parse SSH private key: %w", err)
		}
		if s.cfg.KnownHostsFile != "" {
			cb, err := knownhosts.New(s.cfg.KnownHostsFile)
			if err != nil {
				return nil, fmt.Errorf("load known_hosts %q: %w", s.cfg.KnownHostsFile, err)
			}
			pk.HostKeyCallback = cb
		} else if s.cfg.InsecureIgnoreHostKey {
			pk.HostKeyCallback = ssh.InsecureIgnoreHostKey() // #nosec G106 -- explicitly opted in via --git-ssh-insecure-ignore-host-key
		}
		return pk, nil
	}

	// 2. HTTPS token authentication
	token, err := s.resolveToken()
	if err != nil {
		return nil, err
	}
	if token != "" {
		return &githttp.BasicAuth{
			Username: s.cfg.Username,
			Password: token,
		}, nil
	}

	return nil, nil
}

func (s *Syncer) resolveToken() (string, error) {
	if strings.TrimSpace(s.cfg.Token) != "" {
		return strings.TrimSpace(s.cfg.Token), nil
	}
	if strings.TrimSpace(s.cfg.TokenFile) != "" {
		raw, err := os.ReadFile(s.cfg.TokenFile)
		if err != nil {
			return "", fmt.Errorf("read git token file %q: %w", s.cfg.TokenFile, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return "", nil
}

func (s *Syncer) resolveSSHKey() ([]byte, error) {
	if strings.TrimSpace(s.cfg.SSHKey) != "" {
		return []byte(s.cfg.SSHKey), nil
	}
	if strings.TrimSpace(s.cfg.SSHKeyFile) != "" {
		raw, err := os.ReadFile(s.cfg.SSHKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read git ssh key file %q: %w", s.cfg.SSHKeyFile, err)
		}
		return raw, nil
	}
	return nil, nil
}

func shouldFallbackToHTTPArchive(repoURL string, err error) bool {
	if err == nil {
		return false
	}
	if !strings.HasPrefix(repoURL, "http://") && !strings.HasPrefix(repoURL, "https://") {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sha256") ||
		strings.Contains(msg, "object format") ||
		strings.Contains(msg, "mismatched") ||
		strings.Contains(msg, "invalid hash")
}

func (s *Syncer) buildArchiveURL() (string, error) {
	if s.cfg.ArchiveBaseURL != "" {
		return s.cfg.ArchiveBaseURL, nil
	}
	u, err := url.Parse(s.cfg.RepoURL)
	if err != nil {
		return "", err
	}
	repoPath := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(repoPath, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("cannot derive HTTP archive URL from %q", sanitizeRepoURL(s.cfg.RepoURL))
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "github.com":
		ref := s.cfg.Ref
		if ref != "" {
			return fmt.Sprintf("https://api.github.com/repos/%s/%s/tarball/%s", parts[0], parts[1], url.PathEscape(ref)), nil
		}
		return fmt.Sprintf("https://api.github.com/repos/%s/%s/tarball", parts[0], parts[1]), nil
	case "gitlab.com":
		encoded := url.PathEscape(strings.Join(parts, "/"))
		base := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/archive.tar.gz", encoded)
		if s.cfg.Ref != "" {
			return base + "?sha=" + url.QueryEscape(s.cfg.Ref), nil
		}
		return base, nil
	default:
		return "", fmt.Errorf("HTTP archive fallback only supports github.com and gitlab.com (got %q)", host)
	}
}

func (s *Syncer) syncHTTPArchive(ctx context.Context) (bool, string, error) {
	archiveURL, err := s.buildArchiveURL()
	if err != nil {
		return false, "", err
	}
	token, err := s.resolveToken()
	if err != nil {
		return false, "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return false, "", err
	}
	req.Header.Set("User-Agent", "mockway-gitsync")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	s.mu.RLock()
	prevETag := s.etag
	prevCommit := s.commit
	prevDir := s.activeDir
	s.mu.RUnlock()
	if prevETag != "" && prevDir != "" {
		req.Header.Set("If-None-Match", prevETag)
	}

	client := &http.Client{Timeout: s.cfg.Timeout}
	resp, err := client.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("fetch archive: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		return false, prevCommit, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, "", fmt.Errorf("fetch archive: unexpected HTTP status %d", resp.StatusCode)
	}

	nextDir := s.nextSlotDir()
	_ = os.RemoveAll(nextDir)
	if err := os.MkdirAll(nextDir, 0o750); err != nil {
		return false, "", err
	}

	commitHint, err := extractTarGzStripTopDir(resp.Body, nextDir)
	if err != nil {
		_ = os.RemoveAll(nextDir)
		return false, "", err
	}

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	commit := commitHint
	if commit == "" {
		commit = strings.Trim(etag, `"W/`)
	}
	s.swapActiveDir(nextDir, commit, etag)
	return true, commit, nil
}

func extractTarGzStripTopDir(r io.Reader, dstDir string) (string, error) {
	gzr, err := gzip.NewReader(io.LimitReader(r, maxArchiveBytes))
	if err != nil {
		return "", fmt.Errorf("open gzip archive: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return "", err
	}

	var totalBytes int64
	var topDirName string

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read tar entry: %w", err)
		}

		clean := filepath.ToSlash(filepath.Clean(hdr.Name))
		if clean == "." || clean == "/" || strings.HasPrefix(clean, "..") || hdr.Name == "pax_global_header" {
			continue
		}
		parts := strings.SplitN(clean, "/", 2)
		if topDirName == "" && len(parts) > 0 {
			topDirName = parts[0]
		}
		if len(parts) < 2 || parts[1] == "" {
			continue
		}
		rel := filepath.Clean(filepath.FromSlash(parts[1]))
		if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return "", fmt.Errorf("illegal archive entry path %q", hdr.Name)
		}

		target := filepath.Join(absDst, rel)
		if !strings.HasPrefix(target, absDst+string(os.PathSeparator)) {
			return "", fmt.Errorf("archive path escapes destination: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return "", err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return "", err
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, maxArchiveBytes-totalBytes+1))
			closeErr := f.Close()
			totalBytes += n
			if copyErr != nil {
				return "", copyErr
			}
			if closeErr != nil {
				return "", closeErr
			}
			if totalBytes > maxArchiveBytes {
				return "", fmt.Errorf("archive exceeds max extracted size (%d bytes)", maxArchiveBytes)
			}
		}
	}

	// GitHub tarball top directory ends with "-<short-sha>" (e.g. "lramosduarte-mockway-d2d7148")
	if idx := strings.LastIndexByte(topDirName, '-'); idx > 0 && idx < len(topDirName)-1 {
		return topDirName[idx+1:], nil
	}
	return "", nil
}

func (s *Syncer) nextSlotDir() string {
	s.mu.Lock()
	s.slot++
	n := s.slot
	s.mu.Unlock()
	return filepath.Join(s.cacheRoot, fmt.Sprintf("slot-%d", n))
}

func (s *Syncer) swapActiveDir(nextDir, commit, etag string) {
	s.mu.Lock()
	oldDir := s.activeDir
	s.activeDir = nextDir
	if commit != "" {
		s.commit = commit
	}
	if etag != "" {
		s.etag = etag
	}
	s.mu.Unlock()

	if oldDir != "" && oldDir != nextDir {
		_ = os.RemoveAll(oldDir)
	}
}

// VerifyWebhook authenticates a GitHub/GitLab/generic push webhook and reports whether it matches targetRef.
func VerifyWebhook(r *http.Request, body []byte, secret, targetRef string) (authorized bool, matchesRef bool) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return false, false
	}

	// 1. GitHub HMAC-SHA256: X-Hub-Signature-256: sha256=<hex>
	if sig := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256")); sig != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		authorized = subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) == 1
	} else if glToken := strings.TrimSpace(r.Header.Get("X-Gitlab-Token")); glToken != "" {
		// 2. GitLab token header
		authorized = subtle.ConstantTimeCompare([]byte(glToken), []byte(secret)) == 1
	} else if gen := strings.TrimSpace(r.Header.Get("X-Webhook-Secret")); gen != "" {
		// 3. Generic webhook secret header
		authorized = subtle.ConstantTimeCompare([]byte(gen), []byte(secret)) == 1
	}

	if !authorized {
		return false, false
	}

	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" || len(body) == 0 {
		return true, true
	}

	var payload struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || strings.TrimSpace(payload.Ref) == "" {
		return true, true
	}

	ref := strings.TrimSpace(payload.Ref)
	if ref == targetRef ||
		ref == "refs/heads/"+targetRef ||
		ref == "refs/tags/"+targetRef {
		return true, true
	}
	return true, false
}

func sanitizeRepoURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return raw
	}
	u.User = nil
	return u.String()
}
