package scoreboard

import (
	"encoding/json"
	"fmt"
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
	// Bases is each team's base the player has destroyed; null when the game
	// server doesn't say, empty when they have destroyed none.
	Bases   []Base `json:"bases"`
	Targets *int   `json:"targets"` // targets hit
}

// Base is how many times a player destroyed one team's base.
type Base struct {
	TeamID int `json:"team_id"`
	Count  int `json:"count"`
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

	// unmarked is set when no player listed is marked as playing.
	unmarked bool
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

// decoded is v, or what it holds when it is JSON sent as text.
func decoded(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	var out any
	if json.Unmarshal([]byte(s), &out) != nil {
		return v
	}
	return out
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
	add := func(id *int, e any) {
		f, ok := fieldsOf(decoded(e))
		if !ok {
			return
		}
		if id == nil {
			id = f.number(idKeys...)
		}
		if id != nil {
			out[*id] = f
		}
	}
	switch c := decoded(v).(type) {
	case map[string]any:
		for k, e := range c {
			add(whole(k), e)
		}
	case []any:
		for _, e := range c {
			add(nil, e)
		}
	}
	return out
}

// isSnapshot reports whether a message is a whole-scoreboard snapshot.
func isSnapshot(msg fields) bool {
	return msg.text("command") == eventFull || msg.text("event") == eventFull
}

// dataOf is the part of a snapshot message that holds the scoreboard: its
// command_data, or the message itself.
func dataOf(msg fields) fields {
	if data, ok := fieldsOf(decoded(msg["command_data"])); ok {
		return data
	}
	return msg
}

// layout describes a snapshot whose players could not be read: the names and
// kinds of its fields, and of the objects inside each. Never a value, nor a
// key an object is kept under, which could be a player's name.
func layout(msg fields) string {
	data := dataOf(msg)
	out := data.kinds()
	names := make([]string, 0, len(data))
	for k := range data {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if inner, ok := sample(decoded(data[k])); ok {
			out += "; each in " + k + " has " + inner.kinds()
		}
	}
	return out
}

// sample is one of the objects a collection holds: the one with most fields.
func sample(v any) (best fields, ok bool) {
	consider := func(e any) {
		if f, is := fieldsOf(decoded(e)); is && len(f) > len(best) {
			best, ok = f, true
		}
	}
	switch c := v.(type) {
	case map[string]any:
		for _, e := range c {
			consider(e)
		}
	case []any:
		for _, e := range c {
			consider(e)
		}
	}
	return best, ok
}

// kinds lists the fields' names and what kind of value each holds.
func (f fields) kinds() string {
	list := make([]string, 0, len(f))
	for k, v := range f {
		list = append(list, k+" ("+kind(v)+")")
	}
	sort.Strings(list)
	return strings.Join(list, ", ")
}

func kind(v any) string {
	switch x := v.(type) {
	case nil:
		return "nothing"
	case bool:
		return "yes/no"
	case float64:
		return "number"
	case string:
		return "text"
	case []any:
		return fmt.Sprintf("list of %d", len(x))
	case map[string]any:
		return fmt.Sprintf("object of %d", len(x))
	}
	return "unknown"
}

// basesOf reads whose bases a player has destroyed. The fields number the
// teams from 1, team IDs from 0.
func basesOf(p fields) []Base {
	var out []Base
	for team := 1; team <= 8; team++ {
		n := p.number(fmt.Sprintf("team_%d_base_destroys", team))
		if n == nil {
			continue
		}
		if out == nil {
			out = []Base{}
		}
		if *n > 0 {
			out = append(out, Base{TeamID: team - 1, Count: *n})
		}
	}
	return out
}

// parseBoard reads a snapshot message. unread names the player fields the
// game server sent when none of them was a score or an alias, so that a
// version with other names says which ones it uses. Names only, never values.
func parseBoard(msg fields, now time.Time) (b Board, unread []string) {
	data := dataOf(msg)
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
	players := entries(data.first("player_data"), "player_id", "id")
	// playing marks who is in the game. When it marks nobody, it can't be
	// telling the players apart, so everyone listed is shown. One live venue
	// marks nobody for the whole game, and lists players as their packs join.
	anyPlaying := false
	for _, p := range players {
		anyPlaying = anyPlaying || !isFalse(p["playing"])
	}
	b.unmarked = !anyPlaying && len(players) > 0
	for id, p := range players {
		if names == nil {
			for k := range p {
				names = append(names, k)
			}
		}
		if anyPlaying && isFalse(p["playing"]) {
			continue
		}
		row := Player{
			ID:      id,
			Alias:   p.text("alias", "player_alias"),
			TeamID:  p.number("team_id", "tid", "player_team"),
			Score:   p.number("score", "player_score"),
			Bases:   basesOf(p),
			Targets: p.number("target_hits"),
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
