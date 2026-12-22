package scoreboard

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Player is one row of the scoreboard.
type Player struct {
	ID     int    `json:"id"`
	Alias  string `json:"alias"`
	TeamID *int   `json:"team_id"`
	Team   string `json:"team"`
	Score  *int   `json:"score"`
}

// Board is the scoreboard at one moment.
type Board struct {
	GameNumber   *int      `json:"game_number"`
	GameName     string    `json:"game_name"`
	ServerMode   *int      `json:"server_mode"`
	GameTime     *int      `json:"game_time"`
	GameDuration *int      `json:"game_duration"`
	CapturedAt   time.Time `json:"captured_at"`
	Players      []Player  `json:"players"`
}

// fields is a JSON object with its keys in lower case. The game server writes
// some objects' keys in capitals and others' not, so case is never relied on.
type fields map[string]any

func fieldsOf(v any) (fields, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(fields, len(m))
	for k, val := range m {
		out[strings.ToLower(k)] = val
	}
	return out, true
}

// first is the value of the first of keys that is present and not null.
func (f fields) first(keys ...string) any {
	for _, k := range keys {
		if v, ok := f[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func (f fields) text(keys ...string) string {
	s, _ := f.first(keys...).(string)
	return strings.TrimSpace(s)
}

func (f fields) number(keys ...string) *int { return whole(f.first(keys...)) }

// whole reads a whole number sent as a number or as text; nil for anything
// else, so an unreadable value is never shown as 0.
func whole(v any) *int {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		p, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil
		}
		n = p
	default:
		return nil
	}
	if math.IsNaN(n) || n < math.MinInt32 || n > math.MaxInt32 {
		return nil
	}
	i := int(n)
	return &i
}

// entries reads a collection of objects by number: an object keyed by number,
// or a list whose entries carry their own.
func entries(v any, idKeys ...string) map[int]fields {
	out := map[int]fields{}
	switch c := v.(type) {
	case map[string]any:
		for k, e := range c {
			id := whole(k)
			if f, ok := fieldsOf(e); ok && id != nil {
				out[*id] = f
			}
		}
	case []any:
		for _, e := range c {
			if f, ok := fieldsOf(e); ok {
				if id := f.number(idKeys...); id != nil {
					out[*id] = f
				}
			}
		}
	}
	return out
}

// isSnapshot reports whether a message is a whole-scoreboard snapshot.
func isSnapshot(msg fields) bool {
	return msg.text("command") == eventFull || msg.text("event") == eventFull
}

// parseBoard reads a snapshot message. unread names the player fields the
// game server sent when none of them was a score or an alias, so that a
// version with other names says which ones it uses. Names only, never values.
func parseBoard(msg fields, now time.Time) (b Board, unread []string) {
	data, ok := fieldsOf(msg["command_data"])
	if !ok {
		data = msg
		if s, isText := msg["command_data"].(string); isText {
			var m map[string]any
			if json.Unmarshal([]byte(s), &m) == nil {
				data, _ = fieldsOf(m)
			}
		}
	}

	b = Board{
		GameNumber:   data.number("game_number"),
		GameName:     data.text("game_name"),
		ServerMode:   data.number("server_mode"),
		GameTime:     data.number("game_time"),
		GameDuration: data.number("game_duration"),
		CapturedAt:   now.UTC().Truncate(time.Millisecond),
		Players:      []Player{},
	}

	teams := entries(data.first("team_data"), "team_id", "id")
	aliases, scores := false, false
	var names []string
	for id, p := range entries(data.first("player_data"), "player_id", "id") {
		if names == nil {
			for k := range p {
				names = append(names, k)
			}
		}
		if playing, ok := p["playing"].(bool); ok && !playing {
			continue
		}
		row := Player{
			ID:     id,
			Alias:  p.text("alias", "player_alias"),
			TeamID: p.number("team_id", "tid", "player_team"),
			Score:  p.number("score", "player_score"),
		}
		if row.TeamID != nil {
			row.Team = teams[*row.TeamID].text("name", "team_name", "alias")
		}
		aliases = aliases || row.Alias != ""
		scores = scores || row.Score != nil
		b.Players = append(b.Players, row)
	}
	sort.Slice(b.Players, func(i, j int) bool {
		x, y := b.Players[i], b.Players[j]
		switch {
		case x.Score != nil && y.Score != nil && *x.Score != *y.Score:
			return *x.Score > *y.Score
		case (x.Score == nil) != (y.Score == nil):
			return x.Score != nil
		}
		return x.ID < y.ID
	})
	if len(b.Players) > 0 && (!aliases || !scores) {
		sort.Strings(names)
		unread = names
	}
	return b, unread
}
