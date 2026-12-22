package lasertag

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPacksLiveParsesAndSorts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") != "packs_live" {
			t.Errorf("unexpected action %q", r.URL.Query().Get("action"))
		}
		// Note: scrape numbers arrive as strings, and pack 3 has a null charge.
		_, _ = w.Write([]byte(`{
			"ok": true,
			"ole": true,
			"packs": {
				"3": {"team_id":1,"online":true,"playing":true,"state":6,
				      "scraped":{"resets":"2","timeouts":"5","charge":null,"status":"Playing"}},
				"1": {"team_id":0,"online":true,"playing":false,"state":1,
				      "scraped":{"resets":0,"timeouts":0,"charge":88,"status":"Idle"}}
			}
		}`))
	}))
	defer srv.Close()

	packs, err := New(srv.URL).PacksLive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) != 2 {
		t.Fatalf("got %d packs, want 2", len(packs))
	}
	// Sorted by id.
	if packs[0].PackID != 1 || packs[1].PackID != 3 {
		t.Fatalf("packs not sorted by id: %d, %d", packs[0].PackID, packs[1].PackID)
	}
	// String scrape values parsed.
	if packs[1].Scraped.Resets == nil || *packs[1].Scraped.Resets != 2 {
		t.Errorf("pack 3 resets = %v, want 2", packs[1].Scraped.Resets)
	}
	if packs[1].Scraped.Charge != nil {
		t.Errorf("pack 3 charge should be nil (null in JSON)")
	}
	if packs[0].Scraped.Charge == nil || *packs[0].Scraped.Charge != 88 {
		t.Errorf("pack 1 charge = %v, want 88", packs[0].Scraped.Charge)
	}
	if !packs[0].Online || packs[0].Playing {
		t.Errorf("pack 1 online/playing flags wrong")
	}
}

func TestPacksLiveErrorEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":false,"error":"COM bridge unreachable"}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL).PacksLive(context.Background()); err == nil {
		t.Fatal("expected an error when ok=false")
	}
}

// The shape the app sends: everything under state, with the numbers it reads
// straight from MySQL as strings.
const statusReply = `{"ok":true,"state":{
	"selected_profile_id":7,
	"selected_profile":{"Profile_ID":"7","Profile_Description":"Solo","Duration":"600"},
	"current_game_id":23331,
	"current_game":{"Game_ID":"23331","Profile_Description":"TDM","Duration":"720","Server_Elapsed":"42","Players":"8"},
	"is_running":true,"server_mode":4,"server_mode_name":"GAME_IN_PROGRESS",
	"live_duration":720,"effective_duration":720,"game_elapsed_seconds":42,"game_remaining_seconds":678}}`

func TestStatusAndHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/health.php":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Query().Get("action") == "status":
			_, _ = w.Write([]byte(statusReply))
		default:
			http.Error(w, "nope", 404)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	if err := c.Health(context.Background()); err != nil {
		t.Fatalf("health: %v", err)
	}
	s, err := c.Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if s.ServerMode == nil || *s.ServerMode != 4 {
		t.Fatalf("server mode = %v, want 4", s.ServerMode)
	}
	if s.GameID != 23331 || s.Elapsed != 42 || s.Duration != 720 || s.CurrentGame != "TDM" || s.SelectedProfile != "Solo" {
		t.Fatalf("status parsed wrong: %+v", s)
	}
}

func TestStatusWithNothingRunning(t *testing.T) {
	s, err := statusFrom(t, `{"ok":true,"state":{"selected_profile":null,"current_game_id":0,"current_game":false,
		"server_mode":null,"live_duration":null,"effective_duration":null,"game_elapsed_seconds":null}}`)
	if err != nil {
		t.Fatal(err)
	}
	if s != (ServerStatus{}) {
		t.Fatalf("status = %+v, want nothing set", s)
	}
}

func TestStatusErrors(t *testing.T) {
	for name, body := range map[string]string{
		"not ok":            `{"ok":false,"error":"no"}`,
		"no state":          `{"ok":true,"server_mode":4}`,
		"database not read": `{"ok":true,"state":{"error":"database down"}}`,
	} {
		if _, err := statusFrom(t, body); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func statusFrom(t *testing.T, body string) (ServerStatus, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	return New(srv.URL).Status(context.Background())
}

func TestHealthNotOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":false}`))
	}))
	defer srv.Close()
	if err := New(srv.URL).Health(context.Background()); err == nil {
		t.Fatal("expected health error when ok=false")
	}
}
