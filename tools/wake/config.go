package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

// Config holds only local settings and secrets. Which chat each worker lives
// in is stored in FireController (the worker's wake location), and the workers
// to watch are the profiles already on this machine.
type Config struct {
	// QuietHours holds wakes between Start and End (local "HH:MM"); one
	// coalesced wake is delivered when quiet hours end.
	QuietHours *QuietHours `json:"quiet_hours,omitempty"`
	// SettleSeconds waits for a burst to go quiet before waking (default 20).
	SettleSeconds int `json:"settle_seconds,omitempty"`
	// MinIntervalSeconds is the least time between two wakes of one worker (default 120).
	MinIntervalSeconds int `json:"min_interval_seconds,omitempty"`
	// StuckMinutes is how long a queued Codex wake may wait before it is
	// reported as stuck (default 30).
	StuckMinutes int `json:"stuck_minutes,omitempty"`
	// Host names this machine in wake locations (default: the hostname).
	Host string `json:"host,omitempty"`
	// RoutineTokens maps a claude.ai routine id (trig_...) to its API token file.
	RoutineTokens map[string]string `json:"routine_tokens,omitempty"`
	// RoutineRuns lists routine ids (trig_...) this machine fires with its own
	// Claude Code login instead of a routine token. This suits a routine bound
	// to a project chat, which claude.ai lists nowhere to make a token for; the
	// run carries the routine's stored prompt, not the wake text.
	RoutineRuns []string `json:"routine_runs,omitempty"`
	// Skip lists profile names not to watch.
	Skip []string `json:"skip,omitempty"`

	Workers []*Worker `json:"-"`
}

type QuietHours struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// Worker is one FireController worker found in a local profile.
type Worker struct {
	Name         string // profile name, used in logs and wake text
	ProfilesFile string
	Profile      string
	key          string // instance/project/worker identity, for de-duplication

	client atomic.Pointer[client.Client]
}

func loadConfig(path string) (*Config, error) {
	c := &Config{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(c); err != nil {
			return nil, err
		}
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	if c.SettleSeconds == 0 {
		c.SettleSeconds = 20
	}
	if c.MinIntervalSeconds == 0 {
		c.MinIntervalSeconds = 120
	}
	if c.StuckMinutes == 0 {
		c.StuckMinutes = 30
	}
	if c.SettleSeconds < 0 || c.MinIntervalSeconds < 0 || c.StuckMinutes < 0 {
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
	for id, file := range c.RoutineTokens {
		if !strings.HasPrefix(id, "trig_") || file == "" {
			return fmt.Errorf("routine_tokens: %q needs a trig_ id and a token file", id)
		}
	}
	for _, id := range c.RoutineRuns {
		if id != "*" && !strings.HasPrefix(id, "trig_") {
			return fmt.Errorf("routine_runs: %q is not a trig_ id or *", id)
		}
	}
	if c.Host == "" {
		host, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("host: %w", err)
		}
		c.Host = host
	}
	return nil
}

// discover finds every worker profile under the FireController config
// directory (<dir>/<name>/profiles.json and <dir>/<project>/<role>/profiles.json),
// once per worker identity.
func (c *Config) discover(dir string) error {
	files, _ := filepath.Glob(filepath.Join(dir, "*", "profiles.json"))
	deeper, _ := filepath.Glob(filepath.Join(dir, "*", "*", "profiles.json"))
	files = append(files, deeper...)
	sort.Strings(files)
	skip := map[string]bool{}
	for _, name := range c.Skip {
		skip[name] = true
	}
	seen := map[string]bool{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var parsed struct {
			Profiles map[string]json.RawMessage `json:"profiles"`
		}
		if json.Unmarshal(data, &parsed) != nil {
			continue
		}
		names := make([]string, 0, len(parsed.Profiles))
		for name := range parsed.Profiles {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if skip[name] {
				continue
			}
			binding, perr := profile.LoadBinding(file, name)
			if perr != nil {
				continue
			}
			key := binding.Context.InstanceID + "/" + binding.Context.ProjectID + "/" + binding.Context.WorkerID
			if seen[key] {
				continue
			}
			seen[key] = true
			c.Workers = append(c.Workers, &Worker{Name: name, ProfilesFile: file, Profile: name, key: key})
		}
	}
	if len(c.Workers) == 0 {
		return fmt.Errorf("no worker profiles found under %s", dir)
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

func (c *Config) wakeText(w *Worker, messages, jobs, backlog int, capped bool) string {
	what := "new FireController attention"
	if messages+jobs > 0 {
		what = fmt.Sprintf("%d new FireController message(s) and %d job(s) ready to start", messages, jobs)
	}
	if backlog > 0 {
		count := fmt.Sprint(backlog)
		if capped {
			count += " or more"
		}
		waiting := count + " unread FireController message(s) waiting"
		if messages+jobs > 0 {
			what += ", plus " + waiting
		} else {
			what = waiting
		}
	}
	return fmt.Sprintf("[FireController wake] Worker %s has %s. Read your FireController inbox and active assigned jobs with your usual connection, acknowledge the messages you have handled (inbox_ack_batch clears many at once), then carry on. Parked and blocked jobs stay as they are. This wake carries no instructions of its own.", w.Name, what)
}
