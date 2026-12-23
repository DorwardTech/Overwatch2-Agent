package scoreboard

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net"
	"strconv"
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
	// Not sent is not none.
	if b.Players[0].Bases != nil || b.Players[0].Targets != nil {
		t.Errorf("bases, targets = %v, %v", b.Players[0].Bases, b.Players[0].Targets)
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

func start(t *testing.T, set ...func(*Client)) *rig {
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
	for _, f := range set {
		f(r.c)
	}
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

// The slot is taken once and kept, and between games the final scores stay as
// they were, whatever the game server sends.
func TestTheSlotIsKeptBetweenGames(t *testing.T) {
	r, logged := startLogged(t)
	r.sim.Show(snapshot())
	eventually(t, "the slot", func() bool { return r.c.Status().State == StateConnected })
	time.Sleep(50 * time.Millisecond)
	if _, ok := r.c.Latest(); ok {
		t.Fatal("kept a scoreboard with no game on")
	}

	r.game.Store(true)
	eventually(t, "a scoreboard", func() bool { _, ok := r.c.Latest(); return ok })
	r.game.Store(false)
	time.Sleep(2 * r.c.linger)
	final, _ := r.c.Latest()
	r.sim.Show(live(1, 2))
	// Longer than a silent game is allowed.
	time.Sleep(2 * r.c.silence)
	if b, _ := r.c.Latest(); !b.CapturedAt.Equal(final.CapturedAt) || len(b.Players) != 3 {
		t.Errorf("the final scores changed between games: %+v", b)
	}

	r.game.Store(true)
	eventually(t, "the next game's scores", func() bool { b, _ := r.c.Latest(); return len(b.Players) == 2 })
	eventually(t, "the next game in the log", func() bool { return logged.has("receiving scores for 2 players") })
	if took, gave := r.sim.Slots(); took != 1 || gave != 0 {
		t.Errorf("took the slot %d time(s), gave it back %d", took, gave)
	}
}

// A game server may send nothing between games, and the first scoreboard of a
// game may take a moment. Neither is a failure.
func TestSilenceBetweenGamesIsNoFailure(t *testing.T) {
	r := start(t)
	eventually(t, "the slot", func() bool { return r.c.Status().State == StateConnected })
	time.Sleep(2 * r.c.silence)
	r.game.Store(true)
	time.Sleep(r.c.silence / 2)
	if s := r.c.Status(); s.State != StateConnected {
		t.Errorf("status = %+v", s)
	}
	if took, _ := r.sim.Slots(); took != 1 {
		t.Errorf("took the slot %d times", took)
	}
}

// A game server that keeps dropping the connection is reconnected to each
// time, and logged once.
func TestADroppedConnectionComesBackWithoutFillingTheLog(t *testing.T) {
	r, logged := startLogged(t)
	for n := 1; n <= 4; n++ {
		eventually(t, "the slot", func() bool { took, _ := r.sim.Slots(); return took == n && r.c.Status().State == StateConnected })
		r.sim.Drop()
		eventually(t, "the loss noticed", func() bool { return r.c.Status().State == StateFailed })
	}
	eventually(t, "the slot again", func() bool { return r.c.Status().State == StateConnected })
	if n := logged.count("connection lost"); n != 1 {
		t.Errorf("logged %d losses", n)
	}
	if n := logged.count("connected to "); n != 2 { // at first, and after the loss it logged
		t.Errorf("logged %d connections", n)
	}
}

// A game server switched off for the night is logged once when it goes, and
// once when it is back.
func TestANightSwitchedOffIsLoggedOnce(t *testing.T) {
	r, logged := startLogged(t)
	eventually(t, "the slot", func() bool { return r.c.Status().State == StateConnected })
	r.sim.Refuse(true)
	r.sim.Drop()
	eventually(t, "the refusal", func() bool { return strings.Contains(r.c.Status().Error, "refused") })
	time.Sleep(5 * r.c.retryMax)
	r.sim.Refuse(false)
	eventually(t, "the slot again", func() bool { return r.c.Status().State == StateConnected })
	for line, want := range map[string]int{"connection lost": 1, "refused External": 1, "connected to ": 2} {
		if n := logged.count(line); n != want {
			t.Errorf("logged %q %d times, not %d", line, n, want)
		}
	}
}

// After a night of failed tries the next one can be minutes away. A game
// starting does not wait for it.
func TestAGameStartingCutsTheWaitShort(t *testing.T) {
	r := start(t, func(c *Client) { c.retryFirst, c.retryMax = time.Hour, time.Hour })
	eventually(t, "the slot", func() bool { return r.c.Status().State == StateConnected })
	r.sim.Drop()
	eventually(t, "the loss noticed", func() bool { return r.c.Status().State == StateFailed })
	r.sim.Show(snapshot())
	r.game.Store(true)
	eventually(t, "a scoreboard", func() bool { _, ok := r.c.Latest(); return ok })
}

func TestStoppingBetweenGamesGivesTheSlotBack(t *testing.T) {
	r, logged := startLogged(t)
	eventually(t, "the slot", func() bool { return r.c.Status().State == StateConnected })
	r.stop()
	<-r.done
	if took, gave := r.sim.Slots(); took != 1 || gave != 1 {
		t.Errorf("took %d, gave back %d", took, gave)
	}
	if !logged.has("External slot 1 given back") {
		t.Error("the log does not say so")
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

func (l *logBuffer) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), s)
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
	r.stop()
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
	if !logged.has("none is marked as playing") {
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

// live is laid out as a live venue sent it (23 Dec 2026), with made-up values
// and only some of its fields: nobody is marked as playing, all game long.
func live(players ...int) map[string]any {
	data := map[string]any{}
	for _, id := range players {
		data[strconv.Itoa(id)] = map[string]any{
			"player_id": id, "alias": "P" + strconv.Itoa(id), "score": id * 10, "team_id": id % 2, "rank": 1,
			"playing": false, "player_status": 1, "pack_status": 1, "eliminated": 0, "health": 1,
			"member_id": 555001, "o_member_id": 555002, "qr_code": "555003", "puckrfid": "555004",
			"target_hits": id, "base_destroys": 3, "team_1_base_destroys": 0, "team_2_base_destroys": 1, "team_8_base_destroys": 2,
			"card_int_uid": []any{}, "achievements": []any{}, "member_inventory_list": map[string]any{}, "xp_array": []any{0, 0, 0},
		}
	}
	packs := map[string]any{}
	for id := 1; id <= 42; id++ {
		packs[strconv.Itoa(id)] = false
	}
	teams := map[string]any{}
	if len(players) > 0 {
		for id, name := range []string{"Red", "Blue", "Green"} {
			teams[strconv.Itoa(id)] = map[string]any{"team_id": id, "name": name, "players": 1, "rank": 1, "score": 10}
		}
	}
	return map[string]any{
		"SERVER_MODE": 6, "GAME_TYPE": 1, "GAME_NUMBER": 4261, "GAME_NAME": "Team", "GAME_TIME": 464, "GAME_DURATION": 480,
		"PLAYERS_TOTAL": len(players), "PLAYER_LIST": packs, "TEAM_PACKS": []any{0, 0, 0, 0, 0, 0, 0, 0},
		"TEAMS_PLAYING_TOTAL": []any{0, 0, 0, 0, 0, 0, 0, 0}, "TEAM_DATA": teams, "PLAYER_DATA": data,
	}
}

// At a live venue a game starts with no players and they are listed as their
// packs join. That is no fault, so the log must not call it one.
func TestALiveGameFillsUpAsPacksJoin(t *testing.T) {
	r, logged := startLogged(t)
	r.sim.Show(live())
	r.game.Store(true)
	eventually(t, "the connection", func() bool { return logged.has("connected to ") })
	time.Sleep(30 * time.Millisecond)
	r.sim.Show(live(1, 2))
	eventually(t, "the first players", func() bool { b, _ := r.c.Latest(); return len(b.Players) == 2 })
	r.sim.Show(live(1, 2, 3))
	eventually(t, "a later player", func() bool { b, _ := r.c.Latest(); return len(b.Players) == 3 })

	b, _ := r.c.Latest()
	if p := b.Players[0]; p.Alias != "P3" || p.Team != "Blue" || *p.Score != 30 {
		t.Errorf("first row = %+v", p)
	}
	if p := b.Players[0]; p.Targets == nil || *p.Targets != 3 || len(p.Bases) != 2 || p.Bases[0] != (Base{1, 1}) || p.Bases[1] != (Base{7, 2}) {
		t.Errorf("bases and targets = %+v %v", p.Bases, p.Targets)
	}
	if raw, _ := json.Marshal(b); strings.Contains(string(raw), "5550") {
		t.Errorf("a member or card number in %s", raw)
	}
	if logged.has("no players the agent could read") {
		t.Error("a normal start was logged as a fault")
	}
	if !logged.has("receiving scores for 2 players so far; none is marked as playing") {
		t.Error("the log does not say scores are arriving")
	}
}
