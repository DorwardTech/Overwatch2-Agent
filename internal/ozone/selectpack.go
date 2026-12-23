package ozone

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrNoReply is what a call returns when the game server answered nothing in
// time. The link itself may be fine.
var ErrNoReply = errors.New("no reply")

// selectReplyWait is how long SelectPack waits for an answer. Shorter than
// replyTimeout: the answer is not needed (the pack list says whether it
// worked), and no telemetry is read meanwhile. A variable so tests can shorten
// it.
var selectReplyWait = 2 * time.Second

const cmdSelectPack = "SETPACKSELECTED"

// SelectPack selects or deselects one pack, which is the only thing this agent
// ever changes on the game server.
//
// A nil error means the game server did not refuse, not that the pack is
// selected: read the pack list to know. ErrNoReply is not a failure of the
// link; a refusal is a RefusedError; anything else is.
//
// Not safe for concurrent use with Command.
func (c *Client) SelectPack(id int, on bool) error {
	data := 0
	if on {
		data = 1
	}
	resp, err := c.request(cmdSelectPack, map[string]any{
		"CMD": cmdSelectPack, "PACKID": strconv.Itoa(id), "DATA": data,
	}, selectReplyWait)
	if err != nil {
		return err
	}
	if status, ok := resp["STATUS"].(string); ok && !strings.EqualFold(strings.TrimSpace(status), "OK") {
		return &RefusedError{Status: status}
	}
	if ok, given := resp["SUCCESS"].(bool); given && !ok {
		return &RefusedError{Status: "not successful"}
	}
	return nil
}

// RefusedError is the game server answering that it did not do as asked.
type RefusedError struct{ Status string }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("the game server answered %.80q", e.Status)
}
