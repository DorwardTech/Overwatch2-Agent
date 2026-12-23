package ozonesim

import (
	"encoding/json"
	"net"
	"sync"
	"time"

	"overwatch/agent/internal/ozoneproto"
)

const scoreboardToken = 0x32

// Scoreboard is a fake scoreboard API with one External slot, instance 0. A
// client holding it that has registered evt_full is sent Snapshot every Every.
type Scoreboard struct {
	Every time.Duration

	mu       sync.Mutex
	ln       net.Listener
	holder   net.Conn
	refuse   bool
	snapshot map[string]any
	acquired int
	released int
}

// NewScoreboard creates a scoreboard with nothing to show.
func NewScoreboard() *Scoreboard { return &Scoreboard{Every: time.Second} }

// Start listens on 127.0.0.1:<port>. Use port 0 for an ephemeral port.
func (s *Scoreboard) Start(port int) error {
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return nil
}

// Addr returns the bound address (host:port).
func (s *Scoreboard) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ln.Addr().String()
}

// Close stops the listener.
func (s *Scoreboard) Close() error { return s.ln.Close() }

// Show sets the evt_full data to send; nil sends none.
func (s *Scoreboard) Show(data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshot = data
}

// Refuse makes every request for the slot fail, as when a screen holds it.
func (s *Scoreboard) Refuse(refuse bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = refuse
}

// Drop closes the connection holding the slot, as a restart would.
func (s *Scoreboard) Drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holder != nil {
		_ = s.holder.Close()
	}
}

// Slots returns how many times the slot was taken and given back.
func (s *Scoreboard) Slots() (acquired, released int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquired, s.released
}

func (s *Scoreboard) serve(conn net.Conn) {
	defer conn.Close()
	var write sync.Mutex
	send := func(command string, ok bool, data any) error {
		s.mu.Lock()
		holds := s.holder == conn
		s.mu.Unlock()
		body, err := json.Marshal(map[string]any{
			"acquire_status": holds, "command": command, "command_status": ok, "command_data": data,
		})
		if err != nil {
			return err
		}
		write.Lock()
		defer write.Unlock()
		_, err = conn.Write(ozoneproto.FrameWith(scoreboardToken, body))
		return err
	}
	done := make(chan struct{})
	defer close(done)
	defer func() {
		s.mu.Lock()
		if s.holder == conn {
			s.holder = nil
		}
		s.mu.Unlock()
	}()

	for {
		raw, err := ozoneproto.ReadFrameWith(scoreboardToken, conn)
		if err != nil {
			return
		}
		var req struct {
			Command  string `json:"command"`
			Instance int    `json:"instance"`
			Release  bool   `json:"release"`
			Event    string `json:"event"`
		}
		if json.Unmarshal(raw, &req) != nil {
			continue
		}
		ok := true
		s.mu.Lock()
		switch {
		case req.Command == "cmd_acquire_instance" && req.Release:
			if ok = s.holder == conn; ok {
				s.holder = nil
				s.released++
			}
		case req.Command == "cmd_acquire_instance":
			if ok = !s.refuse && s.holder == nil && req.Instance == 0; ok {
				s.holder = conn
				s.acquired++
			}
		case req.Command == "cmd_register_events" && req.Event == "evt_full":
			go s.feed(conn, send, done)
		default:
			ok = false
		}
		s.mu.Unlock()
		if send(req.Command, ok, nil) != nil {
			return
		}
	}
}

func (s *Scoreboard) feed(conn net.Conn, send func(string, bool, any) error, done <-chan struct{}) {
	t := time.NewTicker(s.Every)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			s.mu.Lock()
			data, holds := s.snapshot, s.holder == conn
			s.mu.Unlock()
			if data != nil && holds && send("evt_full", true, data) != nil {
				return
			}
		}
	}
}
