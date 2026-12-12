package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	_ "modernc.org/sqlite"
)

// errPermanent marks a failure that a retry cannot fix, such as a session
// that is not running or a rejected token.
var errPermanent = errors.New("permanent")

func permanent(err error) bool { return errors.Is(err, errPermanent) }

// errBusy marks a chat that cannot take a wake yet (busy, or an earlier wake
// is still waiting); the notifier keeps the attention and tries again later.
var errBusy = errors.New("busy")

// errUnclaimed marks a worker whose agent has not claimed a chat yet; that is
// not a failure.
var errUnclaimed = errors.New("unclaimed")

// errElsewhere marks a worker whose chat lives on another machine, or whose
// routine token this machine does not hold: another helper owns that wake.
var errElsewhere = errors.New("elsewhere")

// deliver wakes the chat the worker last claimed in FireController.
func deliver(ctx context.Context, config *Config, location client.WakeLocation, text string) error {
	switch location.Kind {
	case "":
		return fmt.Errorf("%w: the worker has not said which chat it lives in (worker_wake_location_claim)", errUnclaimed)
	case "codex", "claude":
		if !strings.EqualFold(location.Host, config.Host) {
			return fmt.Errorf("%w: chat is on %s", errElsewhere, location.Host)
		}
		if location.Kind == "codex" {
			return deliverCodex(ctx, location.Target, text)
		}
		return deliverClaude(ctx, location.Target, text)
	case "routine":
		if file, ok := config.RoutineTokens[location.Target]; ok {
			return deliverRoutine(ctx, location.Target, file, text)
		}
		if slices.Contains(config.RoutineRuns, location.Target) || slices.Contains(config.RoutineRuns, "*") {
			return deliverRoutineRun(ctx, location.Target)
		}
		return fmt.Errorf("%w: no token or login for routine %s", errElsewhere, location.Target)
	}
	return fmt.Errorf("%w: unknown location kind %q", errPermanent, location.Kind)
}

// deliverCodex steers a busy chat on the shared Codex app-server: the text
// joins the running turn at its next step. Otherwise it queues the text on the
// thread; whichever Codex process holds the thread (CLI, desktop app or IDE
// panel) runs it as a new turn, after any running turn. A chat the shared
// app-server has unloaded is loaded there again so it runs the wake at once. codexQueueMu serializes the check-then-queue
// below, so two workers that live in the same chat cannot both queue a wake
// at once.
var codexQueueMu sync.Mutex

func deliverCodex(ctx context.Context, thread, text string) error {
	codexQueueMu.Lock()
	defer codexQueueMu.Unlock()
	err := steerCodex(ctx, codexControlSocket(), thread, text)
	if err == nil {
		log.Printf("codex: steered wake into the running turn of %s", thread)
		return nil
	}
	if !errors.Is(err, errNotSteered) {
		log.Printf("codex steer: %v", err)
	}
	if waiting, err := codexWakeWaiting(ctx, thread); err != nil {
		log.Printf("codex queue check: %v", err)
	} else if waiting {
		return fmt.Errorf("%w: an earlier wake is still queued for this chat", errBusy)
	}
	out, err := exec.CommandContext(ctx, "codex", "queue", "--thread", thread, "--message", text).CombinedOutput()
	if err != nil {
		return fmt.Errorf("codex queue: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// The queue is the one copy of the wake: whichever process runs it removes
	// it, so loading the chat cannot run it twice, and Codex still runs it
	// after any turn that started meanwhile.
	if resumed, err := loadCodexThread(ctx, codexControlSocket(), thread); err != nil {
		log.Printf("codex: could not load idle chat %s on the shared app-server, the wake waits for the chat to open: %v", thread, err)
	} else if resumed {
		log.Printf("codex: loaded idle chat %s on the shared app-server to run its wake", thread)
	}
	return nil
}

// codexWakeWaiting reports whether a wake is already queued and not yet run
// for the thread, so a busy or closed chat gets one wake, not a pile.
func codexWakeWaiting(ctx context.Context, thread string) (bool, error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, _ := os.UserHomeDir()
		home = filepath.Join(dir, ".codex")
	}
	path := filepath.Join(home, "queue_1.sqlite")
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return false, err
	}
	defer db.Close()
	var n int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM queued_items WHERE thread_id=? AND instr(payload_json, '[FireController wake]') > 0`, thread).Scan(&n)
	return n > 0, err
}

type claudeRegistration struct {
	PID                 int    `json:"pid"`
	SessionID           string `json:"sessionId"`
	Name                string `json:"name"`
	MessagingSocketPath string `json:"messagingSocketPath"`
	UpdatedAt           int64  `json:"updatedAt"`
	Status              string `json:"status"`
}

func claudeSessionsDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "sessions")
}

// findClaudeSession returns the live session with this id, with its
// messaging key. A resumed session keeps its id under a new process.
func findClaudeSession(sessionID string) (claudeRegistration, string, error) {
	dir := claudeSessionsDir()
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	var best claudeRegistration
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var r claudeRegistration
		if json.Unmarshal(data, &r) != nil || r.PID <= 0 || r.MessagingSocketPath == "" {
			continue
		}
		if r.SessionID != sessionID {
			continue
		}
		if syscall.Kill(r.PID, 0) != nil {
			continue
		}
		if r.UpdatedAt >= best.UpdatedAt {
			best = r
		}
	}
	if best.PID == 0 {
		return best, "", fmt.Errorf("%w: no running Claude Code session %s", errPermanent, sessionID)
	}
	keys, _ := filepath.Glob(filepath.Join(dir, fmt.Sprintf("%d.*.key", best.PID)))
	if len(keys) != 1 {
		return best, "", fmt.Errorf("%w: messaging key for session %d not found", errPermanent, best.PID)
	}
	key, err := os.ReadFile(keys[0])
	if err != nil {
		return best, "", err
	}
	return best, strings.TrimSpace(string(key)), nil
}

// deliverClaude sends the text to a running Claude Code session through its
// local messaging socket. The session shows it as an incoming message and runs
// it when idle; crossSessionInbound=accept in settings avoids a Deliver/Deny
// prompt in sessions that ask.
func deliverClaude(ctx context.Context, sessionID, text string) error {
	session, key, err := findClaudeSession(sessionID)
	if err != nil {
		// A stopped background session (such as one fc-wake -launch started)
		// is resumed under its own ID with the wake as its next message, as a
		// closed Codex chat is reloaded. Other stopped sessions stay stopped.
		if job, ok := findClaudeBackgroundJob(sessionID); ok {
			return resumeClaudeBackground(ctx, job, text)
		}
		return err
	}
	// A busy session is woken anyway: Claude Code hands an incoming message to
	// the running turn at its next step, so the message steers that turn.
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", session.MessagingSocketPath)
	if err != nil {
		return fmt.Errorf("session %d socket: %w", session.PID, err)
	}
	defer conn.Close()
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	encoder := json.NewEncoder(conn)
	if err := encoder.Encode(map[string]any{"type": "auth", "token": key}); err != nil {
		return err
	}
	if err := encoder.Encode(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}}); err != nil {
		return err
	}
	// Read any immediate reply so a rejected auth shows in the log.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if line, err := bufio.NewReader(conn).ReadString('\n'); err == nil && strings.Contains(line, "error") {
		return fmt.Errorf("%w: session %d replied %s", errPermanent, session.PID, strings.TrimSpace(line))
	}
	return nil
}

// deliverRoutine fires a claude.ai routine pinned to a session.
func deliverRoutine(ctx context.Context, id, tokenFile, text string) error {
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return fmt.Errorf("%w: routine token: %v", errPermanent, err)
	}
	body, _ := json.Marshal(map[string]string{"text": text})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/claude_code/routines/"+id+"/fire", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("anthropic-beta", "experimental-cc-routine-2026-04-01")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	switch {
	case response.StatusCode == http.StatusOK:
		return nil
	case response.StatusCode >= 400 && response.StatusCode < 429:
		return fmt.Errorf("%w: routine fire %d: %s", errPermanent, response.StatusCode, reply)
	default:
		return fmt.Errorf("routine fire %d: %s", response.StatusCode, reply)
	}
}

// deliverRoutineRun runs a routine with this machine's Claude Code login
// (~/.claude/.credentials.json, kept fresh by Claude Code itself). A routine
// bound to a session accepts no caller text, so the session gets the routine's
// stored prompt. The helper never refreshes the login: refreshing rotates the
// token Claude Code holds.
func deliverRoutineRun(ctx context.Context, id string) error {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	data, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err != nil {
		return fmt.Errorf("%w: Claude Code login: %v", errPermanent, err)
	}
	var creds struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(data, &creds) != nil || creds.OAuth.AccessToken == "" {
		return fmt.Errorf("%w: no Claude Code login on this machine", errPermanent)
	}
	if creds.OAuth.ExpiresAt > 0 && time.Now().UnixMilli() >= creds.OAuth.ExpiresAt {
		return fmt.Errorf("%w: the Claude Code login on this machine has expired; start Claude Code once to refresh it", errPermanent)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/code/triggers/"+id+"/run", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+creds.OAuth.AccessToken)
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("anthropic-beta", "ccr-triggers-2026-01-30")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	switch {
	case response.StatusCode == http.StatusOK:
		return nil
	case response.StatusCode >= 400 && response.StatusCode < 429:
		return fmt.Errorf("%w: routine run %d: %s", errPermanent, response.StatusCode, reply)
	default:
		return fmt.Errorf("routine run %d: %s", response.StatusCode, reply)
	}
}

// claudeBackgroundJob is a background session's saved state
// (~/.claude/jobs/<short id>/state.json).
type claudeBackgroundJob struct {
	ShortID   string `json:"-"`
	SessionID string `json:"sessionId"`
}

func findClaudeBackgroundJob(sessionID string) (claudeBackgroundJob, bool) {
	dir := filepath.Join(filepath.Dir(claudeSessionsDir()), "jobs")
	files, _ := filepath.Glob(filepath.Join(dir, "*", "state.json"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var job claudeBackgroundJob
		if json.Unmarshal(data, &job) == nil && job.SessionID == sessionID {
			job.ShortID = filepath.Base(filepath.Dir(file))
			return job, true
		}
	}
	return claudeBackgroundJob{}, false
}

// resumeClaudeBackground restarts the stopped session under its own ID with
// its original flags (claude respawn), waits for it to register, then sends
// the wake through its messaging socket like any running session.
func resumeClaudeBackground(ctx context.Context, job claudeBackgroundJob, text string) error {
	out, err := exec.CommandContext(ctx, claudeBinary(), "respawn", job.ShortID).CombinedOutput()
	if err != nil {
		return fmt.Errorf("respawn Claude session %s: %v: %s", job.ShortID, err, strings.TrimSpace(string(out)))
	}
	for range 30 {
		if _, _, err := findClaudeSession(job.SessionID); err == nil {
			log.Printf("claude: restarted stopped background session %s to run its wake", job.SessionID)
			return deliverClaude(ctx, job.SessionID, text)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("%w: restarted Claude session %s did not come back", errBusy, job.SessionID)
}
