package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

const hostWakePoll = 5 * time.Second
const hostWakeIdle = 48 * time.Hour
const hostWakeLimit = 512

type hostWakeService interface {
	HostWakeAttention(context.Context, string, string, int) (client.HostWakeAttentionPage, error)
	RevalidateHostWake(context.Context, string, string, int64) (client.HostWakeClaim, error)
}

type hostWakePending struct {
	generation int64
	last       time.Time
	cancel     context.CancelFunc
	notifier   *notifier
}

func listenHostWake(ctx context.Context, config *Config, source profileRef) {
	retry := time.Second
	for ctx.Err() == nil {
		binding, profileErr := profile.LoadBinding(source.file, source.name)
		var err error
		if profileErr != nil {
			err = profileErr
		} else {
			connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			c, connectErr := client.New(connectCtx, binding)
			cancel()
			err = connectErr
			if err == nil {
				err = followHostWake(ctx, config, binding.Context, c)
				c.Close()
			}
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("host wake profile %s: %s (retry in %s)", source.name, describe(err), retry)
		if !hostWakeWait(ctx, retry) {
			return
		}
		retry = min(retry*2, time.Minute)
	}
}

func hostWakeWait(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func hostWakeKey(identity profile.Context, host string) string {
	return "host-wake/" + identity.InstanceID + "/" + identity.ProjectID + "/" + identity.WorkerID + "/" + strings.ToLower(host)
}

func followHostWake(ctx context.Context, config *Config, identity profile.Context, service hostWakeService) error {
	cursorKey := hostWakeKey(identity, config.Host)
	cursor := cursors.get(cursorKey)
	pending := map[string]hostWakePending{}
	direct := map[string]bool{}
	for _, worker := range config.Workers {
		direct[worker.key] = true
	}
	defer func() {
		for _, p := range pending {
			p.cancel()
		}
	}()
	retry := time.Second
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, 8*time.Second)
		page, err := service.HostWakeAttention(call, config.Host, cursor, 50)
		cancel()
		if err != nil {
			var ce *client.Error
			if cursor != "" && errors.As(err, &ce) && ce.Code == "wake_cursor_unavailable" {
				// A stale host cursor never replays old inbox items.
				cursor = ""
				continue
			}
			if errors.As(err, &ce) && (ce.Status == 401 || ce.Status == 403 || ce.Status == 404) {
				return err
			}
			// Keep coalesced wakes (including quiet-hour deferrals) through transient
			// read failures. Delivery still independently revalidates the claim.
			log.Printf("host wake poll: %s (retry in %s)", describe(err), retry)
			if !hostWakeWait(ctx, retry) {
				break
			}
			retry = min(retry*2, time.Minute)
			continue
		}
		retry = time.Second
		now := time.Now()
		for k, p := range pending {
			if now.Sub(p.last) > hostWakeIdle {
				p.cancel()
				delete(pending, k)
			}
		}
		for _, item := range page.Items {
			key := identity.InstanceID + "/" + identity.ProjectID + "/" + item.WorkerID
			if direct[key] {
				continue // existing explicit profile has custody of this worker
			}
			p, exists := pending[key]
			if exists && p.generation != item.ClaimGeneration {
				p.cancel()
				delete(pending, key)
				exists = false
			}
			if !exists {
				if len(pending) >= hostWakeLimit {
					return errors.New("host wake worker limit reached")
				}
				worker := &Worker{Name: item.WorkerID, key: key}
				n := newNotifier(config, worker)
				n.hostLookup = func(ctx context.Context) (client.WakeLocation, error) {
					return hostWakeLocation(ctx, service, config.Host, item)
				}
				wakeCtx, cancel := context.WithCancel(ctx)
				p = hostWakePending{generation: item.ClaimGeneration, cancel: cancel, notifier: n}
				go n.run(wakeCtx)
			}
			p.last = now
			pending[key] = p
			switch item.EventType {
			case "message.sent":
				p.notifier.signal(1, 0)
			case "job.ready":
				p.notifier.signal(0, 1)
			}
		}
		if page.NextCursor != "" {
			cursor = page.NextCursor
			cursors.set(cursorKey, cursor)
		}
		if !page.HasMore && !hostWakeWait(ctx, hostWakePoll) {
			break
		}
	}
	return ctx.Err()
}

func hostWakeLocation(ctx context.Context, service hostWakeService, host string, item client.HostWakeAttentionItem) (client.WakeLocation, error) {
	claim, err := service.RevalidateHostWake(ctx, host, item.WorkerID, item.ClaimGeneration)
	if err != nil {
		var ce *client.Error
		if errors.As(err, &ce) && ce.Code == "wake_claim_unavailable" {
			return client.WakeLocation{}, errUnclaimed
		}
		return client.WakeLocation{}, err
	}
	if claim.WorkerID != item.WorkerID || claim.ClaimGeneration != item.ClaimGeneration ||
		claim.Kind != "codex" || claim.Target != item.Target {
		return client.WakeLocation{}, errUnclaimed
	}
	return client.WakeLocation{Revision: item.ClaimGeneration, Kind: claim.Kind, Host: host, Target: claim.Target}, nil
}

func checkHostWake(ctx context.Context, host string, source profileRef) error {
	binding, profileErr := profile.LoadBinding(source.file, source.name)
	if profileErr != nil {
		return profileErr
	}
	c, err := client.New(ctx, binding)
	if err != nil {
		return err
	}
	defer c.Close()
	// Empty cursor snapshots the head without reading pending attention.
	_, err = c.HostWakeAttention(ctx, host, "", 1)
	return err
}
