package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"px0/internal/settings"
)

// pr.go handles git forge pull/merge request reviews: checking out a PR's
// source tree into a throwaway git worktree, diffing it against the merge-base
// with its target branch instead of HEAD, and letting the reviewer leave draft
// comments and submit reviews or batch apply them with AI agents.
//
// Nothing persists past the process. The worktree lives in a system temp dir
// and is removed in prSession.Close.

// prSession is one checked-out PR review. Draft comments live only in
// memory (mu-guarded), same lifetime as an agentJob -- never written to
// disk, never surviving a restart.
type prSession struct {
	mu sync.Mutex

	provider        GitProvider
	target          PRTarget
	meta            PRMeta
	token           string
	tokenSource     string // where token came from: settings, env, gh, glab, session ("" with no token)
	writeAccess     bool
	diffBase        string // merge-base(head, base branch), or "HEAD" if the base couldn't be resolved
	diffBaseWarning string // set when diffBase fell back to "HEAD"; surfaced in the UI so an empty diff doesn't read as "no changes"

	worktree  string // temp checkout, removed in Close
	srcRepo   string // the repo the worktree was registered against ("" for a plain clone)
	srcRemote string // srcRepo's remote that points at the PR's repository

	// pushedSHA is what the PR's branch holds on the remote after this session
	// pushed to it ("" until the first push: the head the PR was checked out
	// at). It bounds "unpushed", and nothing else. meta.HeadSHA deliberately
	// stays at the head the review started from, so a push moves your commits
	// out of "Unpushed" without folding them into "PR changes".
	pushedSHA string

	scopeDir string // temp dir holding the diff files handed to threads; removed in Close

	fastMode   bool
	sparseMode bool
	fastFiles  map[string]PRFileDiff // slash path -> API file diff (fast mode only)
	fastOrder  []PRFileDiff
	fastCache  map[string][]byte // "ref\x00path" -> raw file content (fast mode only)

	viewedFiles     map[string]string                // slash path -> blob/patch hash when marked viewed
	lastReviewedSHA string                           // PR head SHA as of last review/mark-reviewed
	rangeCache      map[string]map[string]PRFileDiff // "base..head" -> relPath -> PRFileDiff (fast mode)

	comments []prComment
	nextID   int64
}

func (p *prSession) IsFast() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fastMode
}

func (p *prSession) FastFiles() []PRFileDiff {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PRFileDiff, len(p.fastOrder))
	copy(out, p.fastOrder)
	return out
}

func (p *prSession) FastDiff(rel string) (PRFileDiff, bool) {
	if p == nil {
		return PRFileDiff{}, false
	}
	rel = strings.TrimPrefix(strings.ReplaceAll(rel, "\\", "/"), "/")
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.fastFiles[rel]
	return d, ok
}

func (p *prSession) FastFileContent(ctx context.Context, rel string) ([]byte, error) {
	return p.FastFileContentAt(ctx, "", rel)
}

func (p *prSession) FastFileContentAt(ctx context.Context, refOverride, rel string) ([]byte, error) {
	rel = strings.TrimPrefix(strings.ReplaceAll(rel, "\\", "/"), "/")
	p.mu.Lock()
	ref := strings.TrimSpace(refOverride)
	if ref == "" {
		ref = p.meta.HeadSHA
		if ref == "" {
			ref = p.meta.HeadRef
		}
	}
	key := ref + "\x00" + rel
	if cached, ok := p.fastCache[key]; ok {
		p.mu.Unlock()
		return cached, nil
	}
	provider, target, token := p.provider, p.target, p.token
	p.mu.Unlock()

	data, err := provider.FetchFileContent(ctx, target, token, ref, rel)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.fastCache == nil {
		p.fastCache = map[string][]byte{}
	}
	if len(p.fastCache) >= 64 {
		p.fastCache = map[string][]byte{}
	}
	p.fastCache[key] = data
	p.mu.Unlock()
	return data, nil
}

// remoteHead returns the commit the PR's branch is at on the remote, as far as
// this session knows. Callers hold p.mu.
func (p *prSession) remoteHead() string {
	if p.pushedSHA != "" {
		return p.pushedSHA
	}
	return p.meta.HeadSHA
}

func (p *prSession) getToken() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.token
}

func (p *prSession) authState() (token string, writeAccess bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.token, p.writeAccess
}

// ErrPRMergedCancelled is returned when opening an already-merged PR is cancelled.
var ErrPRMergedCancelled = errors.New("PR is already merged; opening cancelled")

// computeDiffBase fetches the PR's base branch into worktree and returns a
// merge-base with HEAD to diff against, so review diffs show exactly what
// the PR changes rather than the head's full HEAD diff. Best-effort: if it
// can't be resolved (e.g. the base branch was force-pushed away, or the
// fetch itself failed), diffBase falls back to "HEAD" -- which diffs the
// checkout against its own HEAD and looks empty -- with a warning explaining
// why, so callers can surface it and a blank diff never reads as "no
// changes". Shared by checkoutPR (initial checkout) and prSession.Pull
// (re-sync after new commits land on the PR).
func computeDiffBase(worktree, srcRepo, srcRemote string, fg forgeGit, baseRef string, num int, onProgress func(string)) (diffBase, diffBaseWarning string) {
	if onProgress != nil {
		onProgress(fmt.Sprintf("Computing merge base with %s...", baseRef))
	}
	diffBase = "HEAD"
	if srcRemote == "" {
		srcRemote = "origin"
	}
	fetchErr := fetchPRBase(worktree, srcRepo, srcRemote, fg, baseRef, num)
	if fetchErr == "" {
		if mb := gitMergeBase(worktree, "HEAD", prBaseRef(num)); mb != "" {
			diffBase = mb
		}
	}
	if diffBase == "HEAD" && srcRepo != "" {
		if mb := gitMergeBase(worktree, "HEAD", srcRemote+"/"+baseRef); mb != "" {
			diffBase = mb
			fetchErr = "" // recovered via the local clone's own remote-tracking ref
		}
	}
	if diffBase == "HEAD" {
		diffBaseWarning = fmt.Sprintf("could not resolve a merge-base with %s; diff will show no changes", baseRef)
		if fetchErr != "" {
			diffBaseWarning = fmt.Sprintf("%s (%s)", diffBaseWarning, fetchErr)
		}
		fmt.Fprintln(os.Stderr, "px0: warning:", diffBaseWarning)
		if onProgress != nil {
			onProgress("Warning: " + diffBaseWarning)
		}
	}
	return diffBase, diffBaseWarning
}

// forgeGit is how plain git reaches the PR's repository on its forge.
type forgeGit struct {
	CloneURL string  // https clone URL of the base repository
	HeadRef  string  // the forge's ref for the PR head, "" if it has none
	Auth     gitAuth // empty without a token
}

func newForgeGit(provider GitProvider, target PRTarget, token string) forgeGit {
	if provider == nil {
		provider = &GitHubProvider{}
	}
	return forgeGit{CloneURL: provider.CloneURL(target), HeadRef: provider.PRHeadRef(target), Auth: provider.GitAuth(target, token)}
}

// git is newForgeGit for this session. Callers hold no lock.
func (p *prSession) git() forgeGit {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.target
	if t.Number == 0 {
		t.Number = p.meta.Number
	}
	return newForgeGit(p.provider, t, p.token)
}

// prBaseRef is where a session keeps its fetched copy of the PR's base
// branch: the ref diffs are measured from and an agent rebase targets.
func prBaseRef(num int) string { return fmt.Sprintf("refs/px0/base/%d", num) }

// fetchPRBase force-updates prBaseRef(num) from the PR's base branch,
// returning git's error text ("" on success). Forced, so a base branch that
// was itself rewritten is followed rather than refused.
func fetchPRBase(worktree, srcRepo, srcRemote string, fg forgeGit, baseRef string, num int) string {
	baseRemote := srcRemote
	if srcRepo == "" {
		baseRemote = fg.CloneURL
	}
	refspec := fmt.Sprintf("+refs/heads/%s:%s", baseRef, prBaseRef(num))
	out, err := gitAuthCmd(fg.Auth, "-C", worktree, "fetch", "--no-tags", baseRemote, refspec).CombinedOutput()
	if err == nil {
		return ""
	}
	if msg := fg.Auth.redact(strings.TrimSpace(string(out))); msg != "" {
		return msg
	}
	return err.Error()
}

// checkoutOpts configures optional checkout optimizations (sparse worktrees, etc.).
type checkoutOpts struct {
	Sparse bool
}

// openFastPR initializes an API-first PR review session in under a second with
// zero git clone or worktree creation. Diffs and file contents are served from
// the forge API until the user optionally upgrades to a local checkout.
func openFastPR(ctx context.Context, provider GitProvider, target PRTarget, onProgress func(string)) (*prSession, error) {
	cfg := settings.Read()
	token, tokenSource := provider.ResolveToken(cfg, target)
	if onProgress != nil {
		onProgress(fmt.Sprintf("Fetching PR #%d metadata from %s (fast mode)...", target.Number, provider.Name()))
	}
	meta, err := provider.FetchPR(ctx, target, token)
	if err != nil {
		return nil, err
	}
	if onProgress != nil {
		onProgress(fmt.Sprintf("Fetching PR #%d changed files...", target.Number))
	}
	diffs, err := provider.FetchPRFiles(ctx, target, token)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "px0-pr-fast-*")
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	fastMap := make(map[string]PRFileDiff, len(diffs))
	for _, d := range diffs {
		p := strings.TrimPrefix(strings.ReplaceAll(d.Path, "\\", "/"), "/")
		if p == "" {
			continue
		}
		d.Path = p
		fastMap[p] = d
	}
	writeAccess := provider.CheckPushAccess(ctx, target, token)
	return &prSession{
		provider:    provider,
		target:      target,
		meta:        meta,
		token:       token,
		tokenSource: tokenSource,
		writeAccess: writeAccess,
		diffBase:    meta.BaseRef,
		worktree:    tmp,
		fastMode:    true,
		fastFiles:   fastMap,
		fastOrder:   diffs,
		fastCache:   map[string][]byte{},
	}, nil
}

// checkoutPR fetches a PR's head ref and checks it out into a system temp
// directory: a git worktree of cwd's origin when cwd is already a clone of
// the same repo (the common case -- opened inside the repo), or a shallow
// single-branch clone of the PR head otherwise (a bare URL opened from an
// unrelated directory).
func checkoutPR(ctx context.Context, provider GitProvider, target PRTarget, cwd string, onProgress func(string)) (*prSession, error) {
	cfg := settings.Read()
	sparse := cfg.PRSparseCheckout != nil && *cfg.PRSparseCheckout
	return checkoutPRWithOpts(ctx, provider, target, cwd, checkoutOpts{Sparse: sparse}, onProgress)
}

func checkoutPRWithOpts(ctx context.Context, provider GitProvider, target PRTarget, cwd string, opts checkoutOpts, onProgress func(string)) (*prSession, error) {
	cfg := settings.Read()
	token, tokenSource := provider.ResolveToken(cfg, target)

	if onProgress != nil {
		onProgress(fmt.Sprintf("Fetching PR #%d metadata from %s...", target.Number, provider.Name()))
	}
	meta, err := provider.FetchPR(ctx, target, token)
	if err != nil {
		return nil, err
	}

	tmp, err := os.MkdirTemp("", "px0-pr-*")
	if err != nil {
		return nil, err
	}
	// macOS TempDir lives under /var -> /private/var; git rev-parse
	// --show-toplevel reports the resolved path, so leaving tmp unresolved
	// makes gitStatusAgainst's toplevel-relative prefix check fail for every
	// file, silently emptying the PR's diff/status view.
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	cleanup := func() { os.RemoveAll(tmp) }

	srcRepo, srcRemote := findPRRemote(cwd, target.Owner, target.Repo)
	fg := newForgeGit(provider, target, token)

	// When no local clone was found for a forge that publishes PR head refs,
	// reuse (or populate once) the persistent blobless cache under
	// ~/.px0/repos/<owner>/<repo> so subsequent PRs open in seconds.
	if srcRepo == "" && fg.HeadRef != "" && target.Owner != "" && target.Repo != "" {
		repoSlug := target.Owner + "/" + target.Repo
		if cached, ok := ensureManagedClone(ctx, provider, target, token, onProgress); ok {
			srcRepo, srcRemote = findPRRemote(cached, target.Owner, target.Repo)
			if srcRepo != "" {
				st := &wbStore{path: workbenchStorePath()}
				_ = st.Update(func(f *wbFile) {
					if f.Clones == nil {
						f.Clones = map[string]string{}
					}
					if f.Clones[repoKey(repoSlug)] == "" {
						f.Clones[repoKey(repoSlug)] = srcRepo
					}
				})
			}
		}
	}

	var sparsePaths []string
	if opts.Sparse {
		if diffs, err := provider.FetchPRFiles(ctx, target, token); err == nil && len(diffs) > 0 {
			for _, d := range diffs {
				p := strings.TrimPrefix(strings.ReplaceAll(d.Path, "\\", "/"), "/")
				if p != "" {
					sparsePaths = append(sparsePaths, p)
				}
			}
		}
	}

	num := target.Number
	usedSparse := false
	if srcRepo != "" && fg.HeadRef != "" {
		if onProgress != nil {
			onProgress(fmt.Sprintf("Fetching PR #%d head and preparing worktree...", num))
		}
		headRefspec := fmt.Sprintf("+%s:refs/px0/pr/%d", fg.HeadRef, num)
		if out, err := gitLocalThenToken(fg.Auth, "-C", srcRepo, "fetch", "--no-tags", srcRemote, headRefspec); err != nil {
			cleanup()
			return nil, fmt.Errorf("git fetch PR head: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
		}
		if len(sparsePaths) > 0 {
			if out, err := gitLocalThenToken(fg.Auth, "-C", srcRepo, "worktree", "add", "--no-checkout", "--detach", tmp, fmt.Sprintf("refs/px0/pr/%d", num)); err != nil {
				cleanup()
				return nil, fmt.Errorf("git worktree add: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
			}
			if applySparseCheckout(fg.Auth, tmp, sparsePaths) == nil {
				usedSparse = true
			} else {
				// Fall back to regular checkout if git version lacks sparse-checkout support.
				if out, err := gitLocalThenToken(fg.Auth, "-C", tmp, "checkout", "--force", "HEAD"); err != nil {
					cleanup()
					return nil, fmt.Errorf("git checkout: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
				}
			}
		} else {
			// A partial clone (the workbench's own) fetches file contents here.
			if out, err := gitLocalThenToken(fg.Auth, "-C", srcRepo, "worktree", "add", "--detach", tmp, fmt.Sprintf("refs/px0/pr/%d", num)); err != nil {
				cleanup()
				return nil, fmt.Errorf("git worktree add: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
			}
		}
	} else {
		// No local clone, or a forge with no PR head ref: clone the head
		// branch itself, from wherever it lives (a fork included).
		srcRepo, srcRemote = "", ""
		if onProgress != nil {
			onProgress(fmt.Sprintf("Cloning PR #%d (%s)...", num, meta.HeadRef))
		}
		cloneURL := meta.HeadRepoCloneURL
		if cloneURL == "" {
			cloneURL = fg.CloneURL
		}
		if len(sparsePaths) > 0 {
			if out, err := gitAuthCmd(fg.Auth, "clone", "--filter=blob:none", "--no-checkout", "--branch", meta.HeadRef, "--single-branch", cloneURL, tmp).CombinedOutput(); err != nil {
				cleanup()
				return nil, fmt.Errorf("git clone PR head: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
			}
			if applySparseCheckout(fg.Auth, tmp, sparsePaths) == nil {
				usedSparse = true
			} else if out, err := gitAuthCmd(fg.Auth, "-C", tmp, "checkout", "--force", "HEAD").CombinedOutput(); err != nil {
				cleanup()
				return nil, fmt.Errorf("git checkout: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
			}
		} else {
			if out, err := gitAuthCmd(fg.Auth, "clone", "--filter=blob:none", "--branch", meta.HeadRef, "--single-branch", cloneURL, tmp).CombinedOutput(); err != nil {
				cleanup()
				return nil, fmt.Errorf("git clone PR head: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
			}
		}
	}

	diffBase, diffBaseWarning := computeDiffBase(tmp, srcRepo, srcRemote, fg, meta.BaseRef, num, onProgress)

	writeAccess := provider.CheckPushAccess(ctx, target, token)

	return &prSession{
		provider:        provider,
		target:          target,
		meta:            meta,
		token:           token,
		tokenSource:     tokenSource,
		writeAccess:     writeAccess,
		diffBase:        diffBase,
		diffBaseWarning: diffBaseWarning,
		worktree:        tmp,
		srcRepo:         srcRepo,
		srcRemote:       srcRemote,
		sparseMode:      usedSparse,
	}, nil
}

// applySparseCheckout configures non-cone sparse checkout for the exact PR paths
// and materializes only those files into dir.
func applySparseCheckout(auth gitAuth, dir string, paths []string) error {
	if _, err := gitLocalThenToken(auth, "-C", dir, "sparse-checkout", "init", "--no-cone"); err != nil {
		return err
	}
	args := append([]string{"-C", dir, "sparse-checkout", "set", "--"}, paths...)
	if _, err := gitLocalThenToken(auth, args...); err != nil {
		return err
	}
	_, err := gitLocalThenToken(auth, "-C", dir, "checkout", "--force", "HEAD")
	return err
}

// ensureManagedClone reuses or creates the persistent blobless --no-checkout
// clone at ~/.px0/repos/<owner>/<repo> so standalone CLI `px0 <pr-url>` calls
// avoid re-cloning multi-gigabyte repositories on every invocation.
func ensureManagedClone(ctx context.Context, provider GitProvider, target PRTarget, token string, onProgress func(string)) (string, bool) {
	repo := target.Owner + "/" + target.Repo
	dest := managedCloneDir(repo)
	if top := cloneOf(dest, repo); top != "" {
		return top, true
	}
	mu, _ := cloneLocks.LoadOrStore(repoKey(repo), &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	if top := cloneOf(dest, repo); top != "" {
		return top, true
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", false
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), "."+filepath.Base(dest)+"-*")
	if err != nil {
		return "", false
	}
	defer os.RemoveAll(tmp)
	if onProgress != nil {
		onProgress(fmt.Sprintf("Caching %s metadata into %s (once; future PRs reuse it)...", repo, tildePath(dest)))
	}
	auth := provider.GitAuth(target, token)
	cmd := gitAuthCmd(auth, "clone", "--filter=blob:none", "--no-checkout", provider.CloneURL(target), tmp)
	if _, err := runCtx(ctx, cmd); err != nil {
		return "", false
	}
	os.RemoveAll(dest)
	if err := os.Rename(tmp, dest); err != nil {
		return "", false
	}
	return dest, true
}

func (p *prSession) Root() string { return p.worktree }

// findPRRemote reports the git repository containing dir and the name of its
// remote that points at owner/repo, preferring origin, then upstream (a fork
// checkout), then any other. Both are empty when dir is not such a clone.
func findPRRemote(dir, owner, repo string) (toplevel, remote string) {
	if owner == "" || repo == "" {
		return "", ""
	}
	info := gitProbe(dir)
	if !info.ok || info.toplevel == "" {
		return "", ""
	}
	out, err := exec.Command("git", "-C", info.toplevel, "remote").Output()
	if err != nil {
		return "", ""
	}
	names := strings.Fields(string(out))
	rank := func(n string) int {
		switch n {
		case "origin":
			return 0
		case "upstream":
			return 1
		}
		return 2
	}
	sort.SliceStable(names, func(i, j int) bool { return rank(names[i]) < rank(names[j]) })
	for _, name := range names {
		u, err := exec.Command("git", "-C", info.toplevel, "remote", "get-url", name).Output()
		if err == nil && remoteMatchesRepo(string(u), owner, repo) {
			return info.toplevel, name
		}
	}
	return "", ""
}

// remoteMatchesRepo reports whether a remote URL (https, ssh or scp-style)
// names owner/repo, ignoring case. owner may be a nested GitLab group path
// ("group/sub"), so the whole repository path is compared, not just its last
// two segments; only a local-path remote matches by suffix.
func remoteMatchesRepo(remoteURL, owner, repo string) bool {
	want := strings.ToLower(owner + "/" + repo)
	u := strings.ToLower(strings.TrimSpace(remoteURL))
	local := false
	switch {
	case strings.Contains(u, "://"):
		parsed, err := url.Parse(u)
		if err != nil {
			return false
		}
		local = parsed.Scheme == "file"
		u = parsed.Path
	case remoteHost(u) != "":
		_, u, _ = strings.Cut(u, ":")
	default:
		local = true
	}
	u = strings.TrimSuffix(strings.Trim(u, "/"), ".git")
	return u == want || (local && strings.HasSuffix(u, "/"+want))
}

// Close removes the worktree registration (if any), cleans up temporary
// references, and deletes the temp checkout. Safe on a nil receiver.
func (p *prSession) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	scopeDir := p.scopeDir
	srcRepo := p.srcRepo
	worktree := p.worktree
	num := p.meta.Number
	p.mu.Unlock()
	if scopeDir != "" {
		os.RemoveAll(scopeDir)
	}
	if srcRepo != "" {
		exec.Command("git", "-C", srcRepo, "worktree", "remove", "--force", worktree).Run()
		exec.Command("git", "-C", srcRepo, "update-ref", "-d", fmt.Sprintf("refs/px0/pr/%d", num)).Run()
		exec.Command("git", "-C", srcRepo, "update-ref", "-d", fmt.Sprintf("refs/px0/base/%d", num)).Run()
	}
	if worktree != "" {
		os.RemoveAll(worktree)
	}
}

// httpsRemoteURL rewrites an ssh-style remote (git@github.com:o/r.git,
// ssh://git@github.com/o/r.git) to its https form; anything else is returned as is.
func httpsRemoteURL(raw string) string {
	switch {
	case strings.HasPrefix(raw, "ssh://"):
		rest := strings.TrimPrefix(raw, "ssh://")
		if i := strings.IndexByte(rest, '@'); i >= 0 {
			rest = rest[i+1:]
		}
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			host := rest[:i]
			if j := strings.IndexByte(host, ':'); j >= 0 { // ssh port means nothing to https
				host = host[:j]
			}
			return "https://" + host + rest[i:]
		}
	case strings.Contains(raw, "@") && !strings.Contains(raw, "://"):
		if at := strings.IndexByte(raw, '@'); at >= 0 {
			if host, path, ok := strings.Cut(raw[at+1:], ":"); ok {
				return "https://" + host + "/" + strings.TrimPrefix(path, "/")
			}
		}
	}
	return raw
}

// gitAuthCmd builds a git command that authenticates to the forge over
// https with its token -- what a token-in-the-URL does, minus the token in the
// URL (and so in argv, in git's remote config, and in error text). The header
// travels in the environment, scoped to the forge's URL prefix, and terminal
// prompts are off so a bad or missing token fails fast instead of hanging on a
// password prompt. With no auth it is plain git.
func gitAuthCmd(auth gitAuth, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	// Skip downloading multi-gigabyte Git LFS assets on checkout/worktree add
	// unless the user explicitly opts in via settings (git.lfsSmudge).
	if cfg := settings.Read(); cfg.GitLFSSmudge == nil || !*cfg.GitLFSSmudge {
		env = append(env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	if auth.Header != "" {
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+auth.Prefix+".extraheader",
			"GIT_CONFIG_VALUE_0="+auth.Header,
		)
	}
	cmd.Env = env
	return cmd
}

// gitLocalThenToken runs git as the local clone is set up to, and only if
// that fails and there is a token, again with the token: a clone's own
// credentials may well reach more than the token does.
func gitLocalThenToken(auth gitAuth, args ...string) ([]byte, error) {
	out, err := gitAuthCmd(gitAuth{}, args...).CombinedOutput()
	if err != nil && auth.Header != "" {
		out, err = gitAuthCmd(auth, args...).CombinedOutput()
	}
	return out, err
}

func redactToken(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

// writeScopeFile puts content in a per-session temp dir (outside the worktree, so
// it never shows up as an untracked change) and returns its path, or "" if it
// could not be written.
func (p *prSession) writeScopeFile(name, content string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.scopeDir == "" {
		dir, err := os.MkdirTemp("", "px0-prdiff-*")
		if err != nil {
			return ""
		}
		p.scopeDir = dir
	}
	path := filepath.Join(p.scopeDir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return ""
	}
	return path
}

// errPRDiverged is returned by Pull when the checkout can't be fast-forwarded
// onto the PR's current head -- local commits, or a force-pushed head, that
// don't share a straight-line history with what was fetched. Resolving that
// is not supported: Pull never invokes git's merge machinery, only a reset
// --hard onto an ancestor-verified fast-forward.
var errPRDiverged = errors.New("local checkout has diverged from the PR head; resolve manually")

// Pull re-fetches the PR's current head and, if it's a clean fast-forward,
// resets the worktree onto it and refreshes meta.HeadSHA/diffBase to match.
// Refuses outright when the worktree has uncommitted changes (nothing here
// stashes) or when the fast-forward check fails, in which case the caller
// should surface errPRDiverged as "not supported, resolve manually".
func (p *prSession) Pull() (info string, err error) {
	p.mu.Lock()
	fast := p.fastMode
	provider, target, token := p.provider, p.target, p.token
	worktree, srcRepo, srcRemote, num := p.worktree, p.srcRepo, p.srcRemote, p.meta.Number
	if srcRemote == "" {
		srcRemote = "origin"
	}
	baseRef := p.meta.BaseRef
	headRepoCloneURL, headRef := p.meta.HeadRepoCloneURL, p.meta.HeadRef
	p.mu.Unlock()
	if fast {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		fresh, err := provider.FetchPR(ctx, target, token)
		if err != nil {
			return "", err
		}
		diffs, err := provider.FetchPRFiles(ctx, target, token)
		if err != nil {
			return "", err
		}
		fm := make(map[string]PRFileDiff, len(diffs))
		for _, d := range diffs {
			fm[d.Path] = d
		}
		p.mu.Lock()
		p.meta = fresh
		p.fastFiles = fm
		p.fastOrder = diffs
		p.fastCache = map[string][]byte{}
		p.mu.Unlock()
		return "refreshed PR from forge API", nil
	}
	fg := p.git()

	if gitHasUncommittedChanges(worktree) {
		return "", errors.New("commit or discard your local changes before pulling")
	}

	// Fetch the PR branch itself, forced: it is the source of truth for the
	// PR's head (the forge's PR head ref can lag behind a fresh push), and a
	// force-pushed branch must not be refused as a non-fast-forward ref update.
	// A local clone with no token keeps using its own remote instead, which is
	// the remote that clone can already authenticate to.
	newRef := "FETCH_HEAD"
	if srcRepo != "" && token == "" && fg.HeadRef != "" {
		newRef = fmt.Sprintf("refs/px0/pr/%d", num)
		headRefspec := fmt.Sprintf("+%s:%s", fg.HeadRef, newRef)
		if out, err := exec.Command("git", "-C", srcRepo, "fetch", "--no-tags", srcRemote, headRefspec).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git fetch PR head: %w: %s", err, strings.TrimSpace(string(out)))
		}
	} else {
		cloneURL := headRepoCloneURL
		if cloneURL == "" {
			cloneURL = fg.CloneURL
		}
		if out, err := gitAuthCmd(fg.Auth, "-C", worktree, "fetch", "--no-tags", cloneURL, "+refs/heads/"+headRef).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git fetch PR head: %w: %s", err, fg.Auth.redact(strings.TrimSpace(string(out))))
		}
	}

	headOut, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	head := strings.TrimSpace(string(headOut))
	p.mu.Lock()
	knownHead := p.meta.HeadSHA
	p.mu.Unlock()
	nothingOfMine := head == knownHead // no local commits past the PR head we checked out

	info = "pulled the latest changes"
	upToDate := exec.Command("git", "-C", worktree, "merge-base", "--is-ancestor", newRef, "HEAD").Run() == nil
	switch {
	case upToDate:
		info = "already up to date"
	case exec.Command("git", "-C", worktree, "merge-base", "--is-ancestor", "HEAD", newRef).Run() == nil:
		// plain fast-forward
	case nothingOfMine:
		// The PR branch was rewritten (force-push or rebase) and there is
		// nothing of yours to lose: follow it.
		info = "pulled the latest changes (the PR branch was force-pushed)"
	default:
		return "", errPRDiverged
	}
	if !upToDate {
		if out, err := exec.Command("git", "-C", worktree, "reset", "--hard", newRef).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git reset: %w: %s", err, strings.TrimSpace(string(out)))
		}
		shaOut, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output()
		if err != nil {
			return "", fmt.Errorf("git rev-parse HEAD: %w", err)
		}
		p.mu.Lock()
		p.meta.HeadSHA = strings.TrimSpace(string(shaOut))
		p.pushedSHA = ""
		p.mu.Unlock()
	}

	// Title, state, merged, base branch: refresh what the forge says about the PR
	// itself, so the bar doesn't keep showing the state from session start.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if p.provider == nil {
		// nothing to ask
	} else if fresh, err := p.provider.FetchPR(ctx, target, token); err == nil {
		p.mu.Lock()
		p.meta.Title, p.meta.State, p.meta.Merged, p.meta.MergedAt = fresh.Title, fresh.State, fresh.Merged, fresh.MergedAt
		p.meta.Draft, p.meta.BaseRef = fresh.Draft, fresh.BaseRef
		baseRef = p.meta.BaseRef
		p.mu.Unlock()
	}
	diffBase, diffBaseWarning := computeDiffBase(worktree, srcRepo, srcRemote, fg, baseRef, num, nil)
	p.mu.Lock()
	p.diffBase = diffBase
	p.diffBaseWarning = diffBaseWarning
	p.mu.Unlock()

	return info, nil
}

// FetchBase refreshes the session's copy of the PR's base branch and
// returns its ref -- what an agent rebase or merge of the base targets. px0
// fetches it itself, with the forge token, so the harness never needs
// credentials (and never fetches at all).
func (p *prSession) FetchBase() (string, error) {
	p.mu.Lock()
	worktree, srcRepo, srcRemote := p.worktree, p.srcRepo, p.srcRemote
	baseRef, num := p.meta.BaseRef, p.meta.Number
	p.mu.Unlock()
	if srcRemote == "" {
		srcRemote = "origin"
	}
	if msg := fetchPRBase(worktree, srcRepo, srcRemote, p.git(), baseRef, num); msg != "" {
		return "", fmt.Errorf("git fetch %s: %s", baseRef, msg)
	}
	return prBaseRef(num), nil
}

// refreshDiffBase re-derives diffBase from the base ref already fetched. A
// pushed rebase onto (or merge of) a newer base moves the merge-base, and
// the old one would fold the base's own changes into "PR changes".
func (p *prSession) refreshDiffBase() {
	p.mu.Lock()
	worktree, srcRepo, srcRemote, baseRef, num := p.worktree, p.srcRepo, p.srcRemote, p.meta.BaseRef, p.meta.Number
	p.mu.Unlock()
	mb := gitMergeBase(worktree, "HEAD", prBaseRef(num))
	if mb == "" && srcRepo != "" && srcRemote != "" {
		mb = gitMergeBase(worktree, "HEAD", srcRemote+"/"+baseRef)
	}
	if mb == "" {
		return
	}
	p.mu.Lock()
	p.diffBase = mb
	p.diffBaseWarning = ""
	p.mu.Unlock()
}

// Rewritten reports whether the checkout's history no longer contains the
// PR head on the remote -- a rebase that hasn't been (force-)pushed yet.
// Until it is, the forge still holds the old commits: approving or merging
// would act on those, not on what is checked out.
func (p *prSession) Rewritten() bool {
	p.mu.Lock()
	fast := p.fastMode
	worktree, head := p.worktree, p.remoteHead()
	p.mu.Unlock()
	if fast {
		return false
	}
	return validSHA(head) && !gitIsAncestor(worktree, head, "HEAD")
}

// Push pushes the worktree's current commit to the PR's actual head branch
// on its head repo (which may be a fork). Without force, a rejection means
// the head moved since this checkout or since the last Pull, and the caller
// should Pull before trying again. With force -- only ever after the
// reviewer confirmed pushing a rebase -- it is --force-with-lease against the
// head this session last saw, so commits someone else pushed in the meantime
// are refused rather than silently discarded.
func (p *prSession) Push(force bool) error {
	p.mu.Lock()
	fast := p.fastMode
	worktree := p.worktree
	cloneURL, headRef := p.meta.HeadRepoCloneURL, p.meta.HeadRef
	token := p.token
	lease := p.remoteHead()
	p.mu.Unlock()
	if fast {
		return errors.New("push requires a local checkout; click 'Checkout locally' first")
	}
	if force && !validSHA(lease) {
		return errors.New("can't force-push: the PR head this checkout started from is unknown")
	}
	fg := p.git()

	if cloneURL == "" {
		cloneURL = fg.CloneURL
	}
	// However this checkout was cloned (https or ssh), the push goes over https
	// with the forge token, so it never stops to ask for a password.
	pushURL := cloneURL
	if token != "" {
		pushURL = httpsRemoteURL(cloneURL)
	}
	refspec := fmt.Sprintf("HEAD:refs/heads/%s", headRef)
	args := []string{"-C", worktree, "push"}
	if force {
		args = append(args, fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", headRef, lease))
	}
	out, err := gitAuthCmd(fg.Auth, append(args, pushURL, refspec)...).CombinedOutput()
	if err != nil {
		msg := fg.Auth.redact(strings.TrimSpace(string(out)))
		if force && strings.Contains(msg, "stale info") {
			return fmt.Errorf("git push: someone else pushed to %s since this checkout; pull their commits and rebase again: %s", headRef, msg)
		}
		return fmt.Errorf("git push: %w: %s", err, msg)
	}
	// What you pushed is now part of the PR: the PR head moves up to it, so
	// those commits leave "Your changes" and join "PR changes".
	if sha, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output(); err == nil {
		p.mu.Lock()
		p.meta.HeadSHA = strings.TrimSpace(string(sha))
		p.pushedSHA = ""
		p.mu.Unlock()
	}
	p.refreshDiffBase()
	return nil
}

// ---------------------------------------------------------------- HTTP

func (s *Server) prOrFail(w http.ResponseWriter) bool {
	if s.pr == nil {
		fail(w, http.StatusNotFound, "not a PR review session")
		return false
	}
	return true
}

func (p *prSession) metaMap(files map[string]string) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"number":          p.meta.Number,
		"title":           p.meta.Title,
		"author":          p.meta.Author,
		"base":            p.meta.BaseRef,
		"head":            p.meta.HeadRef,
		"state":           p.meta.State,
		"merged":          p.meta.Merged,
		"mergedAt":        p.meta.MergedAt,
		"writeAccess":     p.writeAccess,
		"readOnly":        p.token == "",
		"draftCount":      len(p.comments),
		"diffBaseWarning": p.diffBaseWarning,
		"headSHA":         p.meta.HeadSHA,
		"url":             p.target.URL,
		"files":           files,
		"fastMode":        p.fastMode,
		"sparseMode":      p.sparseMode,
		"localRepo":       p.srcRepo,
		"viewedFiles":     copyStringMap(p.viewedFiles),
		"fileHashes":      p.computeFileHashesLocked(files),
		"lastReviewedSHA": p.lastReviewedSHA,
		"assetPatterns":   prAssetPatternString(),
		"defaultFilter":   prDefaultFileFilter(),
	}
}

func copyStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

const defaultAssetPatternsCSV = "*.png, *.jpg, *.jpeg, *.webp, *.gif, *.svg, *.psd, *.tga, *.dds, *.fbx, *.obj, *.glb, *.gltf, *.blend, *.wav, *.mp3, *.ogg, *.mp4, *.unity, *.prefab, *.asset, *.mat, *.meta, *.uasset, *.umap, *.ttf, *.woff2, *.lock, package-lock.json, yarn.lock, pnpm-lock.yaml, go.sum, *.min.js, *.min.css"

func prAssetPatternString() string {
	if cfg := settings.Read(); cfg.PRAssetPatterns != nil && strings.TrimSpace(*cfg.PRAssetPatterns) != "" {
		return strings.TrimSpace(*cfg.PRAssetPatterns)
	}
	return defaultAssetPatternsCSV
}

func prDefaultFileFilter() string {
	if cfg := settings.Read(); cfg.PRDefaultFileFilter != nil {
		switch strings.ToLower(strings.TrimSpace(*cfg.PRDefaultFileFilter)) {
		case "code", "assets", "tests", "all":
			return strings.ToLower(strings.TrimSpace(*cfg.PRDefaultFileFilter))
		}
	}
	return "all"
}

func parseAssetPatterns(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		csv = defaultAssetPatternsCSV
	}
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// isAssetPath reports whether rel matches any configured asset glob pattern
// (matching either basename or full slash path, case-insensitively).
func isAssetPath(rel string, patterns []string) bool {
	if len(patterns) == 0 {
		patterns = parseAssetPatterns(prAssetPatternString())
	}
	lower := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(rel, "\\", "/"), "/"))
	base := path.Base(lower)
	for _, pat := range patterns {
		if strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, lower); ok {
				return true
			}
			trimmed := strings.TrimPrefix(pat, "**/")
			if trimmed != pat {
				if ok, _ := path.Match(trimmed, lower); ok {
					return true
				}
				if ok, _ := path.Match(trimmed, base); ok {
					return true
				}
			}
		} else if ok, _ := path.Match(pat, base); ok {
			return true
		}
	}
	return false
}

// classifyPRPath classifies a PR file into "assets", "tests", or "code".
func classifyPRPath(rel string, patterns []string) string {
	if isAssetPath(rel, patterns) {
		return "assets"
	}
	if isTestFile(rel) {
		return "tests"
	}
	return "code"
}

func patchHash(status, patch string) string {
	h := sha256.Sum256([]byte(status + "\x00" + patch))
	return hex.EncodeToString(h[:8])
}

// computeFileHashesLocked computes a content/patch fingerprint for each PR
// file so viewed-file checkmarks survive reloads and automatically reset when
// a file changes on Pull. Caller holds p.mu.
func (p *prSession) computeFileHashesLocked(files map[string]string) map[string]string {
	out := make(map[string]string, len(files))
	if p.fastMode {
		for rel, fd := range p.fastFiles {
			out[rel] = patchHash(fd.Status, fd.Patch)
		}
		return out
	}
	blobs := gitFileBlobHashes(p.worktree, "HEAD")
	for rel, st := range files {
		if h, ok := blobs[rel]; ok && h != "" {
			out[rel] = h
		} else {
			out[rel] = st + ":" + p.meta.HeadSHA
		}
	}
	return out
}

func (p *prSession) StoreRangeDiffs(base, head string, diffs []PRFileDiff) {
	if p == nil || base == "" || head == "" {
		return
	}
	m := make(map[string]PRFileDiff, len(diffs))
	for _, d := range diffs {
		m[strings.TrimPrefix(strings.ReplaceAll(d.Path, "\\", "/"), "/")] = d
	}
	p.mu.Lock()
	if p.rangeCache == nil {
		p.rangeCache = map[string]map[string]PRFileDiff{}
	}
	if len(p.rangeCache) >= 16 {
		for k := range p.rangeCache {
			delete(p.rangeCache, k)
			break
		}
	}
	p.rangeCache[base+".."+head] = m
	p.mu.Unlock()
}

func (p *prSession) IncrementalDiff(base, head, rel string) (PRFileDiff, bool) {
	if p == nil {
		return PRFileDiff{}, false
	}
	rel = strings.TrimPrefix(strings.ReplaceAll(rel, "\\", "/"), "/")
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := p.rangeCache[base+".."+head]; m != nil {
		d, ok := m[rel]
		return d, ok
	}
	return PRFileDiff{}, false
}

// handlePRViewed toggles a file's viewed state in the PR review session and
// persists it (keyed by current file hash) in the PR session file.
func (s *Server) handlePRViewed(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) || !localPost(w, r) {
		return
	}
	var body struct {
		Path   string `json:"path"`
		Viewed bool   `json:"viewed"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil || strings.TrimSpace(body.Path) == "" {
		fail(w, http.StatusBadRequest, "path is required")
		return
	}
	rel := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(body.Path), "\\", "/"), "/")
	p := s.pr
	files := s.ix.PRFiles()
	p.mu.Lock()
	hashes := p.computeFileHashesLocked(files)
	if p.viewedFiles == nil {
		p.viewedFiles = map[string]string{}
	}
	if body.Viewed {
		h := hashes[rel]
		if h == "" {
			h = p.meta.HeadSHA
		}
		p.viewedFiles[rel] = h
	} else {
		delete(p.viewedFiles, rel)
	}
	snap := copyStringMap(p.viewedFiles)
	if s.session != nil {
		s.session.Update(func(ws *WorkspaceSession) { ws.ViewedFiles = copyStringMap(snap) })
	}
	p.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "viewedFiles": snap, "fileHashes": hashes})
}

// handlePRMarkReviewed records the PR head commit up to which the reviewer has
// reviewed, enabling "Changes since last review" incremental diffs on later pushes.
func (s *Server) handlePRMarkReviewed(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) || !localPost(w, r) {
		return
	}
	var body struct {
		SHA string `json:"sha"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body)
	p := s.pr
	p.mu.Lock()
	sha := strings.TrimSpace(body.SHA)
	if sha == "" {
		sha = p.meta.HeadSHA
	}
	p.lastReviewedSHA = sha
	if s.session != nil {
		s.session.Update(func(ws *WorkspaceSession) { ws.LastReviewedSHA = sha })
	}
	p.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "lastReviewedSHA": sha})
}

// handlePRIncremental returns files changed between base (usually lastReviewedSHA)
// and head (usually prHeadSHA) in either local worktree or API-first fast mode.
func (s *Server) handlePRIncremental(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	p := s.pr
	p.mu.Lock()
	base := strings.TrimSpace(r.URL.Query().Get("base"))
	if base == "" {
		base = p.lastReviewedSHA
	}
	head := strings.TrimSpace(r.URL.Query().Get("head"))
	if head == "" {
		head = p.meta.HeadSHA
	}
	fast := p.fastMode
	provider, target, token := p.provider, p.target, p.token
	worktree := p.worktree
	p.mu.Unlock()

	if base == "" || head == "" {
		fail(w, http.StatusBadRequest, "base and head are required")
		return
	}
	if base == head {
		writeJSON(w, map[string]any{"base": base, "head": head, "files": []PRFileDiff{}})
		return
	}
	if fast {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		diffs, err := provider.CompareCommits(ctx, target, token, base, head)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		p.StoreRangeDiffs(base, head, diffs)
		if diffs == nil {
			diffs = []PRFileDiff{}
		}
		writeJSON(w, map[string]any{"base": base, "head": head, "files": diffs})
		return
	}
	if !validGitRef(base) || !validGitRef(head) {
		fail(w, http.StatusBadRequest, "invalid git ref")
		return
	}
	cfiles := gitCompareFiles(worktree, base, head)
	out := make([]PRFileDiff, 0, len(cfiles))
	for _, f := range cfiles {
		out = append(out, PRFileDiff{
			Path:      f.Path,
			OldPath:   f.From,
			Status:    f.Status,
			Additions: f.Add,
			Deletions: f.Del,
			Binary:    f.Binary,
		})
	}
	writeJSON(w, map[string]any{"base": base, "head": head, "files": out})
}

// UpgradeToLocal converts an API-first (-fast) PR session into a real local
// worktree in place without restarting the server or losing draft comments.
func (p *prSession) UpgradeToLocal(ctx context.Context, repoPath string, sparse bool, onProgress func(string)) error {
	p.mu.Lock()
	if !p.fastMode {
		p.mu.Unlock()
		return nil
	}
	provider, target := p.provider, p.target
	oldDir := p.worktree
	p.mu.Unlock()

	cloneDir := "."
	if strings.TrimSpace(repoPath) != "" {
		cwd, _ := os.Getwd()
		expanded, err := expandPath(repoPath, cwd)
		if err != nil {
			return err
		}
		top := cloneOf(expanded, target.Owner+"/"+target.Repo)
		if top == "" {
			return fmt.Errorf("%s is not a clone of %s/%s", expanded, target.Owner, target.Repo)
		}
		cloneDir = top
		rememberLocalClone(target.Owner+"/"+target.Repo, top)
	} else {
		st := &wbStore{path: workbenchStorePath()}
		if known := knownClone(st.Load(), target.Owner+"/"+target.Repo); known != "" {
			cloneDir = known
		}
	}

	upgraded, err := checkoutPRWithOpts(ctx, provider, target, cloneDir, checkoutOpts{Sparse: sparse}, onProgress)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.worktree = upgraded.worktree
	p.srcRepo = upgraded.srcRepo
	p.srcRemote = upgraded.srcRemote
	p.diffBase = upgraded.diffBase
	p.diffBaseWarning = upgraded.diffBaseWarning
	p.meta = upgraded.meta
	p.writeAccess = upgraded.writeAccess
	p.sparseMode = upgraded.sparseMode
	p.fastMode = false
	p.fastFiles = nil
	p.fastOrder = nil
	p.fastCache = nil
	p.mu.Unlock()

	if oldDir != "" && oldDir != upgraded.worktree {
		_ = os.RemoveAll(oldDir)
	}
	return nil
}

// rememberLocalClone records owner/repo -> dir in workbench.json so future
// `px0 <pr-url>` invocations reuse the same local clone automatically.
func rememberLocalClone(repo, dir string) {
	if repo == "" || dir == "" {
		return
	}
	st := &wbStore{path: workbenchStorePath()}
	_ = st.Update(func(f *wbFile) {
		if f.Clones == nil {
			f.Clones = map[string]string{}
		}
		f.Clones[repoKey(repo)] = dir
	})
}

// handlePRCheckoutLocal upgrades an active API-first (-fast) PR session to a
// full local worktree in place, re-indexing the workspace on the real checkout.
func (s *Server) handlePRCheckoutLocal(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) || !localPost(w, r) {
		return
	}
	var body struct {
		RepoPath string `json:"repoPath"`
		Sparse   bool   `json:"sparse"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)
	if !s.pr.IsFast() {
		writeJSON(w, map[string]any{"ok": true, "fastMode": false, "root": s.pr.Root()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	if err := s.pr.UpgradeToLocal(ctx, body.RepoPath, body.Sparse, nil); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	s.pr.mu.Lock()
	newRoot := s.pr.worktree
	diffBase := s.pr.diffBase
	headSHA := s.pr.meta.HeadSHA
	localRepo := s.pr.srcRepo
	sparseMode := s.pr.sparseMode
	s.pr.mu.Unlock()

	s.ix.SwitchRoot(newRoot)
	s.setPRRefs(diffBase, headSHA)
	s.ix.SetDiffBase(diffBase)
	s.ix.SetPRHead(headSHA)
	s.ix.SetPushedHead(headSHA)
	s.ix.Build()
	if s.gitWatcher != nil {
		s.gitWatcher.SetRoot(newRoot)
	}
	if s.lsp != nil {
		s.lsp.SetRoot(newRoot)
	}
	if s.agent != nil {
		s.agent.SetRoot(newRoot)
	}
	if s.threads != nil {
		s.threads.SetRoot(newRoot)
	}
	writeJSON(w, map[string]any{
		"ok":         true,
		"fastMode":   false,
		"root":       newRoot,
		"localRepo":  localRepo,
		"sparseMode": sparseMode,
	})
}

// parsePatchGutter extracts added, modified, and deleted new-file line numbers
// from a unified diff patch for gutter markers in fast (API-first) PR mode.
func parsePatchGutter(patch string) (added, modified, deleted []int) {
	if patch == "" {
		return nil, nil, nil
	}
	lines := strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n")
	newLine := 0
	inHunk := false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if strings.HasPrefix(l, "@@ ") {
			inHunk = true
			if idx := strings.Index(l, "+"); idx >= 0 {
				rest := l[idx+1:]
				end := strings.IndexAny(rest, ", ")
				if end > 0 {
					rest = rest[:end]
				}
				if n, err := strconv.Atoi(rest); err == nil {
					newLine = n
				}
			}
			continue
		}
		if !inHunk || strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "diff --git ") {
			continue
		}
		if strings.HasPrefix(l, "-") {
			delCount := 0
			for i < len(lines) && strings.HasPrefix(lines[i], "-") && !strings.HasPrefix(lines[i], "---") {
				delCount++
				i++
			}
			addStart := newLine
			addCount := 0
			for i < len(lines) && strings.HasPrefix(lines[i], "+") && !strings.HasPrefix(lines[i], "+++") {
				addCount++
				newLine++
				i++
			}
			i-- // compensate for outer loop i++
			if addCount == 0 {
				pos := addStart
				if pos < 1 {
					pos = 1
				}
				deleted = append(deleted, pos)
			} else {
				for k := 0; k < addCount; k++ {
					if k < delCount {
						modified = append(modified, addStart+k)
					} else {
						added = append(added, addStart+k)
					}
				}
			}
		} else if strings.HasPrefix(l, "+") {
			added = append(added, newLine)
			newLine++
		} else if strings.HasPrefix(l, " ") {
			newLine++
		}
	}
	return added, modified, deleted
}

func (s *Server) handlePRMeta(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	writeJSON(w, s.pr.metaMap(s.ix.PRFiles()))
}

// handlePRExistingComments fetches every comment already posted on the PR
// (top-level and inline) directly from the forge -- always live, never
// cached, since another reviewer may have commented since the page loaded.
func (s *Server) handlePRExistingComments(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	p := s.pr
	token := p.getToken()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	issue, review, err := p.provider.FetchComments(ctx, p.target, token)
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	if issue == nil {
		issue = []PRComment{}
	}
	if review == nil {
		review = []PRComment{}
	}
	writeJSON(w, map[string]any{"issueComments": issue, "reviewComments": review})
}

// handlePRIssueCommentPost posts a new top-level PR comment immediately (not
// part of the draft-then-submit review flow below, since GitHub's issue
// comments aren't tied to a review). Used both for starting a new top-level
// comment and for "replying" to one, since GitHub doesn't thread these.
func (s *Server) handlePRIssueCommentPost(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	p := s.pr
	token := p.getToken()
	if token == "" {
		fail(w, http.StatusForbidden, "no auth token configured; posting comments requires a "+p.provider.Info().Label+" token")
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || strings.TrimSpace(body.Body) == "" {
		fail(w, http.StatusBadRequest, "body is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	c, err := p.provider.PostIssueComment(ctx, p.target, token, strings.TrimSpace(body.Body))
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, c)
}

// handlePRReviewCommentReply posts an immediate, threaded reply to an
// existing inline review comment (not a new draft: this bypasses the
// draft-then-submit review flow, matching GitHub's own dedicated reply
// endpoint, which posts right away).
func (s *Server) handlePRReviewCommentReply(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	p := s.pr
	token := p.getToken()
	if token == "" {
		fail(w, http.StatusForbidden, "no auth token configured; posting comments requires a "+p.provider.Info().Label+" token")
		return
	}
	var body struct {
		CommentID int64  `json:"commentId"`
		Body      string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.CommentID <= 0 || strings.TrimSpace(body.Body) == "" {
		fail(w, http.StatusBadRequest, "commentId and body are required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	c, err := p.provider.ReplyToReviewComment(ctx, p.target, token, body.CommentID, strings.TrimSpace(body.Body))
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, c)
}

// handlePRReviewThreadResolve marks an inline review conversation resolved or
// unresolved on the forge.
func (s *Server) handlePRReviewThreadResolve(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	p := s.pr
	token := p.getToken()
	if token == "" {
		fail(w, http.StatusForbidden, "no auth token configured; resolving comments requires a "+p.provider.Info().Label+" token")
		return
	}
	var body struct {
		ThreadID string `json:"threadId"`
		Resolved bool   `json:"resolved"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || strings.TrimSpace(body.ThreadID) == "" {
		fail(w, http.StatusBadRequest, "threadId is required")
		return
	}
	threadID := strings.TrimSpace(body.ThreadID)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := p.provider.ResolveReviewThread(ctx, p.target, token, threadID, body.Resolved); err != nil {
		if errors.Is(err, ErrResolveUnsupported) {
			fail(w, http.StatusNotImplemented, err.Error())
			return
		}
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "threadId": threadID, "resolved": body.Resolved})
}

func (s *Server) handlePRComments(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	p := s.pr
	switch r.Method {
	case http.MethodGet:
		p.mu.Lock()
		defer p.mu.Unlock()
		comments := p.comments
		if comments == nil {
			comments = []prComment{}
		}
		writeJSON(w, map[string]any{"comments": comments})
	case http.MethodPost:
		if !localPost(w, r) {
			return
		}
		var body struct {
			Path string `json:"path"`
			Line int    `json:"line"`
			Side string `json:"side"`
			Body string `json:"body"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil ||
			body.Path == "" || body.Line <= 0 || strings.TrimSpace(body.Body) == "" {
			fail(w, http.StatusBadRequest, "path, line, and body are required")
			return
		}
		side := strings.ToUpper(body.Side)
		if side != "LEFT" {
			side = "RIGHT"
		}
		p.mu.Lock()
		p.nextID++
		c := prComment{ID: p.nextID, Path: body.Path, Line: body.Line, Side: side, Body: strings.TrimSpace(body.Body)}
		p.comments = append(p.comments, c)
		if s.session != nil {
			drafts := append([]prComment(nil), p.comments...)
			s.session.Update(func(ws *WorkspaceSession) { ws.Drafts = drafts })
		}
		p.mu.Unlock()
		writeJSON(w, c)
	default:
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handlePRCommentDelete(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	p := s.pr
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, c := range p.comments {
		if c.ID == id {
			p.comments = append(p.comments[:i], p.comments[i+1:]...)
			break
		}
	}
	if s.session != nil {
		drafts := append([]prComment(nil), p.comments...)
		s.session.Update(func(ws *WorkspaceSession) { ws.Drafts = drafts })
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handlePRSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	p := s.pr
	token, writeAccess := p.authState()
	if token == "" {
		fail(w, http.StatusForbidden, "no auth token configured; review submission is read-only")
		return
	}
	var body struct {
		Event string `json:"event"`
		Body  string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	event := strings.ToUpper(body.Event)
	if event != "APPROVE" && event != "REQUEST_CHANGES" && event != "COMMENT" {
		fail(w, http.StatusBadRequest, "event must be APPROVE, REQUEST_CHANGES, or COMMENT")
		return
	}
	if (event == "APPROVE" || event == "REQUEST_CHANGES") && !writeAccess {
		fail(w, http.StatusForbidden, "no push access on this repository; only Comment reviews are allowed")
		return
	}
	p.mu.Lock()
	comments := append([]prComment(nil), p.comments...)
	headSHA := p.meta.HeadSHA
	token = p.token
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := p.provider.SubmitReview(ctx, p.target, token, headSHA, comments, event, body.Body); err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	p.mu.Lock()
	p.comments = nil
	if headSHA != "" {
		p.lastReviewedSHA = headSHA
	}
	if s.session != nil {
		s.session.Update(func(ws *WorkspaceSession) {
			ws.Drafts = nil
			if headSHA != "" {
				ws.LastReviewedSHA = headSHA
			}
		})
	}
	p.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "lastReviewedSHA": headSHA})
}

// prMergeMessage is a commit title and body, as prefilled in the merge dialog.
type prMergeMessage struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

// prMergeDefaults are the forge-neutral starting points the merge dialog
// prefills for each method that writes a commit: the conventions GitHub,
// GitLab and Gitea all default to. Rebase writes no commit of its own.
// commits is newest first, as git log lists them.
func prMergeDefaults(meta PRMeta, commits []UnpushedCommit) map[string]prMergeMessage {
	var body strings.Builder
	for i := len(commits) - 1; i >= 0; i-- {
		fmt.Fprintf(&body, "* %s\n", commits[i].Subject)
	}
	return map[string]prMergeMessage{
		MergeMethodMerge:  {Title: fmt.Sprintf("Merge pull request #%d from %s", meta.Number, meta.HeadRef), Message: meta.Title},
		MergeMethodSquash: {Title: fmt.Sprintf("%s (#%d)", meta.Title, meta.Number), Message: strings.TrimSpace(body.String())},
	}
}

// prCommits lists the PR's own commits (merge-base..PR head), newest first.
func (s *Server) prCommits() []UnpushedCommit {
	p := s.pr
	p.mu.Lock()
	from, to := p.diffBase, p.meta.HeadSHA
	p.mu.Unlock()
	if !validSHA(from) || !validSHA(to) {
		return nil
	}
	return gitCommitsInRange(s.ix.Root(), from+".."+to, 200)
}

func validMergeMethod(m string) bool {
	return m == MergeMethodMerge || m == MergeMethodSquash || m == MergeMethodRebase
}

// handlePRMergeStatus reports whether the PR can merge and how, plus what the
// merge dialog needs to prefill: per-method default messages and the PR's
// commits. Always live from the forge; mergeability changes under you.
func (s *Server) handlePRMergeStatus(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	p := s.pr
	token := p.getToken()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	st, err := p.provider.MergeStatus(ctx, p.target, token)
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	commits := s.prCommits()
	if commits == nil {
		commits = []UnpushedCommit{}
	}
	p.mu.Lock()
	meta, writeAccess, token := p.meta, p.writeAccess, p.token
	p.mu.Unlock()
	root := s.ix.Root()
	hasInstruction := false
	if cfg := settings.Read(); cfg.GitCommitMessageInstruction != nil {
		hasInstruction = strings.TrimSpace(*cfg.GitCommitMessageInstruction) != ""
	}
	writeJSON(w, map[string]any{
		"status":   st,
		"canMerge": st.CanMerge && writeAccess && token != "",
		// The forge holds commits this checkout hasn't seen: merging now
		// would land code nobody here reviewed. Pull first.
		"stale":          st.HeadSHA != "" && st.HeadSHA != meta.HeadSHA,
		"rewritten":      p.Rewritten(),
		"inProgress":     gitOpInProgress(root),
		"unpushed":       gitCountSince(root, meta.HeadSHA),
		"defaults":       prMergeDefaults(meta, commits),
		"commits":        commits,
		"base":           meta.BaseRef,
		"hasInstruction": hasInstruction,
	})
}

// handlePRMerge merges the PR on the forge, exactly as confirmed in the
// dialog. The forge is told the head the reviewer saw, so a PR that moved
// since is refused there rather than merged unseen.
func (s *Server) handlePRMerge(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	p := s.pr
	token, writeAccess := p.authState()
	if token == "" {
		fail(w, http.StatusForbidden, "no auth token configured; merging requires a token")
		return
	}
	if !writeAccess {
		fail(w, http.StatusForbidden, "no push access on this repository; merging is not allowed")
		return
	}
	var body struct {
		Method  string `json:"method"`
		Title   string `json:"title"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || !validMergeMethod(body.Method) {
		fail(w, http.StatusBadRequest, "method must be merge, squash, or rebase")
		return
	}
	if op := gitOpInProgress(s.ix.Root()); op != "" {
		fail(w, http.StatusConflict, "a "+op+" is in progress in this checkout; finish or abort it first")
		return
	}
	if p.Rewritten() {
		fail(w, http.StatusConflict, "this checkout was rebased but not pushed; force-push it first, or the forge merges the old commits")
		return
	}
	p.mu.Lock()
	head := p.meta.HeadSHA
	token = p.token
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := p.provider.Merge(ctx, p.target, token, PRMergeRequest{
		Method:  body.Method,
		Title:   strings.TrimSpace(body.Title),
		Message: strings.TrimSpace(body.Message),
		HeadSHA: head,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrPRHeadMoved):
			fail(w, http.StatusConflict, "the PR has new commits since this checkout; pull and review them, then merge")
		case errors.Is(err, ErrPRNotMergeable):
			fail(w, http.StatusConflict, err.Error())
		default:
			fail(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	// The bar flips to Merged from the forge's own account of it.
	if fresh, err := p.provider.FetchPR(ctx, p.target, token); err == nil {
		p.mu.Lock()
		p.meta.State, p.meta.Merged, p.meta.MergedAt = fresh.State, fresh.Merged, fresh.MergedAt
		p.mu.Unlock()
	} else {
		p.mu.Lock()
		p.meta.Merged = true
		p.mu.Unlock()
	}
	writeJSON(w, map[string]any{"ok": true, "sha": res.SHA, "message": res.Message})
}

// handlePRMergeMessage has the harness write (or rewrite) the commit message
// a squash or merge commit lands with, from the PR's commits and diff, the
// user's commit message instructions in Settings, and any one-off
// instruction typed in the dialog. It only writes text: px0 shows it in the
// dialog, where it can still be edited before anything is merged.
func (s *Server) handlePRMergeMessage(w http.ResponseWriter, r *http.Request) {
	if !s.prOrFail(w) {
		return
	}
	if !localPost(w, r) {
		return
	}
	if !s.agentOrFail(w) {
		return
	}
	var body struct {
		Method      string `json:"method"`
		Instruction string `json:"instruction"`
		Title       string `json:"title"`
		Message     string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || (body.Method != MergeMethodSquash && body.Method != MergeMethodMerge) {
		fail(w, http.StatusBadRequest, "method must be squash or merge")
		return
	}
	p := s.pr
	p.mu.Lock()
	meta, from := p.meta, p.diffBase
	p.mu.Unlock()
	if !validSHA(from) {
		fail(w, http.StatusConflict, "the PR's merge base is unresolved, so there is no diff to describe")
		return
	}
	root := s.ix.Root()
	instructions := []string{}
	if cfg := settings.Read(); cfg.GitCommitMessageInstruction != nil {
		if t := strings.TrimSpace(*cfg.GitCommitMessageInstruction); t != "" {
			instructions = append(instructions, t)
		}
	}
	if t := strings.TrimSpace(body.Instruction); t != "" {
		instructions = append(instructions, t)
	}
	draft := strings.TrimSpace(strings.TrimSpace(body.Title) + "\n\n" + strings.TrimSpace(body.Message))
	prompt := mergeMessagePrompt(body.Method, meta, s.prCommits(),
		gitRangeStat(root, from, meta.HeadSHA), gitRangeDiff(root, from, meta.HeadSHA), draft, instructions)
	job, err := s.agent.StartPrompt(body.Method+" message", prompt)
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errAgentNone) {
			code = http.StatusBadRequest
		}
		fail(w, code, err.Error())
		return
	}
	writeJSON(w, job)
}

// handleLaunchPR lets an already-running px0 open another PR without
// disturbing its own session: it re-execs itself as a brand new process on
// a new port with "px0 -y <url>". The call returns as soon as the child starts.
func (s *Server) handleLaunchPR(w http.ResponseWriter, r *http.Request) {
	if !localPost(w, r) {
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || strings.TrimSpace(body.Target) == "" {
		fail(w, http.StatusBadRequest, "target is required")
		return
	}
	targetURL := strings.TrimSpace(body.Target)
	if _, _, ok := DetectPRURL(targetURL); !ok {
		fail(w, http.StatusBadRequest, "target must be a valid pull or merge request URL (e.g. "+prURLExamples+")")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	cmd := exec.Command(exe, "-y", targetURL)
	cmd.Dir = s.ix.Root()
	if err := cmd.Start(); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	go cmd.Wait() // reap without blocking the handler
	writeJSON(w, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- forge connect

// forgeTarget is the forge this workspace talks to: the PR's in a review
// session, otherwise the one the branch's remote points at. A plain
// workspace's target has only Provider and Host.
func (s *Server) forgeTarget() (GitProvider, PRTarget, bool) {
	if s.pr != nil {
		s.pr.mu.Lock()
		defer s.pr.mu.Unlock()
		return s.pr.provider, s.pr.target, s.pr.provider != nil
	}
	root := s.ix.Root()
	if !gitAvailable(root) {
		return nil, PRTarget{}, false
	}
	remote := gitRemoteURL(root, gitCurrentBranch(root))
	p := ForgeForRemote(remote)
	if p == nil {
		return nil, PRTarget{}, false
	}
	return p, PRTarget{Provider: p.Name(), Host: remoteHost(remote)}, true
}

// forgeMeta names the forge, whether px0 has a token for it (and from
// where), and how to get one. nil when the workspace has no forge px0 knows.
func (s *Server) forgeMeta() map[string]any {
	p, target, ok := s.forgeTarget()
	if !ok {
		return nil
	}
	source := ""
	if s.pr != nil {
		s.pr.mu.Lock()
		if s.pr.token != "" {
			source = s.pr.tokenSource
			if source == "" {
				source = "session"
			}
		}
		s.pr.mu.Unlock()
	} else {
		_, source = p.ResolveToken(settings.Read(), target)
	}
	return map[string]any{
		"info":     p.Info(),
		"host":     target.Host,
		"hasToken": source != "",
		"source":   source, // settings, env, gh, glab, session
		"setup":    p.TokenSetup(target.Host),
	}
}

// handleForgeConnect takes a token from the Connect dialog. In a PR review it
// is checked by reading the PR with it; one the forge rejects is never kept.
// It is saved to settings unless that would replace a token saved for
// another host of the same forge, in which case it is used for this session
// only. Either way a running review starts using it immediately.
func (s *Server) handleForgeConnect(w http.ResponseWriter, r *http.Request) {
	if !localPost(w, r) {
		return
	}
	var body struct {
		Token string `json:"token"`
		Extra string `json:"extra"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&body); err != nil || strings.TrimSpace(body.Token) == "" {
		fail(w, http.StatusBadRequest, "paste a token first")
		return
	}
	token, extra := strings.TrimSpace(body.Token), strings.TrimSpace(body.Extra)
	provider, target, ok := s.forgeTarget()
	if !ok {
		fail(w, http.StatusBadRequest, "this workspace's remote isn't on a forge px0 knows")
		return
	}
	info, setup := provider.Info(), provider.TokenSetup(target.Host)

	updates := map[string]any{info.TokenKey: token}
	if setup.Extra != nil {
		updates[setup.Extra.Key] = nilIfEmpty(extra)
	}
	persist := true
	if setup.HostKey != "" {
		// A token is already saved: keep it unless it is this host's own.
		if saved, _ := settings.ReadRawMap()[info.TokenKey].(string); strings.TrimSpace(saved) != "" {
			if _, src := provider.ResolveToken(settings.Read(), target); src != "settings" {
				persist = false
			}
		}
		updates[setup.HostKey] = target.Host
	}

	var prev map[string]any
	if persist {
		raw := settings.ReadRawMap()
		prev = map[string]any{}
		for k := range updates {
			prev[k] = raw[k] // nil deletes on restore
		}
		if err := settings.UpdateMap(updates); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	validated, writeAccess := false, false
	if s.pr != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if _, err := provider.FetchPR(ctx, target, token); err != nil {
			if persist {
				settings.UpdateMap(prev)
			}
			fail(w, http.StatusBadRequest, info.Label+" didn't accept this token: "+redactToken(err.Error(), token))
			return
		}
		validated = true
		writeAccess = provider.CheckPushAccess(ctx, target, token)
		s.pr.mu.Lock()
		s.pr.token, s.pr.tokenSource, s.pr.writeAccess = token, "settings", writeAccess
		if !persist {
			s.pr.tokenSource = "session"
		}
		s.pr.mu.Unlock()
	}
	writeJSON(w, map[string]any{"ok": true, "saved": persist, "validated": validated, "writeAccess": writeAccess})
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
