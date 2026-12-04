package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// errPermanent marks a failure that a retry cannot fix, such as a session
// that is not running or a rejected token.
var errPermanent = errors.New("permanent")

func permanent(err error) bool { return errors.Is(err, errPermanent) }

func deliver(ctx context.Context, w *Worker, text string) error {
	switch {
	case w.CodexThread != "":
		return deliverCodex(ctx, w.CodexThread, text)
	case w.ClaudeSession != nil:
		return deliverClaude(ctx, w.ClaudeSession, text)
	default:
		return deliverRoutine(ctx, w.Routine, text)
	}
}

// deliverCodex queues the text on an existing Codex thread. Whichever Codex
// process holds the thread (CLI, desktop app or IDE panel) runs it as a new
// turn, after any running turn; a thread nobody has open runs it when opened.
func deliverCodex(ctx context.Context, thread, text string) error {
	out, err := exec.CommandContext(ctx, "codex", "queue", "--thread", thread, "--message", text).CombinedOutput()
	if err != nil {
		return fmt.Errorf("codex queue: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

type claudeRegistration struct {
	PID                 int    `json:"pid"`
	SessionID           string `json:"sessionId"`
	Name                string `json:"name"`
	MessagingSocketPath string `json:"messagingSocketPath"`
	UpdatedAt           int64  `json:"updatedAt"`
}

func claudeSessionsDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "sessions")
}

// findClaudeSession returns the most recently updated live session matching
// the selector, with its messaging key.
func findClaudeSession(selector *ClaudeSession) (claudeRegistration, string, error) {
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
		if selector.SessionID != "" && r.SessionID != selector.SessionID || selector.Name != "" && r.Name != selector.Name {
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
		return best, "", fmt.Errorf("%w: no running Claude Code session matches %+v", errPermanent, *selector)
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
func deliverClaude(ctx context.Context, selector *ClaudeSession, text string) error {
	session, key, err := findClaudeSession(selector)
	if err != nil {
		return err
	}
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
func deliverRoutine(ctx context.Context, routine *Routine, text string) error {
	token, err := os.ReadFile(routine.TokenFile)
	if err != nil {
		return fmt.Errorf("%w: routine token: %v", errPermanent, err)
	}
	body, _ := json.Marshal(map[string]string{"text": text})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/claude_code/routines/"+routine.ID+"/fire", bytes.NewReader(body))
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
