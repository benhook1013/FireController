// Command fc-wake nudges idle agent sessions on this machine when one of their
// FireController workers receives a message or a job assignment.
//
// It is not a worker and holds no credential of its own. For each configured
// worker it loads that worker's existing private profile and holds the worker's
// own incoming-message stream, so it sees only what that worker can see. The
// wake text only asks the agent to read its inbox and assigned jobs; message
// state stays in FireController. See README.md.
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
	"sync"
	"syscall"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

func main() {
	home, _ := os.UserHomeDir()
	configPath := flag.String("config", filepath.Join(home, ".config", "firecontroller", "wake", "config.json"), "helper configuration")
	check := flag.Bool("check", false, "validate the configuration and worker profiles, then exit")
	testWake := flag.String("test-wake", "", "deliver one wake to the named worker's target now, then exit")
	flag.Parse()
	log.SetFlags(log.LstdFlags)

	config, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	for i := range config.Workers {
		if _, err := profile.LoadBinding(config.Workers[i].ProfilesFile, config.Workers[i].Profile); err != nil {
			log.Fatalf("worker %s: profile: %v", config.Workers[i].Name, err.Message)
		}
	}
	if *check {
		fmt.Printf("ok: %d workers\n", len(config.Workers))
		return
	}
	if *testWake != "" {
		for i := range config.Workers {
			if config.Workers[i].Name == *testWake {
				w := &config.Workers[i]
				if err := deliver(context.Background(), w, config.wakeText(w, 0, 0)); err != nil {
					log.Fatalf("worker %s: %v", w.Name, err)
				}
				fmt.Println("delivered")
				return
			}
		}
		log.Fatalf("no worker named %q", *testWake)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var wg sync.WaitGroup
	for i := range config.Workers {
		w := &config.Workers[i]
		n := newNotifier(config, w)
		wg.Add(2)
		go func() { defer wg.Done(); listen(ctx, w, n) }()
		go func() { defer wg.Done(); n.run(ctx) }()
	}
	log.Printf("watching %d workers", len(config.Workers))
	wg.Wait()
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
		err = follow(ctx, w, c, n, func() { backoff = time.Second })
		w.client.Store(nil)
		c.Close()
		if ctx.Err() != nil {
			return
		}
		fail("stream", err)
	}
}

func follow(ctx context.Context, w *Worker, c *client.Client, n *notifier, healthy func()) error {
	snapCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	snap, err := c.InboxSnapshot(snapCtx, client.PageOptions{Limit: 1}, client.InboxFilter{Unacknowledged: true})
	cancel()
	if err != nil {
		return err
	}
	cursor := snap.EventCursor
	for {
		page, err := c.WaitForMessages(ctx, cursor, client.MessageWaitMaxLimit, client.MessageWaitMaxSeconds)
		if err != nil {
			return err
		}
		healthy()
		cursor = page.Cursor
		messages, jobs := 0, 0
		for _, item := range page.Items {
			if item.Payload.RecipientWorkerID != c.Identity().WorkerID {
				continue
			}
			switch item.Type {
			case "message.sent":
				messages++
			case "job.assigned":
				jobs++
			}
		}
		if messages+jobs > 0 {
			log.Printf("worker %s: %d messages, %d job assignments", w.Name, messages, jobs)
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
