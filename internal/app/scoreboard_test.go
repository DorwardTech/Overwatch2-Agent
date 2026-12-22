package app

import (
	"context"
	"net"
	"testing"
	"time"

	"overwatch/agent/internal/ozonesim"
	"overwatch/agent/internal/scoreboard"
)

// Each scoreboard goes to central once: a poll that was not pushed carries it
// again, and one that was does not.
func TestAScoreboardIsPushedOnce(t *testing.T) {
	sim := ozonesim.NewScoreboard()
	sim.Every = 5 * time.Millisecond
	if err := sim.Start(0); err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	sim.Show(map[string]any{"PLAYER_DATA": map[string]any{"8": map[string]any{"alias": "VENOM", "score": 900}}})

	host, port, _ := net.SplitHostPort(sim.Addr())
	a, _, collect := siteInfoOZone(t, 6, map[string]any{"CMD": "GETSITEINFO"})
	if p := collect(false); p["scoreboard"] != nil {
		t.Fatal("a scoreboard was sent with the feature off")
	}
	a.board = scoreboard.New(scoreboard.Config{Port: port, Slot: 1, Host: func() string { return host }, Wanted: func() bool { return true }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.board.Run(ctx) }()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, ok := a.board.Latest(); ok {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no scoreboard")
		}
	}
	cancel() // no newer one arrives
	<-done

	for range 2 {
		if p := collect(false); p["scoreboard"] == nil {
			t.Fatal("a scoreboard not pushed yet was left out")
		}
	}
	a.boardPushed = a.boardTaken
	if p := collect(false); p["scoreboard"] != nil {
		t.Fatal("the same scoreboard was sent again")
	}
}
