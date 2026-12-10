package reviews

import (
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestQueueWindowPlanReusedAcrossPinnedPagesAndNewPublication(t *testing.T) {
	for _, variant := range []struct {
		name, view string
		topology   bool
	}{{"ordinary", "recent", false}, {"topology", "recent", true}, {"merged", "merged", false}} {
		t.Run(variant.name, func(t *testing.T) {
			f := newAPIFixture(t)
			rs := httptest.NewRequest("GET", "/", nil)
			rs.SetPathValue("project_id", f.project)
			rs.Header.Set("Authorization", "Bearer "+f.readToken)
			scope, err := f.store.Scope(rs, "read")
			if err != nil {
				t.Fatal(err)
			}
			pulls := make([]PullInput, 36)
			for i := range pulls {
				pulls[i] = samplePull(int64(i+1), fmt.Sprint(i+1))
				if variant.view == "merged" {
					pulls[i].MergedAt = time.Now().UTC().Add(time.Duration(-i) * time.Hour).Format(time.RFC3339Nano)
				} else {
					pulls[i].State = "open"
				}
			}
			f.observe(t, reviewRequest(0, pulls), "window-plan-retained-first")
			cache := newQueueWindowCache()
			read := func(c *queueWindowCache, token string) QueueResponse {
				q, err := readQueueWindow(t.Context(), f.store, c, scope, variant.view, token, 1, false, variant.topology, true)
				if err != nil {
					t.Fatal(err)
				}
				return q
			}
			first := read(cache, "")
			if !first.HasMore || len(cache.items) != 1 {
				t.Fatal(first, len(cache.items))
			}
			entry := cache.lru.Front().Value.(queueWindowCacheEntry)
			pulls[19].Title = "later title on a different snapshot"
			f.observe(t, reviewRequest(first.Revision, pulls), "window-plan-retained-next")
			count := 1
			seen := make(map[string]bool)
			for cursor := first.Cursor; cursor != ""; {
				if seen[cursor] {
					t.Fatal("pinned traversal repeated a cursor")
				}
				seen[cursor] = true
				warm := read(cache, cursor)
				cold := read(newQueueWindowCache(), cursor) // restart: no prior process state
				if !reflect.DeepEqual(warm, cold) || warm.SnapshotID != first.SnapshotID || len(warm.Items) != 1 {
					t.Fatal(variant.name, warm, cold)
				}
				if len(cache.items) != 1 || cache.lru.Front().Value.(queueWindowCacheEntry).plan != entry.plan {
					t.Fatal("pinned traversal rebuilt a compact plan after a valid publication")
				}
				cursor = warm.Cursor
				count++
			}
			if count != len(pulls) {
				t.Fatal(count, len(pulls))
			}
		})
	}
}

func TestQueueWindowPlanCacheBoundedEntriesBytesAndDetachedRead(t *testing.T) {
	cache := newQueueWindowCache()
	cache.maxEntries = 2
	cache.maxBytes = 2048
	key := func(id string) queueWindowPlanKey { return queueWindowPlanKey{project: "project", snapshot: id} }
	for _, id := range []string{"a", "b"} {
		cache.put(key(id), &queueWindowPlan{ordered: []queueWindowPlanRow{{physical: 1}}})
	}
	pinned := cache.get(key("a"))
	cache.put(key("c"), &queueWindowPlan{ordered: []queueWindowPlanRow{{physical: 3}}})
	if cache.get(key("b")) != nil || cache.get(key("a")) != pinned {
		t.Fatal("did not evict least recently read plan")
	}
	cache.put(key("huge"), &queueWindowPlan{ordered: make([]queueWindowPlanRow, 0, 4096)})
	if cache.get(key("huge")) != nil || cache.used > cache.maxBytes || len(cache.items) > cache.maxEntries {
		t.Fatal(cache.used, len(cache.items))
	}
	cache.maxBytes = 600
	cache.put(key(strings.Repeat("d", 25)), &queueWindowPlan{ordered: []queueWindowPlanRow{{physical: 4}}})
	if cache.get(key("a")) != nil || pinned.ordered[0].physical != 1 {
		t.Fatal("eviction mutated an in-flight plan")
	}
}
