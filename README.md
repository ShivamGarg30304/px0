<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://px0.ai/logo/px0-logo-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="https://px0.ai/logo/px0-logo-light.png">
  <img alt="px0" src="https://px0.ai/logo/px0-logo-dark.png" width="120">
</picture>

---

px0 is a review workbench and speed-first IDE built for AI-generated code. It turns your browser into a zero-latency console with native Git and multi-forge pull request integrations, instant search across massive codebases, in-place quick fixes, and seamless handoff to local AI coding harnesses.

As AI agents author more code directly from the terminal, engineering productivity is no longer constrained by how fast you type - it is constrained by how fast you can review, navigate, and verify changes. px0 replaces heavy, multi-gigabyte editing suites with an instant, distraction-free environment built specifically for this review loop.

- Less than 1 ms cold start
- 20-30 MB server daemon RAM (100-180 MB total with browser tab, vs. VS Code at 1,440 MB)
- Single static Go binary with zero runtime dependencies (no Electron, no Node, no CGO)
- Native Chroma syntax highlighting for ~280 languages
- Cross-platform support across macOS, Linux, BSD, and Windows

See full performance benchmarks and comparisons at [px0.ai/benchmarks](https://px0.ai/benchmarks).

## Features

- Review workbench: Run `px0` with no arguments to open a unified launchpad on a single port, browse projects, and keep unsubmitted review drafts across sessions.
- Multi-forge pull request reviews: Review pull requests and merge requests from GitHub, GitLab (cloud and self-hosted), Gitea/Forgejo/Codeberg, and Bitbucket Cloud directly from their URLs (`px0 <pr-url>`).
- Fast and large-repo PR checkout: Reuse existing local clones (`-repo`), skip Git LFS downloads by default, materialize only PR-touched files (`-sparse`), or review instantly with zero local clone in API-first mode (`-fast`) with one-click upgrade to a local checkout.
- PR review workflow controls: Filter PR files by category (`All`, `Code`, `Tests`, `Assets`), track hash-persisted viewed-file progress (`Alt+V` and `Alt+N`), toggle incremental diffs ("Since last review"), resolve or unresolve review comment threads, and compare any two commits or branches in a dedicated Compare modal.
- AI-assisted PR review and Quick-Ask: Select any diff or code range and press `Alt+Q` for quick presets (`Why is this here?`, `Check edge cases`, `Suggest fix`, `Suggest PR comments`), or run full-PR and per-file AI reviews in the `AI Review` inspector tab with editable findings you can insert as PR draft comments in one click.
- PR-aware Code Understanding: Press `Alt+P` on selected code to prefill a flow trace prompt with harness and model pickers, highlight `added`, `modified`, and `removed` steps against the PR diff, and export diagrams as Markdown, Mermaid, or SVG.
- Hands-free Verify Loop: Run explicitly approved test or build commands from the PR bar (with automatic command suggestions from `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`, and `Makefile`), enable optional auto-verify after `Batch Apply` or `Pull`, and send failing test logs to AI in one click.
- Multi-turn agent threads: Anchor conversations to code ranges (`Alt+T`), stream live tool execution over Server-Sent Events, queue batch inline edits across files (`Alt+E`), and dispatch to Claude Code, Gemini CLI, Cursor Agent, Antigravity, OpenCode, Codex, Aider, or Goose.
- Unpushed commit review and Git control: Inspect unpushed commits one file diff at a time, stage/unstage files or individual hunks, commit with AI messages, resolve PR rebase conflicts with AI, and squash/merge directly from the browser.
- In-place quick edits: Edit and save a file in the browser (`Cmd/Ctrl+E`, `Cmd/Ctrl+S`) with unsaved-change protection when an agent prompt is overkill.
- Fast navigation and virtual rendering: Fuzzy file search (`Cmd/Ctrl+P`), symbol outline (`Cmd/Ctrl+Shift+O`), workspace regex search (`Cmd/Ctrl+Shift+F`), smooth 400,000-line virtualized scrolling (~60 DOM rows), and automatic OS memory reclamation after 15 seconds idle.
- Rich code viewer: 14 built-in themes, rendered Markdown with Mermaid diagrams, CSV/TSV table view, image inspector, and optional zero-config LSP.

## PR Review and AI Workflow Enhancements

This fork extends upstream px0 with a complete PR review, comparison, AI comment suggestion, and verification workflow that works across GitHub, GitLab, Gitea/Forgejo, and Bitbucket Cloud on macOS, Linux, and Windows.

### Fast Checkout, Local Repo Reuse, and API-First Mode

- Local repo reuse (`-repo <path>`): Point px0 at an existing local clone to create a fast detached worktree without re-cloning. px0 remembers the repo-to-path mapping for future PRs on the same repository.
- Instant API-first mode (`-fast`): Open any PR immediately using only the forge REST API with zero local `git clone`. Upgrade to a full local checkout at any time with the `Checkout locally` button in the PR bar.
- Large repository support: `GIT_LFS_SKIP_SMUDGE=1` is enabled by default (configurable via `git.lfsSmudge` in Settings), and `-sparse` checks out only PR-touched files in the worktree.

### File Category Filters, Viewed Tracking, and Thread Resolution

- Category filter pills (`All`, `Code`, `Tests`, `Assets`): Hide binary, image, 3D, audio, video, Unity/Unreal, lockfile, and minified assets from the PR tree, file stepping, viewed progress counts, and AI review prompts. Customize glob rules via `pr.assetPatterns` and `pr.defaultFileFilter` in Settings.
- Persisted viewed-file progress: Mark files viewed from the sidebar checkbox, diff strip, or `Alt+V`, and jump to the next unviewed file with `Alt+N` or `Next unviewed`. State persists per PR keyed by file blob/patch hash, so files automatically reset to unviewed if new commits modify them after `Pull`.
- Thread resolution: Resolve and unresolve inline review comment conversations directly from the PR comments panel on GitHub, GitLab, and Bitbucket Cloud.

### Incremental PR Diff and Commit-to-Commit Compare

- Changes since last review: Submitting a review or clicking `Mark reviewed` saves the reviewed PR head SHA. When new commits land, toggle `Since last review` in the PR bar to inspect only `lastReviewedSHA..headSHA`.
- Commit-to-commit compare modal: Click `Compare` in the top bar, PR toolbar, or Git panel (or click the compare icon on any recent commit, or run `Git: Compare Commits...` from the Command Palette) to pick presets, recent commits, branches, or tags, filter changed files, and inspect pinned split/unified diffs.

### Quick-Ask AI, Insertable PR Comment Suggestions, and Code Understanding

- Quick-Ask selection popover (`Alt+Q`): Select lines in a diff or file to run presets (`Why is this here?`, `Check edge cases`, `Suggest fix`, `Suggest PR comments`) or ask a custom question with inline harness and model selectors.
- AI PR Review with one-click draft insert: Click `Review with AI` in the PR bar or open the `AI Review` tab in the right inspector to run a full-PR, single-file, or selection review. Each suggestion shows severity, a clickable `file:line` jump, editable comment text, `Insert as draft` (or `Insert all`), `Fix locally`, and a collapsible raw output viewer. Inserted items become editable PR drafts and are never auto-posted.
- PR-aware Code Understanding (`Alt+P`): Pressing `Alt+P` on a selection opens the Code Understanding prompt prefilled with an anchor pill so you can choose a harness/model or refine the question before tracing. Enable `PR Diff` to highlight `added`, `modified`, and `removed` steps in the flow diagram, and export flows via `Copy MD`, `Mermaid`, or `SVG`.
- Windows command-line overflow protection: Large prompts sent to CLI harnesses on Windows automatically spill to a cleaned-up OS temp file so tools like `agy.exe`, `gemini`, `claude`, and `codex` do not hit `CreateProcess` argument length limits.

### Hands-Free Verify Loop

- Approved test/build runner: Click `Verify` in the PR bar (or `PR: Run Verify Command...` in the Command Palette) to select an auto-detected command (`go test ./...`, `npm test`, `npm run check`, `cargo test`, `pytest`, `make test`) or enter a custom command. Unapproved commands are never executed automatically.
- Auto-verify and AI failure diagnosis: Enable `Auto-run` (`verify.autoRun`) to automatically re-verify after `Batch Apply` or `Pull`, track live `Running` / `PASS` / `FAIL` status in the PR bar pill, cancel running jobs, and click `Fix failing test with AI` when checks fail.

### Key PR Review Shortcuts

| Shortcut / Control | Context | Action |
| ------------------ | ------- | ------ |
| `Alt+Q` | Selection in diff or editor | Open Quick-Ask AI popover (presets, custom question, suggest PR comments) |
| `Alt+R` | Selection in diff or editor | Open inline PR review comment composer |
| `Alt+P` | Selection in diff or editor | Prefill Code Understanding flow prompt with code anchor |
| `Alt+T` | Selection or active line | Start multi-turn AI agent thread |
| `Alt+E` | Selection or active line | Open inline AI edit composer |
| `Alt+V` | PR review mode | Toggle current file viewed state |
| `Alt+N` | PR review mode | Jump to next unviewed file in active filter |
| `[c` / `]c` | Diff view | Jump to previous / next diff hunk |
| `[f` / `]f` | Diff view | Jump to previous / next changed file |
| `Cmd/Ctrl+D` | Active tab | Toggle split / unified diff view |

## Installation

Quick install (macOS, Linux, BSD):

```bash
curl -fsSL https://px0.ai/install.sh | sh
```

Build from source on macOS / Linux (requires Go 1.24+ and Node.js or Bun):

```bash
git clone https://github.com/ShivamGarg30304/px0.git
cd px0
make build
install -d ~/.local/bin && install px0 ~/.local/bin/
```

Build and run from source on Windows (PowerShell, requires Go 1.24+ and Node.js):

```powershell
git clone https://github.com/ShivamGarg30304/px0.git
cd px0
node ./scripts/build-web.js
go build -trimpath -o px0.exe .
```

To update an existing installation:

```bash
px0 --update
```

## Usage

```bash
# Open the review workbench: pick any directory or paste a PR URL
px0

# Inspect current directory
px0 .

# Inspect a specific directory or file
px0 ~/workspace/project
px0 main.go:42

# Review a pull request: GitHub, GitLab, Gitea/Forgejo/Codeberg, or Bitbucket Cloud
# (first time? see docs/features/pr-review-getting-started.md)
px0 https://github.com/owner/repo/pull/123
px0 -repo ~/code/repo https://github.com/owner/repo/pull/123   # reuse existing local clone (remembered)
px0 -fast https://github.com/owner/repo/pull/123               # instant API-first review (zero clone)
px0 -sparse https://github.com/owner/repo/pull/123             # sparse worktree (PR-touched files only)
px0 https://gitlab.com/group/project/-/merge_requests/45
px0 https://codeberg.org/owner/repo/pulls/7
px0 https://bitbucket.org/workspace/repo/pull-requests/9

# Remote or headless server mode
px0 -host 0.0.0.0 -port 7777 ~/workspace

# Behind a reverse proxy under a subpath
px0 -base-path /rev-123/ -host 0.0.0.0 -port 7777 ~/workspace
```

When px0 binds to `0.0.0.0`, it prints a `network` URL for every unique non-loopback IPv4 address on the machine, using the port selected by the listener:

```text
  url:        http://0.0.0.0:7777
  network:    http://10.0.0.15:7777
  network:    http://192.168.1.42:7777
```

With no target, px0 serves the [review workbench](docs/features/workbench.md) instead, which runs each directory or PR you open as its own px0 under `/w/<id>/` on the same port. Its list of what you opened is saved in `$XDG_STATE_HOME/px0/workbench.json` (or `~/.px0/workbench.json`).

Open the address that is reachable from your local machine. The list can include LAN, VPN, and container-network addresses, depending on the remote host's interfaces.

Access securely over Tailscale, WireGuard, reverse proxy, or Cloudflare Tunnel with zero remote setup overhead and workspace-confined file access (path traversal protection and DNS rebinding checks). Anyone who can reach the address can also edit files in that workspace, so expose it only over trusted networks. The workbench goes further: anyone who can reach it can browse and open any directory px0 can read.

## Development

```bash
git clone https://github.com/ShivamGarg30304/px0.git
cd px0

# Bundle frontend assets (uses Bun if available, otherwise Node.js fallback)
node ./scripts/build-web.js

# Validate frontend modules
node ./scripts/check-web.js

# Run tests
make test

# Live frontend development (serves web/ assets directly from disk)
go run . -dev .

# Build binary
make build
```

## Benchmarks

```bash
# Clone the benchmark corpus (~3 GB: Linux, Kubernetes, TypeScript, etc.)
./benchmark.sh --clone

# Run benchmarks across the corpus
./benchmark.sh

# Compare px0 directly against VS Code on the current workspace
./benchmark.sh --vscode .

# Profile memory lifecycle (index, search, idle memory release)
./benchmark.sh --memory bench-repos/linux
```

> Architecture and Memory Accounting: px0 separates the lightweight native Go daemon from the browser-rendered UI. The Go server consumes 20-30 MB resident RAM (RSS). The active browser tab allocates 80-150 MB for DOM nodes, V8 JS runtime, and GPU compositing. Combined, the total local memory footprint is 100-180 MB (85-90% lighter than Electron IDEs like VS Code at 1,440 MB, which bundle dedicated Chromium and Node runtimes). In remote or container environments (`px0 -host 0.0.0.0`), the remote host pays strictly the 20-30 MB server cost. See [BENCHMARKS.md](BENCHMARKS.md) for full methodology and breakdowns.

## Documentation

- [PR Review Guide](docs/features/github-pr-review.md)
- [Architecture and API Reference](docs/internals/architecture.md)
- [Docs](https://px0.ai/docs)
- [Benchmarks](https://px0.ai/benchmarks)
- [Blog](https://px0.ai/blog)
- [Changelog](https://px0.ai/changelog)
- [Partners](https://px0.ai/design-partners)

## License

[MIT License](LICENSE) (c) Arpit Bhayani
