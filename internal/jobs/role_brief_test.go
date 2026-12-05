package jobs_test

import (
	"strings"
	"testing"
)

func TestRoleBriefRevisionedReplace(t *testing.T) {
	a, p, token, w, _, _, _ := primaryFixture(t)
	path := "/api/v1/projects/" + p + "/workers/" + w + "/role-brief"
	type brief struct {
		Revision int64  `json:"revision"`
		Body     string `json:"body"`
	}
	read := func() brief {
		t.Helper()
		r := a.call("GET", path, token, "", nil)
		progressOK(t, r, 200)
		var value brief
		decodeResponse(t, r, &value)
		return value
	}
	put := func(key string, revision int64, body string, status int) receipt {
		t.Helper()
		r := a.call("PUT", path, token, key, map[string]any{"expected_revision": revision, "body": body})
		progressOK(t, r, status)
		var value receipt
		if status == 200 {
			decodeResponse(t, r, &value)
		}
		return value
	}
	if got := read(); got.Revision != 0 || got.Body != "" {
		t.Fatalf("empty brief = %+v", got)
	}
	text := "Who I am\nOverseer for FireMUD.\n\nHow I work\n- Push back on status updates I do not need."
	if got := put("one", 0, text, 200); got.Revision != 1 || got.Outcome != "updated" {
		t.Fatalf("first write = %+v", got)
	}
	if got := put("two", 1, text, 200); got.Outcome != "unchanged" {
		t.Fatalf("same text = %+v", got)
	}
	put("stale", 0, "other", 409)
	put("big", 1, strings.Repeat("x", 8<<10+1), 400)
	put("control", 1, "bell\a", 400)
	if got := read(); got.Revision != 1 || got.Body != text {
		t.Fatalf("brief = %+v", got)
	}
}
