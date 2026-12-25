package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// AISuggestion is a structured inline PR comment suggested by a coding harness,
// ready to be inserted as an editable PR draft comment in one click.
type AISuggestion struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	Line         int    `json:"line"`
	Side         string `json:"side"`     // "RIGHT" | "LEFT"
	Severity     string `json:"severity"` // "bug" | "warning" | "nit" | "question"
	Title        string `json:"title"`
	Comment      string `json:"comment"`
	SuggestedFix string `json:"suggestedFix,omitempty"`
}

// AIReviewRun tracks one AI comment-suggestion or PR review pass.
type AIReviewRun struct {
	ID          string         `json:"id"`
	CacheKey    string         `json:"cacheKey"`
	JobID       int64          `json:"jobId"`
	Scope       string         `json:"scope"` // "selection" | "file" | "pr"
	Path        string         `json:"path,omitempty"`
	L1          int            `json:"l1,omitempty"`
	L2          int            `json:"l2,omitempty"`
	HeadSHA     string         `json:"headSha,omitempty"`
	Harness     string         `json:"harness,omitempty"`
	Model       string         `json:"model,omitempty"`
	Running     bool           `json:"running"`
	Error       string         `json:"error,omitempty"`
	Suggestions []AISuggestion `json:"suggestions"`
	RawOutput   string         `json:"rawOutput,omitempty"`
	CreatedAt   int64          `json:"createdAt"`
	DurationMs  int64          `json:"durationMs"`
}

type aiReviewManager struct {
	mu      sync.Mutex
	byKey   map[string]*AIReviewRun
	byID    map[string]*AIReviewRun
	latest  string
	seq     int64
}

func newAIReviewManager() *aiReviewManager {
	return &aiReviewManager{
		byKey: map[string]*AIReviewRun{},
		byID:  map[string]*AIReviewRun{},
	}
}

func cloneAIReviewRun(r *AIReviewRun) *AIReviewRun {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Suggestions = append([]AISuggestion(nil), r.Suggestions...)
	return &cp
}

func (m *aiReviewManager) getByKey(key string) *AIReviewRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneAIReviewRun(m.byKey[key])
}

func (m *aiReviewManager) getByID(id string) *AIReviewRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == "" {
		return cloneAIReviewRun(m.byID[m.latest])
	}
	return cloneAIReviewRun(m.byID[id])
}

func (m *aiReviewManager) listAll() []*AIReviewRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*AIReviewRun, 0, len(m.byID))
	for _, r := range m.byID {
		out = append(out, cloneAIReviewRun(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

func (m *aiReviewManager) store(r *AIReviewRun) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byKey[r.CacheKey] = r
	m.byID[r.ID] = r
	m.latest = r.ID
}

var (
	reJSONFence    = regexp.MustCompile("(?is)```(?:json)?\\s*\\n([\\s\\S]*?)```")
	reTrailComma   = regexp.MustCompile(`,\s*([}\]])`)
)

// parseAISuggestions extracts structured AISuggestion items from a harness's
// stdout (tolerating surrounding prose, fenced ```json blocks, and trailing commas).
func parseAISuggestions(raw, defaultPath, defaultSide string, defaultLine int) []AISuggestion {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []AISuggestion{}
	}
	var candidates []string
	for _, m := range reJSONFence.FindAllStringSubmatch(raw, -1) {
		if len(m) == 2 {
			candidates = append(candidates, strings.TrimSpace(m[1]))
		}
	}
	if i := strings.IndexByte(raw, '['); i >= 0 {
		if j := strings.LastIndexByte(raw, ']'); j > i {
			candidates = append(candidates, raw[i:j+1])
		}
	}
	if i := strings.IndexByte(raw, '{'); i >= 0 {
		if j := strings.LastIndexByte(raw, '}'); j > i {
			candidates = append(candidates, raw[i:j+1])
		}
	}

	type rawItem struct {
		Path         string `json:"path"`
		File         string `json:"file"`
		Line         int    `json:"line"`
		Side         string `json:"side"`
		Severity     string `json:"severity"`
		Title        string `json:"title"`
		Comment      string `json:"comment"`
		Body         string `json:"body"`
		SuggestedFix string `json:"suggestedFix"`
	}

	tryParse := func(text string) ([]rawItem, bool) {
		cleaned := reTrailComma.ReplaceAllString(strings.TrimSpace(text), "$1")
		var arr []rawItem
		if json.Unmarshal([]byte(cleaned), &arr) == nil && arr != nil {
			return arr, true
		}
		var wrapped struct {
			Suggestions []rawItem `json:"suggestions"`
			Findings    []rawItem `json:"findings"`
			Comments    []rawItem `json:"comments"`
		}
		if json.Unmarshal([]byte(cleaned), &wrapped) == nil {
			switch {
			case len(wrapped.Suggestions) > 0:
				return wrapped.Suggestions, true
			case len(wrapped.Findings) > 0:
				return wrapped.Findings, true
			case len(wrapped.Comments) > 0:
				return wrapped.Comments, true
			}
		}
		return nil, false
	}

	for i := len(candidates) - 1; i >= 0; i-- {
		items, ok := tryParse(candidates[i])
		if !ok {
			continue
		}
		out := make([]AISuggestion, 0, len(items))
		for idx, it := range items {
			comment := strings.TrimSpace(it.Comment)
			if comment == "" {
				comment = strings.TrimSpace(it.Body)
			}
			if comment == "" {
				continue
			}
			p := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(it.Path), "\\", "/"), "/")
			if p == "" {
				p = strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(it.File), "\\", "/"), "/")
			}
			if p == "" {
				p = defaultPath
			}
			line := it.Line
			if line <= 0 {
				line = defaultLine
			}
			if line <= 0 {
				line = 1
			}
			side := strings.ToUpper(strings.TrimSpace(it.Side))
			if side != "LEFT" && side != "RIGHT" {
				if defaultSide == "LEFT" {
					side = "LEFT"
				} else {
					side = "RIGHT"
				}
			}
			sev := strings.ToLower(strings.TrimSpace(it.Severity))
			switch sev {
			case "bug", "warning", "nit", "question":
			case "error", "critical", "high":
				sev = "bug"
			case "medium", "warn":
				sev = "warning"
			default:
				sev = "nit"
			}
			title := strings.TrimSpace(it.Title)
			if title == "" {
				title = firstLineTrimmed(comment, 72)
			}
			h := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%d|%s|%s", idx, p, line, side, comment)))
			out = append(out, AISuggestion{
				ID:           hex.EncodeToString(h[:6]),
				Path:         p,
				Line:         line,
				Side:         side,
				Severity:     sev,
				Title:        title,
				Comment:      comment,
				SuggestedFix: strings.TrimSpace(it.SuggestedFix),
			})
		}
		return out
	}
	return []AISuggestion{}
}

func firstLineTrimmed(s string, maxLen int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if len(s) > maxLen {
		return s[:maxLen-1] + "…"
	}
	return s
}

func buildAISuggestPrompt(scope, prTitle, prBase, prHead, targetPath string, l1, l2 int, side, instruction, diffPayload string) string {
	var b strings.Builder
	b.WriteString("You are a senior code reviewer helping review a pull request. Do NOT edit any files.\n")
	if prTitle != "" {
		fmt.Fprintf(&b, "PR: %s (%s -> %s)\n", prTitle, prHead, prBase)
	}
	switch scope {
	case "selection":
		fmt.Fprintf(&b, "SCOPE: Focus specifically on `%s` lines L%d-L%d (side: %s) within the diff below.\n", targetPath, l1, l2, side)
	case "file":
		fmt.Fprintf(&b, "SCOPE: Review the diff of `%s`.\n", targetPath)
	default:
		b.WriteString("SCOPE: Review the full pull request diff below and identify high-signal bugs, edge cases, security/concurrency issues, or maintainability improvements.\n")
	}
	if strings.TrimSpace(instruction) != "" {
		fmt.Fprintf(&b, "REVIEWER FOCUS: %s\n", strings.TrimSpace(instruction))
	}
	b.WriteString(`
Return ONLY a single fenced ` + "```json" + ` array matching this exact schema (return [] if there are no meaningful issues):
` + "```json" + `
[
  {
    "path": "relative/path/to/file.ext",
    "line": 42,
    "side": "RIGHT",
    "severity": "bug | warning | nit | question",
    "title": "Short 4-8 word finding title",
    "comment": "Clear, constructive inline PR review comment ready to post as-is.",
    "suggestedFix": "Optional brief fix note or code snippet."
  }
]
` + "```" + `
RULES:
- Every "path" and 1-based "line" MUST correspond to a real line in the diff ("RIGHT" for added/context lines, "LEFT" for removed lines).
- Be concise, accurate, and high-signal (avoid generic praise or trivial style noise). Aim for 1-8 focused suggestions.
- Output ONLY the fenced JSON array. No prose before or after.

DIFF:
`)
	b.WriteString("```diff\n")
	b.WriteString(diffPayload)
	if !strings.HasSuffix(diffPayload, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("```\n")
	return b.String()
}

func (s *Server) collectAISuggestDiff(scope, rel string, excludeAssets bool) string {
	patterns := parseAssetPatterns(prAssetPatternString())
	const maxBytes = 48 << 10
	var b strings.Builder

	appendFileDiff := func(path, diff string) {
		if strings.TrimSpace(diff) == "" || b.Len() >= maxBytes {
			return
		}
		remain := maxBytes - b.Len()
		if len(diff) > remain {
			diff = diff[:remain] + "\n...[diff truncated]...\n"
		}
		fmt.Fprintf(&b, "### %s\n%s\n", path, diff)
	}

	if scope == "selection" || scope == "file" {
		if s.pr != nil && s.pr.IsFast() {
			if fd, ok := s.pr.FastDiff(rel); ok {
				appendFileDiff(rel, fd.Patch)
			}
			return b.String()
		}
		diffBase := s.getDiffBase()
		prHeadSHA := s.getPRHeadSHA()
		diff := ""
		if s.pr != nil && prHeadSHA != "" {
			diff = gitDiffBetween(s.ix.Root(), rel, diffBase, prHeadSHA)
		}
		if diff == "" {
			diff = gitDiffAgainst(s.ix.Root(), rel, diffBase)
		}
		appendFileDiff(rel, diff)
		return b.String()
	}

	// Full PR scope
	if s.pr != nil && s.pr.IsFast() {
		for _, f := range s.pr.FastFiles() {
			if excludeAssets && isAssetPath(f.Path, patterns) {
				continue
			}
			appendFileDiff(f.Path, f.Patch)
			if b.Len() >= maxBytes {
				break
			}
		}
		return b.String()
	}
	files := s.ix.PRFiles()
	if len(files) == 0 {
		files = s.ix.GitStatusMap()
	}
	names := make([]string, 0, len(files))
	for p := range files {
		if excludeAssets && isAssetPath(p, patterns) {
			continue
		}
		names = append(names, p)
	}
	sort.Strings(names)
	diffBase := s.getDiffBase()
	prHeadSHA := s.getPRHeadSHA()
	for _, p := range names {
		diff := ""
		if s.pr != nil && prHeadSHA != "" {
			diff = gitDiffBetween(s.ix.Root(), p, diffBase, prHeadSHA)
		}
		if diff == "" {
			diff = gitDiffAgainst(s.ix.Root(), p, diffBase)
		}
		appendFileDiff(p, diff)
		if b.Len() >= maxBytes {
			break
		}
	}
	return b.String()
}

// handlePRAISuggestComments dispatches the selected coding harness to suggest
// structured inline PR review comments for a selection, file, or entire PR.
func (s *Server) handlePRAISuggestComments(w http.ResponseWriter, r *http.Request) {
	if !localPost(w, r) {
		return
	}
	if s.agent == nil {
		fail(w, http.StatusServiceUnavailable, "coding harness is disabled")
		return
	}
	var body struct {
		Scope         string `json:"scope"` // "selection" | "file" | "pr"
		Path          string `json:"path"`
		L1            int    `json:"l1"`
		L2            int    `json:"l2"`
		Side          string `json:"side"`
		Instruction   string `json:"instruction"`
		ExcludeAssets *bool  `json:"excludeAssets"`
		Force         bool   `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	scope := strings.ToLower(strings.TrimSpace(body.Scope))
	if scope != "selection" && scope != "file" {
		scope = "pr"
	}
	rel := ""
	if scope == "selection" || scope == "file" {
		var ok bool
		_, rel, ok = s.resolvePath(body.Path)
		if !ok || rel == "" {
			fail(w, http.StatusBadRequest, "valid path is required")
			return
		}
	}
	excl := true
	if body.ExcludeAssets != nil {
		excl = *body.ExcludeAssets
	}
	side := strings.ToUpper(strings.TrimSpace(body.Side))
	if side != "LEFT" {
		side = "RIGHT"
	}

	headSHA := s.getPRHeadSHA()
	prTitle, prBase, prHead := "", "", ""
	if s.pr != nil {
		s.pr.mu.Lock()
		prTitle, prBase, prHead = s.pr.meta.Title, s.pr.meta.BaseRef, s.pr.meta.HeadRef
		s.pr.mu.Unlock()
	}

	cacheKey := fmt.Sprintf("%s|%s|%s|%d|%d|%v|%s", headSHA, scope, rel, body.L1, body.L2, excl, strings.TrimSpace(body.Instruction))
	if !body.Force {
		if existing := s.aiReview.getByKey(cacheKey); existing != nil && (existing.Running || existing.Error == "") {
			writeJSON(w, existing)
			return
		}
	}

	diffPayload := s.collectAISuggestDiff(scope, rel, excl)
	if strings.TrimSpace(diffPayload) == "" {
		fail(w, http.StatusBadRequest, "no diff content available to review")
		return
	}
	prompt := buildAISuggestPrompt(scope, prTitle, prBase, prHead, rel, body.L1, body.L2, side, body.Instruction, diffPayload)
	label := "AI PR review"
	if rel != "" {
		label = "AI comment suggestions · " + rel
	}
	job, err := s.agent.StartPrompt(label, prompt)
	if err != nil {
		status := http.StatusInternalServerError
		if err == errAgentNone {
			status = http.StatusPreconditionRequired
		}
		fail(w, status, err.Error())
		return
	}

	s.aiReview.mu.Lock()
	s.aiReview.seq++
	runID := fmt.Sprintf("air-%d", s.aiReview.seq)
	s.aiReview.mu.Unlock()

	run := &AIReviewRun{
		ID:          runID,
		CacheKey:    cacheKey,
		JobID:       job.ID,
		Scope:       scope,
		Path:        rel,
		L1:          body.L1,
		L2:          body.L2,
		HeadSHA:     headSHA,
		Harness:     job.Harness,
		Model:       s.agent.Model(),
		Running:     true,
		Suggestions: []AISuggestion{},
		CreatedAt:   time.Now().UnixMilli(),
	}
	s.aiReview.store(run)

	go func(jobID int64, rID, defPath, defSide string, defLine int) {
		for {
			time.Sleep(350 * time.Millisecond)
			j := s.agent.Job(jobID)
			if j == nil {
				return
			}
			if j.Running {
				continue
			}
			rawOut := j.Stdout
			if strings.TrimSpace(rawOut) == "" {
				rawOut = j.Log
			}
			sugs := parseAISuggestions(rawOut, defPath, defSide, defLine)
			s.aiReview.mu.Lock()
			if cur := s.aiReview.byID[rID]; cur != nil {
				cur.Running = false
				cur.Error = j.Error
				cur.RawOutput = rawOut
				cur.Suggestions = sugs
				cur.DurationMs = j.Ms
			}
			s.aiReview.mu.Unlock()
			return
		}
	}(job.ID, runID, rel, side, body.L1)

	writeJSON(w, cloneAIReviewRun(run))
}

// handlePRAISuggestions returns the requested AI review run (by ?id=...) or
// the latest run + list of runs for the current PR session.
func (s *Server) handlePRAISuggestions(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id != "" {
		run := s.aiReview.getByID(id)
		if run == nil {
			fail(w, http.StatusNotFound, "unknown AI review run")
			return
		}
		writeJSON(w, run)
		return
	}
	writeJSON(w, map[string]any{
		"latest": s.aiReview.getByID(""),
		"runs":   s.aiReview.listAll(),
	})
}
