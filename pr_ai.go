package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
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
	mu     sync.Mutex
	byKey  map[string]*AIReviewRun
	byID   map[string]*AIReviewRun
	latest string
	seq    int64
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
	if cp.Running && cp.CreatedAt > 0 {
		cp.DurationMs = time.Since(time.UnixMilli(cp.CreatedAt)).Milliseconds()
	}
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
	reJSONFence  = regexp.MustCompile("(?is)```(?:json)?\\s*([\\s\\S]*?)```")
	reTrailComma = regexp.MustCompile(`,\s*([}\]])`)
)

// extractHarnessText unwraps stream-json / JSONL event envelopes emitted by
// harnesses like claude, agy, or gemini so downstream JSON parsing sees only
// the assistant's actual reply text.
func extractHarnessText(harnessName, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	var out strings.Builder
	var lastResult string
	matchedEvents := 0
	for _, line := range lines {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(l, "{") {
			continue
		}
		var evs []claudeEvent
		switch harnessName {
		case "claude":
			evs = parseClaudeEvent(l)
		case "agy":
			evs = parseAgyEvent(l)
		case "gemini":
			evs = parseGeminiEvent(l)
		default:
			if strings.Contains(l, `"type"`) {
				evs = parseClaudeEvent(l)
				if len(evs) == 0 {
					evs = parseGeminiEvent(l)
				}
			}
		}
		if len(evs) == 0 {
			continue
		}
		matchedEvents++
		for _, ev := range evs {
			switch ev.kind {
			case "text":
				if ev.block && out.Len() > 0 {
					out.WriteString("\n")
				}
				out.WriteString(ev.text)
			case "result":
				if strings.TrimSpace(ev.text) != "" {
					lastResult = ev.text
				}
			}
		}
	}
	if matchedEvents > 0 {
		if strings.TrimSpace(out.String()) != "" {
			return strings.TrimSpace(out.String())
		}
		if lastResult != "" {
			return strings.TrimSpace(lastResult)
		}
	}
	return trimmed
}

// extractBalancedJSONBlocks scans text for top-level balanced JSON arrays or
// objects, ignoring brackets inside quoted strings. This avoids naive
// first-'['..last-']' failures when prose contains markdown links or log tags.
func extractBalancedJSONBlocks(s string) []string {
	var out []string
	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		if c != '[' && c != '{' {
			continue
		}
		open, closeCh := c, byte(']')
		if c == '{' {
			closeCh = '}'
		}
		depth := 0
		inStr := false
		escaped := false
		for j := i; j < n; j++ {
			ch := s[j]
			if inStr {
				if escaped {
					escaped = false
				} else if ch == '\\' {
					escaped = true
				} else if ch == '"' {
					inStr = false
				}
				continue
			}
			if ch == '"' {
				inStr = true
			} else if ch == open {
				depth++
			} else if ch == closeCh {
				depth--
				if depth == 0 {
					out = append(out, s[i:j+1])
					i = j
					break
				}
			}
		}
	}
	return out
}

// parseAISuggestions extracts structured AISuggestion items from a harness's
// stdout (tolerating stream-json envelopes, surrounding prose, fenced ```json
// blocks, single objects, and trailing commas).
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
	candidates = append(candidates, extractBalancedJSONBlocks(raw)...)

	type rawItem struct {
		Path         string `json:"path"`
		File         string `json:"file"`
		Line         int    `json:"line"`
		Side         string `json:"side"`
		Severity     string `json:"severity"`
		Title        string `json:"title"`
		Comment      string `json:"comment"`
		Body         string `json:"body"`
		Message      string `json:"message"`
		SuggestedFix string `json:"suggestedFix"`
	}

	tryParse := func(text string) ([]rawItem, bool) {
		cleaned := reTrailComma.ReplaceAllString(strings.TrimSpace(text), "$1")
		var arr []rawItem
		if json.Unmarshal([]byte(cleaned), &arr) == nil && arr != nil {
			// Accept empty array [] or array of items where at least one has comment/body/message.
			if len(arr) == 0 {
				return arr, true
			}
			for _, it := range arr {
				if strings.TrimSpace(it.Comment) != "" || strings.TrimSpace(it.Body) != "" || strings.TrimSpace(it.Message) != "" {
					return arr, true
				}
			}
		}
		var wrapped struct {
			Suggestions []rawItem `json:"suggestions"`
			Findings    []rawItem `json:"findings"`
			Comments    []rawItem `json:"comments"`
			Issues      []rawItem `json:"issues"`
		}
		if json.Unmarshal([]byte(cleaned), &wrapped) == nil {
			switch {
			case wrapped.Suggestions != nil:
				return wrapped.Suggestions, true
			case wrapped.Findings != nil:
				return wrapped.Findings, true
			case wrapped.Comments != nil:
				return wrapped.Comments, true
			case wrapped.Issues != nil:
				return wrapped.Issues, true
			}
		}
		var single rawItem
		if json.Unmarshal([]byte(cleaned), &single) == nil &&
			(strings.TrimSpace(single.Comment) != "" || strings.TrimSpace(single.Body) != "") {
			return []rawItem{single}, true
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
				comment = strings.TrimSpace(it.Message)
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
			case "error", "critical", "high", "security":
				sev = "bug"
			case "medium", "warn":
				sev = "warning"
			case "suggestion", "info", "low", "style":
				sev = "nit"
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

func buildAISuggestPrompt(scope, prTitle, prBase, prHead, targetPath string, l1, l2 int, side, instruction, snippet, diffPayload string) string {
	var b strings.Builder
	b.WriteString("You are a senior code reviewer helping review a pull request. Do NOT edit any files or run destructive commands.\n")
	if prTitle != "" {
		fmt.Fprintf(&b, "PR: %s (%s -> %s)\n", prTitle, prHead, prBase)
	}
	switch scope {
	case "selection":
		fmt.Fprintf(&b, "SCOPE: Focus specifically on `%s` lines L%d-L%d (side: %s).\n", targetPath, l1, l2, side)
	case "file":
		fmt.Fprintf(&b, "SCOPE: Review the diff of `%s`.\n", targetPath)
	default:
		b.WriteString("SCOPE: Review the pull request diff below and identify high-signal bugs, edge cases, security/concurrency issues, or maintainability improvements.\n")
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
- Every "path" and 1-based "line" MUST correspond to a real line in the code/diff ("RIGHT" for added/context lines, "LEFT" for removed lines).
- Be concise, accurate, and high-signal (avoid generic praise or trivial style noise). Aim for 1-8 focused suggestions.
- Output ONLY the fenced JSON array. No prose before or after.
`)
	if strings.TrimSpace(snippet) != "" {
		b.WriteString("\nSELECTED CODE:\n```\n")
		if len(snippet) > 4000 {
			snippet = snippet[:4000] + "\n...[truncated]..."
		}
		b.WriteString(snippet)
		if !strings.HasSuffix(snippet, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("```\n")
	}
	if strings.TrimSpace(diffPayload) != "" {
		b.WriteString("\nDIFF:\n```diff\n")
		b.WriteString(diffPayload)
		if !strings.HasSuffix(diffPayload, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("```\n")
	}
	return b.String()
}

// collectAISuggestDiff gathers bounded diff text for the prompt. The byte cap
// stays safely below Windows .cmd / CreateProcess command-line limits (~8-32KB)
// while prioritizing non-test source code files first.
func (s *Server) collectAISuggestDiff(scope, rel string, excludeAssets bool) string {
	patterns := parseAssetPatterns(prAssetPatternString())
	maxBytes := 14 << 10
	maxPerFile := 4500
	if runtime.GOOS == "windows" {
		maxBytes = 5000
		maxPerFile = 1800
	}
	var b strings.Builder

	appendFileDiff := func(path, diff string) bool {
		if strings.TrimSpace(diff) == "" {
			return false
		}
		if b.Len() >= maxBytes {
			return false
		}
		if scope == "pr" && len(diff) > maxPerFile {
			diff = diff[:maxPerFile] + "\n...[file diff truncated]...\n"
		}
		remain := maxBytes - b.Len()
		if len(diff) > remain {
			diff = diff[:remain] + "\n...[diff truncated]...\n"
		}
		fmt.Fprintf(&b, "### %s\n%s\n", path, diff)
		return true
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

	// Full PR scope: prioritize "code" files ahead of "tests" and docs.
	rankPath := func(p string) int {
		switch classifyPRPath(p, patterns) {
		case "code":
			if strings.HasSuffix(strings.ToLower(p), ".md") {
				return 2
			}
			return 0
		case "tests":
			return 1
		default:
			return 3
		}
	}

	if s.pr != nil && s.pr.IsFast() {
		fastFiles := append([]PRFileDiff(nil), s.pr.FastFiles()...)
		sort.Slice(fastFiles, func(i, j int) bool {
			ri, rj := rankPath(fastFiles[i].Path), rankPath(fastFiles[j].Path)
			if ri != rj {
				return ri < rj
			}
			return fastFiles[i].Path < fastFiles[j].Path
		})
		var skipped []string
		for _, f := range fastFiles {
			if excludeAssets && isAssetPath(f.Path, patterns) {
				continue
			}
			if !appendFileDiff(f.Path, f.Patch) && strings.TrimSpace(f.Patch) != "" {
				skipped = append(skipped, f.Path)
			}
		}
		if len(skipped) > 0 {
			fmt.Fprintf(&b, "\n(Additional changed files omitted for prompt size: %s)\n", strings.Join(skipped, ", "))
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
	sort.Slice(names, func(i, j int) bool {
		ri, rj := rankPath(names[i]), rankPath(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	diffBase := s.getDiffBase()
	prHeadSHA := s.getPRHeadSHA()
	var skipped []string
	for _, p := range names {
		diff := ""
		if s.pr != nil && prHeadSHA != "" {
			diff = gitDiffBetween(s.ix.Root(), p, diffBase, prHeadSHA)
		}
		if diff == "" {
			diff = gitDiffAgainst(s.ix.Root(), p, diffBase)
		}
		if strings.TrimSpace(diff) == "" {
			continue
		}
		if !appendFileDiff(p, diff) {
			skipped = append(skipped, p)
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintf(&b, "\n(Additional changed files not inlined: %s)\n", strings.Join(skipped, ", "))
	}
	return b.String()
}

// ensureAIReviewHarness selects the requested harness/model (or auto-selects
// the first installed harness when none has been picked yet) so clicking
// "Review with AI" works out of the box without a confusing 428 failure.
func (s *Server) ensureAIReviewHarness(reqHarness, reqModel string) error {
	if s.agent == nil {
		return errAgentNone
	}
	reqHarness = strings.TrimSpace(reqHarness)
	reqModel = strings.TrimSpace(reqModel)
	if !s.agent.Pinned() {
		if reqHarness != "" && (s.agent.Name() != reqHarness || (reqModel != "" && s.agent.Model() != reqModel)) {
			if err := s.agent.Select(reqHarness, reqModel); err != nil {
				return err
			}
			return nil
		}
		if s.agent.Name() == "" {
			for _, h := range s.agent.Detect() {
				if h.Installed {
					model := reqModel
					if model == "" {
						model = h.Model
					}
					if err := s.agent.Select(h.Name, model); err == nil {
						return nil
					}
				}
			}
			return fmt.Errorf("no installed AI coding harness found (install claude, gemini, codex, cursor-agent, or agy)")
		}
	}
	return nil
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
		Snippet       string `json:"snippet"`
		Harness       string `json:"harness"`
		Model         string `json:"model"`
		ExcludeAssets *bool  `json:"excludeAssets"`
		Force         bool   `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := s.ensureAIReviewHarness(body.Harness, body.Model); err != nil {
		fail(w, http.StatusPreconditionRequired, err.Error())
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

	harnessName := s.agent.Name()
	modelName := s.agent.Model()
	cacheKey := fmt.Sprintf("%s|%s|%s|%s|%s|%d|%d|%v|%s", headSHA, harnessName, modelName, scope, rel, body.L1, body.L2, excl, strings.TrimSpace(body.Instruction))
	if !body.Force {
		if existing := s.aiReview.getByKey(cacheKey); existing != nil && (existing.Running || (existing.Error == "" && len(existing.Suggestions) > 0)) {
			writeJSON(w, existing)
			return
		}
	}

	diffPayload := s.collectAISuggestDiff(scope, rel, excl)
	if strings.TrimSpace(diffPayload) == "" && strings.TrimSpace(body.Snippet) == "" {
		fail(w, http.StatusBadRequest, "no diff content available to review")
		return
	}
	prompt := buildAISuggestPrompt(scope, prTitle, prBase, prHead, rel, body.L1, body.L2, side, body.Instruction, body.Snippet, diffPayload)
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
		Model:       modelName,
		Running:     true,
		Suggestions: []AISuggestion{},
		CreatedAt:   time.Now().UnixMilli(),
	}
	s.aiReview.store(run)

	go func(jobID int64, rID, hName, defPath, defSide string, defLine int) {
		for {
			time.Sleep(350 * time.Millisecond)
			j := s.agent.Job(jobID)
			if j == nil {
				return
			}
			if j.Running {
				s.aiReview.mu.Lock()
				if cur := s.aiReview.byID[rID]; cur != nil {
					cur.DurationMs = j.Ms
				}
				s.aiReview.mu.Unlock()
				continue
			}
			rawOut := j.Stdout
			if strings.TrimSpace(rawOut) == "" {
				rawOut = j.Log
			}
			cleaned := extractHarnessText(hName, rawOut)
			sugs := parseAISuggestions(cleaned, defPath, defSide, defLine)
			if len(sugs) == 0 && cleaned != rawOut {
				sugs = parseAISuggestions(rawOut, defPath, defSide, defLine)
			}
			errMsg := strings.TrimSpace(j.Error)
			if errMsg != "" && strings.TrimSpace(j.Stderr) != "" {
				tail := strings.TrimSpace(j.Stderr)
				if len(tail) > 600 {
					tail = tail[len(tail)-600:]
				}
				errMsg = errMsg + "\n" + tail
			}
			s.aiReview.mu.Lock()
			if cur := s.aiReview.byID[rID]; cur != nil && cur.Error != "cancelled" {
				cur.Running = false
				cur.Error = errMsg
				if cleaned != "" {
					cur.RawOutput = cleaned
				} else if strings.TrimSpace(j.Stderr) != "" {
					cur.RawOutput = strings.TrimSpace(j.Stderr)
				} else {
					cur.RawOutput = rawOut
				}
				cur.Suggestions = sugs
				cur.DurationMs = j.Ms
			}
			s.aiReview.mu.Unlock()
			return
		}
	}(job.ID, runID, job.Harness, rel, side, body.L1)

	writeJSON(w, cloneAIReviewRun(run))
}

// handlePRAICancel cancels an in-flight AI review suggestion run.
func (s *Server) handlePRAICancel(w http.ResponseWriter, r *http.Request) {
	if !localPost(w, r) {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body)
	run := s.aiReview.getByID(strings.TrimSpace(body.ID))
	if run == nil {
		fail(w, http.StatusNotFound, "unknown AI review run")
		return
	}
	cancelled := false
	if s.agent != nil && run.JobID > 0 {
		cancelled = s.agent.CancelJob(run.JobID)
	}
	s.aiReview.mu.Lock()
	if cur := s.aiReview.byID[run.ID]; cur != nil && cur.Running {
		cur.Running = false
		cur.Error = "cancelled"
	}
	s.aiReview.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "cancelled": cancelled, "run": s.aiReview.getByID(run.ID)})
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
