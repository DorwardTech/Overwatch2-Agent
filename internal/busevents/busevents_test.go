package busevents

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"overwatch/agent/internal/msgbus"
	"overwatch/agent/internal/push"
)

type fakeCentral struct {
	got  []Event
	keys []string
	err  error
}

func (f *fakeCentral) PushBusEvents(payload []byte, key string) error {
	if f.err != nil {
		return f.err
	}
	var body struct {
		Events []Event `json:"events"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return err
	}
	f.got = append(f.got, body.Events...)
	f.keys = append(f.keys, key)
	return nil
}

func record(t *testing.T, r *Recorder, lines ...string) {
	t.Helper()
	for _, l := range lines {
		ev, ok := msgbus.Parse(l)
		if !ok {
			t.Fatalf("%q did not parse", l)
		}
		r.Record(ev)
	}
}

func TestRedact(t *testing.T) {
	cases := []struct {
		line string
		want []any
		ok   bool
	}{
		{"[1000]", []any{}, true},
		{"[1001, 4, -1]", []any{4, -1}, true},
		{"[1001, 4]", []any{4}, true},
		{"[1004, Standard Solo]", []any{"Standard Solo"}, true},
		{"[1004, Bob, Jr's Birthday, 1]", []any{"Bob, Jr's Birthday", true}, true},
		{"[1006, 0, Red, 1, #FF0000]", []any{0, "Red", 1, "#FF0000"}, true},
		{"[1009, 2]", []any{2}, true},
		{"[1011, 2, Apollo]", []any{2, nil}, true},
		{"[1011, 2, Smith, John]", []any{2, nil}, true},
		{"[1022, 0, 1, Red, 1, Green, 10, True]", []any{0, 1, "Red", 1, "Green", 10, true}, true},
		{"[1030, 2, Apollo, 1, 0, 100, 12345678]", []any{2, nil, 1, 0, 100, nil}, true},
		{"[1050, 2, Apollo, N/A]", []any{2, nil, nil}, true},
		{"[1057, 2, 1, Red, 1, #FF0000]", []any{2, 1, "Red", 1, "#FF0000"}, true},
		{"[1077, 2, Apollo, 0, Red, 1, Green]", []any{2, nil, 0, "Red", 1, "Green"}, true},
		{"[1086, 2, Apollo, 0, 1, Cylon]", []any{2, nil, 0, 1, nil}, true},
		{"[1121, 0, 0, RED]", []any{0, 0, "RED"}, true},
		{"[1072, 2, Apollo, 0, Red]", []any{2, nil, 0, "Red"}, true},
		// A piece of the name could be read as the team's: it goes too.
		{"[1072, 2, Al, 5, Kid, 0, Red]", []any{2, nil, 5, nil}, true},
		{"[1078, 0, Red]", []any{0, "Red"}, true},
		{"[1078, 5, 0, Red]", []any{5, 0, "Red"}, true},
		{"[1090, 2, Smith, J, 0, Red, 3, Cylon, 1, Green]", []any{2, nil, 0, nil, 3, nil, 1, nil}, true},
		// A field a newer game server added at the end.
		{"[1053, 2, Apollo, 1, 0, 9]", []any{2, nil, 1, 0}, true},
		{"[1009, 2, 7]", []any{2}, true},
		// Not understood, so nothing is kept.
		{"[1500, 2, Apollo]", nil, false},
		{"[1053, Apollo, 2]", nil, false},
		{"[1011, 2]", nil, false},
	}
	for _, c := range cases {
		ev, _ := msgbus.Parse(c.line)
		got, ok := redact(ev.Code, ev.Args)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s = %v, %v; want %v, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

// Every layout that names a player or a card drops both, commas or not.
func TestNoLayoutKeepsANameOrCard(t *testing.T) {
	sample := map[byte]string{'i': "3", 'b': "True", 'c': "#FF0000", 't': "Team", 'q': "987654321"}
	for code, forms := range layouts {
		for _, form := range forms {
			for _, name := range []string{"SECRET", "SECRET, 7", "7, SECRET", "SECRET, 7, SECRET"} {
				parts := []string{}
				for i := 0; i < len(form); i++ {
					if form[i] == 'n' {
						parts = append(parts, strings.Split(name, ", ")...)
					} else {
						parts = append(parts, sample[form[i]])
					}
				}
				kept, _ := redact(code, parts)
				b, _ := json.Marshal(kept)
				if s := string(b); strings.Contains(s, "SECRET") || strings.Contains(s, "987654321") {
					t.Errorf("%d %q with name %q kept %s", code, form, name, s)
				}
			}
		}
	}
}

func TestEventsAreDeliveredOnceInOrder(t *testing.T) {
	c := &fakeCentral{}
	r := New(c, "test", "")
	record(t, r, "[1012, 0, 90, -1]", "[1001, 7, -1]", "[1005, 50]", "[1003]", "[1000]", "[1009, 0]")
	if err := r.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.got) != 6 || len(c.keys) != 1 {
		t.Fatalf("central got %d events in %d pushes, want 6 in 1", len(c.got), len(c.keys))
	}
	games := []int{}
	for i, e := range c.got {
		if i > 0 && e.Seq <= c.got[i-1].Seq {
			t.Errorf("seq %d does not follow %d", e.Seq, c.got[i-1].Seq)
		}
		if e.Game == nil {
			games = append(games, 0)
		} else {
			games = append(games, *e.Game)
		}
	}
	if want := []int{0, 7, 7, 7, 7, 0}; !reflect.DeepEqual(games, want) {
		t.Errorf("games = %v, want %v", games, want)
	}
}

func TestAnOutageKeepsEventsAndARefusalSkipsThem(t *testing.T) {
	c := &fakeCentral{err: errors.New("down")}
	r := New(c, "test", "")
	record(t, r, "[1009, 0]")
	if r.flush(context.Background()) == nil || r.unsent() != 1 {
		t.Fatal("an event was given up during an outage")
	}
	// A central too old for the endpoint: wait for its update.
	c.err = &push.HTTPError{StatusCode: 404}
	if r.flush(context.Background()) == nil || r.unsent() != 1 {
		t.Fatal("an event was given up on a 404")
	}
	c.err = &push.HTTPError{StatusCode: 422}
	if r.flush(context.Background()) != nil || r.unsent() != 0 {
		t.Fatal("a refused event still blocks the ones behind it")
	}
}

func TestTheListIsBounded(t *testing.T) {
	r := New(&fakeCentral{}, "test", "")
	r.max = 3
	record(t, r, "[1009, 0]", "[1009, 1]", "[1009, 2]", "[1009, 3]", "[1009, 4]")
	p := r.Since(1, 10)
	if len(p.Events) != 3 || !p.Gap || p.Events[0].Args[0] != 2 {
		t.Fatalf("page = %+v, want the newest 3 and a gap", p)
	}
	if r.Status()["dropped"] != int64(2) {
		t.Errorf("status = %v, want 2 dropped", r.Status())
	}
}

func TestSince(t *testing.T) {
	r := New(&fakeCentral{}, "test", "")
	if p := r.Since(0, 5); p.Events == nil || len(p.Events) != 0 || p.NextSince != 0 {
		t.Fatalf("empty page = %+v", p)
	}
	record(t, r, "[1009, 0]", "[1009, 1]", "[1009, 2]")
	newest := r.Since(0, 2)
	if len(newest.Events) != 2 || newest.Events[1].Args[0] != 2 {
		t.Fatalf("no since = %+v, want the newest two, oldest first", newest)
	}
	first := r.Since(newest.Events[0].Seq-1, 1)
	rest := r.Since(first.NextSince, 10)
	if first.Gap || len(first.Events) != 1 || len(rest.Events) != 1 || rest.Events[0].Args[0] != 2 {
		t.Fatalf("paging gave %+v then %+v", first, rest)
	}
	if end := r.Since(rest.NextSince, 10); len(end.Events) != 0 || end.NextSince != rest.NextSince {
		t.Fatalf("at the end = %+v, want the same cursor", end)
	}
}

// A restart keeps the list, what central has had, and a rising seq even when
// the clock went back.
func TestARestartCarriesOn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state", "bus-events.json")
	c := &fakeCentral{}
	r := New(c, "test", file)
	record(t, r, "[1009, 0]")
	if err := r.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	record(t, r, "[1009, 1]")
	r.Save()

	next := New(c, "test", file)
	next.now = func() time.Time { return time.Unix(1000, 0) }
	record(t, next, "[1009, 2]")
	if err := next.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.got) != 3 || c.got[2].Seq <= c.got[1].Seq {
		t.Fatalf("central got %+v, want three rising events", c.got)
	}
	if p := next.Since(0, 10); len(p.Events) != 3 {
		t.Fatalf("list = %+v, want all three", p)
	}
}
