package app

import (
	"testing"

	"overwatch/agent/internal/config"
	"overwatch/agent/internal/msgbus"
)

// With only ENABLE_BUS_EVENTS on, the bus is kept and nothing else changes:
// the game state, the print server and results stay as with no bus.
func TestBusEventsAloneOnlyListen(t *testing.T) {
	a := New(config.Config{BusEventsEnabled: true, OzoneMsgBusPort: "1", BufferMax: 10})
	if a.bus == nil || a.events == nil {
		t.Fatal("bus not built")
	}
	if a.syncsResults() {
		t.Error("listening turned results on")
	}
	if got := presenceState(a); got != "disabled" {
		t.Errorf("print server = %q, want disabled", got)
	}

	a.onBusEvent(msgbus.Event{Code: msgbus.EventGameStart, Args: []string{"9", "-1"}})
	a.onBusEvent(msgbus.Event{Code: msgbus.EventGameFinish})
	if a.gameState.Load() != stateIdle {
		t.Error("listening moved the game state")
	}
	if pending, _ := a.resultsBacklog(); pending != 0 {
		t.Errorf("%d game(s) queued to fetch", pending)
	}
	if page, ok := a.BusEvents(0, 10); !ok || len(page.Events) != 2 {
		t.Errorf("kept %+v, want both events", page)
	}
}

func TestBusEventsTurnedOff(t *testing.T) {
	a := New(config.Config{MsgBusEnabled: true, OzoneMsgBusPort: "1", BufferMax: 10})
	a.onBusEvent(msgbus.Event{Code: msgbus.EventGameStart, Args: []string{"9"}})
	if a.gameState.Load() != stateActive {
		t.Error("ENABLE_MSG_BUS no longer drives the game state")
	}
	if _, ok := a.BusEvents(0, 10); ok {
		t.Error("events kept while turned off")
	}
}
