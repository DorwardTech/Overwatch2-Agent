// Package translate maps legacy Nexus data into the exact payload shapes the
// Overwatch central ingest + game-results endpoints already accept, so every
// downstream feature (dashboards, alerts, analytics) works unchanged. All
// functions here are pure — no I/O — so the mapping is unit-tested against
// fixtures derived from real Nexus data.
package translate

import (
	"encoding/json"
	"strconv"
	"time"

	"overwatch/agent/internal/legacy/lasertag"
)

// TelemetryBytes marshals a TelemetryPayload and returns it with the
// idempotency key (the push sequence) central dedupes on.
func TelemetryBytes(
	seq int64,
	now time.Time,
	packs []lasertag.PackLive,
	status lasertag.ServerStatus,
	aliases map[int]string,
) ([]byte, string) {
	data, _ := json.Marshal(TelemetryPayload(seq, now, packs, status, aliases))
	return data, strconv.FormatInt(seq, 10)
}

// The SERVERMODE values central understands that a Nexus mode maps onto.
const (
	ozoneModeStartup      = 0
	ozoneModeIdle         = 1
	ozoneModeIdleSelected = 2
	ozoneModeStartRequest = 3
	ozoneModeInProgress   = 6
	ozoneModeFinished     = 7
	ozoneModeAborted      = 8
	ozoneModeHistory      = 9
	ozoneModeGameChange   = 10
	ozoneModeShutdown     = 11
)

// The Nexus server's own modes, as the on-box app names them.
const (
	nexusStartup           = 0
	nexusIdle              = 1
	nexusRunning           = 2 // the game module is loaded and waiting to start
	nexusStartRequest      = 3
	nexusGameInProgress    = 4
	nexusAbortRequest      = 5
	nexusAbort             = 6
	nexusFinishRequest     = 7
	nexusFinish            = 8
	nexusHistory           = 9
	nexusEmergencyRequest  = 10
	nexusEmergency         = 11
	nexusGameChangeRequest = 12
	nexusShutdownRequest   = 13
	nexusShutdown          = 14
)

// TelemetryPayload builds the /api/agent/ingest body from a live pack snapshot
// and server status. Battery/wifi/temperature are omitted (null in central) —
// the Nexus system has no such feed — so the live UI shows them as unavailable
// rather than as misleading zeros. aliases maps pack id → roster alias (from
// the Nexus DB), used because the live COM snapshot has no alias.
func TelemetryPayload(
	seq int64,
	now time.Time,
	packs []lasertag.PackLive,
	status lasertag.ServerStatus,
	aliases map[int]string,
) map[string]any {
	packOut := make([]map[string]any, 0, len(packs))
	for _, p := range packs {
		pack := map[string]any{
			"ID":        p.PackID,
			"ALIAS":     aliases[p.PackID],
			"TEAM_ID":   p.TeamID,
			"STATE":     p.State,
			"CONNECTED": p.Online,
			"PLAYING":   p.Playing,
			"ACTIVE":    p.Allocated,
			"BLOCKED":   boolToInt(p.Blocked),
		}
		// Scraped counters are genuine telemetry; include when present.
		if p.Scraped.Resets != nil {
			pack["RESETS"] = *p.Scraped.Resets
		}
		if p.Scraped.Timeouts != nil {
			pack["TIME_OUTS"] = *p.Scraped.Timeouts
		}
		if p.Scraped.Charge != nil {
			pack["BATT_CHARGE"] = *p.Scraped.Charge
		}
		// Deliberately no BATT_MV / WIFI_SIGNAL / SYS_TEMP → central stores null.
		packOut = append(packOut, pack)
	}

	online := 0
	for _, p := range packs {
		if p.Online {
			online++
		}
	}

	payload := map[string]any{
		"push_seq":  seq,
		"client_ts": now.UTC().Format(time.RFC3339),
		"packs":     packOut,
		"agent": map[string]any{
			"mode":         "legacy",
			"packs_online": online,
		},
	}
	if state := serverState(status); state != nil {
		payload["server_state"] = state
	}
	return payload
}

// serverState is the push's server_state, or nil when the server's mode is not
// known. Central then keeps the packs and stores no server reading, rather
// than being told the venue is idle.
func serverState(status lasertag.ServerStatus) map[string]any {
	if status.ServerMode == nil {
		return nil
	}
	mode, ok := ServerMode(*status.ServerMode)
	if !ok {
		return nil
	}

	// The current game stays the last one played until the next starts, so
	// between games the name is the one picked to play next, and no time is left.
	name, other := status.SelectedProfile, status.CurrentGame
	remaining := 0
	switch mode {
	case ozoneModeStartRequest, ozoneModeInProgress:
		name, other = other, name
		remaining = TimeRemaining(status)
	case ozoneModeFinished, ozoneModeAborted, ozoneModeHistory:
		name, other = other, name
	}
	if name == "" {
		name = other
	}

	return map[string]any{
		"SERVERMODE":   mode,
		"GAMENUM":      status.GameID,
		"GAMETIME":     remaining,
		"GAMEDURATION": status.Duration,
		"DESCRIPTION":  name,
		"TELEONLINE":   true,
	}
}

// TimeRemaining is the seconds left in the current game, which is what central
// reads GAMETIME as (the live view's "Time left"). Nexus reports the seconds
// elapsed and the game's length, both in seconds, so it is the length less the
// time elapsed, never below 0. A game whose length Nexus does not report (0)
// has nothing to count down from: 0 is sent, not the elapsed time, which would
// read as time left.
func TimeRemaining(status lasertag.ServerStatus) int {
	if status.Duration <= 0 {
		return 0
	}
	return max(status.Duration-max(status.Elapsed, 0), 0)
}

// ServerMode maps a Nexus server mode to the SERVERMODE central expects; false
// for a mode Nexus does not define. The two systems number their modes
// differently: Nexus 4 is a game in progress and 2 is a game loaded and
// waiting. Central has no emergency mode. An emergency stops the game, so it
// is reported as aborted.
func ServerMode(nexusMode int) (int, bool) {
	switch nexusMode {
	case nexusStartup:
		return ozoneModeStartup, true
	case nexusIdle:
		return ozoneModeIdle, true
	case nexusRunning:
		return ozoneModeIdleSelected, true
	case nexusStartRequest:
		return ozoneModeStartRequest, true
	case nexusGameInProgress:
		return ozoneModeInProgress, true
	case nexusAbortRequest, nexusAbort, nexusEmergencyRequest, nexusEmergency:
		return ozoneModeAborted, true
	case nexusFinishRequest, nexusFinish:
		return ozoneModeFinished, true
	case nexusHistory:
		return ozoneModeHistory, true
	case nexusGameChangeRequest:
		return ozoneModeGameChange, true
	case nexusShutdownRequest, nexusShutdown:
		return ozoneModeShutdown, true
	}
	return 0, false
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
