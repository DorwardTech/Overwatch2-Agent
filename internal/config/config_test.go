package config

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

// Nexus support is gone. A venue still set to it must be told, in whatever
// case the word was typed, not quietly run as an O-Zone venue.
func TestLegacyModeIsRefused(t *testing.T) {
	for _, word := range []string{"legacy", "Legacy", " LEGACY "} {
		centralEnv(t)
		t.Setenv("AGENT_MODE", word)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "no longer supported") {
			t.Errorf("AGENT_MODE=%q: err = %v, want it refused as no longer supported", word, err)
		}
	}
}

// The setup page wrote AGENT_MODE=ozone into every O-Zone venue's file, and
// the old Nexus settings may still be there too. Neither stops the agent.
func TestAnExistingOzoneFileStillLoads(t *testing.T) {
	centralEnv(t)
	t.Setenv("AGENT_MODE", "ozone")
	t.Setenv("NEXUS_DSN", "u:p@tcp(h:3306)/ng_system")
	if _, err := Load(); err != nil {
		t.Fatalf("an O-Zone venue was rejected: %v", err)
	}
}

// The agent's own cache default stays off. Flipping it would turn the cache on
// for every venue in the fleet at the next upgrade, including the Linux ones
// that were never asked. The setup page defaults the checkbox on instead, which
// applies to a venue being configured and writes the choice explicitly — a
// different thing entirely.
func TestTheCacheDefaultsOffInTheAgent(t *testing.T) {
	t.Setenv("CENTRAL_API_URL", "https://ow2.example/api/agent/ingest")
	t.Setenv("AGENT_TOKEN", "OW2_1_abc")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheEnabled {
		t.Error("ENABLE_CACHE now defaults on — that changes every existing venue at upgrade")
	}
	if cfg.ProxyEnabled {
		t.Error("ENABLE_PROXY now defaults on")
	}
	if cfg.MsgBusEnabled {
		t.Error("ENABLE_MSG_BUS now defaults on")
	}
	if cfg.ScoreboardEnabled {
		t.Error("ENABLE_SCOREBOARD now defaults on — it takes a slot a venue's own screen may need")
	}
	if !cfg.BusEventsEnabled {
		t.Error("ENABLE_BUS_EVENTS defaults off; listening asks nothing of the game server")
	}
}

func centralEnv(t *testing.T) {
	t.Setenv("CENTRAL_API_URL", "https://ow2.example/api/agent/ingest")
	t.Setenv("AGENT_TOKEN", "OW2_1_abc")
}

// OZONE_WS_HOST=auto, in any case, turns discovery on and leaves no host to
// dial until one is chosen. An empty value still means this computer.
func TestAutoHostTurnsDiscoveryOn(t *testing.T) {
	for _, word := range []string{"auto", "AUTO", " Auto "} {
		centralEnv(t)
		t.Setenv("OZONE_WS_HOST", word)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("%q: %v", word, err)
		}
		if !cfg.OzoneDiscover || cfg.OzoneHost != "" {
			t.Errorf("%q: discover=%v host=%q, want discovery and no host", word, cfg.OzoneDiscover, cfg.OzoneHost)
		}
	}

	centralEnv(t)
	t.Setenv("OZONE_WS_HOST", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OzoneDiscover || cfg.OzoneHost != "127.0.0.1" {
		t.Fatalf("empty host: discover=%v host=%q, want 127.0.0.1", cfg.OzoneDiscover, cfg.OzoneHost)
	}
	if cfg.LIB.Port != 12106 || !cfg.LIBListener {
		t.Fatalf("LIB = %+v, listener %v; want port 12106 and the report-only listener on by default", cfg.LIB, cfg.LIBListener)
	}
}

func TestAutoModeReadsTheSelectors(t *testing.T) {
	centralEnv(t)
	t.Setenv("OZONE_WS_HOST", "auto")
	t.Setenv("OZONE_SID", "0068")
	t.Setenv("OZONE_ARENA", "1")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LIB.SID == nil || *cfg.LIB.SID != 68 || cfg.LIB.SIDRaw != "0068" || cfg.LIB.Arena == nil || *cfg.LIB.Arena != 1 {
		t.Fatalf("LIB = %+v", cfg.LIB)
	}
}

// In auto mode a malformed selector is an error: it would otherwise widen the
// choice to any server heard. With a fixed host the selectors mean nothing.
func TestBadSelectorsAreAnErrorOnlyInAutoMode(t *testing.T) {
	for key, value := range map[string]string{"OZONE_SID": "42a", "OZONE_ARENA": "256"} {
		centralEnv(t)
		t.Setenv(key, value)
		t.Setenv("OZONE_WS_HOST", "auto")
		if _, err := Load(); err == nil {
			t.Errorf("auto mode accepted %s=%s", key, value)
		}

		t.Setenv("OZONE_WS_HOST", "192.0.2.10")
		cfg, err := Load()
		if err != nil {
			t.Errorf("a fixed host was rejected over %s=%s: %v", key, value, err)
		}
		if cfg.LIB.SID != nil || cfg.LIB.Arena != nil {
			t.Errorf("a fixed host kept selectors: %+v", cfg.LIB)
		}
	}

	centralEnv(t)
	t.Setenv("OZONE_WS_HOST", "192.0.2.10")
	t.Setenv("OZONE_SID", "4242")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LIB.SID != nil || cfg.OzoneHost != "192.0.2.10" {
		t.Fatalf("fixed host: LIB = %+v, host %q", cfg.LIB, cfg.OzoneHost)
	}
}

func TestABadLIBPortIsAnError(t *testing.T) {
	centralEnv(t)
	t.Setenv("OZONE_LIB_PORT", "70000")
	if _, err := Load(); err == nil {
		t.Fatal("OZONE_LIB_PORT=70000 was accepted")
	}
}

// The print-server presence knobs: detection on by default after 3 failed
// dials with a 15-minute cap; 0 turns it off; the cap stays within a minute
// and an hour.
func TestPrintServerPresenceSettings(t *testing.T) {
	cases := []struct {
		name, after, recheck string
		wantAfter            int
		wantRecheck          time.Duration
	}{
		{"defaults", "", "", 3, 15 * time.Minute},
		{"off", "0", "", 0, 15 * time.Minute},
		{"negative is off", "-2", "", 0, 15 * time.Minute},
		{"set", "5", "1800", 5, 30 * time.Minute},
		{"cap below a minute", "3", "10", 3, time.Minute},
		{"cap above an hour", "3", "7200", 3, time.Hour},
		{"malformed cap", "3", "15m", 3, 15 * time.Minute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CENTRAL_API_URL", "https://ow2.example/api/agent/ingest")
			t.Setenv("AGENT_TOKEN", "OW2_1_abc")
			t.Setenv("PRINT_SERVER_ABSENT_AFTER", c.after)
			t.Setenv("PRINT_SERVER_RECHECK_MAX", c.recheck)

			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.PrintServerAbsentAfter != c.wantAfter {
				t.Errorf("PrintServerAbsentAfter = %d, want %d", cfg.PrintServerAbsentAfter, c.wantAfter)
			}
			if cfg.PrintServerRecheckMax != c.wantRecheck {
				t.Errorf("PrintServerRecheckMax = %s, want %s", cfg.PrintServerRecheckMax, c.wantRecheck)
			}
		})
	}
}

// An idle interval that, with the poll's timeout and the loss delay, lets more
// than 30 seconds pass between pushes when the game server stops answering is
// worth a warning: the Agent offline alert would fire for an agent that is up.
func TestAnIdleIntervalThatOutrunsAgentOfflineIsWarnedAbout(t *testing.T) {
	for _, tc := range []struct {
		idle string
		want string
	}{
		{"15", ""},
		{"20", "up to 32s can pass before the agent's first check-in"},
		{"30", "at/above the Agent offline alert's default of 30 seconds"},
	} {
		t.Setenv("CENTRAL_API_URL", "https://ow2.example/api/agent/ingest")
		t.Setenv("AGENT_TOKEN", "OW2_1_abc")
		t.Setenv("IDLE_POLL_INTERVAL", tc.idle)
		var out bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&out)
		_, err := Load()
		log.SetOutput(prev)
		if err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if tc.want == "" && strings.Contains(got, "IDLE_POLL_INTERVAL") {
			t.Errorf("IDLE_POLL_INTERVAL=%s: warned %q", tc.idle, got)
		}
		if tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("IDLE_POLL_INTERVAL=%s: log %q, want %q", tc.idle, got, tc.want)
		}
	}
}
