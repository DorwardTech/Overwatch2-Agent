// Package busevents keeps what the game server announces on its message bus
// and delivers it to central.
//
// The events sit in one bounded list, oldest first, that serves two readers:
// the admin API reads the recent ones, and the delivery loop sends the ones
// central has not had yet. An outage therefore costs nothing until the list
// is full, when the oldest go. It lives in memory and is written to disk when
// the agent stops, so a restart loses neither.
//
// Players' names and card codes are taken out before an event is kept (see
// redact), so neither the list, the file nor central ever holds one.
package busevents

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"overwatch/agent/internal/msgbus"
	"overwatch/agent/internal/push"
)

const (
	// maxEvents bounds the list. A busy game announces a few hundred events,
	// so this holds a day or more of trading in a few megabytes.
	maxEvents = 10000
	// batchSize is the most events sent at once; central takes up to 500.
	batchSize = 250

	flushInterval = 5 * time.Second
	retryBase     = 15 * time.Second
	retryMax      = 5 * time.Minute
)

// Event is one announcement, as kept, served and sent.
type Event struct {
	// Seq identifies the event at this venue and only ever rises, across
	// restarts too: it is the time in microseconds, or one more than the last
	// where that is higher. Readers use it to ask for what came after.
	Seq  int64     `json:"seq"`
	At   time.Time `json:"at"`
	Code int       `json:"code"`
	// Game is the number of the game being played, or null outside one (or
	// when the agent started part-way through).
	Game *int `json:"game"`
	// Args are the announcement's values in order, with null where a player's
	// name or a card's code was. Null when they could not be read safely.
	Args []any `json:"args"`
}

// Forwarder delivers a batch to central. *push.Pusher satisfies it.
type Forwarder interface {
	PushBusEvents(payload []byte, idempotencyKey string) error
}

// Recorder is the list and its delivery loop.
type Recorder struct {
	fwd     Forwarder
	version string
	file    string // "" keeps the list in memory only
	max     int
	now     func() time.Time

	mu       sync.Mutex
	events   []Event
	last     int64 // the newest Seq given out
	sent     int64 // central has everything up to here
	game     *int  // the game being played
	recorded int64 // since the agent started
	dropped  int64 // removed before central had them, since the agent started
}

// New builds a recorder and restores the list saved in file.
func New(fwd Forwarder, version, file string) *Recorder {
	r := &Recorder{fwd: fwd, version: version, file: file, max: maxEvents, now: time.Now}
	if file != "" {
		if err := r.load(); err != nil {
			log.Printf("[agent] bus events: restore failed: %v", err)
		} else if n := r.unsent(); n > 0 {
			log.Printf("[agent] bus events: restored %d unsent event(s) from %s", n, file)
		}
	}
	return r
}

// Record keeps one event.
func (r *Recorder) Record(ev msgbus.Event) {
	args, _ := redact(ev.Code, ev.Args)

	r.mu.Lock()
	defer r.mu.Unlock()
	if n, ok := ev.GameNumber(); ok {
		r.game = &n
	}
	now := r.now()
	r.last = max(r.last+1, now.UnixMicro())
	r.events = append(r.events, Event{Seq: r.last, At: now.UTC(), Code: ev.Code, Game: r.game, Args: args})
	r.recorded++
	if ev.Code == msgbus.EventIdle || ev.Code == msgbus.EventGameAbort {
		r.game = nil
	}
	r.trimLocked()
}

func (r *Recorder) trimLocked() {
	over := len(r.events) - r.max
	if over <= 0 {
		return
	}
	for _, e := range r.events[:over] {
		if e.Seq > r.sent {
			r.dropped++
		}
	}
	r.events = r.events[over:]
}

// Page is one read of the list.
type Page struct {
	Events []Event `json:"events"`
	// NextSince is the since to ask for next.
	NextSince int64 `json:"next_since"`
	// Gap is true when events after since had already been removed.
	Gap bool `json:"gap"`
}

// Since returns up to limit events after since, oldest first. A since of 0
// means the newest limit events instead, still oldest first.
func (r *Recorder) Since(since int64, limit int) Page {
	r.mu.Lock()
	defer r.mu.Unlock()

	p := Page{Events: []Event{}, NextSince: max(since, 0)}
	from := r.afterLocked(since)
	if since <= 0 {
		from = max(0, len(r.events)-limit)
	} else if from == 0 && len(r.events) > 0 && len(r.events) >= r.max {
		p.Gap = r.events[0].Seq > since
	}
	p.Events = append(p.Events, r.events[from:min(len(r.events), from+limit)]...)
	if n := len(p.Events); n > 0 {
		p.NextSince = p.Events[n-1].Seq
	}
	return p
}

// afterLocked is the index of the first event newer than seq.
func (r *Recorder) afterLocked(seq int64) int {
	i := len(r.events)
	for i > 0 && r.events[i-1].Seq > seq {
		i--
	}
	return i
}

func (r *Recorder) unsent() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events) - r.afterLocked(r.sent)
}

// Status is a summary for the admin overview.
func (r *Recorder) Status() map[string]any {
	unsent := r.unsent()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := map[string]any{
		"kept":          len(r.events),
		"unsent":        unsent,
		"recorded":      r.recorded,
		"dropped":       r.dropped,
		"last_event_at": nil,
	}
	if n := len(r.events); n > 0 {
		s["last_event_at"] = r.events[n-1].At
	}
	return s
}

// Run sends events to central until ctx ends.
func (r *Recorder) Run(ctx context.Context) {
	wait, retry := flushInterval, retryBase
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err := r.flush(ctx); err != nil {
			log.Printf("[agent] bus events: not delivered, %d waiting: %v (retry in %s)", r.unsent(), err, retry)
			wait, retry = retry, min(retry*2, retryMax)
			continue
		}
		wait, retry = flushInterval, retryBase
	}
}

// flush sends everything central has not had, oldest first.
func (r *Recorder) flush(ctx context.Context) error {
	for ctx.Err() == nil {
		r.mu.Lock()
		from := r.afterLocked(r.sent)
		batch := append([]Event(nil), r.events[from:min(len(r.events), from+batchSize)]...)
		r.mu.Unlock()
		if len(batch) == 0 {
			return nil
		}
		payload, err := json.Marshal(map[string]any{
			"events": batch,
			"agent":  map[string]any{"version": r.version},
		})
		if err != nil {
			return err
		}
		upTo := batch[len(batch)-1].Seq
		if err := r.fwd.PushBusEvents(payload, "bus-"+strconv.FormatInt(upTo, 10)); err != nil {
			if !push.Unsendable(err) {
				return err
			}
			// Central will refuse these every time, and newer ones wait
			// behind them.
			log.Printf("[agent] bus events: central refused %d event(s), skipping them: %v", len(batch), err)
		}
		r.mu.Lock()
		r.sent = max(r.sent, upTo)
		r.mu.Unlock()
	}
	return nil
}

// saved is the file's contents.
type saved struct {
	Sent   int64   `json:"sent"`
	Events []Event `json:"events"`
}

// Save writes the list to disk, for the next start.
func (r *Recorder) Save() {
	if r.file == "" {
		return
	}
	r.mu.Lock()
	data, err := json.Marshal(saved{Sent: r.sent, Events: r.events})
	r.mu.Unlock()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(r.file), 0o755)
	}
	tmp := r.file + ".tmp"
	if err == nil {
		err = os.WriteFile(tmp, data, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, r.file)
	}
	if err != nil {
		log.Printf("[agent] bus events: save failed: %v", err)
	}
}

func (r *Recorder) load() error {
	data, err := os.ReadFile(r.file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var s saved
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events, r.sent, r.last = s.Events, s.Sent, s.Sent
	if n := len(r.events); n > 0 {
		r.last = max(r.last, r.events[n-1].Seq)
	}
	r.trimLocked()
	return nil
}
