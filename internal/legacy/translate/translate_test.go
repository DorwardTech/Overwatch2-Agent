package translate

import (
	"encoding/json"
	"testing"
	"time"

	"overwatch/agent/internal/legacy/lasertag"
)

func mode(n int) *int { return &n }

func TestServerModeMapping(t *testing.T) {
	want := map[int]int{
		0: 0,       // startup
		1: 1,       // idle
		2: 2,       // game loaded, waiting to start
		3: 3,       // start request
		4: 6,       // game in progress
		5: 8, 6: 8, // abort
		7: 7, 8: 7, // finish
		9:  9,        // history
		10: 8, 11: 8, // emergency
		12: 10,         // game change
		13: 11, 14: 11, // shutdown
	}
	for nexus, ozone := range want {
		if got, ok := ServerMode(nexus); !ok || got != ozone {
			t.Errorf("ServerMode(%d) = %d, %v, want %d", nexus, got, ok, ozone)
		}
	}
	for _, unknown := range []int{-1, 15} {
		if got, ok := ServerMode(unknown); ok {
			t.Errorf("ServerMode(%d) = %d, want it reported as unknown", unknown, got)
		}
	}
}

func TestServerStateIsLeftOutWhenTheModeIsUnknown(t *testing.T) {
	packs := []lasertag.PackLive{{PackID: 1, Online: true}, {PackID: 2}}
	for _, m := range []*int{nil, mode(99)} {
		out := TelemetryPayload(1, time.Unix(1700000000, 0), packs, lasertag.ServerStatus{ServerMode: m, GameID: 42}, nil)
		if state, present := out["server_state"]; present {
			t.Errorf("server_state = %v, want it left out", state)
		}
		if len(out["packs"].([]map[string]any)) != 2 {
			t.Error("the packs must still be sent")
		}
		if got := out["agent"].(map[string]any)["packs_online"]; got != 1 {
			t.Errorf("packs_online = %v, want 1", got)
		}
	}
}

// The current game stays the last one played until the next starts.
func TestGameNameAndTimeBetweenGames(t *testing.T) {
	status := lasertag.ServerStatus{GameID: 42, CurrentGame: "Played", SelectedProfile: "Next", Elapsed: 100, Duration: 600}
	cases := []struct {
		nexus     int
		name      string
		remaining int
	}{
		{2, "Next", 0},
		{4, "Played", 500},
		{8, "Played", 0},
	}
	for _, c := range cases {
		status.ServerMode = mode(c.nexus)
		srv := TelemetryPayload(1, time.Unix(1700000000, 0), nil, status, nil)["server_state"].(map[string]any)
		if srv["DESCRIPTION"] != c.name || srv["GAMETIME"] != c.remaining {
			t.Errorf("mode %d: name %v, time %v, want %s and %d", c.nexus, srv["DESCRIPTION"], srv["GAMETIME"], c.name, c.remaining)
		}
	}
}

func TestTelemetryPayloadOmitsUnavailableMetrics(t *testing.T) {
	r := 3
	packs := []lasertag.PackLive{
		{PackID: 1, TeamID: 0, Online: true, Playing: true, State: 6, Allocated: true,
			Scraped: lasertag.ScrapedPack{Resets: &r}},
	}
	status := lasertag.ServerStatus{ServerMode: mode(4), GameID: 42, Elapsed: 10, Duration: 600}

	out := TelemetryPayload(7, time.Unix(1700000000, 0), packs, status, map[int]string{1: "Batman"})

	packsOut := out["packs"].([]map[string]any)
	if len(packsOut) != 1 {
		t.Fatalf("want 1 pack, got %d", len(packsOut))
	}
	p := packsOut[0]
	if p["ALIAS"] != "Batman" {
		t.Errorf("alias = %v, want Batman (from roster)", p["ALIAS"])
	}
	if p["CONNECTED"] != true || p["PLAYING"] != true {
		t.Errorf("connected/playing flags wrong: %v", p)
	}
	if p["RESETS"] != 3 {
		t.Errorf("resets = %v, want 3", p["RESETS"])
	}
	// The unavailable telemetry must be ABSENT (→ null in central), not zero.
	for _, k := range []string{"BATT_MV", "WIFI_SIGNAL", "SYS_TEMP"} {
		if _, present := p[k]; present {
			t.Errorf("%s should be omitted for legacy packs, got %v", k, p[k])
		}
	}
	srv := out["server_state"].(map[string]any)
	if srv["SERVERMODE"] != ozoneModeInProgress || srv["GAMENUM"] != 42 {
		t.Errorf("server_state wrong: %v", srv)
	}
}

// Central reads GAMETIME as the seconds left in the game (the live view's "Time
// left"). Nexus reports the seconds elapsed, so the agent sends the game's
// length less the time elapsed, never below 0, and 0 when Nexus does not say
// how long the game is.
func TestGameTimeIsTheTimeRemaining(t *testing.T) {
	cases := []struct {
		name              string
		elapsed, duration int
		want              int
	}{
		{"under way", 10, 600, 590},
		{"just started", 0, 720, 720},
		{"at the end", 720, 720, 0},
		{"overrun", 735, 720, 0},
		{"length unknown", 42, 0, 0},
		{"idle", 0, 0, 0},
		{"negative elapsed", -5, 600, 600},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status := lasertag.ServerStatus{ServerMode: mode(4), GameID: 42, Elapsed: c.elapsed, Duration: c.duration}
			if got := TimeRemaining(status); got != c.want {
				t.Fatalf("TimeRemaining(elapsed %d, duration %d) = %d, want %d", c.elapsed, c.duration, got, c.want)
			}
			srv := TelemetryPayload(1, time.Unix(1700000000, 0), nil, status, nil)["server_state"].(map[string]any)
			if srv["GAMETIME"] != c.want || srv["GAMEDURATION"] != c.duration {
				t.Fatalf("server_state GAMETIME=%v GAMEDURATION=%v, want %d and %d", srv["GAMETIME"], srv["GAMEDURATION"], c.want, c.duration)
			}
		})
	}
}

func TestGameResultsPayloadShapeMatchesAnalyzer(t *testing.T) {
	// Player 1: dealt weapon+front tags, received a back tag, logged-in member.
	players := []PlayerAgg{
		{
			PackID: 1, PackName: "Blade", TeamID: 0, MemberID: 749, Shots: 10,
			DealtByZone:    [7]int{2, 3, 0, 0, 0, 0, 0}, // weapon=2, front=3 → total 5
			ReceivedByZone: [7]int{0, 0, 0, 0, 0, 0, 1}, // back=1 → total 1
		},
		{PackID: 2, PackName: "Vader", TeamID: 1, MemberID: -1, Shots: 4}, // walk-in
	}
	meta := GameMeta{GameNumber: 23331, GameName: "TDM", GameType: 1, Duration: 720, Date: "2026-03-20 04:42:32"}

	out := GameResultsPayload(meta, players)

	if out["game_number"] != 23331 {
		t.Fatalf("game_number = %v", out["game_number"])
	}
	data := out["data"].(map[string]any)
	playerMap := data["players"].(map[string]any)
	p1 := playerMap["1"].(map[string]any)

	if p1["omid"] != "749" {
		t.Errorf("logged-in member omid = %v, want 749", p1["omid"])
	}
	if playerMap["2"].(map[string]any)["omid"] != "-1" {
		t.Errorf("walk-in omid should be -1")
	}
	// accuracy = dealt(5)/shots(10) = 50
	if p1["acc"] != 50 {
		t.Errorf("acc = %v, want 50", p1["acc"])
	}
	// Fitness zeroed (unavailable on legacy).
	if p1["steps"] != 0 || p1["distance"] != 0 || p1["calories"] != 0 {
		t.Errorf("fitness should be zero on legacy: %v", p1)
	}

	// The zone arrays must round-trip through sumDetailedZones' expected shape:
	// tagsbyl = dealt, entry keys "0".."6".
	tagsbyl := p1["tagsbyl"].([]map[string]int)
	if len(tagsbyl) != 1 || tagsbyl[0]["0"] != 2 || tagsbyl[0]["1"] != 3 {
		t.Errorf("tagsbyl zone map wrong: %v", tagsbyl)
	}
	tagsonl := p1["tagsonl"].([]map[string]int)
	if tagsonl[0]["6"] != 1 {
		t.Errorf("tagsonl back zone = %v, want 1", tagsonl[0]["6"])
	}

	// Whole payload must be JSON-serialisable (it's posted as-is).
	if _, err := json.Marshal(out); err != nil {
		t.Fatalf("payload not serialisable: %v", err)
	}
}

func TestAccuracyGuardsZeroShots(t *testing.T) {
	if accuracy(5, 0) != 0 {
		t.Error("accuracy with zero shots must be 0, not a divide-by-zero")
	}
	if accuracy(3, 6) != 50 {
		t.Errorf("accuracy(3,6) = %d, want 50", accuracy(3, 6))
	}
}
