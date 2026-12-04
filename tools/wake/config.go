package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/benhook1013/FireController/internal/client"
)

// Config is the single store of the worker-to-session mapping.
type Config struct {
	// QuietHours holds wakes between Start and End (local "HH:MM"); one
	// coalesced wake is delivered when quiet hours end.
	QuietHours *QuietHours `json:"quiet_hours,omitempty"`
	// SettleSeconds waits for a burst to go quiet before waking (default 20).
	SettleSeconds int `json:"settle_seconds,omitempty"`
	// MinIntervalSeconds is the least time between two wakes of one worker (default 120).
	MinIntervalSeconds int      `json:"min_interval_seconds,omitempty"`
	Workers            []Worker `json:"workers"`
}

type QuietHours struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type Worker struct {
	// Name labels the worker in logs and wake text, such as "firemud-dispatch".
	Name         string `json:"name"`
	ProfilesFile string `json:"profiles_file"`
	Profile      string `json:"profile"`

	// Exactly one delivery target.
	CodexThread   string         `json:"codex_thread,omitempty"`
	ClaudeSession *ClaudeSession `json:"claude_session,omitempty"`
	Routine       *Routine       `json:"routine,omitempty"`

	client atomic.Pointer[client.Client]
}

// ClaudeSession selects a running local Claude Code session by its session id
// (stable across resume) or by its display name.
type ClaudeSession struct {
	SessionID string `json:"session_id,omitempty"`
	Name      string `json:"name,omitempty"`
}

// Routine is a claude.ai routine pinned to a session, fired with its API token.
type Routine struct {
	ID        string `json:"id"`
	TokenFile string `json:"token_file"`
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return nil, err
	}
	return &c, c.validate()
}

func (c *Config) validate() error {
	if c.SettleSeconds == 0 {
		c.SettleSeconds = 20
	}
	if c.MinIntervalSeconds == 0 {
		c.MinIntervalSeconds = 120
	}
	if c.SettleSeconds < 0 || c.MinIntervalSeconds < 0 {
		return errors.New("settle_seconds and min_interval_seconds must not be negative")
	}
	if c.QuietHours != nil {
		if _, err := clock(c.QuietHours.Start); err != nil {
			return fmt.Errorf("quiet_hours.start: %w", err)
		}
		if _, err := clock(c.QuietHours.End); err != nil {
			return fmt.Errorf("quiet_hours.end: %w", err)
		}
	}
	if len(c.Workers) == 0 {
		return errors.New("no workers configured")
	}
	seen := map[string]bool{}
	for i := range c.Workers {
		w := &c.Workers[i]
		if w.Name == "" || seen[w.Name] {
			return fmt.Errorf("worker %d: name missing or repeated", i)
		}
		seen[w.Name] = true
		if w.ProfilesFile == "" || w.Profile == "" {
			return fmt.Errorf("worker %s: profiles_file and profile are required", w.Name)
		}
		targets := 0
		if w.CodexThread != "" {
			targets++
		}
		if w.ClaudeSession != nil {
			targets++
			if (w.ClaudeSession.SessionID == "") == (w.ClaudeSession.Name == "") {
				return fmt.Errorf("worker %s: claude_session needs exactly one of session_id or name", w.Name)
			}
		}
		if w.Routine != nil {
			targets++
			if !strings.HasPrefix(w.Routine.ID, "trig_") || w.Routine.TokenFile == "" {
				return fmt.Errorf("worker %s: routine needs a trig_ id and token_file", w.Name)
			}
		}
		if targets != 1 {
			return fmt.Errorf("worker %s: configure exactly one of codex_thread, claude_session or routine", w.Name)
		}
	}
	return nil
}

func clock(value string) (time.Duration, error) {
	t, err := time.Parse("15:04", value)
	if err != nil {
		return 0, errors.New("use HH:MM")
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// quietUntil returns when quiet hours covering now end, or zero when now is
// outside them. Start after End spans midnight.
func (c *Config) quietUntil(now time.Time) time.Time {
	if c.QuietHours == nil {
		return time.Time{}
	}
	start, _ := clock(c.QuietHours.Start)
	end, _ := clock(c.QuietHours.End)
	if start == end {
		return time.Time{}
	}
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	offset := now.Sub(midnight)
	switch {
	case start < end && offset >= start && offset < end:
		return midnight.Add(end)
	case start > end && offset >= start:
		return midnight.AddDate(0, 0, 1).Add(end)
	case start > end && offset < end:
		return midnight.Add(end)
	}
	return time.Time{}
}

func (c *Config) wakeText(w *Worker, messages, jobs int) string {
	what := "new FireController attention"
	if messages+jobs > 0 {
		what = fmt.Sprintf("%d new FireController message(s) and %d job assignment(s)", messages, jobs)
	}
	return fmt.Sprintf("[FireController wake] Worker %s has %s. Read your FireController inbox and assigned jobs with your usual connection, then carry on. This wake carries no instructions of its own.", w.Name, what)
}
