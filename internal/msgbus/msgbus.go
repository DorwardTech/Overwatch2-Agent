// Package msgbus is a client for O-Zone's External Message Bus (TCP 12111). The
// bus is transmit-only: O-Zone pushes "[code, arg, ...]" strings. Every event
// can be kept and shared (see internal/busevents), and with ENABLE_MSG_BUS the
// game lifecycle events (idle/start/abort/finish) also drive the agent's
// game-state machine, which is the primary signal for idle-gating print-server
// access (with WS SERVERMODE as a backstop).
//
// See Project-Lattice/Init-Resources/ExternalMessageBusAPI.MD for the full event
// table; the codes below are the lifecycle subset the agent acts on.
package msgbus

import (
	"context"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Lifecycle event codes (ExternalMessageBusAPI.MD §"Game Events").
const (
	EventIdle          = 1000
	EventGameStart     = 1001
	EventGameAbort     = 1002
	EventGameFinish    = 1003
	EventGameName      = 1004
	EventTimeRemaining = 1005
	EventTeamAdded     = 1006
	EventTeamWinning   = 1007
	EventPreGame       = 1012
	EventPostGame      = 1013
)

// Event is one parsed message-bus line.
type Event struct {
	Code int
	Args []string
	Raw  string
}

// GameNumber returns the game number argument of a GAME_START event, if present.
func (e Event) GameNumber() (int, bool) {
	if e.Code != EventGameStart || len(e.Args) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(e.Args[0]))
	if err != nil {
		return 0, false
	}
	return n, true
}

// Parse parses one bus line, e.g. "[1001, 4, -1]" -> {Code:1001, Args:["4","-1"]}.
func Parse(line string) (Event, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "[") || !strings.HasSuffix(line, "]") {
		return Event{}, false
	}
	inner := strings.TrimSpace(line[1 : len(line)-1])
	if inner == "" {
		return Event{}, false
	}
	parts := strings.Split(inner, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	code, err := strconv.Atoi(parts[0])
	if err != nil {
		return Event{}, false
	}
	return Event{Code: code, Args: parts[1:], Raw: line}, true
}

// Client is a reconnecting Message Bus consumer.
type Client struct {
	mu        sync.Mutex
	host      string
	port      string
	handler   func(Event)
	connected atomic.Bool
}

// New creates a client that calls handler for each parsed event. host may be
// empty when the game server's address is not known yet; SetHost then sets it
// before Run.
func New(host, port string, handler func(Event)) *Client {
	return &Client{host: host, port: port, handler: handler}
}

// SetHost sets the game server's address. Call it before Run.
func (c *Client) SetHost(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.host = host
}

// Connected reports whether the bus is currently connected.
func (c *Client) Connected() bool { return c.connected.Load() }

// Run connects and consumes events until ctx is cancelled, reconnecting with
// capped exponential backoff. The bus is best-effort: failures never stop the
// agent, they just fall back to SERVERMODE-based gating.
func (c *Client) Run(ctx context.Context) {
	c.mu.Lock()
	host, port := c.host, c.port
	c.mu.Unlock()
	// An empty host would dial this computer, which on a game server's own PC
	// is the real bus: an address not yet chosen is never dialled.
	if strings.TrimSpace(host) == "" {
		log.Print("[agent] message bus not started: no game server address")
		return
	}
	addr := net.JoinHostPort(host, port)
	backoff := time.Second
	for ctx.Err() == nil {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
		if err != nil {
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}
		log.Printf("[agent] message bus connected (%s)", addr)
		c.connected.Store(true)
		since := time.Now()
		c.consume(ctx, conn)
		c.connected.Store(false)
		_ = conn.Close()
		// A connection that lasted starts the wait again. One closed straight
		// away keeps growing it, so a server that turns us away is not
		// dialled in a tight loop.
		if time.Since(since) > maxBackoff {
			backoff = time.Second
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff)
	}
}

func (c *Client) consume(ctx context.Context, conn net.Conn) {
	// Close the connection when the context ends so the blocking scan returns.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	var s splitter
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		s.feed(buf[:n], func(msg string) {
			if ev, ok := Parse(msg); ok {
				c.handler(ev)
			}
		})
		if err != nil {
			return
		}
	}
}

// maxMessage bounds one message. The longest is a handful of short fields.
const maxMessage = 64 << 10

// splitter cuts the bus's byte stream into "[...]" messages. Only the
// brackets are promised: messages may be on their own lines or run together,
// and a read may end anywhere inside one. Anything outside brackets is
// skipped, and a message past maxMessage is dropped.
type splitter struct {
	buf  []byte
	open bool
}

func (s *splitter) feed(b []byte, emit func(string)) {
	for _, c := range b {
		switch {
		case !s.open:
			if c == '[' {
				s.open = true
				s.buf = append(s.buf[:0], c)
			}
		case c == ']':
			s.open = false
			emit(string(append(s.buf, c)))
		case len(s.buf) >= maxMessage:
			s.open = false
		default:
			s.buf = append(s.buf, c)
		}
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

// maxBackoff caps the wait between connection attempts.
const maxBackoff = 30 * time.Second

func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}
