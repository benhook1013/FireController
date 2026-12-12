package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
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
	// HostWakeProfiles opts this helper into one existing project-manager
	// profile per project. Host claims replace individual worker profiles.
	HostWakeProfiles []string `json:"host_wake_profiles,omitempty"`
	// SpawnRoots explicitly admits chat launches beneath canonical roots for one instance/project.
	SpawnRoots      map[string][]string `json:"spawn_roots,omitempty"`
	hostWakeSources []profileRef

	Workers []*Worker `json:"-"`
}

type QuietHours struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// Worker is one FireController worker found in local profiles. Several
// profiles can bind the same worker (for example a manager login beside the
// worker's own); the helper watches with one at a time and moves to the next
// when a connection fails before its stream works.
type Worker struct {
	Name         string // active profile name, used in logs and wake text
	ProfilesFile string
	Profile      string
	key          string // instance/project/worker identity, for de-duplication

	mu         sync.Mutex
	candidates []profileRef
	active     int

	client atomic.Pointer[client.Client]
}

type profileRef struct{ file, name string }

func (w *Worker) name() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Name
}

// problemKey identifies the worker for open problems, whichever profile is active.
func (w *Worker) problemKey() string {
	if w.key != "" {
		return w.key
	}
	return w.name()
}

func (w *Worker) profile() (file, name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ProfilesFile, w.Profile
}

// rotate makes the next candidate profile active and returns its name; with
// one candidate it changes nothing.
func (w *Worker) rotate() (from, to string, moved bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.candidates) < 2 {
		return w.Name, w.Name, false
	}
	from = w.Name
	w.active = (w.active + 1) % len(w.candidates)
	next := w.candidates[w.active]
	w.Name, w.ProfilesFile, w.Profile = next.name, next.file, next.name
	return from, next.name, true
}

func (w *Worker) candidateNames() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	names := make([]string, 0, len(w.candidates))
	for _, c := range w.candidates {
		names = append(names, c.name+" ("+c.file+")")
	}
	return names
}

func loadConfig(path string) (*Config, error) {
	c := &Config{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var unknown []string
		c, unknown, err = decodeConfig(data)
		for _, name := range unknown {
			log.Printf("WARNING: unknown field %q ignored; upgrade fc-wake", name)
		}
		if err != nil {
			return nil, err
		}
	}
	return c, c.validate()
}

// Ignore future top-level settings while still strictly decoding the known
// values and any nested settings understood by this binary.
func decodeConfig(data []byte) (*Config, []string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, nil, err
	}
	known := map[string]bool{}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[Config]()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			known[name] = true
		}
	}
	var unknown []string
	for name := range fields {
		if !known[strings.ToLower(name)] {
			unknown = append(unknown, name)
			delete(fields, name)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		var err error
		data, err = json.Marshal(fields)
		if err != nil {
			return nil, unknown, err
		}
	}
	c := &Config{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(c); err != nil {
		return nil, unknown, err
	}
	return c, unknown, nil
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
	return c.validateSpawnRoots()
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
	seen := map[string]*Worker{}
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
			if w := seen[key]; w != nil {
				w.candidates = append(w.candidates, profileRef{file: file, name: name})
				continue
			}
			w := &Worker{Name: name, ProfilesFile: file, Profile: name, key: key, candidates: []profileRef{{file: file, name: name}}}
			seen[key] = w
			c.Workers = append(c.Workers, w)
		}
	}
	for _, w := range c.Workers {
		if len(w.candidates) > 1 {
			log.Printf("WARNING: %d profiles bind worker %s: %s. Watching with the first whose stream works; skip or remove the others in wake config.",
				len(w.candidates), w.key, strings.Join(w.candidateNames(), ", "))
		}
	}
	requested := map[string]bool{}
	for _, name := range c.HostWakeProfiles {
		if name == "" || requested[name] {
			return errors.New("host_wake_profiles must list unique nonempty profile names")
		}
		requested[name] = true
	}
	projects := map[string]bool{}
	for _, file := range files {
		for name := range requested {
			binding, err := profile.LoadBinding(file, name)
			if err != nil {
				continue
			}
			if !requested[name] {
				return errors.New("host wake profile name exists in more than one file")
			}
			key := binding.Context.InstanceID + "/" + binding.Context.ProjectID
			if projects[key] {
				return errors.New("configure only one host wake profile per project")
			}
			projects[key] = true
			requested[name] = false
			c.hostWakeSources = append(c.hostWakeSources, profileRef{file, name})
		}
	}
	for _, missing := range requested {
		if missing {
			return errors.New("configured host wake profile was not found")
		}
	}
	if len(c.Workers) == 0 && len(c.hostWakeSources) == 0 {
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
	count := func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %s", n, many)
	}
	what := count(messages, "message", "messages") + ", " + count(jobs, "job", "jobs")
	if backlog > 0 {
		waiting := count(backlog, "unread message", "unread messages")
		if capped {
			waiting = fmt.Sprintf("%d+ unread messages", backlog)
		}
		if messages+jobs > 0 {
			what += ", plus " + waiting
		} else {
			what = waiting
		}
	}
	return fmt.Sprintf("[FireController wake] %s: %s. Check inbox and active jobs, ack what you handle. No instructions of its own.", w.name(), what)
}
