package app

import (
	"errors"
	"log"
	"time"

	"overwatch/agent/internal/ozone"
)

// Find a pack: central's find_pack command selects one pack on the game server
// so staff can pick it out, or deselects it again. It is meant for use during a
// game: somebody watching the scoreboard taps a player to see which vest is
// theirs.
//
// Only the poll loop may use the game server link, so the command goroutine
// hands it the request and waits.

const (
	// How often to ask central for find_pack requests. Somebody is standing
	// there waiting, so far more often than for other commands; less so
	// between games.
	findCheckInGame = 3 * time.Second
	findCheckIdle   = 10 * time.Second
	// findHandover is how long a request waits for the poll loop to take it. A
	// poll in progress is over well within it; a link that is down is not.
	findHandover = 15 * time.Second
	// findRecheck is the pause before the pack list is read a second time, for
	// a game server that takes a moment to show the change.
	findRecheck = time.Second
	// litFor is how long a pack stays lit when nobody turns it off.
	litFor = 5 * time.Minute
	// putOutTries is how many polls in a row try to turn a pack off.
	putOutTries = 3
)

// litPack is a pack this agent lit up. One lit during a game goes out with it.
// A pack selected on the game server by anyone else is never touched.
type litPack struct {
	until  time.Time
	inGame bool
	tries  int
}

type findRequest struct {
	pack int
	on   bool
	done chan findResult // buffered: the poll loop never waits on it
}

// findResult is a find_pack outcome: its ack status, and what central is told.
type findResult struct {
	status string
	detail map[string]any
}

// Reasons a find_pack command failed, which central puts into words.
const (
	findInvalid      = "invalid"
	findNotConnected = "game_server_unreachable"
	findNoPack       = "pack_not_connected"
	findRefused      = "refused"
	findUnconfirmed  = "not_confirmed"
)

func findFailed(reason string) findResult {
	return findResult{"failed", map[string]any{"reason": reason}}
}

// findPack runs a find_pack command. It is never deferred: a pack lighting up
// long after somebody asked helps nobody.
func (a *App) findPack(payload map[string]any) (string, map[string]any) {
	pack := toInt(payload["pack"])
	on, ok := payload["on"].(bool)
	if pack <= 0 || !ok {
		r := findFailed(findInvalid)
		return r.status, r.detail
	}

	req := findRequest{pack: pack, on: on, done: make(chan findResult, 1)}
	select {
	case a.findRequests <- req:
		r := <-req.done
		return r.status, r.detail
	case <-time.After(findHandover):
		r := findFailed(findNotConnected)
		return r.status, r.detail
	}
}

// lightPack does the work of a find request on the game server link. The error
// is the link failing, which ends the connection.
func (a *App) lightPack(client *ozone.Client, req findRequest) (findResult, error) {
	if a.otherServerAtOurAddress() {
		return findFailed(findNotConnected), nil
	}

	var refused *ozone.RefusedError
	err := client.SelectPack(req.pack, req.on)
	switch {
	case errors.As(err, &refused):
		log.Printf("[agent] find pack: pack %d: %v", req.pack, err)
		r := findFailed(findRefused)
		r.detail["error"] = err.Error()
		return r, nil
	case err != nil && !errors.Is(err, ozone.ErrNoReply):
		return findFailed(findNotConnected), err
	}

	// Asked for, so to be put out again, whether or not it can be confirmed.
	if req.on {
		a.lit[req.pack] = &litPack{until: time.Now().Add(litFor), inGame: a.inGame()}
	}

	for try := 0; ; try++ {
		pack, err := a.readPack(client, req.pack)
		if err != nil {
			return findFailed(findNotConnected), err
		}
		if pack == nil || !truthy(pack["CONNECTED"]) {
			return findFailed(findNoPack), nil
		}
		if truthy(pack["SELECTED"]) == req.on {
			if !req.on {
				delete(a.lit, req.pack)
			}
			return findResult{"acked", map[string]any{"pack": req.pack, "on": req.on}}, nil
		}
		if try == 1 {
			log.Printf("[agent] find pack: the game server didn't show pack %d as changed", req.pack)
			return findFailed(findUnconfirmed), nil
		}
		time.Sleep(findRecheck)
	}
}

// putOut turns off the packs this agent lit whose time is up or whose game has
// ended, or with all, every one of them. The error is the link failing.
func (a *App) putOut(client *ozone.Client, now time.Time, all bool) error {
	for id, l := range a.lit {
		if !all && now.Before(l.until) && (!l.inGame || a.inGame()) {
			continue
		}
		var refused *ozone.RefusedError
		err := client.SelectPack(id, false)
		if err != nil && !errors.Is(err, ozone.ErrNoReply) && !errors.As(err, &refused) {
			return err
		}
		if all {
			delete(a.lit, id)
			continue
		}
		pack, err := a.readPack(client, id)
		if err != nil {
			return err
		}
		if pack == nil || !truthy(pack["SELECTED"]) {
			delete(a.lit, id)
			log.Printf("[agent] find pack: pack %d turned off again", id)
			continue
		}
		if l.tries++; l.tries >= putOutTries {
			delete(a.lit, id)
			log.Printf("[agent] find pack: couldn't turn pack %d off; turn it off from Overwatch or at the game server", id)
		}
	}
	return nil
}

// processFinds runs the find_pack requests waiting at central.
func (a *App) processFinds() {
	if !a.findBusy.CompareAndSwap(false, true) {
		return
	}
	defer a.findBusy.Store(false)

	cmds, err := a.pusher.FetchCommandsOf("find_pack")
	if err != nil {
		return // processCommands says so when central can't be reached
	}
	for _, c := range cmds {
		if c.Type != "find_pack" {
			continue // an older central; it hands them out again
		}
		status, result := a.findPack(c.Payload)
		if err := a.pusher.AckCommand(c.ID, status, result); err != nil {
			log.Printf("[agent] commands: ack #%d failed: %v", c.ID, err)
			continue
		}
		log.Printf("[agent] commands: #%d (%s) -> %s", c.ID, c.Type, status)
	}
}

// readPack is one pack's entry in the game server's list, nil if not there.
func (a *App) readPack(client *ozone.Client, id int) (map[string]any, error) {
	reply, err := client.Command("GETACTIVEPACKS")
	if err != nil {
		return nil, err
	}
	list, _ := reply["PACKS"].([]any)
	for _, p := range list {
		if pack, ok := p.(map[string]any); ok && toInt(pack["ID"]) == id {
			return pack, nil
		}
	}
	return nil, nil
}

// truthy reads a flag sent as true or as a number.
func truthy(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return toInt(v) != 0
}
