// Package scoreboard reads the game server's live scoreboard (TCP 12127) and
// keeps the latest one: each player's alias, score and team.
//
// The game server lets only as many scoreboards connect as the venue's licence
// has External scoreboard slots, and the venue's own screens use the same
// slots. So the agent takes one only when it is switched on. It then keeps it,
// between games too, until the agent stops, so the slot can't be lost to
// something else and scores show from a game's first second.
//
// It asks for one thing, the snapshot the game server sends every second, and
// sends nothing else. Snapshots are read only for a game: between games the
// last game's final scores stay.
package scoreboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"overwatch/agent/internal/ozoneproto"
)

const (
	token        = 0x32
	cmdAcquire   = "cmd_acquire_instance"
	cmdRegister  = "cmd_register_events"
	eventFull    = "evt_full"
	replyTimeout = 10 * time.Second
	// modeInProgress is the server mode while a game is being played.
	modeInProgress = 6
	// releaseTimeout bounds giving the slot back, so stopping is never held up.
	releaseTimeout = 2 * time.Second
)

// States, as reported to central and the admin API.
const (
	StateWaiting   = "waiting"   // not connected yet
	StateConnected = "connected" // holding a slot, whether or not a game is on
	StateFailed    = "failed"    // not connected, and trying again; see Error
)

// Config is what a Client needs.
type Config struct {
	Port string
	Slot int           // External scoreboard slot, from 1 as the licence numbers them
	Host func() string // the game server's address; "" while it is not known
	// Wanted reports whether a game is on.
	Wanted func() bool
}

// Status is how the connection stands.
type Status struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// UnreadFields names the player fields of a scoreboard whose alias or
	// score could not be found.
	UnreadFields []string `json:"unread_fields,omitempty"`
}

// Client keeps the latest scoreboard.
type Client struct {
	cfg Config

	// Timings, fields so tests can shorten them.
	tick       time.Duration // how often to look whether a game is on
	linger     time.Duration // keep reading this long after a game, for the final scores
	silence    time.Duration // no scoreboard for this long during a game is a failure
	retryFirst time.Duration
	retryMax   time.Duration
	relog      time.Duration // a failure that comes and goes is logged once in this long

	mu     sync.Mutex
	board  *Board
	status Status

	// The rest is for Run's goroutine only.

	lastWanted time.Time
	// playing is wanted's last answer, and since when it has been true.
	playing      bool
	playingSince time.Time

	// The last failure, and when each was last logged. quiet is set while one
	// that keeps coming back is being kept out of the log.
	lastErr  string
	loggedAt map[string]time.Time
	quiet    bool

	// What has been logged about this game's scoreboards.
	saidPlayers, saidEmpty bool
	// emptySince is when a game's scoreboards began to come without players.
	emptySince time.Time
	// sawPlaying is set once a player was marked as playing.
	sawPlaying bool
}

// New makes a Client. Nothing connects until Run.
func New(cfg Config) *Client {
	return &Client{
		cfg:        cfg,
		tick:       time.Second,
		linger:     30 * time.Second,
		silence:    time.Minute,
		retryFirst: 15 * time.Second,
		retryMax:   5 * time.Minute,
		relog:      time.Hour,
		loggedAt:   map[string]time.Time{},
		status:     Status{State: StateWaiting},
	}
}

// Latest is the last scoreboard received. Between games it is the last game's.
func (c *Client) Latest() (Board, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.board == nil {
		return Board{}, false
	}
	return *c.board, true
}

// Status reports how the connection stands.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Run holds the slot and follows each game's scoreboard until ctx ends. It
// returns once the slot has been given back.
func (c *Client) Run(ctx context.Context) {
	log.Printf("[agent] scoreboard: on, using External slot %d; it stays connected between games", c.cfg.Slot)
	retry := c.retryFirst
	for ctx.Err() == nil {
		// Not found yet, in auto mode: there is nothing to connect to.
		if c.host() == "" {
			sleep(ctx, c.tick)
			continue
		}
		began := time.Now()
		connected, err := c.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			continue
		}
		// One that lasted was a working connection, not another failed try.
		if connected && time.Since(began) > c.silence {
			retry = c.retryFirst
		}
		c.setState(StateFailed, err.Error())
		c.logFailure(connected, err)
		// A slot in use, or a licence without one, does not change by asking
		// again sooner. A game starting is worth asking for straight away.
		if c.pause(ctx, retry) {
			retry = c.retryFirst
		} else if retry *= 2; retry > c.retryMax {
			retry = c.retryMax
		}
	}
}

// logFailure logs a failure, unless it only repeats: a venue that is switched
// off overnight, or a game server that keeps dropping the connection, must not
// fill the log.
func (c *Client) logFailure(connected bool, err error) {
	what := err.Error()
	if !connected && what == c.lastErr {
		return
	}
	c.lastErr = what
	at, before := c.loggedAt[what]
	if c.quiet = before && time.Since(at) < c.relog; c.quiet {
		return
	}
	c.loggedAt[what] = time.Now()
	log.Printf("[agent] scoreboard: External slot %d: %v (trying again)", c.cfg.Slot, err)
}

// pause waits for d, or until a game starts, and reports whether one did.
func (c *Client) pause(ctx context.Context, d time.Duration) bool {
	was := c.wanted()
	for end := time.Now().Add(d); ctx.Err() == nil && time.Now().Before(end); {
		sleep(ctx, min(c.tick, time.Until(end)))
		is := c.wanted()
		if is && !was {
			return true
		}
		was = is
	}
	return false
}

func (c *Client) host() string { return strings.TrimSpace(c.cfg.Host()) }

// wanted is Config.Wanted, held true for linger after it was last so. When a
// game starts, what was logged about the last one is forgotten.
func (c *Client) wanted() bool {
	now := time.Now()
	is := c.cfg.Wanted()
	if is {
		c.lastWanted = now
	} else {
		is = !c.lastWanted.IsZero() && now.Sub(c.lastWanted) < c.linger
	}
	if is && !c.playing {
		c.playingSince = now
		c.newGame()
	}
	c.playing = is
	return is
}

func (c *Client) newGame() {
	c.saidPlayers, c.saidEmpty, c.sawPlaying = false, false, false
	c.emptySince = time.Time{}
}

// session connects, takes the slot and keeps each game's snapshots until ctx
// ends (nil), the game server is found at another address (nil) or something
// fails. connected reports whether it got the slot.
//
// Between games nothing need arrive. A game server that has gone without
// closing the connection is found by TCP keep-alive, which Go's Dialer has on.
func (c *Client) session(ctx context.Context) (connected bool, err error) {
	host := c.host()
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, c.cfg.Port))
	if err != nil {
		return false, fmt.Errorf("could not connect: %w", err)
	}
	defer conn.Close()

	// One reader for the connection: replies and snapshots share it. done
	// ends it when nobody is listening any more.
	msgs := make(chan fields)
	readErr := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			raw, err := ozoneproto.ReadFrameWith(token, conn)
			if err != nil {
				readErr <- err
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			f, _ := fieldsOf(m)
			select {
			case msgs <- f:
			case <-done:
				return
			}
		}
	}()

	send := func(cmd map[string]any, timeout time.Duration) error {
		body, err := json.Marshal(cmd)
		if err != nil {
			return err
		}
		_ = conn.SetWriteDeadline(time.Now().Add(timeout))
		_, err = conn.Write(ozoneproto.FrameWith(token, body))
		return err
	}
	gone := false // the connection is lost, and the slot with it
	// await waits for the reply to cmd, keeping any snapshot that comes first.
	await := func(ctx context.Context, cmd string, timeout time.Duration) (fields, error) {
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		for {
			select {
			case m := <-msgs:
				if isSnapshot(m) {
					c.keep(m)
				} else if echo := m.text("command"); echo == "" || echo == cmd {
					return m, nil
				}
			case err := <-readErr:
				gone = true
				return nil, lost(err)
			case <-deadline.C:
				return nil, fmt.Errorf("no answer to %s", cmd)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}

	// The licence numbers the slots from 1, the wire from 0.
	acquire := map[string]any{"command": cmdAcquire, "instance": c.cfg.Slot - 1, "release": false}
	// From here the slot may be ours, whatever happens next, so give it back
	// on every way out. A fresh context: the slot matters most when ctx ended.
	defer func() {
		acquire["release"] = true
		if !gone && send(acquire, releaseTimeout) == nil {
			_, failed := await(context.Background(), cmdAcquire, releaseTimeout)
			if connected && failed == nil {
				log.Printf("[agent] scoreboard: disconnected, External slot %d given back", c.cfg.Slot)
			}
		}
	}()
	if err := send(acquire, replyTimeout); err != nil {
		return connected, fmt.Errorf("could not ask for a scoreboard slot: %w", err)
	}
	reply, err := await(ctx, cmdAcquire, replyTimeout)
	if err != nil {
		return connected, ended(ctx, err)
	}
	if isFalse(reply["acquire_status"]) || isFalse(reply["command_status"]) {
		return connected, fmt.Errorf("the game server refused External scoreboard slot %d: it is not in the licence, or a screen is using it", c.cfg.Slot)
	}
	if err := send(map[string]any{"command": cmdRegister, "event": eventFull, "register": true}, replyTimeout); err != nil {
		return connected, fmt.Errorf("could not ask for the scoreboard: %w", err)
	}
	// Its status is not read: false can mean only that nothing changed. A
	// scoreboard that never comes is caught by the silence check below.
	if _, err = await(ctx, cmdRegister, replyTimeout); err != nil {
		return connected, ended(ctx, err)
	}
	connected = true
	c.setState(StateConnected, "")
	if !c.quiet {
		c.newGame() // so the log says again that scores are arriving
		log.Printf("[agent] scoreboard: connected to %s on External slot %d", conn.RemoteAddr(), c.cfg.Slot)
	}

	tick := time.NewTicker(c.tick)
	defer tick.Stop()
	heard := time.Now()
	for {
		select {
		case m := <-msgs:
			if isSnapshot(m) {
				heard = time.Now()
				c.keep(m)
			}
		case err := <-readErr:
			gone = true
			return connected, lost(err)
		case <-tick.C:
			if h := c.host(); h != "" && h != host {
				return connected, nil
			}
			// Counted from the game's start: silence before it is no fault.
			if c.wanted() && c.cfg.Wanted() && time.Since(heard) > c.silence && time.Since(c.playingSince) > c.silence {
				return connected, errors.New("connected, but the game server sent no scoreboard")
			}
		case <-ctx.Done():
			return connected, nil
		}
	}
}

// ended is nil when err only says that ctx ended.
func ended(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// lost is a dropped connection, without the port numbers that would make each
// one read as a new problem.
func lost(err error) error {
	var op *net.OpError
	if errors.As(err, &op) {
		err = op.Err
	}
	return fmt.Errorf("connection lost: %w", err)
}

// keep stores a game's snapshot. Between games, and when it has no players, it
// is not kept: the last game's final scores stay up.
func (c *Client) keep(m fields) {
	if !c.wanted() {
		return
	}
	b, unread := parseBoard(m, time.Now())
	if len(b.Players) == 0 {
		// No players is normal before a game and for its first seconds, while
		// the packs join (seen live: 15 s). Only longer than that is a fault.
		if c.saidEmpty || c.saidPlayers || (b.ServerMode != nil && *b.ServerMode != modeInProgress) {
			return
		}
		if c.emptySince.IsZero() {
			c.emptySince = time.Now()
		}
		if time.Since(c.emptySince) > c.silence {
			c.saidEmpty = true
			log.Printf("[agent] scoreboard: the game server sent a scoreboard with no players the agent could read: %s", layout(m))
		}
		return
	}
	if b.unmarked && c.sawPlaying {
		// The game is over and everyone has stopped playing: the scores of
		// those who played stay up.
		return
	}
	c.sawPlaying = c.sawPlaying || !b.unmarked
	if !c.saidPlayers {
		c.saidPlayers = true
		note := ""
		if b.unmarked {
			note = "; none is marked as playing, so everyone listed is shown"
		}
		log.Printf("[agent] scoreboard: receiving scores for %d players so far%s", len(b.Players), note)
	}
	c.mu.Lock()
	first := len(unread) > 0 && len(c.status.UnreadFields) == 0
	c.board, c.status.UnreadFields = &b, unread
	c.mu.Unlock()
	if first {
		log.Printf("[agent] scoreboard: could not find every player's alias or score; the game server sent the fields %s", strings.Join(unread, ", "))
	}
}

func (c *Client) setState(state, problem string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.State, c.status.Error = state, problem
}

// isFalse reports an explicit no. A field that is absent is not one.
func isFalse(v any) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return strings.EqualFold(x, "false") || x == "0"
	}
	return false
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
