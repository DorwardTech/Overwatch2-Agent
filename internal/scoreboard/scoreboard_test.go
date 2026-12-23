package scoreboard

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"overwatch/agent/internal/ozonesim"
)

func snapshot() map[string]any {
	return map[string]any{
		"SERVER_MODE": 6, "GAME_NUMBER": 2257, "GAME_NAME": "Team", "GAME_TIME": 300, "GAME_DURATION": 780,
		"TEAM_DATA": map[string]any{
			"0": map[string]any{"team_id": 0, "name": "Red", "score": 900},
			"1": map[string]any{"team_id": 1, "name": "Blue", "score": 1200},
		},
		"PLAYER_DATA": map[string]any{
			"8":  map[string]any{"player_id": 8, "alias": "VENOM", "score": 900, "team_id": 0, "playing": true, "qr_code": "123", "o_member_id": 77},
			"10": map[string]any{"player_id": 10, "alias": "BLADE", "score": 1200, "team_id": 1, "playing": true},
			"11": map[string]any{"player_id": 11, "alias": "SPARE", "score": 0, "team_id": 1, "playing": false},
			"12": map[string]any{"player_id": 12, "alias": "ZERO", "score": -50, "team_id": 0, "playing": true},
		},
	}
}

func parse(t *testing.T, v any) (Board, []string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	f, _ := fieldsOf(m)
	return parseBoard(f, time.Now())
}

func TestASnapshotBecomesATableInScoreOrder(t *testing.T) {
	b, unread := parse(t, map[string]any{"command": "evt_full", "command_data": snapshot()})
	if unread != nil {
		t.Errorf("unread = %v", unread)
	}
	var rows []string
	for _, p := range b.Players {
		rows = append(rows, p.Alias+"/"+p.Team)
	}
	if got := strings.Join(rows, " "); got != "BLADE/Blue VENOM/Red ZERO/Red" {
		t.Errorf("rows = %s", got)
	}
	if *b.Players[2].Score != -50 || *b.GameNumber != 2257 || b.GameName != "Team" || *b.GameTime != 300 {
		t.Errorf("board = %+v", b)
	}
}

// The snapshot carries card and member numbers. Only the table's fields leave
// this package.
func TestMemberAndCardNumbersAreDropped(t *testing.T) {
	b, _ := parse(t, map[string]any{"command": "evt_full", "command_data": snapshot()})
	raw, _ := json.Marshal(b)
	for _, s := range []string{"qr", "member", "123", "77\""} {
		if strings.Contains(string(raw), s) {
			t.Errorf("%q in %s", s, raw)
		}
	}
}

func TestAMissingScoreIsNotZeroAndNamesTheFields(t *testing.T) {
	b, unread := parse(t, map[string]any{"command": "evt_full", "command_data": map[string]any{
		"PLAYER_DATA": map[string]any{"3": map[string]any{"ALIAS": "ACE", "POINTS": 5}},
	}})
	if len(b.Players) != 1 || b.Players[0].Alias != "ACE" || b.Players[0].Score != nil {
		t.Errorf("players = %+v", b.Players)
	}
	if strings.Join(unread, ",") != "alias,points" {
		t.Errorf("unread = %v", unread)
	}
}

type rig struct {
	sim  *ozonesim.Scoreboard
	c    *Client
	game atomic.Bool
	stop context.CancelFunc
	done chan struct{}
}

func start(t *testing.T) *rig {
	t.Helper()
	r := &rig{sim: ozonesim.NewScoreboard(), done: make(chan struct{})}
	r.sim.Every = 5 * time.Millisecond
	if err := r.sim.Start(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.sim.Close() })
	host, port, _ := net.SplitHostPort(r.sim.Addr())
	r.c = New(Config{Port: port, Slot: 1, Host: func() string { return host }, Wanted: r.game.Load})
	r.c.tick, r.c.linger, r.c.silence = 5*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond
	r.c.retryFirst, r.c.retryMax = 20*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	go func() { defer close(r.done); r.c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-r.done })
	return r
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

// The slot belongs to the venue: taken for the game, given back after it.
func TestTheSlotIsHeldOnlyForTheGame(t *testing.T) {
	r := start(t)
	r.sim.Show(snapshot())
	time.Sleep(50 * time.Millisecond)
	if n, _ := r.sim.Slots(); n != 0 {
		t.Fatalf("took the slot %d time(s) with no game on", n)
	}

	r.game.Store(true)
	eventually(t, "a scoreboard", func() bool { _, ok := r.c.Latest(); return ok })
	if s := r.c.Status(); s.State != StateConnected {
		t.Errorf("status = %+v", s)
	}

	r.game.Store(false)
	eventually(t, "the slot given back", func() bool { _, n := r.sim.Slots(); return n == 1 })
	eventually(t, "waiting", func() bool { return r.c.Status().State == StateWaiting })
	if b, ok := r.c.Latest(); !ok || len(b.Players) != 3 {
		t.Error("the final scores did not stay up after the game")
	}
}

func TestStoppingMidGameGivesTheSlotBack(t *testing.T) {
	r := start(t)
	r.sim.Show(snapshot())
	r.game.Store(true)
	eventually(t, "a scoreboard", func() bool { _, ok := r.c.Latest(); return ok })
	r.stop()
	<-r.done
	if took, gave := r.sim.Slots(); took != 1 || gave != 1 {
		t.Errorf("took %d, gave back %d", took, gave)
	}
}

func TestARefusedSlotIsReportedAndRetried(t *testing.T) {
	r := start(t)
	r.sim.Refuse(true)
	r.sim.Show(snapshot())
	r.game.Store(true)
	eventually(t, "a refusal", func() bool {
		s := r.c.Status()
		return s.State == StateFailed && strings.Contains(s.Error, "slot 1")
	})
	r.sim.Refuse(false)
	eventually(t, "a scoreboard", func() bool { _, ok := r.c.Latest(); return ok })
}

func TestASilentScoreboardIsAFailure(t *testing.T) {
	r := start(t)
	r.game.Store(true)
	eventually(t, "a failure", func() bool { return strings.Contains(r.c.Status().Error, "sent no scoreboard") })
	eventually(t, "the slot given back", func() bool { _, n := r.sim.Slots(); return n > 0 })
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.b.String(), s)
}

// Someone at the venue reads the log to see whether the scoreboard is
// connected, and on which slot.
func TestTheLogSaysWhenItConnectsAndOnWhichSlot(t *testing.T) {
	r, logged := startLogged(t)
	r.sim.Refuse(true)
	r.sim.Show(snapshot())
	eventually(t, "the slot named before any game", func() bool { return logged.has("on, using External slot 1") })
	r.game.Store(true)
	eventually(t, "the refusal", func() bool { return logged.has("External slot 1: the game server refused") })
	if logged.has("connected to ") {
		t.Error("said connected when the slot was refused")
	}
	r.sim.Refuse(false)
	eventually(t, "the connection", func() bool { return logged.has("connected to " + r.sim.Addr() + " on External slot 1") })
	eventually(t, "scores", func() bool { return logged.has("receiving scores for 3 players") })
	r.game.Store(false)
	eventually(t, "the slot given back", func() bool { return logged.has("External slot 1 given back") })
}

// startLogged is start with the log captured.
func startLogged(t *testing.T) (*rig, *logBuffer) {
	t.Helper()
	logged := &logBuffer{}
	old := log.Writer()
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(old) })
	return start(t), logged
}

func TestPlayersAreReadInTheOtherShapesTheyCouldComeIn(t *testing.T) {
	list := []any{
		map[string]any{"player_id": 8, "alias": "VENOM", "score": 900, "team_id": 0, "playing": 1},
		map[string]any{"player_id": 9, "alias": "SPARE", "score": 0, "team_id": 0, "playing": 0},
	}
	text, _ := json.Marshal(list)
	for name, players := range map[string]any{"list": list, "text": string(text)} {
		b, _ := parse(t, map[string]any{"command": "evt_full", "command_data": map[string]any{"PLAYER_DATA": players}})
		if len(b.Players) != 1 || b.Players[0].Alias != "VENOM" {
			t.Errorf("%s: players = %+v", name, b.Players)
		}
	}
}

// If nobody is marked as playing the mark can't be trusted, but once somebody
// has been, it only means the game is over.
func TestNobodyMarkedAsPlaying(t *testing.T) {
	over := snapshot()
	for _, p := range over["PLAYER_DATA"].(map[string]any) {
		p.(map[string]any)["playing"] = false
	}
	r, logged := startLogged(t)
	r.sim.Show(over)
	r.game.Store(true)
	eventually(t, "everyone listed", func() bool { b, _ := r.c.Latest(); return len(b.Players) == 4 })
	if !logged.has("no player is marked as playing") {
		t.Error("the log does not say so")
	}
	r.sim.Show(snapshot())
	eventually(t, "those playing", func() bool { b, _ := r.c.Latest(); return len(b.Players) == 3 })
	r.sim.Show(over)
	time.Sleep(50 * time.Millisecond)
	if b, _ := r.c.Latest(); len(b.Players) != 3 {
		t.Errorf("%d players once the game was over", len(b.Players))
	}
}

// The first venue to try it got a scoreboard every second and no players, and
// nothing said why. The log now gives the layout, and never a value.
func TestAScoreboardWithNoReadablePlayersIsDescribedInTheLog(t *testing.T) {
	r, logged := startLogged(t)
	r.sim.Show(map[string]any{"SERVER_MODE": 6, "PLAYERS": map[string]any{"VENOM": map[string]any{"score": 900}}, "GAME_NAME": "Secret"})
	r.game.Store(true)
	eventually(t, "the layout", func() bool {
		return logged.has("no players the agent could read") && logged.has("players (object of 1)") && logged.has("each in players has score (number)")
	})
	if logged.has("VENOM") || logged.has("Secret") || logged.has("900") {
		t.Error("a value was logged")
	}
}
