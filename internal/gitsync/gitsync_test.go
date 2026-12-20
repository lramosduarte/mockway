package gitsync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/lramosduarte/mockway/internal/parser"
)

func TestSyncer_GoGitLocalRepoCloneNoOpAndUpdate(t *testing.T) {
	// Create a real local Git repository using go-git (no git CLI needed).
	originDir := t.TempDir()
	repo, err := git.PlainInit(originDir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}

	writeCommit := func(relPath, content, msg string) string {
		full := filepath.Join(originDir, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(relPath); err != nil {
			t.Fatal(err)
		}
		h, err := wt.Commit(msg, &git.CommitOptions{
			Author: &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()},
		})
		if err != nil {
			t.Fatal(err)
		}
		return h.String()
	}

	c1 := writeCommit("mocks/default/health.md", "---\nid: health\nmatch:\n  method: GET\n  path: /health\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"v\":1}\n```\n", "v1")

	syncer, err := New(Config{
		RepoURL: originDir,
		SubPath: "mocks",
	})
	if err != nil {
		t.Fatalf("New syncer: %v", err)
	}
	defer func() { _ = syncer.Close() }()

	// 1. Initial sync clones commit c1.
	changed, commit, err := syncer.Sync(context.Background())
	if err != nil || !changed || commit != c1 {
		t.Fatalf("initial Sync: changed=%v commit=%q want=%q err=%v", changed, commit, c1, err)
	}
	loaded, err := parser.LoadDirectory(syncer.MocksDir())
	if err != nil || len(loaded.Defaults) != 1 || !strings.Contains(loaded.Defaults[0].Response.Body, `"v":1`) {
		t.Fatalf("LoadDirectory after initial sync: err=%v defaults=%+v", err, loaded.Defaults)
	}

	// 2. Second sync with no upstream change hits ls-remote fast-path (changed=false).
	changed2, commit2, err := syncer.Sync(context.Background())
	if err != nil || changed2 || commit2 != c1 {
		t.Fatalf("no-op Sync: changed=%v commit=%q err=%v", changed2, commit2, err)
	}

	// 3. New commit on origin triggers update (changed=true).
	c2 := writeCommit("mocks/default/health.md", "---\nid: health\nmatch:\n  method: GET\n  path: /health\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n{\"v\":2}\n```\n", "v2")
	changed3, commit3, err := syncer.Sync(context.Background())
	if err != nil || !changed3 || commit3 != c2 {
		t.Fatalf("updated Sync: changed=%v commit=%q want=%q err=%v", changed3, commit3, c2, err)
	}
	loaded2, err := parser.LoadDirectory(syncer.MocksDir())
	if err != nil || len(loaded2.Defaults) != 1 || !strings.Contains(loaded2.Defaults[0].Response.Body, `"v":2`) {
		t.Fatalf("LoadDirectory after v2 sync: err=%v defaults=%+v", err, loaded2.Defaults)
	}
}

func TestSyncer_HTTPArchiveWithETagAndBearerAuth(t *testing.T) {
	makeTarGz := func(topDir, body string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		name := topDir + "/mocks/default/ping.md"
		content := []byte("---\nid: ping\nmatch:\n  method: GET\n  path: /ping\n---\n## Response\n```yaml\nstatus: 200\n```\n```json\n" + body + "\n```\n")
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(content)
		_ = tw.Close()
		_ = gz.Close()
		return buf.Bytes()
	}

	var version atomic.Int32
	version.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-pat" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		v := version.Load()
		etag := `"etag-v1"`
		if v == 2 {
			etag = `"etag-v2"`
		}
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
		if v == 1 {
			_, _ = w.Write(makeTarGz("org-repo-aaa111", `{"ver":1}`))
		} else {
			_, _ = w.Write(makeTarGz("org-repo-bbb222", `{"ver":2}`))
		}
	}))
	defer srv.Close()

	syncer, err := New(Config{
		RepoURL:        "https://github.com/org/repo",
		SubPath:        "mocks",
		Token:          "secret-pat",
		ArchiveBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syncer.Close() }()

	// 1. Initial download -> 200 OK
	changed, commit, err := syncer.Sync(context.Background())
	if err != nil || !changed || commit != "aaa111" {
		t.Fatalf("archive sync #1: changed=%v commit=%q err=%v", changed, commit, err)
	}
	// 2. Same ETag -> 304 Not Modified (changed=false)
	changed2, commit2, err := syncer.Sync(context.Background())
	if err != nil || changed2 || commit2 != "aaa111" {
		t.Fatalf("archive sync #2 (304): changed=%v commit=%q err=%v", changed2, commit2, err)
	}
	// 3. Updated ETag -> 200 OK (changed=true)
	version.Store(2)
	changed3, commit3, err := syncer.Sync(context.Background())
	if err != nil || !changed3 || commit3 != "bbb222" {
		t.Fatalf("archive sync #3: changed=%v commit=%q err=%v", changed3, commit3, err)
	}
	if st := syncer.Status(); st.Transport != "http-archive" || st.Commit != "bbb222" {
		t.Fatalf("unexpected syncer status: %+v", st)
	}
}

func TestVerifyWebhook(t *testing.T) {
	secret := "whsec_test_123"
	body := []byte(`{"ref":"refs/heads/main"}`)

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	goodSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	// Valid GitHub HMAC + matching branch
	req := httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", goodSig)
	ok, branchMatch := VerifyWebhook(req, body, secret, "main")
	if !ok || !branchMatch {
		t.Fatalf("expected valid GitHub HMAC + branch match, got ok=%v branch=%v", ok, branchMatch)
	}

	// Valid GitHub HMAC + non-matching branch
	ok, branchMatch = VerifyWebhook(req, body, secret, "staging")
	if !ok || branchMatch {
		t.Fatalf("expected valid auth + branch mismatch, got ok=%v branch=%v", ok, branchMatch)
	}

	// Invalid GitHub HMAC
	badReq := httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", bytes.NewReader(body))
	badReq.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	if ok, _ := VerifyWebhook(badReq, body, secret, "main"); ok {
		t.Fatalf("expected invalid signature rejection")
	}

	// Valid GitLab token
	glReq := httptest.NewRequest(http.MethodPost, "/_admin/webhooks/git", bytes.NewReader(body))
	glReq.Header.Set("X-Gitlab-Token", secret)
	if ok, bm := VerifyWebhook(glReq, body, secret, "main"); !ok || !bm {
		t.Fatalf("expected valid GitLab token")
	}
}
