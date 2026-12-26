package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCompareCommitsAllForges(t *testing.T) {
	ctx := context.Background()

	t.Run("github", func(t *testing.T) {
		orig := githubHTTPClient.Transport
		defer func() { githubHTTPClient.Transport = orig }()
		githubHTTPClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/repos/o/r/compare/aaa...bbb" {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("404")), Header: make(http.Header)}, nil
			}
			body := `{"files":[{"filename":"app.go","status":"modified","additions":3,"deletions":1,"patch":"@@ -1,2 +1,4 @@\n package main\n-var a = 1\n+var a = 2\n+var b = 3"}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		g := &GitHubProvider{}
		tg := PRTarget{Provider: "github", Host: "github.com", Owner: "o", Repo: "r", Number: 7}
		files, err := g.CompareCommits(ctx, tg, "tok", "aaa", "bbb")
		if err != nil || len(files) != 1 || files[0].Path != "app.go" || files[0].Status != "M" || !strings.Contains(files[0].Patch, "+var b = 3") {
			t.Fatalf("github compare = %+v, err=%v", files, err)
		}
	})

	t.Run("gitlab", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/repository/compare") || r.URL.Query().Get("from") != "aaa" || r.URL.Query().Get("to") != "bbb" {
				w.WriteHeader(404)
				return
			}
			io.WriteString(w, `{"diffs":[{"old_path":"x.go","new_path":"x.go","new_file":true,"diff":"@@ -0,0 +1 @@\n+package x"}]}`)
		}))
		defer srv.Close()
		orig := gitlabAPIBase
		gitlabAPIBase = func(string) string { return srv.URL + "/api/v4" }
		defer func() { gitlabAPIBase = orig }()

		g := &GitLabProvider{}
		tg := PRTarget{Provider: "gitlab", Host: "gitlab.test", Owner: "grp", Repo: "app", Number: 4}
		files, err := g.CompareCommits(ctx, tg, "tok", "aaa", "bbb")
		if err != nil || len(files) != 1 || files[0].Path != "x.go" || files[0].Status != "A" {
			t.Fatalf("gitlab compare = %+v, err=%v", files, err)
		}
	})

	t.Run("gitea", func(t *testing.T) {
		_, tg := fakeGitea(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api/v1/repos/o/r/compare/aaa...bbb": reply(200, `{"files":[{"filename":"g.go","status":"modified","additions":1,"deletions":0,"patch":"@@ -1 +1,2 @@\n package g\n+var k = 1"}]}`),
		})
		g := &GiteaProvider{}
		files, err := g.CompareCommits(ctx, tg, "tok", "aaa", "bbb")
		if err != nil || len(files) != 1 || files[0].Path != "g.go" || files[0].Status != "M" {
			t.Fatalf("gitea compare = %+v, err=%v", files, err)
		}
	})

	t.Run("bitbucket", func(t *testing.T) {
		_, tg := fakeBitbucket(t, bbRoutes(map[string]func(http.ResponseWriter, *http.Request){
			"GET /2.0/repositories/ws/r/diff/bbb..aaa": reply(200, "diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -1 +1,2 @@\n package c\n+var v = 1\n"),
		}))
		b := &BitbucketProvider{}
		files, err := b.CompareCommits(ctx, tg, "tok", "aaa", "bbb")
		if err != nil || len(files) != 1 || files[0].Path != "c.go" || !strings.Contains(files[0].Patch, "+var v = 1") {
			t.Fatalf("bitbucket compare = %+v, err=%v", files, err)
		}
	})
}

func TestPRFileClassificationAndAssetPatterns(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	patterns := parseAssetPatterns(prAssetPatternString())
	cases := map[string]string{
		"src/main.go":                  "code",
		"pkg/auth_test.go":             "tests",
		"web/src/foo.test.js":          "tests",
		"tests/integration/run.py":     "tests",
		"Assets/Textures/hero.png":     "assets",
		"Assets/Scenes/Main.unity":     "assets",
		"Content/Maps/Level.umap":      "assets",
		"package-lock.json":            "assets",
		"go.sum":                       "assets",
		"dist/bundle.min.js":           "assets",
	}
	for p, want := range cases {
		if got := classifyPRPath(p, patterns); got != want {
			t.Errorf("classifyPRPath(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestPRViewedPersistenceAndIncrementalAPI(t *testing.T) {
	orig := githubHTTPClient.Transport
	defer func() { githubHTTPClient.Transport = orig }()
	githubHTTPClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/o/r/pulls/9":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"number":9,"title":"Inc PR","state":"open","user":{"login":"ana"},"base":{"ref":"main"},"head":{"ref":"feat","sha":"sha2"}}`)), Header: make(http.Header)}, nil
		case "/repos/o/r":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"permissions":{"push":true}}`)), Header: make(http.Header)}, nil
		case "/repos/o/r/pulls/9/files":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[
				{"filename":"main.go","status":"modified","additions":2,"deletions":0,"patch":"@@ -1 +1,3 @@\n package main\n+var a = 1\n+var b = 2"},
				{"filename":"hero.png","status":"added","additions":0,"deletions":0,"patch":""}
			]`)), Header: make(http.Header)}, nil
		case "/repos/o/r/compare/sha1...sha2":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"files":[{"filename":"main.go","status":"modified","additions":1,"deletions":0,"patch":"@@ -1,2 +1,3 @@\n package main\n var a = 1\n+var b = 2"}]}`)), Header: make(http.Header)}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("404")), Header: make(http.Header)}, nil
		}
	})

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "tok")

	tg := PRTarget{Provider: "github", Host: "github.com", Owner: "o", Repo: "r", Number: 9, URL: "https://github.com/o/r/pull/9"}
	pr, err := openFastPR(context.Background(), &GitHubProvider{}, tg, nil)
	if err != nil {
		t.Fatalf("openFastPR: %v", err)
	}
	defer pr.Close()

	ix := NewIndex(pr.Root())
	s := NewServer(ix, nil)
	s.SetPR(pr)

	// Mark main.go viewed and confirm persisted hash matches current hash.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/pr/viewed", strings.NewReader(`{"path":"main.go","viewed":true}`))
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:7777")
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/api/pr/viewed status=%d body=%s", rec.Code, rec.Body.String())
	}
	var viewedResp struct {
		OK          bool              `json:"ok"`
		ViewedFiles map[string]string `json:"viewedFiles"`
		FileHashes  map[string]string `json:"fileHashes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &viewedResp); err != nil {
		t.Fatal(err)
	}
	if !viewedResp.OK || viewedResp.ViewedFiles["main.go"] == "" || viewedResp.ViewedFiles["main.go"] != viewedResp.FileHashes["main.go"] {
		t.Fatalf("unexpected viewed response: %+v", viewedResp)
	}

	// Mark reviewed at sha1, then query incremental diff sha1..sha2.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/pr/mark-reviewed", strings.NewReader(`{"sha":"sha1"}`))
	req2.Host = "127.0.0.1:7777"
	req2.Header.Set("Origin", "http://127.0.0.1:7777")
	s.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("/api/pr/mark-reviewed status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	code, inc := get(t, s, "/api/pr/incremental")
	if code != 200 || inc["base"] != "sha1" || inc["head"] != "sha2" {
		t.Fatalf("/api/pr/incremental = %d %v", code, inc)
	}
	files, _ := inc["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("expected 1 incremental file, got %v", inc["files"])
	}

	// Incremental /api/diff?path=main.go&base=sha1&ref=sha2 returns the incremental patch.
	code, diffResp := get(t, s, "/api/diff?path=main.go&base=sha1&ref=sha2")
	if code != 200 || diffResp["available"] != true || !strings.Contains(diffResp["diff"].(string), "+var b = 2") {
		t.Fatalf("incremental /api/diff = %d %v", code, diffResp)
	}
}

func TestValidGitRefAndCompareFilesAPI(t *testing.T) {
	for _, good := range []string{"HEAD", "HEAD~1", "main", "origin/main", "abc1234", "v1.0.0-rc1", "feat/foo_bar"} {
		if !validGitRef(good) {
			t.Errorf("validGitRef(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "-exec", "--all", "a..b", "a b", "foo;rm -rf"} {
		if validGitRef(bad) {
			t.Errorf("validGitRef(%q) = true, want false", bad)
		}
	}

	if !gitInstalled() {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	t.Cleanup(func() {
		filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	gitTestRun(t, dir, "init", "-q", "-b", "main")
	for _, cfg := range [][2]string{{"user.email", "t@example.com"}, {"user.name", "T"}, {"commit.gpgsign", "false"}} {
		gitTestRun(t, dir, "config", cfg[0], cfg[1])
	}
	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nvar x = 1\n"), 0o644)
	gitTestRun(t, dir, "add", ".")
	gitTestRun(t, dir, "commit", "-qm", "c1")
	c1 := strings.TrimSpace(gitTestRun(t, dir, "rev-parse", "HEAD"))

	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nvar x = 2\nvar y = 3\n"), 0o644)
	gitTestRun(t, dir, "add", ".")
	gitTestRun(t, dir, "commit", "-qm", "c2")
	c2 := strings.TrimSpace(gitTestRun(t, dir, "rev-parse", "HEAD"))

	ix := NewIndex(dir)
	ix.Build()
	s := NewServer(ix, nil)

	code, m := get(t, s, "/api/compare/files?base="+c1+"&head="+c2)
	if code != 200 {
		t.Fatalf("/api/compare/files = %d %v", code, m)
	}
	files, _ := m["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("expected 1 compared file, got %v", m)
	}

	// Rejects invalid refs safely.
	code, _ = get(t, s, "/api/compare/files?base=--exec&head=HEAD")
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid base ref, got %d", code)
	}

	// /api/compare/refs lists recent commits and presets.
	code, refs := get(t, s, "/api/compare/refs")
	if code != 200 {
		t.Fatalf("/api/compare/refs = %d %v", code, refs)
	}
	commits, _ := refs["commits"].([]any)
	if len(commits) < 2 {
		t.Fatalf("expected at least 2 commits in /api/compare/refs, got %v", refs)
	}
}

func TestParseAISuggestions(t *testing.T) {
	raw := "Here are the findings:\n```json\n[\n  {\"path\":\"pkg/a.go\",\"line\":14,\"side\":\"RIGHT\",\"severity\":\"error\",\"title\":\"Nil dereference\",\"comment\":\"Check err before dereferencing resp.\",\"suggestedFix\":\"if err != nil { return err }\",},\n  {\"line\":0,\"severity\":\"warn\",\"body\":\"Consider closing the file handle.\"}\n]\n```\n"
	sugs := parseAISuggestions(raw, "pkg/default.go", "RIGHT", 20)
	if len(sugs) != 2 {
		t.Fatalf("expected 2 suggestions, got %d: %+v", len(sugs), sugs)
	}
	if sugs[0].Path != "pkg/a.go" || sugs[0].Line != 14 || sugs[0].Severity != "bug" || sugs[0].Title != "Nil dereference" {
		t.Fatalf("unexpected sug[0]: %+v", sugs[0])
	}
	if sugs[1].Path != "pkg/default.go" || sugs[1].Line != 20 || sugs[1].Severity != "warning" {
		t.Fatalf("unexpected sug[1]: %+v", sugs[1])
	}

	// Also handle stream-json event envelopes and prose with markdown [links].
	streamRaw := "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"See [docs](https://example.com).\\n```json[{\\\"path\\\":\\\"a.go\\\",\\\"line\\\":5,\\\"severity\\\":\\\"bug\\\",\\\"comment\\\":\\\"Race condition.\\\"}]```\"}]}}\n"
	unwrapped := extractHarnessText("claude", streamRaw)
	sugs2 := parseAISuggestions(unwrapped, "", "RIGHT", 1)
	if len(sugs2) != 1 || sugs2[0].Path != "a.go" || sugs2[0].Line != 5 || sugs2[0].Severity != "bug" {
		t.Fatalf("stream-json suggestions = %+v (unwrapped=%q)", sugs2, unwrapped)
	}
}

func TestPreparePromptForExecOverflowGuard(t *testing.T) {
	short := "short prompt"
	got, cleanup := preparePromptForExec(short)
	defer cleanup()
	if got != short {
		t.Fatalf("short prompt modified: %q", got)
	}
	huge := strings.Repeat("a", windowsPromptArgLimit+5000)
	got2, cleanup2 := preparePromptForExec(huge)
	defer cleanup2()
	if len(got2) > windowsPromptArgLimit && strings.Contains(got2, "px0-prompt-") {
		t.Fatalf("pointer prompt too long: %d", len(got2))
	}
}

func TestVerifyDetectAndRun(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"scripts":{"test":"vitest","check":"tsc"}}`), 0o644)
	os.WriteFile(filepath.Join(dir, "Makefile"), []byte("test:\n\tgo test ./...\n"), 0o644)

	sugs := detectVerifySuggestions(dir)
	if len(sugs) < 3 {
		t.Fatalf("expected at least 3 suggestions, got %+v", sugs)
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ix := NewIndex(dir)
	s := NewServer(ix, nil)

	// Run a simple cross-platform command and wait for completion.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/verify/run", strings.NewReader(`{"command":"echo px0-verify-ok","save":true}`))
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:7777")
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/api/verify/run status=%d body=%s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := s.verify.Snapshot()
		if !snap.Running {
			if !snap.OK || !strings.Contains(snap.Output, "px0-verify-ok") {
				t.Fatalf("verify run failed: %+v", snap)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("verify run timed out")
}

func TestUnderstandingPromptIncludesPRDiff(t *testing.T) {
	p := buildUnderstandingFlowPrompt("How does auth work?", "auth.go", 10, 20, "### auth.go\n@@ -10 +10,2 @@\n+checkToken()\n")
	for _, want := range []string{"PR / CHANGES DIFF CONTEXT", "### auth.go", `"change": "added | modified | removed | unchanged"`} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestFastPRModeAuditFixes(t *testing.T) {
	orig := githubHTTPClient.Transport
	defer func() { githubHTTPClient.Transport = orig }()
	githubHTTPClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/o/r/pulls/11":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"number":11,"title":"Fast Audit PR","state":"open","user":{"login":"ana"},"base":{"ref":"main"},"head":{"ref":"feat","sha":"sha2"}}`)), Header: make(http.Header)}, nil
		case "/repos/o/r":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"permissions":{"push":true}}`)), Header: make(http.Header)}, nil
		case "/repos/o/r/pulls/11/files":
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[
				{"filename":"main.go","status":"modified","additions":2,"deletions":0,"patch":"@@ -1 +1,3 @@\n package main\n+var a = 1\n+var b = 2"}
			]`)), Header: make(http.Header)}, nil
		case "/repos/o/r/contents/main.go":
			ref := req.URL.Query().Get("ref")
			body := "package main\nvar a = 1\nvar b = 2\n"
			if ref == "sha1" {
				body = "package main\nvar a = 1\n"
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("404")), Header: make(http.Header)}, nil
		}
	})

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "tok")

	tg := PRTarget{Provider: "github", Host: "github.com", Owner: "o", Repo: "r", Number: 11, URL: "https://github.com/o/r/pull/11"}
	pr, err := openFastPR(context.Background(), &GitHubProvider{}, tg, nil)
	if err != nil {
		t.Fatalf("openFastPR: %v", err)
	}
	defer pr.Close()

	// 1. Rewritten() must be false in -fast mode (must not block Approve/Merge with 409).
	if pr.Rewritten() {
		t.Fatal("expected pr.Rewritten() == false in -fast mode")
	}

	ix := NewIndex(pr.Root())
	ix.LoadVirtualPRFiles(pr.FastFiles())
	gw := NewGitWatcher(ix)
	s := NewServer(ix, nil)
	s.gitWatcher = gw
	s.SetPR(pr)

	// 2. GitWatcher.Subscribe() and /api/git/refresh preserve git:true + PR statuses.
	ch, unsub := gw.Subscribe()
	defer unsub()
	select {
	case msg := <-ch:
		raw := string(msg)
		idx := strings.Index(raw, "data: ")
		if idx < 0 {
			t.Fatalf("unexpected SSE payload: %q", raw)
		}
		payload := strings.TrimSpace(raw[idx+len("data: "):])
		var ev struct {
			Git      bool              `json:"git"`
			Statuses map[string]string `json:"statuses"`
		}
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			t.Fatalf("unmarshal git watcher payload: %v (raw=%q)", err, raw)
		}
		if !ev.Git || ev.Statuses["main.go"] != "M" {
			t.Fatalf("expected virtual PR git payload, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial GitWatcher payload")
	}

	code, refresh := get(t, s, "/api/git/refresh")
	if code != 200 || refresh["git"] != true {
		t.Fatalf("/api/git/refresh in -fast mode = %d %v", code, refresh)
	}

	// 3. /api/git/sync-state does not report rewritten:true in -fast mode.
	code, syncState := get(t, s, "/api/git/sync-state")
	if code != 200 || syncState["rewritten"] == true {
		t.Fatalf("/api/git/sync-state in -fast mode = %d %v", code, syncState)
	}

	// 4. Multiple compare ranges do not clobber each other in rangeCache.
	pr.StoreRangeDiffs("sha1", "sha2", []PRFileDiff{{
		Path:   "main.go",
		Status: "M",
		Patch:  "@@ -1,2 +1,3 @@\n package main\n var a = 1\n+var b = 2",
	}})
	pr.StoreRangeDiffs("sha0", "sha1", []PRFileDiff{{
		Path:   "other.go",
		Status: "A",
		Patch:  "@@ -0,0 +1 @@\n+package other",
	}})
	if d, ok := pr.IncrementalDiff("sha1", "sha2", "main.go"); !ok || !strings.Contains(d.Patch, "+var b = 2") {
		t.Fatalf("sha1..sha2 range was clobbered: ok=%v diff=%+v", ok, d)
	}
	if d, ok := pr.IncrementalDiff("sha0", "sha1", "other.go"); !ok || !strings.Contains(d.Patch, "+package other") {
		t.Fatalf("sha0..sha1 range missing: ok=%v diff=%+v", ok, d)
	}

	// 5. /api/gutter respects base & ref in -fast mode.
	code, gutter := get(t, s, "/api/gutter?path=main.go&base=sha1&ref=sha2")
	if code != 200 || gutter["available"] != true {
		t.Fatalf("/api/gutter in -fast mode = %d %v", code, gutter)
	}
	added, _ := gutter["added"].([]any)
	if len(added) != 1 || added[0].(float64) != 3 {
		t.Fatalf("expected added=[3] from sha1..sha2 gutter, got %v", gutter)
	}

	// 6. /api/file respects ref & base in -fast mode (fetches at ref=sha1, 23 bytes vs 33 bytes at head).
	code, fileResp := get(t, s, "/api/file?path=main.go&base=sha0&ref=sha1")
	if code != 200 || fileResp["size"].(float64) != 23 {
		t.Fatalf("/api/file at ref=sha1 = %d %v", code, fileResp)
	}
}

func TestLocalGutterWithBaseAndRef(t *testing.T) {
	if !gitInstalled() {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	t.Cleanup(func() {
		filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	gitTestRun(t, dir, "init", "-q", "-b", "main")
	for _, cfg := range [][2]string{{"user.email", "t@example.com"}, {"user.name", "T"}, {"commit.gpgsign", "false"}} {
		gitTestRun(t, dir, "config", cfg[0], cfg[1])
	}
	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nvar x = 1\n"), 0o644)
	gitTestRun(t, dir, "add", ".")
	gitTestRun(t, dir, "commit", "-qm", "c1")
	c1 := strings.TrimSpace(gitTestRun(t, dir, "rev-parse", "HEAD"))

	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\nvar x = 1\nvar y = 2\n"), 0o644)
	gitTestRun(t, dir, "add", ".")
	gitTestRun(t, dir, "commit", "-qm", "c2")
	c2 := strings.TrimSpace(gitTestRun(t, dir, "rev-parse", "HEAD"))

	ix := NewIndex(dir)
	ix.Build()
	s := NewServer(ix, nil)

	code, gutter := get(t, s, "/api/gutter?path=a.go&base="+c1+"&ref="+c2)
	if code != 200 || gutter["available"] != true {
		t.Fatalf("/api/gutter base..ref = %d %v", code, gutter)
	}
	added, _ := gutter["added"].([]any)
	if len(added) != 1 || added[0].(float64) != 3 {
		t.Fatalf("expected added=[3], got %v", gutter)
	}
}

func TestVerifyCancelExitCode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ix := NewIndex(dir)
	s := NewServer(ix, nil)

	sleepCmd := "sleep 10"
	if runtime.GOOS == "windows" {
		sleepCmd = "powershell -NoProfile -Command Start-Sleep -Seconds 10"
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/verify/run", strings.NewReader(`{"command":"`+sleepCmd+`"}`))
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:7777")
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/api/verify/run status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Wait briefly for process to start, then cancel.
	time.Sleep(150 * time.Millisecond)
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/verify/cancel", strings.NewReader(`{}`))
	req2.Host = "127.0.0.1:7777"
	req2.Header.Set("Origin", "http://127.0.0.1:7777")
	s.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("/api/verify/cancel status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := s.verify.Snapshot()
		if !snap.Running {
			if snap.ExitCode != 130 || snap.Error != "cancelled" {
				t.Fatalf("expected exitCode=130 error=cancelled, got %+v", snap)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("cancelled verify command did not terminate promptly")
}
