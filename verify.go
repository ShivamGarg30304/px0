package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"px0/internal/settings"
)

// VerifySuggestion is an auto-detected test/build command offered to the user.
// px0 never runs detected commands automatically; the user confirms one first.
type VerifySuggestion struct {
	Label   string `json:"label"`
	Command string `json:"command"`
	Source  string `json:"source"`
}

// VerifyRunSnapshot describes the current or most recent verify run.
type VerifyRunSnapshot struct {
	Running    bool   `json:"running"`
	Command    string `json:"command"`
	OK         bool   `json:"ok"`
	ExitCode   int    `json:"exitCode"`
	Error      string `json:"error,omitempty"`
	Output     string `json:"output"`
	StartedAt  int64  `json:"startedAt,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
}

const (
	verifyTimeout  = 5 * time.Minute
	verifyMaxBytes = 64 << 10
)

type verifyManager struct {
	mu     sync.Mutex
	snap   VerifyRunSnapshot
	buf    *tailBuffer
	cancel context.CancelFunc
	start  time.Time
}

func newVerifyManager() *verifyManager {
	return &verifyManager{}
}

func (vm *verifyManager) Snapshot() VerifyRunSnapshot {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	s := vm.snap
	if vm.buf != nil {
		s.Output = vm.buf.String()
	}
	if s.Running && !vm.start.IsZero() {
		s.DurationMs = time.Since(vm.start).Milliseconds()
	}
	return s
}

func (vm *verifyManager) Cancel() bool {
	vm.mu.Lock()
	c := vm.cancel
	vm.mu.Unlock()
	if c != nil {
		c()
		return true
	}
	return false
}

func (vm *verifyManager) Run(root, command string) VerifyRunSnapshot {
	vm.Cancel()

	ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
	buf := &tailBuffer{max: verifyMaxBytes}
	now := time.Now()

	vm.mu.Lock()
	vm.cancel = cancel
	vm.buf = buf
	vm.start = now
	vm.snap = VerifyRunSnapshot{
		Running:   true,
		Command:   command,
		StartedAt: now.UnixMilli(),
	}
	initial := vm.snap
	vm.mu.Unlock()

	go func() {
		defer cancel()
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.Command("cmd", "/C", command)
		} else {
			cmd = exec.Command("sh", "-c", command)
		}
		configureVerifyCmd(cmd)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CI=1", "GIT_TERMINAL_PROMPT=0")
		cmd.Stdout = buf
		cmd.Stderr = buf

		if err := ctx.Err(); err != nil {
			vm.mu.Lock()
			if vm.buf == buf {
				vm.snap.Running = false
				vm.snap.OK = false
				if err == context.DeadlineExceeded {
					vm.snap.ExitCode = 124
					vm.snap.Error = "verify command timed out"
				} else {
					vm.snap.ExitCode = 130
					vm.snap.Error = "cancelled"
				}
				vm.snap.DurationMs = time.Since(now).Milliseconds()
				vm.cancel = nil
			}
			vm.mu.Unlock()
			return
		}

		err := cmd.Start()
		if err == nil {
			killTree, releaseTree := attachVerifyProcessTree(cmd)
			defer releaseTree()
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err = <-done:
			case <-ctx.Done():
				killTree()
				select {
				case err = <-done:
				case <-time.After(3 * time.Second):
					err = ctx.Err()
				}
			}
		}
		exitCode := 0
		errStr := ""
		if err != nil {
			errStr = err.Error()
			switch {
			case ctx.Err() == context.DeadlineExceeded:
				exitCode = 124
				errStr = "verify command timed out"
			case ctx.Err() == context.Canceled:
				exitCode = 130
				errStr = "cancelled"
			default:
				if ee, ok := err.(*exec.ExitError); ok {
					exitCode = ee.ExitCode()
				} else {
					exitCode = 1
				}
			}
		}

		vm.mu.Lock()
		// Only overwrite if this run is still the active one.
		if vm.buf == buf {
			vm.snap.Running = false
			vm.snap.OK = err == nil
			vm.snap.ExitCode = exitCode
			vm.snap.Error = errStr
			vm.snap.Output = buf.String()
			vm.snap.DurationMs = time.Since(now).Milliseconds()
			vm.cancel = nil
		}
		vm.mu.Unlock()
	}()

	return initial
}

// detectVerifySuggestions inspects workspace manifest files to suggest common
// test/check commands without executing anything.
func detectVerifySuggestions(root string) []VerifySuggestion {
	if root == "" {
		return []VerifySuggestion{}
	}
	var out []VerifySuggestion
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(root, name))
		return err == nil
	}
	if exists("go.mod") {
		out = append(out, VerifySuggestion{Label: "Go tests", Command: "go test ./...", Source: "go.mod"})
	}
	if b, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(b, &pkg) == nil {
			if _, ok := pkg.Scripts["test"]; ok {
				out = append(out, VerifySuggestion{Label: "npm test", Command: "npm test", Source: "package.json"})
			}
			if _, ok := pkg.Scripts["check"]; ok {
				out = append(out, VerifySuggestion{Label: "npm run check", Command: "npm run check", Source: "package.json"})
			}
		}
	}
	if exists("Cargo.toml") {
		out = append(out, VerifySuggestion{Label: "Cargo tests", Command: "cargo test", Source: "Cargo.toml"})
	}
	if exists("pyproject.toml") || exists("pytest.ini") {
		out = append(out, VerifySuggestion{Label: "pytest", Command: "pytest", Source: "pyproject.toml"})
	}
	if b, err := os.ReadFile(filepath.Join(root, "Makefile")); err == nil {
		if strings.Contains(string(b), "\ntest:") || strings.HasPrefix(string(b), "test:") {
			out = append(out, VerifySuggestion{Label: "make test", Command: "make test", Source: "Makefile"})
		}
	}
	if out == nil {
		out = []VerifySuggestion{}
	}
	return out
}

func (s *Server) handleVerifyStatus(w http.ResponseWriter, r *http.Request) {
	cfg := settings.Read()
	cmd := ""
	if cfg.VerifyCommand != nil {
		cmd = strings.TrimSpace(*cfg.VerifyCommand)
	}
	autoRun := cfg.VerifyAutoRun != nil && *cfg.VerifyAutoRun
	available := s.pr == nil || !s.pr.IsFast()
	var suggestions []VerifySuggestion
	if available {
		suggestions = detectVerifySuggestions(s.ix.Root())
	} else {
		suggestions = []VerifySuggestion{}
	}
	writeJSON(w, map[string]any{
		"available":   available,
		"command":     cmd,
		"autoRun":     autoRun,
		"suggestions": suggestions,
		"run":         s.verify.Snapshot(),
	})
}

func (s *Server) handleVerifyRun(w http.ResponseWriter, r *http.Request) {
	if !localPost(w, r) {
		return
	}
	if s.pr != nil && s.pr.IsFast() {
		fail(w, http.StatusConflict, "verify requires a local checkout; click 'Checkout locally' first")
		return
	}
	var body struct {
		Command string `json:"command"`
		Save    bool   `json:"save"`
		AutoRun *bool  `json:"autoRun"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)
	cmd := strings.TrimSpace(body.Command)
	if cmd == "" {
		if cfg := settings.Read(); cfg.VerifyCommand != nil {
			cmd = strings.TrimSpace(*cfg.VerifyCommand)
		}
	}
	if cmd == "" {
		fail(w, http.StatusBadRequest, "no verify command configured")
		return
	}
	if body.Save || body.AutoRun != nil {
		updates := map[string]any{}
		if body.Save {
			updates["verify.command"] = cmd
		}
		if body.AutoRun != nil {
			updates["verify.autoRun"] = *body.AutoRun
		}
		_ = settings.UpdateMap(updates)
	}
	snap := s.verify.Run(s.ix.Root(), cmd)
	writeJSON(w, map[string]any{"ok": true, "run": snap})
}

func (s *Server) handleVerifyCancel(w http.ResponseWriter, r *http.Request) {
	if !localPost(w, r) {
		return
	}
	cancelled := s.verify.Cancel()
	writeJSON(w, map[string]any{"ok": true, "cancelled": cancelled, "run": s.verify.Snapshot()})
}
