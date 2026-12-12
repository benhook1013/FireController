// Package workerspawn defines the bounded worker launch protocol shared by the
// server, its clients and the host helper.
package workerspawn

import (
	"math"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxRoleBrief         = 8 << 10
	MaxJobBrief          = 32 << 10
	MaxExtraInstructions = 8 << 10
	MaxRequestBytes      = 320 << 10
	HostWaitSeconds      = 4
)

type Request struct {
	Name              string `json:"name"`
	RoleBrief         string `json:"role_brief"`
	JobID             string `json:"job_id,omitempty"`
	ExpectedRevision  int64  `json:"expected_revision,omitempty"`
	Title             string `json:"title,omitempty"`
	Brief             string `json:"brief,omitempty"`
	Host              string `json:"host"`
	Kind              string `json:"kind"`
	Cwd               string `json:"cwd"`
	Model             string `json:"model,omitempty"`
	Effort            string `json:"effort,omitempty"`
	PermissionMode    string `json:"permission_mode,omitempty"`
	ExtraInstructions string `json:"extra_instructions,omitempty"`
}

func (r Request) Valid() bool {
	existing := Token(r.JobID, 128) && r.ExpectedRevision > 0 && r.ExpectedRevision < math.MaxInt64 && r.Title == "" && r.Brief == ""
	newJob := r.JobID == "" && r.ExpectedRevision == 0 && text(r.Title, 240, false) && strings.TrimSpace(r.Title) == r.Title && strings.TrimSpace(r.Brief) != "" && len(r.Brief) <= MaxJobBrief && utf8.ValidString(r.Brief)
	return (existing || newJob) && text(r.Name, 200, false) &&
		strings.TrimSpace(r.Name) == r.Name && !strings.HasPrefix(r.Name, "-") &&
		strings.TrimSpace(r.RoleBrief) != "" && text(r.RoleBrief, MaxRoleBrief, true) && text(r.ExtraInstructions, MaxExtraInstructions, true) &&
		r.Launch("").ValidSettings()
}

type Receipt struct {
	LaunchID string `json:"launch_id"`
	WorkerID string `json:"worker_id"`
	JobID    string `json:"job_id"`
	Host     string `json:"host"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	ChatID   string `json:"chat_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type Launch struct {
	Host           string `json:"host"`
	Kind           string `json:"kind"`
	Cwd            string `json:"cwd"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	Name           string `json:"name"`
	Message        string `json:"message"`
}

func (r Request) Launch(message string) Launch {
	return Launch{Host: r.Host, Kind: r.Kind, Cwd: r.Cwd, Model: r.Model, Effort: r.Effort,
		PermissionMode: r.PermissionMode, Name: r.Name, Message: message}
}

func (l Launch) ValidSettings() bool {
	if !Token(l.Host, 253) || !path.IsAbs(l.Cwd) ||
		!text(l.Cwd, 4096, false) || l.Model != "" && !option(l.Model, 128) || l.Effort != "" && !option(l.Effort, 32) {
		return false
	}
	switch l.Kind {
	case "codex":
		return l.PermissionMode == ""
	case "claude":
		switch l.PermissionMode {
		case "default", "acceptEdits", "plan", "dontAsk", "auto":
			return true
		}
	}
	return false
}

func (l Launch) Valid() bool {
	return l.ValidSettings() && text(l.Name, 200, false) && strings.TrimSpace(l.Name) == l.Name &&
		!strings.HasPrefix(l.Name, "-") && text(l.Message, MaxExtraInstructions+4096, true) && strings.TrimSpace(l.Message) != ""
}

// Claim returns launch content only to the helper that acquired the claim.
type Claim struct {
	Launch *Launch `json:"launch,omitempty"`
}

type Finish struct {
	Host   string `json:"host"`
	Claim  string `json:"claim"`
	ChatID string `json:"chat_id,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (f Finish) Valid() bool {
	if !Token(f.Host, 253) || !Token(f.Claim, 128) || f.ChatID != "" && !Token(f.ChatID, 128) {
		return false
	}
	switch f.Reason {
	case "":
		return f.ChatID != ""
	case "directory_unavailable":
		return f.ChatID == ""
	case "launch_unconfirmed":
		return true
	}
	return false
}

func Token(value string, max int) bool {
	return value != "" && len(value) <= max && strings.IndexFunc(value, func(r rune) bool {
		return !asciiAlnum(r) && r != '.' && r != '_' && r != '-' && r != ':'
	}) < 0
}

func asciiAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// Provider option values are literal arguments, including model IDs with
// provider-specific suffixes. A leading dash could instead select a CLI flag.
func option(value string, max int) bool {
	return text(value, max, false) && strings.TrimSpace(value) == value && !strings.HasPrefix(value, "-")
}

func text(value string, max int, multiline bool) bool {
	return (multiline || value != "") && len(value) <= max && utf8.ValidString(value) && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) && !(multiline && (r == '\n' || r == '\t'))
	}) < 0
}
