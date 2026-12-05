// Command fc-wake wakes agent chats on this machine when one of their
// FireController workers receives a message or a job ready to start.
//
// It is not a worker and holds no credential of its own. It watches every
// worker profile already on this machine with that worker's own incoming-message
// stream, and wakes the chat the worker last claimed in FireController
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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

func main() {
	home, _ := os.UserHomeDir()
	configPath := flag.String("config", filepath.Join(home, ".config", "firecontroller", "wake", "config.json"), "local settings (optional)")
	profilesDir := flag.String("profiles", filepath.Join(profile.ConfigDirectory(environ()), "firecontroller"), "directory holding worker profiles")
	check := flag.Bool("check", false, "list the workers found and where each lives, then exit")
	testWake := flag.String("test-wake", "", "deliver one wake to the named worker's chat now, then exit")
	flag.Parse()
	log.SetFlags(log.LstdFlags)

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
	log.Printf("watching %d workers as host %s", len(config.Workers), config.Host)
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
		if !check && w.Name != name {
			continue
		}
		found = true
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		location, err := readLocation(ctx, w)
		switch {
		case err != nil:
			fmt.Printf("%-28s error: %s\n", w.Name, describe(err))
			code = 1
		case check && location.Kind == "":
			fmt.Printf("%-28s no chat claimed\n", w.Name)
		case check:
			fmt.Printf("%-28s %s %s %s (claimed %s)\n", w.Name, location.Kind, location.Host, location.Target, location.ClaimedAt)
		default:
			if err := deliver(ctx, config, location, config.wakeText(w, 0, 0, 0, false)); err != nil {
				fmt.Printf("%s: %v\n", w.Name, err)
				code = 1
			} else {
				fmt.Printf("%s: woke %s %s\n", w.Name, location.Kind, location.Target)
			}
		}
		cancel()
	}
	if !found {
		fmt.Printf("no worker profile named %q\n", name)
		return 1
	}
	return code
}

func readLocation(ctx context.Context, w *Worker) (client.WakeLocation, error) {
	binding, perr := profile.LoadBinding(w.ProfilesFile, w.Profile)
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
		log.Printf("worker %s: %s: %v (retry in %s)", w.Name, stage, describe(err), backoff)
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
	for ctx.Err() == nil {
		binding, perr := profile.LoadBinding(w.ProfilesFile, w.Profile)
		if perr != nil {
			fail("profile", perr)
			continue
		}
		connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		c, err := client.New(connectCtx, binding)
		cancel()
		if err != nil {
			fail("connect", err)
			continue
		}
		w.client.Store(c)
		err = follow(ctx, w, c, n, &cursor, firstStart, func() { backoff = time.Second })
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
		fail("stream", err)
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
			log.Printf("worker %s: %d unread at start (more: %v)", w.Name, unread, snap.Inbox.HasMore)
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
			log.Printf("worker %s: %d messages, %d jobs ready", w.Name, messages, jobs)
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
