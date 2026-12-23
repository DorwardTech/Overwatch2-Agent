// Package scoreboard reads the game server's live scoreboard (TCP 12127) and
// keeps the latest one: each player's alias, score and team.
//
// The game server lets only as many scoreboards connect as the venue's licence
// has External scoreboard slots, and the venue's own screens use the same
// slots. So the agent takes one only when it is switched on, only while a game
// is on, and gives it back as soon as the game is over or the agent stops.
//
// It asks for one thing, the snapshot the game server sends every second
// during a game, and sends nothing else while players are on the field.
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
	StateWaiting   = "waiting"   // no game on: not connected, no slot held
	StateConnected = "connected" // holding a slot
	StateFailed    = "failed"    // a game is on, but there is no scoreboard; see Error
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
	linger     time.Duration // stay connected this long after a game, for the final scores
	silence    time.Duration // no scoreboard for this long during a game is a failure
	retryFirst time.Duration
	retryMax   time.Duration

	mu     sync.Mutex
	board  *Board
	status Status

	lastWanted time.Time // Run goroutine only

	// What this connection has logged about its scoreboards; session's
	// goroutine only.
	saidPlayers, saidEmpty bool
	// emptySince is when a game's scoreboards began to come without players.
	emptySince time.Time
	// sawPlaying is set once a player was marked as playing.
	sawPlaying bool
}

// New makes a Client. Nothing connects until Run sees a game.
func New(cfg Config) *Client {
	return &Client{
		cfg:        cfg,
		tick:       time.Second,
		linger:     30 * time.Second,
		silence:    time.Minute,
		retryFirst: 15 * time.Second,
		retryMax:   5 * time.Minute,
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

// Run follows each game's scoreboard until ctx ends. It returns once the slot
// has been given back.
func (c *Client) Run(ctx context.Context) {
	// Between games nothing connects, so say now which slot it will be.
	log.Printf("[agent] scoreboard: on, using External slot %d; it connects when a game starts", c.cfg.Slot)
	retry := c.retryFirst
	lastErr := ""
	for ctx.Err() == nil {
		if !c.wanted() {
			c.setState(StateWaiting, "")
			retry, lastErr = c.retryFirst, ""
			sleep(ctx, c.tick)
			continue
		}
		connected, got, err := c.session(ctx)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if got {
			retry = c.retryFirst
		}
		c.setState(StateFailed, err.Error())
		// The same failure again is logged only if it had connected since.
		if connected || err.Error() != lastErr {
			lastErr = err.Error()
			log.Printf("[agent] scoreboard: External slot %d: %v (trying again during games)", c.cfg.Slot, err)
		}
		// A slot in use, or a licence without one, does not change by asking
		// again sooner.
		sleep(ctx, retry)
		if retry *= 2; retry > c.retryMax {
			retry = c.retryMax
		}
	}
}

// wanted is Config.Wanted, held true for linger after it was last so.
func (c *Client) wanted() bool {
	now := time.Now()
	if c.cfg.Wanted() {
		c.lastWanted = now
		return true
	}
	return !c.lastWanted.IsZero() && now.Sub(c.lastWanted) < c.linger
}

// session connects, takes the slot and keeps every snapshot until the game is
// over (nil), ctx ends (nil) or something fails. connected reports whether it
// got the slot, and got whether any snapshot arrived.
func (c *Client) session(ctx context.Context) (connected, got bool, err error) {
	host := strings.TrimSpace(c.cfg.Host())
	if host == "" {
		return false, false, errors.New("the game server's address is not known yet")
	}
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(host, c.cfg.Port))
	if err != nil {
		return false, false, fmt.Errorf("could not connect: %w", err)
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
	// await waits for the reply to cmd, keeping any snapshot that comes first.
	await := func(ctx context.Context, cmd string, timeout time.Duration) (fields, error) {
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		for {
			select {
			case m := <-msgs:
				if isSnapshot(m) {
					got = c.keep(m) || got
				} else if echo := m.text("command"); echo == "" || echo == cmd {
					return m, nil
				}
			case err := <-readErr:
				return nil, fmt.Errorf("connection lost: %w", err)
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
		if send(acquire, releaseTimeout) == nil {
			_, gone := await(context.Background(), cmdAcquire, releaseTimeout)
			if connected && gone == nil {
				log.Printf("[agent] scoreboard: disconnected, External slot %d given back", c.cfg.Slot)
			}
		}
	}()
	if err := send(acquire, replyTimeout); err != nil {
		return connected, got, fmt.Errorf("could not ask for a scoreboard slot: %w", err)
	}
	reply, err := await(ctx, cmdAcquire, replyTimeout)
	if err != nil {
		return connected, got, ended(ctx, err)
	}
	if isFalse(reply["acquire_status"]) || isFalse(reply["command_status"]) {
		return connected, got, fmt.Errorf("the game server refused External scoreboard slot %d: it is not in the licence, or a screen is using it", c.cfg.Slot)
	}
	if err := send(map[string]any{"command": cmdRegister, "event": eventFull, "register": true}, replyTimeout); err != nil {
		return connected, got, fmt.Errorf("could not ask for the scoreboard: %w", err)
	}
	// Its status is not read: false can mean only that nothing changed. A
	// scoreboard that never comes is caught by the silence check below.
	if _, err = await(ctx, cmdRegister, replyTimeout); err != nil {
		return connected, got, ended(ctx, err)
	}
	connected = true
	c.saidPlayers, c.saidEmpty, c.sawPlaying = false, false, false
	c.emptySince = time.Time{}
	c.setState(StateConnected, "")
	log.Printf("[agent] scoreboard: connected to %s on External slot %d", conn.RemoteAddr(), c.cfg.Slot)

	tick := time.NewTicker(c.tick)
	defer tick.Stop()
	heard := time.Now()
	for {
		select {
		case m := <-msgs:
			if isSnapshot(m) {
				heard = time.Now()
				got = c.keep(m) || got
			}
		case err := <-readErr:
			return connected, got, fmt.Errorf("connection lost: %w", err)
		case <-tick.C:
			if !c.wanted() {
				return connected, got, nil
			}
			if c.cfg.Wanted() && time.Since(heard) > c.silence {
				return connected, got, errors.New("connected, but the game server sent no scoreboard")
			}
		case <-ctx.Done():
			return connected, got, nil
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

// keep stores a snapshot. One with no players is not kept: between games the
// last game's final scores stay up.
func (c *Client) keep(m fields) bool {
	b, unread := parseBoard(m, time.Now())
	if len(b.Players) == 0 {
		// No players is normal before a game and for its first seconds, while
		// the packs join (seen live: 15 s). Only longer than that is a fault.
		if c.saidEmpty || c.saidPlayers || (b.ServerMode != nil && *b.ServerMode != modeInProgress) {
			return false
		}
		if c.emptySince.IsZero() {
			c.emptySince = time.Now()
		}
		if time.Since(c.emptySince) > c.silence {
			c.saidEmpty = true
			log.Printf("[agent] scoreboard: the game server sent a scoreboard with no players the agent could read: %s", layout(m))
		}
		return false
	}
	if b.unmarked && c.sawPlaying {
		// The game is over and everyone has stopped playing: the scores of
		// those who played stay up.
		return false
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
	return true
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
