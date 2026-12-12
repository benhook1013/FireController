// Command fc-wake wakes agent chats on this machine when one of their
// FireController workers receives a message or a job ready to start.
//
// It is not a worker and holds no credential of its own. It watches every
// worker profile on this machine with its own stream, plus explicitly configured
// host projects, and wakes the chat the worker last claimed in FireController
// (worker_wake_location_claim) when that chat lives here. The wake text only
// asks the agent to read its inbox and assigned jobs. See docs/worker-wake.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

func main() {
	home, _ := os.UserHomeDir()
	configPath := flag.String("config", filepath.Join(home, ".config", "firecontroller", "wake", "config.json"), "local settings (optional)")
	profilesDir := flag.String("profiles", filepath.Join(profile.ConfigDirectory(environ()), "firecontroller"), "directory holding worker profiles")
	check := flag.Bool("check", false, "validate local configuration, list the workers found and where each lives, then exit")
	testWake := flag.String("test-wake", "", "deliver one wake to the named worker's chat now, then exit")
	launch := flag.Bool("launch", false, "start a new chat (-kind codex|claude, -cwd, -name, -message-file, optional -model, -effort; claude also -permission-mode), print its ID, then exit")
	launchKind := flag.String("kind", "codex", "with -launch: codex (shared Codex app-server) or claude (background Claude Code session with Remote Control)")
	launchPermission := flag.String("permission-mode", "", "with -launch -kind claude: Claude Code permission mode for the session")
	launchCwd := flag.String("cwd", "", "with -launch: absolute folder the chat works in")
	launchName := flag.String("name", "", "with -launch: chat title")
	launchModel := flag.String("model", "", "with -launch: model (default: the user's default)")
	launchEffort := flag.String("effort", "", "with -launch: reasoning effort (default: the user's default)")
	launchMessage := flag.String("message-file", "", "with -launch: file holding the first message")
	flag.Parse()
	log.SetFlags(log.LstdFlags)
	if *launch {
		os.Exit(runLaunch(*launchKind, *launchPermission, *launchCwd, *launchModel, *launchEffort, *launchName, *launchMessage))
	}

	config, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := config.discover(*profilesDir); err != nil {
		log.Fatal(err)
	}
	if *check || *testWake != "" {
		os.Exit(oneShot(config, *check, *testWake))
	}

	cursors = openCursorStore(filepath.Join(home, ".local", "state", "fc-wake", "cursors.json"))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	for _, w := range config.Workers {
		n := newNotifier(config, w)
		wg.Add(2)
		go func() { defer wg.Done(); listen(ctx, w, n) }()
		go func() { defer wg.Done(); n.run(ctx) }()
	}
	for _, source := range config.hostWakeSources {
		wg.Add(1)
		go func() { defer wg.Done(); listenHostWake(ctx, config, source) }()
	}
	log.Printf("watching %d local workers and %d host wake logins as host %s", len(config.Workers), len(config.hostWakeSources), config.Host)
	wg.Wait()
}

// cursors is the helper's saved event position per worker.
var cursors *cursorStore

func environ() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// oneShot connects each selected worker once to show its location or send a
// test wake. It returns the process exit code.
func oneShot(config *Config, check bool, name string) int {
	code := 0
	found := false
	for _, w := range config.Workers {
		if !check && w.name() != name {
			continue
		}
		found = true
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		location, err := readLocation(ctx, w)
		switch {
		case err != nil:
			fmt.Printf("%-28s error: %s\n", w.name(), describe(err))
			code = 1
		case check && location.Kind == "":
			fmt.Printf("%-28s no chat claimed\n", w.name())
		case check:
			fmt.Printf("%-28s %s %s %s (claimed %s)\n", w.name(), location.Kind, location.Host, location.Target, location.ClaimedAt)
		default:
			if err := deliver(ctx, config, location, config.wakeText(w, 0, 0, 0, false)); err != nil {
				fmt.Printf("%s: %v\n", w.name(), err)
				code = 1
			} else {
				fmt.Printf("%s: woke %s %s\n", w.name(), location.Kind, location.Target)
			}
		}
		cancel()
	}
	if check {
		for _, source := range config.hostWakeSources {
			found = true
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			results, err := checkHostWake(ctx, config.Host, source)
			cancel()
			if err != nil {
				fmt.Printf("host wake profile %s: %s\n", source.name, describe(err))
				code = 1
				continue
			}
			ready := 0
			for handle, err := range results {
				if err != nil {
					fmt.Printf("host wake profile %s: project %s skipped: %s\n", source.name, handle, describe(err))
				} else {
					ready++
					fmt.Printf("host wake profile %s: project %s ready on %s\n", source.name, handle, config.Host)
				}
			}
			if ready == 0 {
				code = 1
			}
		}
	}
	if !found {
		fmt.Printf("no worker profile named %q\n", name)
		return 1
	}
	return code
}

func readLocation(ctx context.Context, w *Worker) (client.WakeLocation, error) {
	file, name := w.profile()
	binding, perr := profile.LoadBinding(file, name)
	if perr != nil {
		return client.WakeLocation{}, perr
	}
	c, err := client.New(ctx, binding)
	if err != nil {
		return client.WakeLocation{}, err
	}
	defer c.Close()
	return c.WakeLocation(ctx)
}

// listen holds one worker's incoming stream for the life of the helper,
// reconnecting with backoff. It starts at the current position, so messages
// already pending at startup do not cause a wake.
func listen(ctx context.Context, w *Worker, n *notifier) {
	backoff := time.Second
	fail := func(stage string, err error) {
		log.Printf("worker %s: %s: %v (retry in %s)", w.name(), stage, describe(err), backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
	// The cursor survives reconnects (network drop, sleep, service restart of
	// FireController), so events in the gap still count. It is empty only at
	// helper start or after the server asks for a resync.
	cursor := cursors.get(w.key)
	firstStart := cursor == "" && cursors.existed
	// failed holds, per profile, why it could not stream; with several
	// profiles for this worker a failure before the stream works moves on
	// to the next one.
	failed := map[string]string{}
	var reported bool
	failover := func(stage string, err error) {
		fail(stage, err)
		failed[w.name()] = stage + ": " + describe(err)
		if from, to, moved := w.rotate(); moved {
			log.Printf("WARNING: worker %s: profile %s failed (%s); trying profile %s for the same worker", w.key, from, failed[from], to)
		}
	}
	for ctx.Err() == nil {
		file, name := w.profile()
		binding, perr := profile.LoadBinding(file, name)
		if perr != nil {
			failover("profile", perr)
			continue
		}
		connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		c, err := client.New(connectCtx, binding)
		cancel()
		if err != nil {
			failover("connect", err)
			continue
		}
		w.client.Store(c)
		streaming := false
		err = follow(ctx, w, c, n, &cursor, firstStart, func() {
			backoff = time.Second
			if streaming {
				return
			}
			streaming = true
			delete(failed, name)
			if len(failed) > 0 && !reported {
				reported = true
				broken := make([]string, 0, len(failed))
				for profileName, why := range failed {
					broken = append(broken, profileName+" ("+why+")")
				}
				sort.Strings(broken)
				detail := fmt.Sprintf("duplicate profiles for this worker: %s failed, watching with %s. Skip or remove the broken profile in the wake config.", strings.Join(broken, ", "), name)
				log.Printf("WARNING: worker %s: %s", w.key, detail)
				openProblems.raise(w, "wake_failed", detail)
			}
		})
		firstStart = false
		w.client.Store(nil)
		c.Close()
		if ctx.Err() != nil {
			return
		}
		var ce *client.Error
		if errors.As(err, &ce) && ce.Code == "resync_required" {
			cursor = ""
		}
		if streaming {
			fail("stream", err)
		} else {
			failover("stream", err)
		}
	}
}

// follow streams one connection. Without a cursor it starts at the current
// position; only a worker's very first start turns its unread backlog into a
// single wake, so restarts and resyncs never re-wake for the same messages.
func follow(ctx context.Context, w *Worker, c *client.Client, n *notifier, cursor *string, firstStart bool, healthy func()) error {
	if *cursor == "" {
		snapCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		snap, err := c.InboxSnapshot(snapCtx, client.PageOptions{Limit: client.MessageWaitMaxLimit}, client.InboxFilter{Unread: true})
		cancel()
		if err != nil {
			return err
		}
		*cursor = snap.EventCursor
		cursors.set(w.key, *cursor)
		if unread := len(snap.Inbox.Items); firstStart && unread > 0 {
			log.Printf("worker %s: %d unread at start (more: %v)", w.name(), unread, snap.Inbox.HasMore)
			n.signalBacklog(unread, snap.Inbox.HasMore)
		}
	}
	for {
		page, err := c.WaitForWakeEvents(ctx, *cursor, client.MessageWaitMaxLimit, client.MessageWaitMaxSeconds)
		if err != nil {
			return err
		}
		healthy()
		*cursor = page.Cursor
		cursors.set(w.key, *cursor)
		messages, jobs := 0, 0
		for _, item := range page.Items {
			if item.Payload.RecipientWorkerID != c.Identity().WorkerID {
				continue
			}
			switch item.Type {
			case "message.sent":
				messages++
			case "job.ready":
				// Only a job that is ready to start wakes the worker;
				// assigning parked or blocked work does not.
				jobs++
			}
		}
		if messages+jobs > 0 {
			log.Printf("worker %s: %d messages, %d jobs ready", w.name(), messages, jobs)
			n.signal(messages, jobs)
		}
	}
}

func describe(err any) string {
	var ce *client.Error
	if e, ok := err.(error); ok && errors.As(e, &ce) {
		return ce.Code + ": " + ce.Message
	}
	if pe, ok := err.(*profile.Error); ok {
		return pe.Code + ": " + pe.Message
	}
	return fmt.Sprint(err)
}
