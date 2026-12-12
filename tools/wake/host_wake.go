package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

const hostWakeIdle = 48 * time.Hour
const hostWakeLimit = 512

type hostWakeService interface {
	HostWakeAttention(context.Context, string, string, int) (client.HostWakeAttentionPage, error)
	WaitForHostWake(context.Context, string, string, int, int) (client.HostWakeAttentionPage, error)
	RevalidateHostWake(context.Context, string, string, int64) (client.HostWakeClaim, error)
}

type hostWakePending struct {
	generation int64
	last       time.Time
	cancel     context.CancelFunc
	notifier   *notifier
}

// hostWakeRelist is how often a manager login's project list is read again,
// so a project it starts managing is followed without a restart.
const hostWakeRelist = 15 * time.Minute

// hostWakeProjects stops two manager logins on one machine following the same
// project twice.
var hostWakeProjects = struct {
	sync.Mutex
	held map[string]bool
}{held: map[string]bool{}}

func holdHostWakeProject(key string) bool {
	hostWakeProjects.Lock()
	defer hostWakeProjects.Unlock()
	if hostWakeProjects.held[key] {
		return false
	}
	hostWakeProjects.held[key] = true
	return true
}

func releaseHostWakeProject(key string) {
	hostWakeProjects.Lock()
	defer hostWakeProjects.Unlock()
	delete(hostWakeProjects.held, key)
}

func listenHostWake(ctx context.Context, config *Config, source profileRef) {
	retry := time.Second
	for ctx.Err() == nil {
		err := superviseHostWake(ctx, config, source)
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

// hostWakeProjectClient is the part of the client a supervisor needs.
type hostWakeProjectClient interface {
	ListProjects(context.Context, bool, client.PageOptions) (client.ProjectList, error)
}

// listHostWakeProjects reads every active project the login can see.
func listHostWakeProjects(ctx context.Context, c hostWakeProjectClient) ([]client.ProjectSummary, error) {
	var projects []client.ProjectSummary
	cursor := ""
	for range 100 {
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		page, err := c.ListProjects(call, false, client.PageOptions{Limit: 100, Cursor: cursor})
		cancel()
		if err != nil {
			return nil, err
		}
		projects = append(projects, page.Items...)
		if !page.HasMore || page.Cursor == "" {
			return projects, nil
		}
		cursor = page.Cursor
	}
	return projects, nil
}

type hostWakeEnded struct {
	project string
	err     error
}

// superviseHostWake follows every project the source's manager login can see,
// so one login per machine covers all of its projects. A project it does not
// manage refuses the feed; it is logged once and tried again at the next
// listing.
func superviseHostWake(ctx context.Context, config *Config, source profileRef) error {
	binding, profileErr := profile.LoadBinding(source.file, source.name)
	if profileErr != nil {
		return profileErr
	}
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	c, err := client.New(connectCtx, binding)
	cancel()
	if err != nil {
		return err
	}
	defer c.Close()
	running := map[string]context.CancelFunc{}
	refused := map[string]bool{}
	ended := make(chan hostWakeEnded)
	var wg sync.WaitGroup
	defer func() {
		for _, stop := range running {
			stop()
		}
		go func() {
			for range ended {
			}
		}()
		wg.Wait()
		close(ended)
	}()
	ticker := time.NewTicker(hostWakeRelist)
	defer ticker.Stop()
	for {
		projects, err := listHostWakeProjects(ctx, c)
		if err != nil {
			return err
		}
		for _, project := range projects {
			if _, ok := running[project.ID]; ok {
				continue
			}
			held := binding.Context.InstanceID + "/" + project.ID
			if !holdHostWakeProject(held) {
				continue
			}
			pc, err := c.ForProject(project.ID)
			if err != nil {
				releaseHostWakeProject(held)
				return err
			}
			identity := binding.Context
			identity.ProjectID = project.ID
			projectCtx, stop := context.WithCancel(ctx)
			running[project.ID] = stop
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer releaseHostWakeProject(held)
				if roots := config.SpawnRoots[held]; len(roots) > 0 {
					done := make(chan struct{})
					go func() {
						defer close(done)
						followWorkerLaunches(projectCtx, config.Host, roots, pc)
					}()
					defer func() {
						stop()
						<-done
					}()
				}
				err := followHostWake(projectCtx, config, identity, pc)
				ended <- hostWakeEnded{project: project.ID, err: err}
			}()
			if !refused[project.ID] {
				log.Printf("host wake profile %s: following project %s", source.name, project.Handle)
			}
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case end := <-ended:
				running[end.project]()
				delete(running, end.project)
				if ctx.Err() == nil && !refused[end.project] {
					refused[end.project] = true
					log.Printf("host wake profile %s: project %s stopped: %s (tried again in %s)", source.name, end.project, describe(end.err), hostWakeRelist)
				}
			case <-ticker.C:
				waiting = false
			}
		}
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
	// The feed is the same persistent event stream the per-worker profiles
	// use (message-events/stream with host=), so hints arrive on commit and
	// nothing polls. An empty cursor takes the current head first; a stale
	// one never replays old inbox items.
	//
	// A host-woken worker has no start-up backlog scan (this login cannot read
	// its inbox), so the saved cursor never passes an event whose wake is still
	// settling: a restart then replays it instead of dropping the wake. The
	// stream is re-read sooner while a wake is outstanding so the cursor moves
	// on once it is delivered.
	saved := cursor
	retry := time.Second
	for ctx.Err() == nil {
		var page client.HostWakeAttentionPage
		var err error
		if cursor == "" {
			call, cancel := context.WithTimeout(ctx, 15*time.Second)
			page, err = service.HostWakeAttention(call, config.Host, "", 1)
			cancel()
		} else {
			wait := client.MessageWaitMaxSeconds
			if saved != cursor {
				wait = hostWakeHeldWaitSeconds
			}
			page, err = service.WaitForHostWake(ctx, config.Host, cursor, 50, wait)
		}
		if err != nil {
			var ce *client.Error
			if cursor != "" && errors.As(err, &ce) && (ce.Code == "wake_cursor_unavailable" || ce.Code == "resync_required") {
				cursor = ""
				continue
			}
			if errors.As(err, &ce) && (ce.Status == 401 || ce.Status == 403 || ce.Status == 404) {
				return err
			}
			// Keep coalesced wakes (including quiet-hour deferrals) through transient
			// stream failures. Delivery still independently revalidates the claim.
			log.Printf("host wake stream: %s (retry in %s)", describe(err), retry)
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
		}
		if cursor != saved && (saved == "" || !anyHostWakeOutstanding(pending)) {
			saved = cursor
			cursors.set(cursorKey, saved)
		}
	}
	return ctx.Err()
}

// hostWakeHeldWaitSeconds bounds a stream read while a settling wake holds the
// saved cursor back, so delivery is noticed within a few minutes.
const hostWakeHeldWaitSeconds = 60

func anyHostWakeOutstanding(pending map[string]hostWakePending) bool {
	for _, p := range pending {
		if p.notifier.outstanding() {
			return true
		}
	}
	return false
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
		claim.Kind != item.Kind || claim.Target != item.Target {
		return client.WakeLocation{}, errUnclaimed
	}
	return client.WakeLocation{Revision: item.ClaimGeneration, Kind: claim.Kind, Host: host, Target: claim.Target}, nil
}

// checkHostWake probes the feed of every project the source's login can see
// and reports which ones it may follow.
func checkHostWake(ctx context.Context, host string, source profileRef) (map[string]error, error) {
	binding, profileErr := profile.LoadBinding(source.file, source.name)
	if profileErr != nil {
		return nil, profileErr
	}
	c, err := client.New(ctx, binding)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	projects, err := listHostWakeProjects(ctx, c)
	if err != nil {
		return nil, err
	}
	result := map[string]error{}
	for _, project := range projects {
		pc, err := c.ForProject(project.ID)
		if err == nil {
			// Empty cursor snapshots the head without reading pending attention.
			_, err = pc.HostWakeAttention(ctx, host, "", 1)
		}
		result[project.Handle] = err
	}
	return result, nil
}
