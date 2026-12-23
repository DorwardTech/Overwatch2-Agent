package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"overwatch/agent/internal/config"
	"overwatch/agent/internal/ozone"
)

// findOZone is a fake game server with pack 7 connected and pack 8 not. mode
// is its server mode; ignore makes it answer the select without doing it, and
// status is what it answers.
type findOZone struct {
	mu       sync.Mutex
	mode     int
	ignore   bool
	status   string
	selected bool
	sent     []map[string]any // the select requests it was sent
}

func (o *findOZone) answer(req map[string]any) map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	cmd, _ := req["CMD"].(string)
	switch cmd {
	case "GETSERVERSTATE":
		return map[string]any{"CMD": cmd, "STATUS": "OK", "SERVERMODE": o.mode}
	case "GETACTIVEPACKS":
		return map[string]any{"CMD": cmd, "STATUS": "OK", "PACKS": []any{
			map[string]any{"ID": 7, "CONNECTED": true, "SELECTED": o.selected},
			map[string]any{"ID": 8, "CONNECTED": false, "SELECTED": false},
		}}
	case "SETPACKSELECTED":
		o.sent = append(o.sent, req)
		if !o.ignore {
			o.selected = req["DATA"] == float64(1)
		}
		return map[string]any{"CMD": cmd, "STATUS": o.status}
	}
	return map[string]any{"CMD": cmd, "STATUS": "OK"}
}

func (o *findOZone) requests() []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]map[string]any(nil), o.sent...)
}

func (o *findOZone) dial(t *testing.T) *ozone.Client {
	t.Helper()
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req map[string]any
			if conn.ReadJSON(&req) != nil || conn.WriteJSON(o.answer(req)) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	client, err := ozone.Dial(host, port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func newFindApp() *App {
	return New(config.Config{
		Token: "test", BufferMax: 10,
		PollInterval: time.Second, IdlePollInterval: time.Hour, SlowPollInterval: time.Hour,
	})
}

// Through the real poll loop: the command goroutine hands the request over,
// the pack is selected, and the change is pushed without waiting for the next
// idle poll.
func TestFindPackSelectsAndDeselects(t *testing.T) {
	o := &findOZone{mode: 6, status: "OK"}
	a := newFindApp()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.pollLoop(ctx, o.dial(t)); close(done) }()
	defer func() { cancel(); <-done }()

	for i, on := range []bool{true, false} {
		status, detail := a.findPack(map[string]any{"pack": float64(7), "on": on})
		if status != "acked" || detail["on"] != on {
			t.Fatalf("on=%v: %s %v", on, status, detail)
		}
		got := o.requests()[i]
		want := float64(0)
		if on {
			want = 1
		}
		if got["PACKID"] != "7" || got["DATA"] != want {
			t.Fatalf("sent %v", got)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for a.buf.Len() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := a.buf.Len(); n < 2 {
		t.Fatalf("%d pushes queued, want the change pushed at once", n)
	}
}

// lightIn lights pack 7 with the server in the given mode, as the poll loop
// would.
func lightIn(t *testing.T, mode int) (*App, *findOZone, *ozone.Client) {
	t.Helper()
	o := &findOZone{mode: mode, status: "OK"}
	a := newFindApp()
	a.noteServerMode(mode)
	client := o.dial(t)
	if r, err := a.lightPack(client, findRequest{pack: 7, on: true}); err != nil || r.status != "acked" {
		t.Fatalf("lighting it: %v %v", r, err)
	}
	return a, o, client
}

func TestAPackLitInAGameGoesOutWhenItEnds(t *testing.T) {
	a, o, client := lightIn(t, 6)
	now := time.Now()
	if err := a.putOut(client, now, false); err != nil || len(o.requests()) != 1 {
		t.Fatalf("put out during its game: %v %v", err, o.requests())
	}
	a.noteServerMode(7)
	if err := a.putOut(client, now, false); err != nil || o.selected || len(a.lit) != 0 {
		t.Fatalf("still lit after the game: %v", err)
	}
	if err := a.putOut(client, now.Add(time.Hour), false); err != nil || len(o.requests()) != 2 {
		t.Fatalf("asked again once out: %v", o.requests())
	}
}

func TestAForgottenPackGoesOut(t *testing.T) {
	a, o, client := lightIn(t, 1)
	_ = a.putOut(client, time.Now().Add(litFor-time.Minute), false)
	if !o.selected {
		t.Fatal("put out early")
	}
	_ = a.putOut(client, time.Now().Add(litFor+time.Second), false)
	if o.selected {
		t.Fatal("still lit after its time")
	}
}

// A pack ticked on the game server by somebody else is not ours to untick.
func TestPutOutLeavesOtherSelectionsAlone(t *testing.T) {
	o := &findOZone{mode: 1, status: "OK", selected: true}
	if err := newFindApp().putOut(o.dial(t), time.Now().Add(time.Hour), true); err != nil || len(o.requests()) != 0 {
		t.Fatalf("%v %v", err, o.requests())
	}
}

func TestPutOutGivesUpOnAPackThatStaysLit(t *testing.T) {
	a, o, client := lightIn(t, 1)
	o.mu.Lock()
	o.ignore = true
	o.mu.Unlock()
	for range putOutTries + 2 {
		_ = a.putOut(client, time.Now().Add(time.Hour), false)
	}
	if n := len(o.requests()); n != 1+putOutTries {
		t.Fatalf("%d requests, want %d", n, 1+putOutTries)
	}
}

func TestFindPackFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		o      *findOZone
		pack   int
		reason string
	}{
		"not connected": {&findOZone{mode: 1, status: "OK"}, 8, findNoPack},
		"unknown pack":  {&findOZone{mode: 1, status: "OK"}, 9, findNoPack},
		"refused":       {&findOZone{mode: 1, status: "UNKNOWN_COMMAND"}, 7, findRefused},
		"no change":     {&findOZone{mode: 1, status: "OK", ignore: true}, 7, findUnconfirmed},
	} {
		r, err := newFindApp().lightPack(tc.o.dial(t), findRequest{pack: tc.pack, on: true})
		if err != nil || r.status != "failed" || r.detail["reason"] != tc.reason {
			t.Errorf("%s: %v %v", name, r, err)
		}
	}
	for _, p := range []map[string]any{{}, {"pack": float64(7)}, {"on": true}, {"pack": float64(-1), "on": true}} {
		if status, d := newFindApp().findPack(p); status != "failed" || d["reason"] != findInvalid {
			t.Errorf("payload %v: %s %v", p, status, d)
		}
	}
}
