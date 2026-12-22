package app

import (
	"reflect"
	"testing"
)

func TestGameListReadsTheModesInTheReply(t *testing.T) {
	assassins := map[string]any{"COMPATIBLE": true, "BETA": false, "SELECTED": true, "VALID": true}
	modes := map[string]any{"assassins": assassins}
	for name, tc := range map[string]struct {
		reply map[string]any
		want  any
	}{
		"each mode beside the command": {map[string]any{"CMD": "GETGAMELIST", "STATUS": "OK", "assassins": assassins}, modes},
		"under GAMES":                  {map[string]any{"CMD": "GETGAMELIST", "STATUS": "OK", "GAMES": modes}, modes},
		"no modes":                     {map[string]any{"CMD": "GETGAMELIST", "STATUS": "OK"}, nil},
	} {
		if got := gameList(tc.reply); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: gameList = %v, want %v", name, got, tc.want)
		}
	}
}
