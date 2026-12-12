package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func TestQuietUntil(t *testing.T) {
	day := func(h, m int) time.Time { return time.Date(2026, 12, 4, h, m, 0, 0, time.UTC) }
	overnight := &Config{QuietHours: &QuietHours{Start: "23:00", End: "07:30"}}
	daytime := &Config{QuietHours: &QuietHours{Start: "12:00", End: "13:00"}}
	for _, tc := range []struct {
		name   string
		config *Config
		now    time.Time
		want   time.Time
	}{
		{"before overnight start", overnight, day(22, 59), time.Time{}},
		{"after overnight start", overnight, day(23, 30), time.Date(2026, 12, 5, 7, 30, 0, 0, time.UTC)},
		{"after midnight", overnight, day(3, 0), day(7, 30)},
		{"overnight end is awake", overnight, day(7, 30), time.Time{}},
		{"inside daytime window", daytime, day(12, 15), day(13, 0)},
		{"none configured", &Config{}, day(3, 0), time.Time{}},
	} {
		if got := tc.config.quietUntil(tc.now); !got.Equal(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNotifierCoalescesAndSpacesWakes(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	config := &Config{SettleSeconds: 10, MinIntervalSeconds: 120}
	n := newNotifier(config, &Worker{Name: "w"})
	n.now = func() time.Time { return now }

	if _, ok := n.due(); ok {
		t.Fatal("nothing pending yet")
	}
	n.signal(1, 0)
	now = now.Add(8 * time.Second)
	n.signal(1, 1) // burst extends the settle window
	if wait, _ := n.due(); wait != 10*time.Second {
		t.Fatalf("settle wait = %v, want 10s", wait)
	}
	now = now.Add(20 * time.Second)
	n.signal(0, 1) // a steady trickle is capped at 3x settle from the first signal
	if wait, _ := n.due(); wait != 2*time.Second {
		t.Fatalf("capped wait = %v, want 2s", wait)
	}
	if m, j := n.take(); m != 2 || j != 2 {
		t.Fatalf("took %d/%d, want 2/2", m, j)
	}
	n.signal(1, 0)
	if wait, _ := n.due(); wait != 120*time.Second {
		t.Fatalf("min interval wait = %v, want 120s", wait)
	}
}

func TestDeliverOnlyWakesChatsThisHelperOwns(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	config := &Config{Host: "BENDESKTOP", RoutineTokens: map[string]string{}, RoutineRuns: []string{"trig_login"}}
	for _, tc := range []struct {
		name     string
		location client.WakeLocation
		want     error
	}{
		{"unclaimed", client.WakeLocation{}, errUnclaimed},
		{"other machine", client.WakeLocation{Revision: 1, Kind: "codex", Host: "LAPTOP", Target: "t"}, errElsewhere},
		{"routine without token", client.WakeLocation{Revision: 1, Kind: "routine", Target: "trig_x"}, errElsewhere},
		{"routine run without login", client.WakeLocation{Revision: 1, Kind: "routine", Target: "trig_login"}, errPermanent},
	} {
		if err := deliver(t.Context(), config, tc.location, "wake"); !errors.Is(err, tc.want) {
			t.Errorf("%s: err=%v, want %v", tc.name, err, tc.want)
		}
	}
	config.RoutineRuns = []string{"*"}
	for _, tc := range []struct {
		name     string
		location client.WakeLocation
		want     error
	}{
		{"any routine with *", client.WakeLocation{Revision: 1, Kind: "routine", Target: "trig_other"}, errPermanent},
	} {
		if err := deliver(t.Context(), config, tc.location, "wake"); !errors.Is(err, tc.want) {
			t.Errorf("%s: err=%v, want %v", tc.name, err, tc.want)
		}
	}
}

// fakeAppServer serves the app-server control socket protocol: a WebSocket
// over a Unix socket carrying JSON-RPC. It reports one loaded thread whose
// latest turn has the given status, and records turn/steer and thread/resume
// calls.
func fakeAppServer(t *testing.T, thread, turnStatus string) (string, *[]map[string]any) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "s.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var steers []map[string]any
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		request, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		accept := sha1.Sum([]byte(request.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(accept[:]))
		// The server side reuses the client framing; masking is legal to read.
		rpc := &appServerRPC{conn: conn, reader: reader}
		_ = rpc.write(map[string]any{"method": "remoteControl/status/changed", "params": map[string]any{}})
		for {
			data, err := rpc.read()
			if err != nil {
				return
			}
			var call struct {
				ID     *int           `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			_ = json.Unmarshal(data, &call)
			if call.ID == nil {
				continue
			}
			var result any = map[string]any{}
			switch call.Method {
			case "thread/loaded/list":
				result = map[string]any{"data": []string{thread}}
			case "thread/turns/list":
				result = map[string]any{"data": []map[string]any{{"id": "turn-1", "status": turnStatus}}}
			case "turn/steer":
				steers = append(steers, call.Params)
				result = map[string]any{"turnId": "turn-1"}
			case "thread/resume":
				steers = append(steers, map[string]any{"resumed": call.Params["threadId"]})
			}
			_ = rpc.write(map[string]any{"id": *call.ID, "result": result})
		}
	}()
	return socket, &steers
}

func TestSteerCodexOnlySteersARunningTurn(t *testing.T) {
	socket, steers := fakeAppServer(t, "thread-1", "inProgress")
	if err := steerCodex(t.Context(), socket, "thread-1", "wake"); err != nil {
		t.Fatalf("busy chat: %v", err)
	}
	if len(*steers) != 1 || (*steers)[0]["expectedTurnId"] != "turn-1" {
		t.Fatalf("steers = %v", *steers)
	}

	socket, steers = fakeAppServer(t, "thread-1", "completed")
	if err := steerCodex(t.Context(), socket, "thread-1", "wake"); !errors.Is(err, errNotSteered) || len(*steers) != 0 {
		t.Fatalf("idle chat: err=%v steers=%v", err, *steers)
	}
	socket, _ = fakeAppServer(t, "thread-1", "inProgress")
	if err := steerCodex(t.Context(), socket, "thread-2", "wake"); !errors.Is(err, errNotSteered) {
		t.Fatalf("chat held elsewhere: err=%v", err)
	}
	if err := steerCodex(t.Context(), filepath.Join(t.TempDir(), "none"), "thread-1", "wake"); !errors.Is(err, errNotSteered) {
		t.Fatalf("no shared app-server: err=%v", err)
	}
}

func TestLoadCodexThreadOnlyLoadsAnUnloadedChat(t *testing.T) {
	socket, calls := fakeAppServer(t, "thread-1", "completed")
	if resumed, err := loadCodexThread(t.Context(), socket, "thread-1"); err != nil || resumed || len(*calls) != 0 {
		t.Fatalf("loaded chat: resumed=%v err=%v calls=%v", resumed, err, *calls)
	}
	socket, calls = fakeAppServer(t, "thread-1", "completed")
	if resumed, err := loadCodexThread(t.Context(), socket, "thread-2"); err != nil || !resumed || len(*calls) != 1 || (*calls)[0]["resumed"] != "thread-2" {
		t.Fatalf("unloaded chat: resumed=%v err=%v calls=%v", resumed, err, *calls)
	}
}

func TestWakeTextIsShort(t *testing.T) {
	c := &Config{}
	w := &Worker{Name: "firemud-dispatch"}
	for _, tc := range []struct {
		messages, jobs, backlog int
		capped                  bool
		want                    string
	}{
		{1, 0, 0, false, "[FireController wake] firemud-dispatch: 1 message, 0 jobs. Check inbox and active jobs, ack what you handle. No instructions of its own."},
		{3, 1, 0, false, "[FireController wake] firemud-dispatch: 3 messages, 1 job. Check inbox and active jobs, ack what you handle. No instructions of its own."},
		{0, 0, 12, true, "[FireController wake] firemud-dispatch: 12+ unread messages. Check inbox and active jobs, ack what you handle. No instructions of its own."},
		{1, 0, 1, false, "[FireController wake] firemud-dispatch: 1 message, 0 jobs, plus 1 unread message. Check inbox and active jobs, ack what you handle. No instructions of its own."},
	} {
		if got := c.wakeText(w, tc.messages, tc.jobs, tc.backlog, tc.capped); got != tc.want {
			t.Errorf("wakeText(%d,%d,%d,%v) = %q", tc.messages, tc.jobs, tc.backlog, tc.capped, got)
		}
	}
}
