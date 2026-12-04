package jobs_test

import "testing"

type wakeLocation struct {
	Revision  int64  `json:"revision"`
	Kind      string `json:"kind"`
	Host      string `json:"host"`
	Target    string `json:"target"`
	ClaimedAt string `json:"claimed_at"`
}

func TestWakeLocationLastClaimWins(t *testing.T) {
	a, p, token, w, _, _, _ := primaryFixture(t)
	path := "/api/v1/projects/" + p + "/workers/" + w + "/wake-location"
	read := func() wakeLocation {
		t.Helper()
		r := a.call("GET", path, token, "", nil)
		progressOK(t, r, 200)
		var value wakeLocation
		decodeResponse(t, r, &value)
		return value
	}
	claim := func(key string, body map[string]any, status int) receipt {
		t.Helper()
		r := a.call("PUT", path, token, key, body)
		progressOK(t, r, status)
		var value receipt
		if status == 200 {
			decodeResponse(t, r, &value)
		}
		return value
	}

	if got := read(); got.Revision != 0 || got.Kind != "" {
		t.Fatalf("unclaimed location = %+v", got)
	}
	codex := map[string]any{"kind": "codex", "host": "BENDESKTOP", "target": "01a1fb81-dc7a-7f33-bdee-046dfc604f1c"}
	if got := claim("one", codex, 200); got.Revision != 1 || got.Outcome != "updated" {
		t.Fatalf("first claim = %+v", got)
	}
	if got := claim("two", codex, 200); got.Revision != 1 || got.Outcome != "unchanged" {
		t.Fatalf("same claim = %+v", got)
	}
	routine := map[string]any{"kind": "routine", "host": "", "target": "trig_016eJxok6s6XLcx9DNoJwRz1"}
	if got := claim("three", routine, 200); got.Revision != 2 || got.Outcome != "updated" {
		t.Fatalf("new claim = %+v", got)
	}
	if got := read(); got.Kind != "routine" || got.Host != "" || got.Target != "trig_016eJxok6s6XLcx9DNoJwRz1" || got.ClaimedAt == "" {
		t.Fatalf("location = %+v", got)
	}
	for i, bad := range []map[string]any{
		{"kind": "codex", "host": "", "target": "x"},
		{"kind": "routine", "host": "BENDESKTOP", "target": "trig_x"},
		{"kind": "routine", "host": "", "target": "not-a-trigger"},
		{"kind": "claude", "host": "BENDESKTOP", "target": "has space"},
		{"kind": "slack", "host": "h", "target": "t"},
	} {
		claim("bad-"+string(rune('a'+i)), bad, 400)
	}
	if got := read(); got.Revision != 2 {
		t.Fatalf("rejected claims changed the location: %+v", got)
	}
}
