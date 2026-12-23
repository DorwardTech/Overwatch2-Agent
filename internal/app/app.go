// Package app wires the agent together: poll O-Zone, assemble a batch, deliver to
// central (buffering on failure), and expose health. Reconnects with backoff.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"overwatch/agent/internal/adminapi"
	"overwatch/agent/internal/buffer"
	"overwatch/agent/internal/busevents"
	"overwatch/agent/internal/cache"
	"overwatch/agent/internal/config"
	"overwatch/agent/internal/health"
	"overwatch/agent/internal/msgbus"
	"overwatch/agent/internal/ozone"
	"overwatch/agent/internal/ozonelib"
	"overwatch/agent/internal/packir"
	"overwatch/agent/internal/platform"
	"overwatch/agent/internal/proxy"
	"overwatch/agent/internal/push"
	"overwatch/agent/internal/results"
	"overwatch/agent/internal/scoreboard"
	"overwatch/agent/internal/store"
)

// Game-state machine values (primary idle-gating signal, fed by the Message Bus;
// reconciled with WS SERVERMODE as a backstop).
const (
	stateIdle      int32 = 0
	stateActive    int32 = 1
	stateFinishing int32 = 2
)

// errGameActive is returned when a print-server operation is refused because a
// game is (or became) active. It is not a fetch failure: the work is retried in
// the next safe window without burning a retry attempt.
var errGameActive = errors.New("game in progress: print server off-limits")

// errLinkStale is returned when a print-server operation is refused because the
// agent has no CURRENT reading of O-Zone's server state. Like errGameActive it
// defers rather than fails — the work is retried once the link is back — but it
// is a distinct error so an operator is never told "game in progress" when the
// truth is that the agent lost contact with O-Zone.
var errLinkStale = errors.New("O-Zone link stale: server state unknown")

// errPollUnsettled is returned when a print-server operation is refused because
// the last poll could not confirm that the server state it read was current:
// the poll failed, a frame that could have been the server state turned up
// beside the reply it took, a frame was lost unseen, or a game had started
// (the message bus said so, or a server state said a game was on) since the
// poll before it began (see collect). Like errLinkStale it means "not now";
// the next clean poll settles it. A game in progress is reported as
// errGameActive instead, so operators are told that.
var errPollUnsettled = errors.New("O-Zone server state unconfirmed: waiting for a clean poll after a failed or out-of-step poll or a game start")

// errFrameMismatch is returned when a results reply identifies itself as a
// different game than the one requested — the signature of a desynchronised
// connection. Caching or pushing such a reply would file one game's data under
// another game's number, so it is refused.
var errFrameMismatch = errors.New("results: reply is for a different game")

// errNotGameData is returned when a reply is well-formed and in sequence but
// isn't game data — O-Zone answers a game it no longer holds with
// {"error":"Game not found"}. Storing that as the verbatim payload would mark
// the game cached, serve the error blob to TORN in its place, and stop the
// agent ever fetching the real thing.
var errNotGameData = errors.New("results: reply is not game data")

// errNotGameList is a reply to "list" that is not a game list (a refusal).
var errNotGameList = errors.New("results: reply to the game list request is not a game list")

// errIdentityLost ends a poll that found the machine at our address has become
// a different game server (auto mode; see identityLost). The run is ending to
// choose again, so it is not a poll error to reconnect after.
var errIdentityLost = errors.New("O-Zone at our address is a different game server")

// monoEpoch anchors the agent's monotonic readings: time.Since(monoEpoch) is
// read from the monotonic clock, which a step of the wall clock (NTP
// correcting a drifted clock, an operator, a virtual machine resuming) does
// not move. See App.monoNow.
var monoEpoch = time.Now()

// unknownServerMode stands for "the server state could not be read as a mode".
// It is deliberately outside both printServerSafe and gameActive, so it neither
// opens the print-server gate nor claims a game is running.
const unknownServerMode = -1

// maxFailoverPushes bounds how many game payloads the failover backup may hold
// in memory at once. A bulk resync caches hundreds of games back to back, and
// each backup took its own full copy of the payload the moment it was queued —
// hundreds of copies live at once, in an agent limited to 128 MB, competing
// with the very telemetry buffer that exists to survive an outage. Goroutines
// are cheap; payloads are not, so the payload is now read from the store only
// once a slot is free. Four at a time keeps the backup useful without letting
// it become the reason the agent is killed.
const maxFailoverPushes = 4

// maxServerModeAge bounds how old a SERVERMODE reading may be and still be
// trusted to gate print-server access. Only the O-Zone WebSocket link writes it
// (collect, and observeFrame on that link's reader), so the reading only
// refreshes while the poll loop's connection is up; when
// that link drops, Run reconnects with a backoff capped at 30s and keeps trying
// for as long as the outage lasts. Without an age bound the last reading stands
// forever, and paths that do not depend on the poll loop — an operator pressing
// Resync, a Message Bus finish handler — would keep passing a gate that is
// really just an old memory of an idle server.
//
// Two minutes is comfortably above the worst honest gap between readings (a
// slow poll can spend ~10s on each of six WebSocket commands plus a ~15s push
// before the next idle tick) and far below any real outage.
const maxServerModeAge = 2 * time.Minute

// deliverRetryInterval is how often deliverLoop re-attempts a drain that it has
// no signal for.
//
// enqueue() signals on every batch, so in normal running this ticker only ever
// fires on an empty buffer and costs one Peek. It earns its place when central
// is unreachable AND polling has stopped — an O-Zone outage, say — where there
// is no enqueue left to nudge it and the buffer would otherwise sit untouched
// until the box came back. Short enough to recover promptly, long enough not to
// hammer a central that is already struggling.
const deliverRetryInterval = 3 * time.Second

// maxBatchFetchErrors bounds how many CONNECTION failures in a row a batch
// (backfill/resync or a cache refresh) will absorb before giving up: read
// errors and desyncs, each of which now costs a reconnect on top of its
// timeout. A print server failing that consistently will not serve the rest of
// the list either, and the batch holds the results lock while it tries — far
// better to release it and let the next run start fresh. A game the server
// simply refuses does NOT count: that is one bad game, not a bad server, and
// the rest of the list is still worth fetching.
const maxBatchFetchErrors = 3

// Per-game retry policy for results fetches. A game whose fetch keeps failing
// (e.g. the print server is stuck on it) backs off exponentially and is
// abandoned after maxFetchAttempts so it can't hammer the print server on every
// poll forever. Abandoned games are surfaced in the agent self-report and can
// still be recovered manually via a refetch_game command.
const (
	maxFetchAttempts = 10
	fetchBackoffBase = 30 * time.Second
	fetchBackoffMax  = 30 * time.Minute
)

// pendingGame tracks the retry state of one finished game awaiting fetch.
type pendingGame struct {
	attempts  int
	nextRetry time.Time // zero = due immediately
	notBefore time.Time // not fetched or cached before this (see App.notBefore)
	queued    uint64    // queue order (see App.queueSeq): the oldest go first when the queue is capped
}

// fetchBackoff returns the wait before retry number attempts+1.
func fetchBackoff(attempts int) time.Duration {
	d := fetchBackoffBase
	for i := 1; i < attempts && d < fetchBackoffMax; i++ {
		d *= 2
	}
	if d > fetchBackoffMax {
		return fetchBackoffMax
	}
	return d
}

type App struct {
	cfg          config.Config
	pusher       *push.Pusher
	buf          *buffer.Buffer
	health       *health.Health
	seq          atomic.Int64 // the last push_seq taken: collect and the heartbeat take them (see nextSeq)
	startedAt    time.Time
	lastGameNum  int
	lastBusGame  int          // game number from the most recent GAME_START bus event
	serverMode   atomic.Int32 // latest O-Zone SERVERMODE
	serverModeAt atomic.Int64 // monoNow in nanoseconds when serverMode was last read: monotonic, not wall-clock (0 = never)
	// serverModeWall is the wall-clock time (unix nanos) of the same reading.
	// The gate trusts a reading only while both clocks call it current: Linux's
	// monotonic clock stops while the host is suspended, and only the wall
	// clock sees that time pass (see serverModeFresh). 0 = no wall time kept.
	serverModeWall atomic.Int64
	gameState      atomic.Int32 // idle/active/finishing (Message Bus driven)
	// pollUnsettled is set when the last poll failed, could not be sure the
	// server state it took was its own, or followed a sign that a game had
	// started (see collect): its reading may not be current, so it may not
	// clear an active game or open the print-server gate.
	pollUnsettled atomic.Bool
	// finishPending is set when a finished game's follow-up work (the fetches
	// it queued and a cache refresh) found the print server off-limits; the
	// next poll that finds it open runs that work (see finishWork).
	finishPending atomic.Bool
	// stateMu orders a poll's verdict against signs that a game has started,
	// and guards startSignals, the count of those signs (a GAME_START from the
	// bus, or a server state saying a game is on, seen as it arrived; see
	// observeFrame), and prevStarts, that count when the last completed poll
	// began. A poll with a sign since the poll before it began may not clear a
	// game on an idle reading (see collect).
	stateMu         sync.Mutex
	startSignals    int64
	prevStarts      int64
	fetchedGames    map[int]bool
	pendingFetch    map[int]*pendingGame // finished games awaiting a safe (non-game) window
	givenUpFetch    map[int]bool         // games abandoned after maxFetchAttempts
	queueSeq        uint64               // counts queueFetch additions (pendingGame.queued)
	finishHold      map[int]time.Time    // bus-finished games held until GAME_FINISH_DELAY is over, queued or not
	mu              sync.Mutex           // guards fetchedGames + pendingFetch + givenUpFetch + queueSeq + finishHold + lastBusGame
	resultsMu       sync.Mutex           // serialises O-Zone results-API access
	cmdBusy         atomic.Bool          // single-flight for command processing
	findRequests    chan findRequest     // find_pack requests for the poll loop, which owns the game server link (see findpack.go)
	findBusy        atomic.Bool          // single-flight for find_pack requests, apart from cmdBusy: a long backfill must not hold them up
	lit             map[int]*litPack     // packs this agent lit up, to put out again; the poll loop's own
	deferLogged     map[int]string       // the reason each command was last logged deferred with (logDeferred)
	collectBusy     atomic.Bool          // single-flight for a "collect from central" run
	fetchBusy       atomic.Bool          // single-flight for a pending-results drain
	printServerBusy atomic.Int32         // depth of in-progress print-server work (see nextPollInterval)
	failoverSem     chan struct{}        // bounds concurrent failover payload copies
	stopRun         context.CancelFunc   // set by Run; requestShutdown cancels it (graceful reboot)
	deliverSignal   chan struct{}        // nudges deliverLoop that the buffer has work
	lastPushAt      atomic.Int64         // unix nanos of the last ENQUEUED telemetry batch
	lastPushMode    atomic.Int32         // SERVERMODE carried by that batch (see pushDue)

	// ozoneHost is this process's game server address: set once, from the
	// configuration or, in auto mode, from the announcement chosen before
	// the first dial, and never changed (see setOzoneHost, discovery.go).
	ozoneHost atomic.Pointer[string]
	lib       *ozonelib.Service  // LAN announcement listener (nil if off)
	pin       ozonelib.Candidate // the server auto mode chose (Run goroutine only)
	pinnedAt  time.Time          // when it was chosen (Run goroutine only)
	// restartReason is why discovery ended the run (Run goroutine only; tests
	// read it after Run returns).
	restartReason string
	// Discovery timings, fields so tests can shorten them.
	libWindow   time.Duration // listen this long before choosing
	followAfter time.Duration // our address silent this long before following a move
	lossDelay   time.Duration // a lost link stays down this long before its first heartbeat
	probe       func(ctx context.Context, host, port string, timeout time.Duration) (int, error)
	// mono replaces the monotonic clock (tests only; see monoNow).
	mono func() time.Duration
	// wall replaces the wall clock for serverModeWall (tests only).
	wall func() time.Time

	// frames tallies the frames the O-Zone connection discarded, across
	// reconnects, for the log and the self-report (see frames.go).
	frames frameTally

	// site is the game server's system type, from GETSITEINFO (see
	// siteinfo.go). Each connection starts it afresh.
	site siteInfo
	// ps tracks whether the print server answers (see printserver.go).
	ps printServerPresence
	// ozLink tracks whether the game server's WebSocket API answers (see
	// ozonelink.go).
	ozLink ozoneLink
	// dialResults dials the print server: results.Dial, replaced in tests.
	dialResults func(host, port string, timeout time.Duration) (*results.Client, error)
	// link is the one connection to the print server (see printlink.go and
	// psLink, which makes it for an App built without New).
	link     *printLink
	linkOnce sync.Once
	// pushedMu handles one game sent unasked at a time (see takePushedGame).
	pushedMu sync.Mutex

	store  *store.Store        // local verbatim game cache (nil if disabled/unavailable)
	cache  *cache.Cache        // O-Zone-shaped view over the store
	bus    *msgbus.Client      // External Message Bus consumer
	events *busevents.Recorder // what the bus announces (nil if disabled)
	proxy  *proxy.Server       // transparent print-server proxy (TORN connects here)
	packir *packir.Server      // LAN pack-IR bench listener + forwarder (nil if disabled)

	// board follows the live scoreboard during games (nil if disabled).
	board *scoreboard.Client
	// boardTaken is the time of the scoreboard in the latest poll's payload, and
	// boardPushed of the last one handed to delivery, so each goes to central
	// once (poll goroutine only).
	boardTaken, boardPushed time.Time
}

func New(cfg config.Config) *App {
	a := &App{
		cfg:          cfg,
		pusher:       push.New(cfg.CentralURL, cfg.Token),
		buf:          buffer.New(cfg.BufferMax),
		health:       health.New(),
		startedAt:    time.Now(),
		fetchedGames: map[int]bool{},
		pendingFetch: map[int]*pendingGame{},
		givenUpFetch: map[int]bool{},
		failoverSem:  make(chan struct{}, maxFailoverPushes),
		findRequests: make(chan findRequest),
		lit:          map[int]*litPack{},
		// Depth 1 is deliberate: the signal means "there is work", not "there
		// are N items". A send that finds the slot full has nothing to add,
		// because the receiver has not run yet and will see the new entry when
		// it does. That is what lets enqueue() be non-blocking.
		deliverSignal: make(chan struct{}, 1),
		// Two broadcast periods and a margin: every server on the LAN is
		// heard at least twice before one is chosen.
		libWindow:   11 * time.Second,
		followAfter: 60 * time.Second,
		lossDelay:   2 * time.Second,
		probe:       ozone.Probe,
		dialResults: results.Dial,
	}
	// Seed push_seq from the clock so idempotency keys never repeat across
	// restarts (pushes are >1s apart, so seconds always outrun the counter).
	a.seq.Store(time.Now().Unix())
	a.psLink()
	if !cfg.OzoneDiscover {
		a.setOzoneHost(cfg.OzoneHost)
	}
	// No heartbeat for the start grace unless an attempt fails (or discovery
	// stalls) first: a normal first connection is not an outage.
	a.ozLink.start(cfg.OzoneDiscover, a.startGrace(), a.startedAt)
	// The announcement listener: always in auto mode, and by default with a
	// fixed host too, where it only reports what it hears.
	if cfg.OzoneDiscover || cfg.LIBListener {
		a.lib = ozonelib.New(ozonelib.Config{
			Port:      cfg.LIB.Port,
			Auto:      cfg.OzoneDiscover,
			Selector:  ozonelib.Selector{SID: cfg.LIB.SID, SIDRaw: cfg.LIB.SIDRaw, Arena: cfg.LIB.Arena},
			FixedHost: cfg.OzoneHost,
		})
		if cfg.OzoneDiscover {
			a.health.SetReason(a.lib.NotReadyReason)
		}
	}

	// A volume mounted where the image keeps its state, that the agent cannot
	// write to: say so, since the cache and the spill files then fall back to
	// places a redeploy wipes (platform.StateDir).
	if p := platform.StateDirProblem(); p != "" {
		log.Printf("[agent] %s", p)
	}

	// Restore telemetry spilled by the previous process (outage + restart).
	if cfg.BufferFile != "" {
		if n, err := a.buf.Load(cfg.BufferFile); err != nil {
			log.Printf("[agent] buffer: restore failed: %v", err)
		} else if n > 0 {
			log.Printf("[agent] buffer: restored %d unsent batch(es) from %s", n, cfg.BufferFile)
		}
	}

	// Optional LAN pack-IR bench listener (independent of O-Zone). Created here
	// (not in Run) so Overview can read it without a data race.
	if cfg.PackIRAddr != "" {
		a.packir = packir.New(cfg.PackIRAddr, cfg.Version, a.pusher, cfg.BufferMax, cfg.PackIRBufferFile)
	}

	if cfg.CacheEnabled {
		if s, err := store.Open(cfg.CacheDir); err != nil {
			log.Printf("[agent] cache disabled: %v", err)
		} else {
			a.store = s
			a.cache = cache.New(s)
			log.Printf("[agent] cache ready at %s (%d games)", cfg.CacheDir, s.Count())
		}
	}
	if cfg.BusEventsEnabled {
		a.events = busevents.New(a.pusher, cfg.Version, cfg.BusEventsFile)
	}
	if cfg.MsgBusEnabled || a.events != nil {
		// In auto mode the address is set, and the bus started, once chosen.
		a.bus = msgbus.New(a.ozoneAddr(), cfg.OzoneMsgBusPort, a.onBusEvent)
	}
	if cfg.ScoreboardEnabled {
		a.board = scoreboard.New(scoreboard.Config{
			Port: cfg.OzoneScoreboardPort,
			Slot: cfg.ScoreboardSlot,
			Host: a.ozoneAddr,
			// A reading that has gone stale says nothing about now, and a slot
			// must not stay taken on the strength of one.
			Wanted: func() bool { return a.inGame() && a.serverModeFresh() },
		})
	}
	// With results, the cache and the message bus all off nothing dials the
	// print server on its own; an operator's command still may, and that
	// says nothing about the venue, so the state stays "disabled".
	a.ps.configure(cfg.PrintServerAbsentAfter, cfg.PrintServerRecheckMax,
		!cfg.ResultsEnabled && a.store == nil && !cfg.MsgBusEnabled, time.Now())
	return a
}

// Cache exposes the O-Zone-shaped cache view for the proxy/admin API (may be nil).
func (a *App) Cache() *cache.Cache { return a.cache }

// --- adminapi.Backend implementation ---------------------------------------

// Games returns cached game metadata (nil if the cache is disabled).
func (a *App) Games() []store.GameMeta {
	if a.store == nil {
		return nil
	}
	return a.store.AllMeta()
}

// GameRaw returns the verbatim "all" payload for a game.
func (a *App) GameRaw(gameNumber int) ([]byte, bool) {
	if a.cache == nil {
		return nil, false
	}
	return a.cache.GameRaw(gameNumber)
}

// Overview summarises cache + game-state for the admin API.
func (a *App) Overview() map[string]any {
	games := 0
	if a.store != nil {
		games = a.store.Count()
	}
	pending, givenUp := a.resultsBacklog()
	overview := map[string]any{
		"games":             games,
		"state":             stateName(a.gameState.Load()),
		"server_mode":       int(a.serverMode.Load()),
		"msg_bus_connected": a.bus != nil && a.bus.Connected(),
		"version":           a.cfg.Version,
		"uptime_seconds":    int(time.Since(a.startedAt).Seconds()),
		"results_pending":   pending,
		"results_given_up":  givenUp,
		"buffered":          a.buf.Len(),
	}
	if a.proxy != nil {
		overview["proxy_connections"] = a.proxy.Connections()
		overview["proxy_served"] = a.proxy.Served()
		// Non-zero means something on the venue LAN opened more connections
		// than the listener will hold — worth an operator's attention.
		overview["proxy_refused"] = a.proxy.Refused()
	}
	if a.events != nil {
		overview["bus_events"] = a.events.Status()
	}
	if a.packir != nil {
		overview["pack_ir"] = a.packir.Status()
	}
	if a.lib != nil {
		overview["lib"] = a.lib.Status()
	}
	// The game server's address: the configured one, or in auto mode the one
	// chosen ("" until then).
	overview["ozone_host"] = a.ozoneAddr()
	// Frames discarded from the game server since the agent started.
	overview["frames"] = a.frames.report()
	// Whether the print server answers (same block as the self-report's).
	overview["print_server"] = a.printServerReport()
	// Whether the game server answers (same block as the self-report's).
	overview["ozone_link"] = a.ozLink.report()
	return overview
}

// Scoreboard is the latest live scoreboard and how its connection stands, for
// the admin API. scoreboard is null until a game has been seen.
func (a *App) Scoreboard() map[string]any {
	out := map[string]any{"enabled": a.board != nil, "status": nil, "scoreboard": nil}
	if a.board != nil {
		out["status"] = a.board.Status()
		if b, ok := a.board.Latest(); ok {
			out["scoreboard"] = b
		}
	}
	return out
}

// BusEvents returns kept message bus events for the admin API.
func (a *App) BusEvents(since int64, limit int) (busevents.Page, bool) {
	if a.events == nil {
		return busevents.Page{}, false
	}
	return a.events.Since(since, limit), true
}

// Resync triggers an idle-gated cache refresh in the background. It is an
// operator's request, so it dials even a print server treated as absent (once,
// still only between games): a success brings it back.
func (a *App) Resync() {
	go func() {
		if err := a.refreshCache(true); err != nil && !deferrable(err) {
			log.Printf("[agent] cache: resync failed: %v", err)
		}
	}()
}

// Purge drops every cached game.
func (a *App) Purge() (int, error) {
	if a.store == nil {
		return 0, nil
	}
	return a.store.PurgeAll()
}

func stateName(s int32) string {
	switch s {
	case stateActive:
		return "active"
	case stateFinishing:
		return "finishing"
	default:
		return "idle"
	}
}

func (a *App) Run(ctx context.Context) {
	// Wrap the signal context so a reboot_agent command can also stop the run
	// gracefully (deferred closers run, the buffer spills to disk).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.stopRun = cancel

	if a.cfg.BufferFile != "" {
		defer a.saveBuffer()
	}
	// The game server sees the print-server connection close as the agent
	// stops, not when the connection times out.
	defer a.psLink().close()

	go a.health.Serve(a.cfg.HealthAddr)

	// With a fixed host the listener only reports; a port it cannot bind is
	// logged and changes nothing.
	if a.lib != nil && !a.cfg.OzoneDiscover {
		if err := a.lib.Start(ctx); err != nil {
			log.Printf("[agent] LIB: not listening for the game server's announcement on UDP %d: %v (reporting only; nothing else changes)%s", a.lib.Port(), err, because(a.lib.Port(), err))
		}
	}
	// In auto mode the bus starts once the address is chosen (awaitOzone).
	if a.bus != nil && !a.cfg.OzoneDiscover {
		go a.bus.Run(ctx)
	}
	if a.events != nil {
		defer a.events.Save()
		go a.events.Run(ctx)
	}
	if a.store != nil {
		go a.pruneLoop(ctx)
		// Cold start with an empty cache: restore from central's failover store.
		if a.cfg.FailoverEnabled && a.store.Count() == 0 {
			go a.restoreFromCentral(ctx)
		}
	}

	// The proxy serves TORN from the cache; never expose it beyond the venue LAN.
	if a.cfg.ProxyEnabled && a.cache != nil {
		p := proxy.New(a.cache, a.cfg.ProxyListenAddr)
		if err := p.Start(); err != nil {
			log.Printf("[agent] print-server proxy failed to start: %v", err)
		} else {
			a.proxy = p
			defer p.Close()
		}
	}
	// Token-protected admin/control API (only if both address and token are set).
	if a.cfg.AdminAddr != "" && a.cfg.AdminToken != "" {
		var links adminapi.Links
		if base := strings.TrimRight(a.cfg.PublicDocsBase, "/"); base != "" {
			links = adminapi.Links{Changelog: base + "/agent/changelog", APIDocs: base + "/agent/api"}
		}
		admin := adminapi.New(a, a.cfg.AdminAddr, a.cfg.AdminToken, links)
		_ = admin.Start()
		defer admin.Close()
	} else if a.cfg.AdminAddr != "" {
		log.Print("[agent] admin API not started: ADMIN_API_TOKEN is required")
	}

	// LAN pack-IR bench listener: forwards emitter-strength readings to central,
	// buffering on outage. Runs regardless of whether O-Zone connects.
	if a.packir != nil {
		_ = a.packir.Start(ctx)
		defer a.packir.Close()
	}

	// Started before the dial loop and outliving every reconnect: telemetry
	// already buffered still deserves delivering while O-Zone is unreachable.
	go a.deliverLoop(ctx)
	// And while it is unreachable (or not yet found), central still hears
	// from the agent, and why (see ozonelink.go).
	go a.heartbeatLoop(ctx)

	// Stopping waits for the scoreboard slot to be given back (a few seconds at
	// most): one left taken could keep a venue's own screen off.
	if a.board != nil {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			a.board.Run(ctx)
		}()
		defer func() {
			cancel()
			<-stopped
		}()
	}

	if a.cfg.OzoneDiscover && !a.awaitOzone(ctx) {
		return
	}

	backoff := time.Second
	for ctx.Err() == nil {
		if a.maybeFollow(ctx) {
			return
		}
		host := a.ozoneAddr()
		client, err := ozone.Dial(host, a.cfg.OzonePort)
		if err != nil {
			a.ozLink.failed(err, time.Now())
			log.Printf("[agent] O-Zone connect failed: %v (retry in %s)", err, backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		log.Printf("[agent] connected to O-Zone ws://%s:%s", host, a.cfg.OzonePort)
		backoff = time.Second
		a.pollLoop(ctx, client)
		client.Close()
	}
}

func (a *App) pollLoop(ctx context.Context, client *ozone.Client) {
	// Cadence is dynamic: poll fast while a game is active, slow when the server
	// is idle. The timer is reset after each poll based on the latest mode.
	timer := time.NewTimer(0)
	defer timer.Stop()

	// This connection's discard counters start at zero. collect samples them
	// on every poll; this samples them once more as the connection ends, so
	// what was counted after the last poll, or in a poll that failed, is kept.
	a.frames.connected()
	defer func() { a.frames.sample(frameCountsOf(client)) }()
	// The address may answer for another game server after a reconnect.
	a.site = siteInfo{}

	var lastSlow time.Time
	poll := func() bool {
		slow := time.Since(lastSlow) >= a.cfg.SlowPollInterval
		payload, key, err := a.collect(client, slow)
		if errors.Is(err, errIdentityLost) {
			return false // logged; the run is ending to choose again
		}
		if err != nil {
			a.ozLink.failed(err, time.Now())
			log.Printf("[agent] poll error: %v (reconnecting)", err)
			return false
		}
		if slow {
			lastSlow = time.Now()
			// Discarded frames: an explanation once, then at most a summary
			// an hour and a warning every five minutes (see frameTally.lines).
			// Another program using the game server makes some on every poll.
			for _, line := range a.frames.lines(time.Now(), frameSummaryEvery) {
				log.Print(line)
			}
			if a.cfg.CommandsEnabled {
				go a.processCommands()
			}
			if a.store != nil {
				go func() { _ = a.refreshCache(false) }()
			}
		}
		a.health.MarkPoll()
		if a.pushDue(time.Now(), slow) {
			a.enqueue(key, payload)
			a.boardPushed = a.boardTaken
		}
		if err := a.putOut(client, time.Now(), false); err != nil {
			a.ozLink.failed(err, time.Now())
			log.Printf("[agent] find pack: %v (reconnecting)", err)
			return false
		}
		return true
	}

	finds := time.NewTicker(findCheckInGame)
	defer finds.Stop()
	var lastFind time.Time

	for {
		select {
		case <-ctx.Done():
			// Nothing would put them out once the agent has gone.
			_ = a.putOut(client, time.Now(), true)
			return
		case <-finds.C:
			if a.cfg.CommandsEnabled && (a.inGame() || time.Since(lastFind) >= findCheckIdle) {
				lastFind = time.Now()
				go a.processFinds()
			}
		case <-timer.C:
			if !poll() {
				return
			}
			timer.Reset(a.nextPollInterval())
		case req := <-a.findRequests:
			result, err := a.lightPack(client, req)
			req.done <- result
			if err != nil {
				a.ozLink.failed(err, time.Now())
				log.Printf("[agent] find pack: %v (reconnecting)", err)
				return
			}
			// Tell central at once what the pack looks like now: the next
			// poll's push is sent whatever the telemetry interval says.
			a.lastPushAt.Store(0)
			timer.Reset(0)
		}
	}
}

// nextPollInterval picks the cadence for the next poll.
//
// Fast while a game is active, idle rate otherwise. The idle rate is kept short
// enough to stay inside central's agent-offline window, so the agent never flaps
// "offline" between idle pushes.
//
// Fast ALSO while print-server work is in progress, and that one is a safety
// property rather than a nicety. collect() is the only thing that ever discovers
// a game has started, so the idle gate every print-server operation re-checks
// can be no more current than the last poll. Between polls the agent is blind: a
// game starting just after an idle reading stays invisible for up to
// IdlePollInterval, and a results drain or a backfill would keep opening NEW
// fetches straight through that gap. Polling at the in-game rate while the agent
// is touching the print server shrinks that blind spot from the idle interval to
// the active one. It cannot reach zero — an operation already in flight still
// runs to its timeout, which is the separately parked mid-flight abort — but it
// bounds how long after play begins a new one can start.
func (a *App) nextPollInterval() time.Duration {
	if a.inGame() {
		return a.cfg.PollInterval
	}
	// An unsettled poll that read idle holds the print server off until a
	// clean one follows; that one should come at the fast rate, not the idle
	// one. After every game the first idle poll is unsettled (a game start
	// holds for two polls), and a finished game's fetches wait on the poll
	// after it. A reading that is not idle (O-Zone starting up or shutting
	// down) cannot be settled by polling sooner.
	if a.pollUnsettled.Load() && printServerSafe(int(a.serverMode.Load())) {
		return a.cfg.PollInterval
	}
	if a.printServerBusy.Load() > 0 {
		return a.cfg.PollInterval
	}
	return a.cfg.IdlePollInterval
}

// inGame reports whether play is under way, by either signal.
func (a *App) inGame() bool {
	return gameActive(int(a.serverMode.Load())) || a.gameState.Load() == stateActive
}

// telemetryInterval is how often a SAMPLE should be recorded — which is not the
// same question as how often to POLL.
//
// nextPollInterval deliberately runs at the fast rate whenever print-server
// work is in flight, because collect() is the only thing that ever discovers a
// game has started and that gate must stay current. That is a safety property
// and it stays. But it used to drag telemetry along with it: at an idle venue,
// one cache refresh per minute was enough to make a nominal 15s idle cadence
// average about 7.9s, because every one of those safety polls also wrote a row.
//
// Separating the two means the agent can watch closely while recording at the
// rate the venue actually asked for.
func (a *App) telemetryInterval() time.Duration {
	if a.inGame() {
		return a.cfg.PollInterval
	}
	return a.cfg.IdlePollInterval
}

// pushDue reports whether this poll's payload should be recorded, and claims
// the slot when it should.
//
// A SLOW poll always goes: it is the only payload carrying team info, the game
// list, licences and the agent's own self-report, and dropping one would blind
// central's agent-health view for a minute at a time. pollLoop is the only
// caller, so the read-then-store needs no lock of its own.
//
// A CHANGE OF SERVER MODE always goes too, and without it the throttle eats the
// most important sample there is. The end of a game is the moment the interval
// widens — inGame() goes false, so telemetryInterval() jumps from the in-game
// rate to the idle one — and the poll that DISCOVERS the game has ended is
// therefore measured against the new, wider interval. A venue running 1s in
// game and 30s idle would have that first post-game sample rejected for being
// 1s after the last one, leaving central showing a game still in progress for
// up to another 30 seconds. Nothing else would carry it: a mode change does not
// enqueue anything of its own, and deliverLoop only drains what enqueue
// accepted.
//
// The throttle is meant to skip samples that say the same thing as the last
// one. A sample that reports a different mode is the opposite of that.
func (a *App) pushDue(now time.Time, slow bool) bool {
	mode := a.serverMode.Load()

	if !slow && mode == a.lastPushMode.Load() {
		if last := a.lastPushAt.Load(); last != 0 && now.Sub(time.Unix(0, last)) < a.telemetryInterval() {
			return false
		}
	}
	a.lastPushAt.Store(now.UnixNano())
	a.lastPushMode.Store(mode)

	return true
}

// collect polls O-Zone and assembles a push payload.
func (a *App) collect(client *ozone.Client, slow bool) ([]byte, string, error) {
	// Every frame is looked at as it arrives, not only those this poll's
	// calls take (see observeFrame).
	client.Observe(a.observeFrame)
	// What came in before this poll asked says nothing about it.
	client.Flush()
	a.stateMu.Lock()
	starts := a.startSignals
	a.stateMu.Unlock()

	// The gate keeps the last poll's verdict while this one runs, so a clean
	// poll does not close it under work already passed through it. A poll that
	// fails part-way closes it; a call fails within replyTimeout.
	server, err := client.Command("GETSERVERSTATE")
	if err != nil {
		a.pollUnsettled.Store(true)
		return nil, "", err
	}
	// In auto mode, the machine at our address may have become a different
	// game server. That is checked on every poll, here, before its reading
	// is used or anything starts on the strength of it: finish work, results
	// drains, commands, cache refreshes and the push all come after. A poll
	// that finds it is dropped, starts nothing, closes the gate on work
	// already running, and ends the run to choose again (see identityLost).
	// With a fixed host this is false at once.
	if a.identityLost() {
		return nil, "", errIdentityLost
	}
	mode := toInt(server["SERVERMODE"])
	// A reading that closes the gate needs no confirming: act on it now, so a
	// slow or failed GETACTIVEPACKS cannot leave the gate open behind it.
	if !printServerSafe(mode) {
		a.noteServerMode(mode)
		a.reconcileState(mode)
	}
	// Frames kept so far came before this poll's request or answer other
	// commands. Those lost unseen still count: one may have been the reply.
	client.DropDiscarded()

	packs, err := client.Command("GETACTIVEPACKS")
	if err != nil {
		a.pollUnsettled.Store(true)
		return nil, "", err
	}
	// Both replies are in: the link works. Recorded here, not after collect
	// returns, so this poll's own self-report already says so, and so a
	// heartbeat that found the link down is queued before this push (see
	// ozoneLink.whileDown).
	a.ozLink.ok(time.Now())

	// Only now, with both replies in, may a reading open the gate or clear a
	// game. A frame dropped meanwhile that could be the server state (one
	// echoing GETSERVERSTATE, or one with no echo but a SERVERMODE) means the
	// reply taken may not be this poll's: the real one may be that frame. If
	// one of them reads otherwise than idle, it wins and the poll stays
	// unsettled; if they all read idle, the verdict is the same whichever was
	// this poll's, and the poll settles. Frames echoing another command are
	// other clients' traffic or leftovers, and cannot be the server state.
	//
	// GETACTIVEPACKS's own reply is judged with them. A reply without an echo
	// is accepted by any command, so the real server state, sent with none,
	// could be the frame GETACTIVEPACKS took. A frame dropped unseen (lost)
	// could have been anything, so the poll does not settle.
	extras, lost := client.TakeDiscarded()
	if lost != 0 {
		a.frames.lostPoll()
	}
	settled := lost == 0 && printServerSafe(mode)
	for _, f := range append(extras, packs) {
		if !mayBeServerState(f) {
			continue
		}
		m := toInt(f["SERVERMODE"])
		if !printServerSafe(m) {
			settled = false
			if !gameActive(mode) {
				mode = m
			}
		}
	}
	// A sign that a game has started (a GAME_START from the bus, or a server
	// state saying a game is on, seen as it arrived) since the previous poll
	// began means this poll's idle reading may predate the start: it may not
	// clear the game. Since the previous poll, not this one: the frame this
	// poll took can be another client's reading from before the start, and
	// that client's packs reply can end this poll ahead of its own server
	// state, which then turns up only after the verdict. Held under stateMu, so
	// a sign is either seen here or lands after the reconcile below.
	a.stateMu.Lock()
	if a.startSignals != a.prevStarts {
		settled = false
	}
	a.prevStarts = starts
	a.pollUnsettled.Store(!settled)
	a.noteServerMode(mode)
	a.reconcileState(mode)
	a.stateMu.Unlock()
	// With the gate open: a finished game's follow-up work that found the
	// print server off-limits runs now, off this goroutine; and the
	// print-server connection is opened if it is not, and owed
	// acknowledgements sent (see printLink.maintain).
	if a.printServerGate() == nil {
		if a.finishPending.Load() {
			go a.finishWork()
		}
		go a.psLink().maintain()
	}
	if a.cfg.ResultsEnabled {
		a.checkGameResults(server)
	}

	seq := a.nextSeq()
	payload := map[string]any{
		"push_seq":     seq,
		"client_ts":    time.Now().UTC().Format(time.RFC3339),
		"server_state": server,
		"packs":        packs["PACKS"],
	}

	if a.board != nil {
		if b, ok := a.board.Latest(); ok && !b.CapturedAt.Equal(a.boardPushed) {
			payload["scoreboard"] = b
			a.boardTaken = b.CapturedAt
		}
	}

	if slow {
		// The first of these to fail ends the round. Each waits up to
		// replyTimeout, and all the while nothing reads the server state, so
		// the gate stands on this poll's verdict: one unanswered command must
		// not leave it there for three timeouts.
		roundOK := true
		for _, cmd := range []string{"GETTEAMINFO", "GETGAMELIST", "GETFEATURELICINFO"} {
			r, err := client.Command(cmd)
			if err != nil {
				roundOK = false
				break
			}
			switch cmd {
			case "GETTEAMINFO":
				payload["team_info"] = teamList(r)
			case "GETGAMELIST":
				payload["game_list"] = gameList(r)
			default:
				// Forward the full feature-licence response (feature flags +
				// TIMEDLICS), so the Agent Log shows everything and central
				// can extract the timed licences for expiry tracking.
				payload["licence_info"] = r
			}
		}
		// What system the game server is (SYSFLAG in GETSITEINFO), asked once
		// a connection and then hourly, and only on a settled poll between
		// games: a core that does not know the command may answer nothing, and
		// its reply timeout must never hold up the poll while packs are
		// playing. Only after the round above went through, as it ends on
		// the first failure. Every slow push repeats the last reading.
		if roundOK && settled && a.site.due(time.Now()) {
			r, _ := client.Command("GETSITEINFO")
			a.site.note(r, time.Now())
		}
		if info := a.site.report(); info != nil {
			payload["site_info"] = info
		}
	}

	// On every poll, after its last call, so the self-report below includes
	// what this poll discarded.
	a.frames.sample(frameCountsOf(client))

	if slow {
		payload["agent"] = a.selfReport()
	}

	data, err := json.Marshal(payload)
	return data, strconv.FormatInt(seq, 10), err
}

// nextSeq takes the next push_seq.
func (a *App) nextSeq() int64 { return a.seq.Add(1) }

// selfReport is the agent's self-report: version and health, so central can
// surface it. Every slow poll's push carries it, and so does every heartbeat
// (see sendHeartbeat).
func (a *App) selfReport() map[string]any {
	return a.selfReportWith(a.ozLink.report())
}

// selfReportWith is selfReport with the ozone_link block given: the heartbeat
// builds it while holding the link's tracker (see ozoneLink.whileDown).
func (a *App) selfReportWith(link map[string]any) map[string]any {
	pending, givenUp := a.resultsBacklog()
	r := map[string]any{
		"version":          a.cfg.Version,
		"buffered":         a.buf.Len(),
		"uptime_seconds":   int(time.Since(a.startedAt).Seconds()),
		"poll_interval":    int(a.cfg.PollInterval.Seconds()),
		"results":          a.cfg.ResultsEnabled,
		"commands":         a.cfg.CommandsEnabled,
		"results_pending":  pending,
		"results_given_up": givenUp,
		"frames":           a.frames.report(),
		"print_server":     a.printServerReport(),
		"ozone_link":       link,
	}
	if a.lib != nil {
		r["lib"] = a.lib.Report()
	}
	if a.board != nil {
		r["scoreboard"] = a.board.Status()
	}
	return r
}

// enqueue hands a batch to the delivery goroutine and returns immediately.
//
// THIS IS THE WHOLE POINT OF THE SPLIT. pollLoop used to call deliver(), which
// blocks on an HTTPS round trip to central over the public internet, and only
// once it returned did the loop reset its timer — so the real sampling period
// was `interval + O-Zone round trips + central's latency`, never the interval
// alone. At a venue configured for a 1s in-game rate that produced ~2.4s, and
// no setting could fix it: the push was on the critical path.
//
// Now the poll loop's only obligation is to read O-Zone and hand the bytes
// over. Central being slow, or down, no longer stretches the sampling clock.
func (a *App) enqueue(key string, payload []byte) {
	a.buf.Push(key, payload)
	a.signalDelivery()
}

// logDeferred logs a command the print-server gate deferred, once per command
// and reason: central hands it out again on the next fetch, every minute for
// as long as the gate stays shut (all night, with the game server off). Only
// processCommands calls it, and cmdBusy keeps that to one at a time.
func (a *App) logDeferred(c push.Command, gate error) {
	reason := gate.Error()
	if a.deferLogged[c.ID] == reason {
		return
	}
	if a.deferLogged == nil || len(a.deferLogged) >= 256 {
		a.deferLogged = map[int]string{} // bounded: commands that never came back
	}
	a.deferLogged[c.ID] = reason
	log.Printf("[agent] commands: deferred %s #%d — %v (logged once until the reason changes)", c.Type, c.ID, gate)
}

// signalDelivery wakes deliverLoop for an entry just queued.
func (a *App) signalDelivery() {
	select {
	case a.deliverSignal <- struct{}{}:
	default: // already signalled and not yet serviced; the drain will see this entry
	}
}

// deliverLoop owns every push to central for the life of the process.
//
// It outlives an O-Zone reconnect on purpose: buffered telemetry is still worth
// delivering while the agent is failing to reach the box, and tying the drain
// to pollLoop would have stalled it exactly when the buffer matters most.
//
// The ticker is a backstop rather than the mechanism — enqueue signals on every
// batch — but it is what retries a failed push when polling has stopped, and a
// drain on an empty buffer costs one mutexed Peek.
func (a *App) deliverLoop(ctx context.Context) {
	tick := time.NewTicker(deliverRetryInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.deliverSignal:
		case <-tick.C:
		}
		a.drainBuffer()
	}
}

// deliver queues the batch then drains the buffer oldest-first, synchronously.
//
// Retained as the single-shot form the tests drive directly; the running agent
// goes through enqueue() + deliverLoop() instead.
func (a *App) deliver(key string, payload []byte) {
	a.buf.Push(key, payload)
	a.drainBuffer()
}

// drainBuffer pushes queued batches oldest-first until the queue empties or
// central stops accepting them.
func (a *App) drainBuffer() {
	for {
		entry, ok := a.buf.Peek()
		if !ok {
			return
		}
		err := a.pusher.Push(entry.Data, entry.Key)
		if err == nil {
			// PopSent, not PopFront: this drain runs on deliverLoop's
			// goroutine while pollLoop keeps enqueuing, so the bounded queue
			// can evict THIS entry during the round trip above. Popping the
			// head unconditionally would then discard whatever replaced it,
			// which has not been sent. A false return means capacity already
			// removed it, so there is nothing to do but carry on.
			a.buf.PopSent(entry)
			// A heartbeat says the agent is up, not that telemetry is
			// reaching central, which is what /readyz means.
			if !isHeartbeat(entry.Key) {
				a.health.MarkPush()
			}
			continue
		}
		if push.Unsendable(err) {
			// The batch itself is what central objects to, so replaying it can
			// only fail the same way — and the queue is strictly FIFO, so
			// leaving it at the head holds back every NEWER batch behind it
			// until capacity finally evicts it, hours later. Drop it here and
			// keep the fresher telemetry flowing.
			log.Printf("[agent] push rejected permanently — dropping batch %s: %v (buffered=%d)",
				entry.Key, err, a.buf.Len())
			a.buf.PopSent(entry)
			continue
		}
		log.Printf("[agent] push failed: %v (buffered=%d)", err, a.buf.Len())
		return
	}
}

// checkGameResults watches live server state for a finished game. A finished
// game is queued, then fetched ONLY when the server is in a safe (non-game)
// mode — the O-Zone print server must never be hit during active play, as it
// degrades game performance. Back-to-back games therefore defer the previous
// game's fetch until the server next goes idle/finished.
//
// Only a game number moving forward says the previous game finished (agent
// 1.12.1). A step back is the game server dropping a game it never stored:
// a start-up game, say, numbered 3510 and discarded, so the number goes back
// to 3509. Taken as a finish, 3510 was asked for until the agent gave up on
// it, and the real game 3510 that followed was then never fetched. Numbers
// that start again from 1 step back too; a game that really finished is still
// seen by its finish modes (7, 18) or the message bus.
func (a *App) checkGameResults(server map[string]any) {
	gameNum := toInt(server["GAMENUM"])
	mode := toInt(server["SERVERMODE"])

	finished := 0
	switch {
	case (mode == 7 || mode == 18) && gameNum > 0: // GAME_FINISH / POST_GAME
		finished = gameNum
	case a.lastGameNum > 0 && gameNum > a.lastGameNum: // advanced to a new game
		finished = a.lastGameNum
	}
	if a.lastGameNum > 0 && gameNum > a.lastGameNum {
		// A number in use again is a new game, whatever happened to a game
		// that had it before (one discarded, then given up on).
		a.forgetAbandoned(gameNum)
	}
	if a.lastGameNum > 0 && gameNum > 0 && gameNum < a.lastGameNum {
		log.Printf("[agent] results: the game number went back from #%d to #%d; #%d is not taken as a finished game", a.lastGameNum, gameNum, a.lastGameNum)
	}
	if gameNum > 0 {
		a.lastGameNum = gameNum
	}
	// A game newly queued is a game that just ended: a print server treated
	// as absent that answered earlier is checked at once (see gameFinished).
	// Only newly: the server sits in mode 7 or 18 for poll after poll.
	if finished > 0 && !a.isFetched(finished) && a.queueFetch(finished) {
		a.ps.gameFinished(time.Now())
	}

	// Only ever touch the print server when it's safe to do so, and run the
	// drain OFF this goroutine. collect() is the only writer of an idle
	// serverMode (observeFrame records only readings that close the gate), so
	// blocking it inside a drain would freeze the very idle signal every fetch
	// re-checks: without the Message Bus, a game starting mid-drain would go
	// unnoticed and the next queued game would be pulled from the print server
	// during live play. Keeping the poll loop free also stops a slow drain from
	// stalling telemetry past central's offline window.
	if a.safeForPrintServer(mode) {
		go a.drainPendingFetches()
	}
}

// drainPendingFetches fetches every queued finished game that is due (its
// per-game backoff has elapsed). Called only from a safe (non-game) server mode,
// and never on the poll goroutine (see checkGameResults). Single-flighted, so
// repeated polls during a long drain can't pile up goroutines; a game queued
// after the run started is picked up by the next drain.
//
// It reports whether it left a due game untried for want of a safe moment (the
// gate, the results lock, or a drain already running), so a caller that must
// see the work done can try again later; see finishWork.
func (a *App) drainPendingFetches() (deferred bool) {
	if !a.fetchBusy.CompareAndSwap(false, true) {
		return true // a drain is already in progress
	}
	defer a.fetchBusy.Store(false)

	// Print-server work in progress: poll at the in-game rate so a game starting
	// mid-drain is seen within one fast tick instead of one idle tick. The
	// bracket covers the WHOLE drain, gaps between games included, because it is
	// exactly in one of those gaps that the next fetch is about to start.
	a.printServerBusy.Add(1)
	defer a.printServerBusy.Add(-1)

	now := time.Now()
	a.mu.Lock()
	pending := make([]int, 0, len(a.pendingFetch))
	for n, p := range a.pendingFetch {
		if now.Before(p.nextRetry) || now.Before(p.notBefore) {
			continue // backing off, or inside the finish delay; not due yet
		}
		pending = append(pending, n)
	}
	a.mu.Unlock()

	sort.Ints(pending) // oldest game first
	for _, n := range pending {
		if a.isFetched(n) {
			a.clearPending(n)
			continue
		}
		if a.fetchGameResults(n) {
			deferred = true
		}
	}
	return deferred
}

// fetchGameResults handles the automatic finish path. It refuses to run during
// active play, and yields (TryLock) if a command-driven sync is using the
// results API — retrying on a later poll. Genuine fetch failures back off
// per-game and give up after maxFetchAttempts. It reports whether it put the
// game off for want of a safe moment, without trying it.
func (a *App) fetchGameResults(gameNumber int) (deferred bool) {
	if a.printServerGate() != nil {
		return true // a game is active, or the link is stale; never touch it now
	}
	if !a.resultsMu.TryLock() {
		return true // a command is using the results API; retry next poll
	}
	defer a.resultsMu.Unlock()

	if err := a.pullGameResults(gameNumber, false); err != nil {
		if deferrable(err) {
			return true // not now; retry in the next safe window, no attempt burnt
		}
		if errors.Is(err, errPrintServerAbsent) {
			// The print server is not answering. The game stays queued with no
			// attempt burnt and no line logged, and is not put off either:
			// finish work retried on every poll would only find it absent
			// again. It is drained once the print server answers (see
			// onPrintServerBack).
			return false
		}
		a.noteFetchFailure(gameNumber, err)
		return false
	}
	a.markFetched(gameNumber)
	a.clearPending(gameNumber)
	log.Printf("[agent] results: game #%d synced to central", gameNumber)
	return false
}

// forgetAbandoned takes game n off the abandoned list, with any attempts
// counted against it: the game server has moved on to a game with that number,
// so the one given up on was not it.
func (a *App) forgetAbandoned(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.givenUpFetch[n] {
		delete(a.givenUpFetch, n)
		log.Printf("[agent] results: game #%d is being played again, so it is no longer abandoned", n)
	}
	if p := a.pendingFetch[n]; p != nil {
		p.attempts, p.nextRetry = 0, time.Time{}
	}
}

// noteFetchFailure records a failed results fetch: exponential per-game backoff,
// abandoning the game after maxFetchAttempts so a stuck print-server game can't
// be hammered on every poll forever (the #347 failure mode).
func (a *App) noteFetchFailure(n int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.pendingFetch[n]
	if p == nil {
		p = &pendingGame{}
		a.pendingFetch[n] = p
	}
	p.attempts++
	if p.attempts >= maxFetchAttempts {
		delete(a.pendingFetch, n)
		a.givenUpFetch[n] = true
		if len(a.givenUpFetch) > 100 {
			a.givenUpFetch = map[int]bool{n: true} // bound memory
		}
		log.Printf("[agent] results: game #%d abandoned after %d attempts: %v (recover with a refetch_game command)",
			n, p.attempts, err)
		return
	}
	wait := fetchBackoff(p.attempts)
	p.nextRetry = time.Now().Add(wait)
	log.Printf("[agent] results: game #%d failed (attempt %d/%d, next retry in %s): %v",
		n, p.attempts, maxFetchAttempts, wait, err)
}

// resultsBacklog reports the pending-fetch depth and the abandoned games, for
// the agent self-report and the admin API.
func (a *App) resultsBacklog() (pending int, givenUp []int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	givenUp = make([]int, 0, len(a.givenUpFetch))
	for n := range a.givenUpFetch {
		givenUp = append(givenUp, n)
	}
	sort.Ints(givenUp)
	return len(a.pendingFetch), givenUp
}

// pendingCount is the number of finished games waiting to be fetched.
func (a *App) pendingCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pendingFetch)
}

// onPrintServerBack resumes the work that waited while the print server was
// treated as absent: every queued game becomes due (its attempts kept), and the
// next poll that finds the gate open drains them and refreshes the cache (see
// finishWork). notBefore is left alone: a game that has only just finished is
// still not fetched before GAME_FINISH_DELAY is over.
func (a *App) onPrintServerBack() {
	a.mu.Lock()
	for _, p := range a.pendingFetch {
		p.nextRetry = time.Time{}
	}
	a.mu.Unlock()
	a.finishPending.Store(true)
}

// resultsSession is a run of print-server work — one game or a whole backfill
// — over the agent's one print-server connection (see printLink).
//
// Since 1.11.0 a session no longer owns a connection: it uses the one the
// agent holds open, dialling it first if it is not open, and leaves it open
// when it is done (with PRINT_SERVER_KEEP_OPEN off the last session closes
// it). Every request passes the print-server gate as it is sent, and every
// reply is checked against the game it reports for itself.
//
// manual marks a session an operator asked for (refetch_game, backfill_all,
// resync_all, cache_resync, the admin Resync). It still waits for the gate,
// but dials even a print server treated as absent: one press is one check.
type resultsSession struct {
	app    *App
	manual bool
	using  bool // holds the connection and a printServerBusy count until retire
}

func (a *App) newResultsSession(manual bool) *resultsSession {
	return &resultsSession{app: a, manual: manual}
}

// dial opens a connection to the print server (see App.dialResults).
func (a *App) dial(host, port string, timeout time.Duration) (*results.Client, error) {
	if a.dialResults != nil {
		return a.dialResults(host, port, timeout)
	}
	return results.Dial(host, port, timeout)
}

// connect makes sure the connection is open (see printLink.ensure, which
// dials only with the gate open).
func (s *resultsSession) connect() error {
	if err := s.app.psLink().ensure(s.manual); err != nil {
		return err
	}
	if !s.using {
		s.using = true
		s.app.psLink().use()
		// A run of print-server work in progress; see nextPollInterval.
		s.app.printServerBusy.Add(1)
	}
	return nil
}

// retire ends the session. The connection stays open unless
// PRINT_SERVER_KEEP_OPEN is off.
func (s *resultsSession) retire() {
	if !s.using {
		return
	}
	s.using = false
	s.app.printServerBusy.Add(-1)
	s.app.psLink().release()
}

// list fetches the verbatim game list.
func (s *resultsSession) list() ([]byte, error) {
	if err := s.connect(); err != nil {
		return nil, err
	}
	raw, err := s.app.psLink().request(map[string]any{"command": "list"}, 0)
	if err != nil {
		return nil, err
	}
	// A refusal is not an empty list: read as one, a backfill would report
	// success having synced nothing.
	if f := classifyFrame(raw); f.kind != frameList {
		return nil, fmt.Errorf("%w (%s)", errNotGameList, f.kind)
	}
	return raw, nil
}

// game fetches one game's verbatim payload and verifies the reply is for the
// game that was asked for.
func (s *resultsSession) game(gameNumber int) ([]byte, error) {
	if err := s.connect(); err != nil {
		return nil, err
	}
	raw, err := s.app.psLink().request(map[string]any{"gamenumber": gameNumber, "command": "all"}, gameNumber)
	if err != nil {
		return nil, err
	}
	// The link takes as the reply only the whole game naming the game asked
	// for, or a refusal (see linkWaiter.wants), so a reply for another game is
	// not expected here; it is still checked, as every payload cached is. A
	// refusal was read cleanly — the game server declining the game — and the
	// connection stays.
	if err := verifyPayload(raw, gameNumber); err != nil {
		return nil, err
	}
	return raw, nil
}

// verifyPayload reports whether a verbatim results payload may be cached as
// gameNumber. It is the single rule for that, and it applies to every way a
// payload can reach the cache — the print server via resultsSession.game, and
// central's failover store via restoreFromCentral and Collect.
//
// Caching a payload under the wrong number is the one cache error that does not
// heal. HasRaw then reports the game as present, so refreshCache never asks the
// print server for it again, and the proxy serves the wrong game's scores to
// TORN under the right game's number for as long as the cache keeps it. The
// print-server path has checked this since the connection could desynchronise;
// the failover path could not desynchronise but is fed by agents that once
// could, so a payload central holds under the wrong number would be restored
// straight back into a rebuilt venue cache. Neither path is trusted now.
func verifyPayload(raw []byte, gameNumber int) error {
	got, isGame := payloadGameNumber(raw)
	if !isGame {
		return fmt.Errorf("%w (game #%d)", errNotGameData, gameNumber)
	}
	if got > 0 && got != gameNumber {
		return fmt.Errorf("%w: asked for #%d, got #%d", errFrameMismatch, gameNumber, got)
	}
	return nil
}

// payloadGameNumber reads the game number a results payload reports for itself.
// isGame is false when the reply carries no "game" section at all — an error
// reply rather than game data. The number is 0 when the section is there but
// nameless, which is NOT treated as a mismatch: the check only ever rejects a
// reply that positively identifies as a DIFFERENT game.
func payloadGameNumber(raw []byte) (number int, isGame bool) {
	var payload struct {
		Game map[string]any `json:"game"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Game == nil {
		return 0, false
	}
	return toInt(payload.Game["gamenum"]), true
}

// pullGameResults fetches one game from O-Zone's results API and pushes it to
// central. Shared by the automatic finish detector and the command queue. It is
// the single chokepoint for per-game print-server access: every caller gets the
// idle-gate re-checked here, closing any window between an earlier check and
// the actual connection. manual is set for an operator's refetch_game (see
// resultsSession).
func (a *App) pullGameResults(gameNumber int, manual bool) error {
	s := a.newResultsSession(manual)
	defer s.retire()

	raw, err := s.game(gameNumber)
	if err != nil {
		return err
	}
	// Cache verbatim first (the proxy's source of truth), then push the decoded
	// game to central for analytics.
	a.cacheGame(gameNumber, raw)

	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	// Not acknowledged: the agent asked for it (see printLink).
	return a.pusher.PushGameResults(gameNumber, data)
}

// psLink returns the print-server connection, making it on first use.
func (a *App) psLink() *printLink {
	a.linkOnce.Do(func() {
		if a.link == nil {
			a.link = newPrintLink(a)
		}
	})
	return a.link
}

// printServerReport is the self-report's (and the overview's) print_server
// block: whether the print server answers, and the connection to it.
func (a *App) printServerReport() map[string]any {
	return a.psLink().report(a.ps.report(time.Now()))
}

// gameEndedUnasked handles part of a game the game server sent unasked (see
// printLink): word that game n has ended, never its results. Unless it is
// already fetched, it waits out GAME_FINISH_DELAY, as a finish the message bus
// reports does, and is then asked for whole between games: queued when
// results (or the message bus) are on, and found by the next cache refresh
// when only the cache is.
//
// A game already held or queued keeps the wait it has: the message bus's finish
// set it, and its finish work runs once when that wait is over, so moving the
// wait later would make that run skip the game (and part of a game sent again
// and again would put it off for as long as it kept coming).
func (a *App) gameEndedUnasked(n int) {
	if a.isFetched(n) {
		return
	}
	a.holdUnlessWaiting(n, time.Now().Add(a.cfg.GameFinishDelay))
	if a.syncsResults() {
		a.queueFetch(n)
	}
}

// syncsResults reports whether finished games are sent to central: with game
// results on, and with the message bus on whatever ENABLE_GAME_RESULTS says
// (its finish fetches the game; see handleBusEvent).
func (a *App) syncsResults() bool { return a.cfg.ResultsEnabled || a.cfg.MsgBusEnabled }

// takePushedGame handles a whole game the game server sent unasked as it
// ended (see printLink). It is cached and sent to central like a fetched game, so the
// game is never asked for. Should central not take it, the game is queued to
// be asked for between games, with the usual back-off.
func (a *App) takePushedGame(n int, raw []byte) {
	a.pushedMu.Lock()
	defer a.pushedMu.Unlock()
	// Cached unless the cache holds exactly this already (the game asked for
	// and then sent again unasked): a different payload under the number is
	// replaced, as a fetch replaces it, so the cache does not keep an older
	// game's payload under a number the game server has used again. (A number
	// used again within one run is still not sent to central a second time:
	// isFetched below, as on every other path.)
	if a.store != nil {
		if old, ok, err := a.store.GameRaw(n); err != nil || !ok || !bytes.Equal(old, raw) {
			a.cacheGame(n, raw)
		}
	}
	if !a.syncsResults() || a.isFetched(n) {
		return
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return
	}
	if err := a.pusher.PushGameResults(n, data); err != nil {
		a.queueFetch(n)
		if !a.cfg.ResultsEnabled {
			// Only the message bus syncs results here, and only its finish
			// work drains the queue: it runs once, after GAME_FINISH_DELAY,
			// and would skip a game put off by a back-off. Left queued with no
			// attempt used, that run fetches and sends it, as before.
			log.Printf("[agent] results: game #%d sent by the game server as it ended, but central did not take it (%v); it will be fetched after the game's finish delay", n, err)
			return
		}
		a.noteFetchFailure(n, err)
		return
	}
	a.markFetched(n)
	a.clearPending(n)
	log.Printf("[agent] results: game #%d sent by the game server as it ended; synced to central", n)
}

// processCommands pulls queued commands from central, runs each, and reports
// the outcome. Runs in its own goroutine (so a long backfill never stalls
// telemetry) and is single-flighted so runs can't overlap. A successful
// reboot_agent ack exits the process for the container to restart it.
func (a *App) processCommands() {
	if !a.cmdBusy.CompareAndSwap(false, true) {
		return // a previous run is still in progress
	}
	defer a.cmdBusy.Store(false)

	cmds, err := a.pusher.FetchCommands()
	if err != nil {
		log.Printf("[agent] commands: fetch failed: %v", err)
		return
	}
	for _, c := range cmds {
		// Commands that hit the O-Zone print server must never run during active
		// play. Defer them (central re-queues) until the server is idle.
		if isResultsCommand(c.Type) {
			if gate := a.printServerGate(); gate != nil {
				_ = a.pusher.AckCommand(c.ID, "deferred", map[string]any{"reason": gate.Error()})
				a.logDeferred(c, gate)
				continue
			}
		}
		delete(a.deferLogged, c.ID)

		status, result := a.runCommand(c)
		if err := a.pusher.AckCommand(c.ID, status, result); err != nil {
			log.Printf("[agent] commands: ack #%d failed: %v", c.ID, err)
			continue
		}
		log.Printf("[agent] commands: #%d (%s) -> %s", c.ID, c.Type, status)

		if c.Type == "reboot_agent" && status == "acked" {
			// Stop the run loop gracefully (defers run, the buffer spills to
			// disk) and let the container restart policy bring us back up.
			log.Printf("[agent] reboot requested — shutting down for container restart")
			if a.stopRun != nil {
				a.stopRun()
			}
			return
		}
	}
}

// isResultsCommand reports whether a command type connects to the O-Zone print
// server (and so must be blocked during active play).
func isResultsCommand(t string) bool {
	switch t {
	case "refetch_game", "backfill_all", "resync_all", "cache_resync":
		return true
	}
	return false
}

// gameActive reports whether a game is starting, running, paused or pre-game —
// the window where pack telemetry should be polled fast.
func gameActive(mode int) bool {
	switch mode {
	case 3, 4, 5, 6, 10, 12, 13, 14, 15, 16, 17:
		return true
	}
	return false
}

// printServerSafe reports whether it's safe to connect to the O-Zone print
// server. Only true when the server is clearly NOT in active play: idle,
// running-idle, finished, aborted, history, or post-game.
func printServerSafe(mode int) bool {
	switch mode {
	case 1, 2, 7, 8, 9, 18:
		return true
	}
	return false
}

// safeForPrintServer combines the two idle signals — the Message Bus driven game
// state (primary) AND the WS SERVERMODE allowlist (backstop) — with the age of
// the SERVERMODE reading itself. Both signals must say idle, and the reading
// they rest on must be current, before the agent touches the O-Zone print
// server. The age matters because, without the Message Bus, the WS link is the
// only source of both (collect, and observeFrame for readings that close the
// gate): once it drops they stop moving, so a favourable pair is only as good
// as the moment it was read (see maxServerModeAge).
func (a *App) safeForPrintServer(mode int) bool {
	// identityChanged comes after serverModeFresh: a fresh reading means a poll
	// has run, so the chosen server it reads was set before (see printServerGate).
	return printServerSafe(mode) && a.gameState.Load() == stateIdle && a.serverModeFresh() && !a.pollUnsettled.Load() && !a.otherServerAtOurAddress()
}

// otherServerAtOurAddress reports whether the machine at our address has
// become another game server (auto mode only; see identityChanged).
func (a *App) otherServerAtOurAddress() bool {
	_, lost := a.identityChanged()
	return lost
}

// noteServerMode records a freshly read SERVERMODE. It is the ONLY writer of
// serverMode, so the value and the time it was read can never drift apart — the
// gate trusts the value only because this pairs it with its age.
func (a *App) noteServerMode(mode int) {
	// SERVERMODE arrives as untrusted JSON and is stored narrowed to int32.
	// A value outside that range TRUNCATES, and a truncated value can land
	// inside printServerSafe's allowlist — 2^32+1 becomes 1, "idle" — so a
	// nonsense reading could open the print-server gate during a live game.
	// Out-of-range is therefore recorded as a mode no allowlist contains, which
	// closes the gate: not being able to read the server state is not the same
	// as reading that it is idle.
	if mode < math.MinInt32 || mode > math.MaxInt32 {
		mode = unknownServerMode
	}
	a.serverMode.Store(int32(mode))
	// Wall time first: a reader that sees the new monotonic stamp also sees
	// the wall time that goes with it.
	a.serverModeWall.Store(a.wallNow().UnixNano())
	a.serverModeAt.Store(max(int64(a.monoNow()), 1)) // never 0, which means "never read"
}

// wallNow is the wall clock (see App.wall).
func (a *App) wallNow() time.Time {
	if a.wall != nil {
		return a.wall()
	}
	return time.Now()
}

// monoNow is how long the process has run, read from the monotonic clock (see
// monoEpoch). Readings that gate the print server are timed with it, never
// with the wall clock.
func (a *App) monoNow() time.Duration {
	if a.mono != nil {
		return a.mono()
	}
	return time.Since(monoEpoch)
}

// serverModeAge is how long ago SERVERMODE was last read, on the monotonic
// clock; ok is false if it never has been.
func (a *App) serverModeAge() (age time.Duration, ok bool) {
	at := a.serverModeAt.Load()
	if at == 0 {
		return 0, false
	}
	return a.monoNow() - time.Duration(at), true
}

// serverModeFresh reports whether the last SERVERMODE reading is recent enough
// to gate print-server access. A never-polled agent is never fresh: not knowing
// the server state is not the same as knowing it is idle.
//
// The age is measured on the monotonic clock: on the wall clock, a step back
// (NTP correcting a clock that ran fast, say) made a reading from before an
// outage look current, and could open the gate on it. But Linux's monotonic
// clock stops while the host is suspended, so a reading taken before a
// suspend would look current after it, however long the host slept and
// whatever O-Zone (a separate appliance) did meanwhile. The wall clock does
// see that time pass, so it must not call the reading old either. A wall
// clock stepped back only makes the reading look younger there, which leaves
// the decision to the monotonic clock.
func (a *App) serverModeFresh() bool {
	age, ok := a.serverModeAge()
	if !ok || age < 0 || age > maxServerModeAge {
		return false
	}
	if wall := a.serverModeWall.Load(); wall != 0 && a.wallNow().Sub(time.Unix(0, wall)) > maxServerModeAge {
		return false
	}
	return true
}

// printServerGate is safeForPrintServer with the reason attached, for the paths
// that report why they deferred. nil means the print server may be touched.
func (a *App) printServerGate() error {
	if !a.serverModeFresh() {
		return errLinkStale
	}
	// The machine at our address has become another game server: its print
	// server is not ours, whatever reaches for it between polls (an admin
	// Resync, a finish timer, a drain or backfill already running). collect
	// notices on the next poll and restarts; until then the gate stays shut.
	// Checked after freshness, which only a poll provides, so the chosen
	// server identityChanged reads was set before it (awaitOzone sets it
	// before the first poll and nothing changes it after).
	if a.otherServerAtOurAddress() {
		return errPollUnsettled
	}
	// A game is reported before an unsettled poll: every poll during a game
	// is unsettled (its reading does not read idle), and "game in progress" is
	// what is happening.
	if !printServerSafe(int(a.serverMode.Load())) || a.gameState.Load() != stateIdle {
		return errGameActive
	}
	if a.pollUnsettled.Load() {
		return errPollUnsettled
	}
	if !a.safeForPrintServer(int(a.serverMode.Load())) {
		return errGameActive
	}
	return nil
}

// deferrable reports whether an error means "not now" rather than "this
// failed": the work is retried in the next safe window without burning an
// attempt or counting against a batch's failure budget.
func deferrable(err error) bool {
	return errors.Is(err, errGameActive) || errors.Is(err, errLinkStale) || errors.Is(err, errPollUnsettled)
}

// reconcileState lets WS SERVERMODE correct the bus-driven game state if the bus
// is absent or missed an event. It only promotes to active or clears a stale
// active; the finishing grace period is cleared by the finish timer alone.
func (a *App) reconcileState(mode int) {
	switch {
	case gameActive(mode):
		a.gameState.Store(stateActive)
	case printServerSafe(mode) && !a.pollUnsettled.Load():
		a.gameState.CompareAndSwap(stateActive, stateIdle)
	}
}

// observeFrame is shown every frame O-Zone sends, as it arrives (see
// ozone.Client.Observe). A server state that reads otherwise than idle closes
// the gate at once wherever it turns up: as a reply, as a frame a call drops,
// after the poll's verdict, or between polls. It counts as a sign that a game
// has started, so neither the poll under way nor the next may clear a game on
// an idle reading (see collect). It can only close the gate, never open it or
// clear a game.
func (a *App) observeFrame(f map[string]any) {
	if !mayBeServerState(f) {
		return
	}
	m := toInt(f["SERVERMODE"])
	if printServerSafe(m) {
		return
	}
	a.stateMu.Lock()
	a.startSignals++
	a.noteServerMode(m)
	a.reconcileState(m)
	a.stateMu.Unlock()
}

// mayBeServerState reports whether f could be a reply to GETSERVERSTATE: one
// echoing it, or one with no echo but a SERVERMODE.
func mayBeServerState(f map[string]any) bool {
	_, hasMode := f["SERVERMODE"]
	return ozone.Answers(f, "GETSERVERSTATE") && (f["CMD"] != nil || hasMode)
}

// onBusEvent keeps every External Message Bus event, and passes it on to the
// game state only with ENABLE_MSG_BUS on.
func (a *App) onBusEvent(ev msgbus.Event) {
	if a.events != nil {
		// Not another game server's, should our address have become one.
		if _, lost := a.identityChanged(); !lost {
			a.events.Record(ev)
		}
	}
	if a.cfg.MsgBusEnabled {
		a.handleBusEvent(ev)
	}
}

// handleBusEvent maps External Message Bus lifecycle events onto the game state.
func (a *App) handleBusEvent(ev msgbus.Event) {
	switch ev.Code {
	case msgbus.EventGameStart:
		a.stateMu.Lock()
		a.startSignals++
		a.gameState.Store(stateActive)
		a.stateMu.Unlock()
		if n, ok := ev.GameNumber(); ok {
			a.mu.Lock()
			a.lastBusGame = n
			a.mu.Unlock()
		}
		log.Print("[agent] bus: GAME_START — game active, print server off-limits")
	case msgbus.EventGameAbort, msgbus.EventIdle:
		a.gameState.Store(stateIdle)
	case msgbus.EventGameFinish:
		// The bus speaks for the machine at our address. If that has become
		// a different game server (auto mode), this finish is not our
		// server's: queue nothing and start nothing. The next poll ends the
		// run to choose again.
		if reason, lost := a.identityChanged(); lost {
			log.Printf("[agent] bus: GAME_FINISH ignored — %s", reason)
			return
		}
		a.gameState.Store(stateFinishing)
		a.mu.Lock()
		g := a.lastBusGame
		a.mu.Unlock()
		if g > 0 {
			a.queueFetch(g)
			a.notBefore(g, time.Now().Add(a.cfg.GameFinishDelay))
		}
		// A print server treated as absent that answered earlier is checked
		// by the drain after this game, once the delay is over.
		a.ps.gameFinished(time.Now())
		go a.afterFinish()
	}
}

// notBefore keeps game n off the print server until t. A game the bus reports
// finished is not fetched until GAME_FINISH_DELAY has passed, so O-Zone has
// finished writing it, whatever reaches it first: afterFinish waits the delay
// out, but a drain or cache refresh a poll launches (finish work left pending
// from an earlier game, results polling, the slow poll's refresh) need not.
//
// The hold is kept for a game that is not queued too (a print server treated
// as absent that has not answered in this run queues nothing): should it
// answer inside the delay, the cache refresh and a later queueFetch still
// wait.
func (a *App) notBefore(n int, t time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.notBeforeLocked(n, t)
}

// holdUnlessWaiting is notBefore for a game not already waiting: one held, or
// queued to be fetched, keeps the wait it has. Checked and set under one lock,
// so a finish the message bus reports in between is not moved later (see
// gameEndedUnasked).
func (a *App) holdUnlessWaiting(n int, t time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, queued := a.pendingFetch[n]; queued || time.Now().Before(a.finishHold[n]) {
		return
	}
	a.notBeforeLocked(n, t)
}

// notBeforeLocked is notBefore's body; a.mu must be held.
func (a *App) notBeforeLocked(n int, t time.Time) {
	now := time.Now()
	for k, until := range a.finishHold {
		if !now.Before(until) {
			delete(a.finishHold, k)
		}
	}
	if a.finishHold == nil {
		a.finishHold = map[int]time.Time{}
	}
	if a.finishHold[n].Before(t) {
		a.finishHold[n] = t
	}
	if p := a.pendingFetch[n]; p != nil && p.notBefore.Before(t) {
		p.notBefore = t
	}
}

// tooSoon reports whether game n is still inside the wait notBefore set.
func (a *App) tooSoon(n int, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if now.Before(a.finishHold[n]) {
		return true
	}
	p := a.pendingFetch[n]
	return p != nil && now.Before(p.notBefore)
}

// afterFinish waits out the finish delay (so O-Zone finishes writing the game),
// returns to idle, then drains any pending fetch and refreshes the cache.
func (a *App) afterFinish() {
	time.Sleep(a.cfg.GameFinishDelay)
	a.gameState.CompareAndSwap(stateFinishing, stateIdle)
	a.finishWork()
}

// finishWork drains the fetches a finished game queued and refreshes the cache.
// If the print server is off-limits right now (the poll confirming the game's
// end has not come yet, or the next game has begun), or the drain has to put a
// game off part-way (a poll failing under it, the results lock busy), the work
// is left to the next poll that finds the print server open, rather than
// dropped until another game ends: with results polling off, nothing else
// drains what the bus queued.
//
// The work is marked pending before the gate is read and claimed after, so a
// poll that opens the gate in between still finds it.
func (a *App) finishWork() {
	a.finishPending.Store(true)
	if a.printServerGate() != nil {
		return
	}
	if !a.finishPending.CompareAndSwap(true, false) {
		return // another run has taken it
	}
	if a.drainPendingFetches() {
		a.finishPending.Store(true)
	}
	_ = a.refreshCache(false)
}

// refreshCache pulls the O-Zone game list and backfills the local cache with any
// missing valid games. Cache-only (no central push), idle-gated, and serialised
// behind the results mutex. Cheap to call repeatedly — it skips games it has,
// and while the print server is treated as absent it dials nothing until the
// next check is due. manual is set for an operator's request (cache_resync, the
// admin Resync): see resultsSession.
//
// It returns why the game list could not be read: the gate's refusal (which
// defers), or the print server's error. What happens to single games after
// that is logged, not returned.
func (a *App) refreshCache(manual bool) error {
	if a.store == nil {
		return nil
	}
	if err := a.printServerGate(); err != nil {
		if errors.Is(err, errLinkStale) {
			// The poll loop refreshes the reading, so it is never stale on the
			// polled path — this is a Resync or a bus finish arriving while the
			// O-Zone link is down. Say so, or the refresh looks like a no-op.
			log.Printf("[agent] cache: refresh deferred — %v", err)
		}
		return err
	}
	// Automatic work skips a refresh already under way. An operator's waits
	// for it, as refetch_game and backfill do, so it really tries and says
	// how that went: the slow poll starts its own refresh beside the
	// commands, and taking that for this one's success would ack a resync
	// that never dialled. Waiting is safe: connect checks the gate again
	// before it dials, and the game loop checks it before each game.
	if manual {
		a.resultsMu.Lock()
	} else if !a.resultsMu.TryLock() {
		return nil
	}
	defer a.resultsMu.Unlock()

	sess := a.newResultsSession(manual)
	defer sess.retire()

	listRaw, err := sess.list()
	if err != nil {
		return err
	}
	var list struct {
		GameList []map[string]any `json:"gamelist"`
	}
	if err := json.Unmarshal(listRaw, &list); err != nil {
		return err
	}
	for _, gm := range list.GameList {
		a.upsertListEntry(gm)
	}
	consecutive := 0
	for _, gm := range list.GameList {
		num := toInt(gm["gamenum"])
		if num <= 0 || toInt(gm["valid"]) != 1 || a.store.HasRaw(num) {
			continue
		}
		if a.tooSoon(num, time.Now()) {
			continue // just finished: the finish work caches it after the delay
		}
		// Stop immediately if a game starts mid-refresh.
		if !a.safeForPrintServer(int(a.serverMode.Load())) {
			return nil
		}
		raw, err := sess.game(num)
		if err != nil {
			if deferrable(err) || errors.Is(err, errPrintServerAbsent) {
				// A game started, or the link went stale, before reconnect; or
				// the print server stopped answering and is now treated as
				// absent (said once, by the tracker).
				return nil
			}
			log.Printf("[agent] cache: refresh of game #%d failed: %v", num, err)
			if errors.Is(err, errNotGameData) {
				continue // this game only; the connection is still good
			}
			// The session has retired the connection, so the next game dials
			// afresh. Stop once the server has failed repeatedly in a row —
			// this runs again in a minute, and it holds the results lock
			// meanwhile.
			consecutive++
			if consecutive >= maxBatchFetchErrors {
				log.Printf("[agent] cache: refresh stopped after %d consecutive failures", consecutive)
				return nil
			}
			continue
		}
		consecutive = 0
		a.cacheGame(num, raw)
	}
	// Nothing is acknowledged: the list and every game were asked for (see
	// printLink). Before 1.12.1 this sent {"success": true} after every
	// refresh, once a minute between games, even when it fetched nothing.
	return nil
}

// cacheGame stores a verbatim "all" payload in the local cache and, when failover
// is enabled, backs it up to central asynchronously (best-effort).
func (a *App) cacheGame(gameNumber int, raw []byte) {
	if a.store == nil {
		return
	}
	meta := metaFromRaw(gameNumber, raw)
	if err := a.store.StoreGame(meta, raw); err != nil {
		log.Printf("[agent] cache: store game #%d failed: %v", gameNumber, err)
		return
	}
	if a.cfg.FailoverEnabled {
		go a.failoverPush(meta.GameNumber)
	}
}

// failoverPush backs one game up to central's failover store (best-effort).
// The payload is read from the store rather than carried in, and only after a
// slot is acquired, so a backlog of pending backups costs goroutines rather
// than a copy of every game payload it is waiting to send.
func (a *App) failoverPush(gameNumber int) {
	a.failoverSem <- struct{}{}
	defer func() { <-a.failoverSem }()

	if a.store == nil {
		return
	}
	m, ok := a.store.Meta(gameNumber)
	if !ok {
		return
	}
	raw, ok, err := a.store.GameRaw(gameNumber)
	if err != nil || !ok {
		return // pruned or unreadable since it was queued; nothing to back up
	}

	err = a.pusher.PushOzoneGame(push.OzoneGameMeta{
		GameNumber:  m.GameNumber,
		GameName:    m.GameName,
		GameType:    m.GameType,
		Duration:    m.Duration,
		StartTime:   m.StartTime,
		EndTime:     m.EndTime,
		PlayerCount: m.PlayerCount,
		Valid:       m.Valid,
	}, raw)
	if err != nil {
		log.Printf("[agent] failover: game #%d backup failed: %v", m.GameNumber, err)
	}
}

// restoreFromCentral repopulates an empty local cache from central's failover
// store after an on-prem rebuild. Best-effort; runs once at startup.
func (a *App) restoreFromCentral(ctx context.Context) {
	metas, err := a.pusher.FetchOzoneGameMeta()
	if err != nil || len(metas) == 0 {
		return
	}
	restored := 0
	for _, m := range metas {
		if ctx.Err() != nil {
			return
		}
		raw, ok, err := a.pusher.FetchOzoneGameRaw(m.GameNumber)
		if err != nil || !ok {
			continue
		}
		sm := store.GameMeta{
			GameNumber:  m.GameNumber,
			GameName:    m.GameName,
			GameType:    m.GameType,
			Duration:    m.Duration,
			StartTime:   m.StartTime,
			EndTime:     m.EndTime,
			PlayerCount: m.PlayerCount,
			Valid:       m.Valid,
		}
		// The list entry is central's METADATA and is kept either way: it costs
		// nothing, and leaving HasRaw false is exactly what lets refreshCache
		// fetch the real payload from the print server later.
		_ = a.store.UpsertListEntry(sm) // carries end_time/duration
		if err := verifyPayload(raw, m.GameNumber); err != nil {
			log.Printf("[agent] cache: restore of game #%d rejected: %v", m.GameNumber, err)
			continue
		}
		if err := a.store.StoreGame(sm, raw); err == nil {
			restored++
		}
	}
	if restored > 0 {
		log.Printf("[agent] cache: restored %d game(s) from central failover", restored)
	}
}

// ozoneStartLayout is O-Zone's start_time format (SQL NOW(), naive local time).
const ozoneStartLayout = "2006-01-02 15:04:05"

// parseOzoneStart parses an O-Zone start_time; ok is false for empty/"None"/
// unparseable values (which can't be placed on a timeframe).
func parseOzoneStart(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "None" {
		return time.Time{}, false
	}
	t, err := time.Parse(ozoneStartLayout, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// Collect pulls games from central's failover store into the local cache for the
// window [from, to] (zero bounds are open-ended), skipping games already cached.
// It only reads from central and writes to disk — it never touches the O-Zone
// print server, so it is safe to run during a live game. Returns a summary.
func (a *App) Collect(from, to time.Time) (map[string]any, error) {
	if a.store == nil {
		return nil, fmt.Errorf("cache is disabled on this agent")
	}
	if !a.collectBusy.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("a collect is already running")
	}
	defer a.collectBusy.Store(false)

	metas, err := a.pusher.FetchOzoneGameMeta()
	if err != nil {
		return nil, fmt.Errorf("fetch game list from central: %w", err)
	}

	filtering := !from.IsZero() || !to.IsZero()
	var collected, already, outOfRange, failed int
	for _, m := range metas {
		if filtering {
			t, ok := parseOzoneStart(m.StartTime)
			if !ok || (!from.IsZero() && t.Before(from)) || (!to.IsZero() && t.After(to)) {
				outOfRange++
				continue
			}
		}
		if a.store.HasRaw(m.GameNumber) {
			already++
			continue
		}
		raw, ok, err := a.pusher.FetchOzoneGameRaw(m.GameNumber)
		if err != nil || !ok {
			failed++
			continue
		}
		sm := store.GameMeta{
			GameNumber:  m.GameNumber,
			GameName:    m.GameName,
			GameType:    m.GameType,
			Duration:    m.Duration,
			StartTime:   m.StartTime,
			EndTime:     m.EndTime,
			PlayerCount: m.PlayerCount,
			Valid:       m.Valid,
		}
		_ = a.store.UpsertListEntry(sm)
		if err := verifyPayload(raw, m.GameNumber); err != nil {
			log.Printf("[agent] collect: game #%d rejected: %v", m.GameNumber, err)
			failed++
			continue
		}
		if err := a.store.StoreGame(sm, raw); err != nil {
			failed++
			continue
		}
		collected++
	}

	log.Printf("[agent] collect: %d collected, %d already cached, %d out of range, %d failed (central had %d)",
		collected, already, outOfRange, failed, len(metas))
	return map[string]any{
		"collected":      collected,
		"already_cached": already,
		"out_of_range":   outOfRange,
		"failed":         failed,
		"central_total":  len(metas),
	}, nil
}

// upsertListEntry records the metadata from one O-Zone game-list element (the
// only place the end time / actual duration are available).
func (a *App) upsertListEntry(gm map[string]any) {
	if a.store == nil {
		return
	}
	num := toInt(gm["gamenum"])
	if num <= 0 {
		return
	}
	end, _ := gm["endtime"].(string)
	if end == "None" {
		end = ""
	}
	name, _ := gm["gamename"].(string)
	start, _ := gm["starttime"].(string)
	_ = a.store.UpsertListEntry(store.GameMeta{
		GameNumber:  num,
		GameName:    name,
		Duration:    toInt(gm["duration"]),
		StartTime:   start,
		EndTime:     end,
		PlayerCount: toInt(gm["playercount"]),
		Valid:       toInt(gm["valid"]),
	})
}

// metaFromRaw derives cache metadata from a verbatim "all" payload. It does NOT
// set Duration: the "all" payload only carries the configured game length, while
// the list response carries the actual run time, which StoreGame preserves.
func metaFromRaw(gameNumber int, raw []byte) store.GameMeta {
	meta := store.GameMeta{GameNumber: gameNumber}
	var payload struct {
		Game    map[string]any             `json:"game"`
		Players map[string]json.RawMessage `json:"players"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return meta
	}
	if g := payload.Game; g != nil {
		if n := toInt(g["gamenum"]); n > 0 {
			meta.GameNumber = n
		}
		if s, ok := g["gamename"].(string); ok {
			meta.GameName = s
		}
		meta.GameType = toInt(g["gametype"])
		if s, ok := g["date"].(string); ok {
			meta.StartTime = s
		}
	}
	meta.PlayerCount = len(payload.Players)
	return meta
}

// pruneLoop enforces the cache retention window once an hour.
func (a *App) pruneLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := a.store.Prune(time.Now().Add(-a.cfg.CacheRetention)); err == nil && n > 0 {
				log.Printf("[agent] cache: pruned %d game(s) past retention", n)
			}
		}
	}
}

// runCommand executes a single command and returns its ack status + result.
func (a *App) runCommand(c push.Command) (string, map[string]any) {
	switch c.Type {
	case "refetch_game":
		n := toInt(c.Payload["game_number"])
		if n <= 0 {
			return "failed", map[string]any{"error": "missing or invalid game_number"}
		}
		a.resultsMu.Lock()
		err := a.pullGameResults(n, true)
		a.resultsMu.Unlock()
		if deferrable(err) {
			// A game started between the command-queue gate and now, or the
			// O-Zone link went stale; central re-queues deferred commands for
			// the next safe window.
			return "deferred", map[string]any{"reason": err.Error(), "game_number": n}
		}
		if err != nil {
			return "failed", map[string]any{"error": err.Error(), "game_number": n}
		}
		a.markFetched(n)
		return "acked", map[string]any{"game_number": n}

	case "backfill_all":
		return a.syncGames(c.Payload, false)
	case "resync_all":
		return a.syncGames(c.Payload, true)

	case "reboot_agent":
		// The actual restart is handled after the ack so it isn't repeated.
		return "acked", map[string]any{"rebooting": true}

	case "agent_overview":
		// Read-only status snapshot — identical to the admin API's /overview.
		// Lets an operator reach the agent's admin view through central without
		// any inbound path to the venue.
		return "acked", a.Overview()

	case "cache_resync":
		// Idle-gated cache refresh — the admin API's /resync. Listed in
		// isResultsCommand so central re-queues it until the server is idle
		// rather than running it during a live game. An operator's request:
		// it dials even a print server treated as absent, and says if the
		// print server did not answer.
		err := a.refreshCache(true)
		if deferrable(err) {
			return "deferred", map[string]any{"reason": err.Error()}
		}
		if err != nil {
			return "failed", map[string]any{"error": err.Error()}
		}
		n := 0
		if a.store != nil {
			n = a.store.Count()
		}
		return "acked", map[string]any{"games": n}

	case "find_pack":
		return a.findPack(c.Payload)

	case "cache_purge":
		// Drop every cached game — the admin API's /purge. Local filesystem
		// only, so it never touches the print server and is safe any time.
		n, err := a.Purge()
		if err != nil {
			return "failed", map[string]any{"error": err.Error()}
		}
		return "acked", map[string]any{"purged": n}

	default:
		return "failed", map[string]any{"error": "unsupported command type: " + c.Type}
	}
}

// syncGames lists the games O-Zone holds and fetches each one central is
// missing (backfill) or every valid game (resync, force=true). The whole
// batch runs over a single results connection.
func (a *App) syncGames(payload map[string]any, force bool) (string, map[string]any) {
	have := map[int]bool{}
	if !force {
		if arr, ok := payload["have"].([]any); ok {
			for _, v := range arr {
				have[toInt(v)] = true
			}
		}
	}

	a.resultsMu.Lock()
	defer a.resultsMu.Unlock()

	// processCommands checked the idle gate BEFORE the (potentially long) wait on
	// resultsMu — a refreshCache holding the lock can run for tens of seconds, so
	// a game may have started while we blocked here. Re-check before dialling:
	// every print-server connection is made under a freshly read idle signal,
	// exactly as pullGameResults does for the per-game path.
	if err := a.printServerGate(); err != nil {
		return "deferred", map[string]any{"reason": err.Error()}
	}

	// An operator's command: it dials even a print server treated as absent.
	sess := a.newResultsSession(true)
	defer sess.retire()

	listRaw, err := sess.list()
	if err != nil {
		if deferrable(err) {
			// A game started (or the link went stale) during the list's
			// dial: put off, as a game starting mid-batch is, so central
			// queues it again for the next safe window.
			return "deferred", map[string]any{"reason": err.Error()}
		}
		return "failed", map[string]any{"error": err.Error()}
	}
	var list map[string]any
	if err := json.Unmarshal(listRaw, &list); err != nil {
		return "failed", map[string]any{"error": err.Error()}
	}
	games, _ := list["gamelist"].([]any)

	synced, failed, skipped, consecutive := 0, 0, 0, 0
	for _, g := range games {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		a.upsertListEntry(gm) // keep the cache's game list in sync with O-Zone
		num := toInt(gm["gamenum"])
		if num <= 0 || toInt(gm["valid"]) != 1 {
			skipped++
			continue
		}
		if !force && have[num] {
			skipped++
			continue
		}
		// Stop immediately if a game starts mid-batch — a long backfill must
		// never keep pulling from the print server during active play. The same
		// applies if the O-Zone link goes stale under us: the gate is then an
		// old reading, not a live all-clear. Central re-queues the deferred
		// command for the next safe window.
		if err := a.printServerGate(); err != nil {
			log.Printf("[agent] sync aborted mid-batch: %v (%d synced so far)", err, synced)
			return "deferred", map[string]any{
				"reason": err.Error(), "synced": synced, "skipped": skipped, "failed": failed,
			}
		}
		raw, err := sess.game(num)
		if err != nil {
			if deferrable(err) {
				log.Printf("[agent] sync aborted before reconnect: %v (%d synced so far)", err, synced)
				return "deferred", map[string]any{
					"reason": err.Error(), "synced": synced, "skipped": skipped, "failed": failed,
				}
			}
			log.Printf("[agent] sync: game #%d failed: %v", num, err)
			failed++
			if errors.Is(err, errNotGameData) {
				continue // this game only; the connection is still good
			}
			// The connection has been retired; the next game dials afresh. Stop
			// once the print server has failed repeatedly in a row rather than
			// grinding through the rest of the list holding the results lock —
			// central can re-issue the command.
			consecutive++
			if consecutive >= maxBatchFetchErrors {
				log.Printf("[agent] sync abandoned after %d consecutive failures (%d synced)", consecutive, synced)
				return "failed", map[string]any{
					"error": err.Error(), "synced": synced, "skipped": skipped, "failed": failed,
				}
			}
			continue
		}
		consecutive = 0
		a.cacheGame(num, raw)

		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			failed++
			continue
		}
		if err := a.pusher.PushGameResults(num, data); err != nil {
			failed++
			continue
		}
		a.markFetched(num)
		synced++
	}

	log.Printf("[agent] sync (%s): %d synced, %d skipped, %d failed",
		map[bool]string{true: "resync", false: "backfill"}[force], synced, skipped, failed)
	return "acked", map[string]any{"synced": synced, "skipped": skipped, "failed": failed}
}

func (a *App) isFetched(n int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fetchedGames[n]
}

func (a *App) markFetched(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fetchedGames[n] = true
	delete(a.givenUpFetch, n) // a manual refetch recovers an abandoned game
	if len(a.fetchedGames) > 500 {
		a.fetchedGames = map[int]bool{n: true} // bound memory; re-pushes are idempotent
	}
}

// queueFetch records a finished game awaiting a safe window to be fetched, and
// reports whether it was newly queued. Re-queueing an already-pending game
// keeps its retry state (backoff must not reset just because the finish was
// noticed again on a later poll).
//
// While the print server is treated as absent: if it has not answered once in
// this run there is nothing to fetch from, so nothing is queued (the backlog
// would only sit there, counted on Fleet, forever); if it answered earlier,
// games keep queueing to be fetched when it is back, the newest
// maxPendingWhileAbsent by queue order (game numbers can start again from 1),
// the older ones dropped and counted.
func (a *App) queueFetch(n int) bool {
	absent, everReached := a.ps.queueing()
	if absent && !everReached {
		return false
	}
	a.mu.Lock()
	if a.givenUpFetch[n] {
		a.mu.Unlock()
		return false // abandoned after repeated failures; only refetch_game revives it
	}
	_, had := a.pendingFetch[n]
	if !had {
		a.queueSeq++
		a.pendingFetch[n] = &pendingGame{queued: a.queueSeq, notBefore: a.finishHold[n]}
	}
	dropped := 0
	if absent {
		dropped = a.capPendingLocked(maxPendingWhileAbsent)
	}
	if len(a.pendingFetch) > 500 {
		a.pendingFetch = map[int]*pendingGame{n: a.pendingFetch[n]} // bound memory
	}
	a.mu.Unlock()
	if dropped > 0 {
		a.ps.addDropped(dropped)
	}
	return !had
}

// capPendingLocked drops the earliest-queued games until at most limit are
// pending, and returns how many it dropped. a.mu must be held.
func (a *App) capPendingLocked(limit int) int {
	over := len(a.pendingFetch) - limit
	if over <= 0 {
		return 0
	}
	order := make([]int, 0, len(a.pendingFetch))
	for n := range a.pendingFetch {
		order = append(order, n)
	}
	sort.Slice(order, func(i, j int) bool {
		return a.pendingFetch[order[i]].queued < a.pendingFetch[order[j]].queued
	})
	for _, n := range order[:over] {
		delete(a.pendingFetch, n)
	}
	return over
}

func (a *App) clearPending(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pendingFetch, n)
}

// saveBuffer spills unsent telemetry to disk so it survives the restart.
func (a *App) saveBuffer() {
	if err := a.buf.Save(a.cfg.BufferFile); err != nil {
		log.Printf("[agent] buffer: spill failed: %v", err)
	} else if n := a.buf.Len(); n > 0 {
		log.Printf("[agent] buffer: spilled %d unsent batch(es) to %s", n, a.cfg.BufferFile)
	}
}

// toInt coerces O-Zone JSON values (float64, string, int) to an int.
// toInt reads an O-Zone numeric field. Every value that arrives here is small —
// a pack id, a game number, a server mode, a count — and some are stored
// narrowed to int32. A value too large to fit would TRUNCATE on the way in, and
// truncation lands on plausible small numbers: 2^32+1 becomes 1, which for
// SERVERMODE means "idle" and opens the print-server gate. So out-of-range
// input saturates at the int32 limits, which no allowlist contains, instead of
// wrapping into one. Bounding it here rather than at each use keeps the
// guarantee with the parser, where every caller inherits it.
func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return clampFloatToInt32(n)
	case int:
		return clampToInt32(int64(n))
	case int64:
		return clampToInt32(n)
	case json.Number:
		i, _ := n.Int64()
		return clampToInt32(i)
	case string:
		// ParseInt with an explicit bit size saturates at the int32 bounds on
		// overflow, where Atoi would hand back a value that cannot be stored.
		i, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 32)
		return int(i)
	default:
		return 0
	}
}

func clampToInt32(v int64) int {
	switch {
	case v > math.MaxInt32:
		return math.MaxInt32
	case v < math.MinInt32:
		return math.MinInt32
	default:
		return int(v)
	}
}

// clampFloatToInt32 bounds before converting: converting an out-of-range float
// to an integer type is undefined in Go, so the comparison has to come first.
func clampFloatToInt32(f float64) int {
	switch {
	case math.IsNaN(f):
		return 0
	case f > math.MaxInt32:
		return math.MaxInt32
	case f < math.MinInt32:
		return math.MinInt32
	default:
		return int(f)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

// gameList is the game modes in a GETGAMELIST reply: each is an entry of the
// reply itself, named for the mode, beside the command and status, which are not
// objects. The agent read a GAMES entry until 1.12.4 and so never sent any.
// GAMES is still read when the reply has one, as the simulator answered before
// it was corrected. Nil when the reply lists no modes.
func gameList(r map[string]any) any {
	if games, ok := r["GAMES"].(map[string]any); ok {
		return games
	}
	games := map[string]any{}
	for name, entry := range r {
		if mode, ok := entry.(map[string]any); ok {
			games[name] = mode
		}
	}
	if len(games) == 0 {
		return nil
	}
	return games
}

// teamList is the team list in a GETTEAMINFO reply. O-Zone sends it as
// TEAMDETAILS (seen in production replies, October 2026); the agent read
// TEAMS until 1.9.1 and so never sent one. TEAMS is still read when there is
// no TEAMDETAILS, as the simulator answered before it was corrected.
func teamList(r map[string]any) any {
	if teams, ok := r["TEAMDETAILS"]; ok && teams != nil {
		return teams
	}
	return r["TEAMS"]
}
