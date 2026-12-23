package busevents

import (
	"strconv"
	"strings"
)

// What each argument of a message is, one letter per argument:
//
//	i  a whole number (an id, an index, a count)
//	b  True or False (or 1 or 0)
//	c  a colour (#RRGGBB)
//	t  text that is kept (a team or game name)
//	n  a player's name: never kept
//	q  a card's code: never kept
//
// Values are not quoted on the wire, so a name with a comma in it arrives as
// extra arguments. The letters are what tell a name from the numbers around
// it, and so what keeps a piece of one from being passed on as something else.
//
// A message whose length changed between game server versions lists each form,
// the longest first.
var layouts = func() map[int][]string {
	m := map[int][]string{}
	add := func(forms []string, codes ...int) {
		for _, c := range codes {
			m[c] = forms
		}
	}
	add([]string{""}, 1000, 1002, 1003, 1087, 1088)
	add([]string{"ii", "i"}, 1001)
	add([]string{"tb", "t"}, 1004)
	add([]string{"i"}, 1005, 1009, 1010, 1120, 1140)
	add([]string{"itic"}, 1006, 1007, 1008)
	add([]string{"in"}, 1011, 1052, 1070, 1071)
	add([]string{"iii", "ii"}, 1012)
	add([]string{"ii"}, 1013, 1040, 1042, 1141, 1142)
	add([]string{"iiticb", "iitic"}, 1020, 1021, 1024, 1025, 1026, 1027, 1059)
	add([]string{"iititib", "iititi"}, 1022, 1023)
	add([]string{"iniiiq", "iniii"}, 1030, 1031)
	add([]string{"iiii"}, 1041)
	add([]string{"inq", "in"}, 1050, 1051)
	add([]string{"inii"}, 1053, 1054, 1084)
	add([]string{"inii", "ini"}, 1055, 1085)
	add([]string{"ini"}, 1056, 1076)
	add([]string{"iitic"}, 1057)
	add([]string{"init"}, 1072, 1073, 1074, 1080, 1081, 1082, 1083, 1092)
	add([]string{"initiit", "initit"}, 1077, 1079)
	add([]string{"iit", "it"}, 1078)
	add([]string{"iniin", "inin"}, 1086)
	add([]string{"i", ""}, 1089)
	add([]string{"initinit"}, 1090, 1091, 1093)
	add([]string{"it"}, 1094)
	add([]string{"iit", "ii"}, 1121)
	add([]string{"initii"}, 1122)
	return m
}()

// redact turns a message's arguments into what may be kept: numbers, True or
// False, colours, and team and game names, each in its place, with null where
// a player's name or a card's code was. ok is false, and nothing is kept, for
// a message with no known layout or that does not fit it: any argument could
// then be a name.
func redact(code int, args []string) (kept []any, ok bool) {
	forms, known := layouts[code]
	if !known {
		return nil, false
	}
	for _, form := range forms {
		if len(form) != len(args) {
			continue
		}
		if kept, ok := bind(form, args); ok {
			return kept, true
		}
	}
	// More arguments than the form: a comma inside a name, or fields a newer
	// game server added at the end.
	for _, form := range forms {
		if len(form) >= len(args) {
			continue
		}
		if kept, ok := bind(form, args); ok {
			return kept, true
		}
	}
	return nil, false
}

// bind fits args to a form. Text takes as few arguments as leaves the ones up
// to the next text matching; text at the end takes the rest. Arguments left
// over at the end are ignored.
func bind(form string, args []string) ([]any, bool) {
	surplus := len(args) != len(form)
	named := false // a player's name has gone by
	kept := make([]any, 0, len(form))
	at := 0
	for i := 0; i < len(form); i++ {
		if at >= len(args) {
			return nil, false
		}
		kind := form[i]
		if !isText(kind) {
			if !matches(kind, args[at]) {
				return nil, false
			}
			kept = append(kept, value(kind, args[at]))
			at++
			continue
		}

		end := i + 1
		for end < len(form) && !isText(form[end]) {
			end++
		}
		fixed := form[i+1 : end]
		next := at + 1
		switch {
		case i == len(form)-1:
			next = len(args)
		default:
			for !allMatch(fixed, args, next) {
				next++
				if next+len(fixed) > len(args) {
					return nil, false
				}
			}
		}
		// With arguments to spare, the text after a player's name may be the
		// rest of that name, so it goes too.
		if kind == 'n' || (named && surplus) {
			kept = append(kept, nil)
		} else {
			kept = append(kept, strings.Join(args[at:next], ", "))
		}
		named = named || kind == 'n'
		at = next
	}
	return kept, true
}

func isText(kind byte) bool { return kind == 't' || kind == 'n' }

func allMatch(kinds string, args []string, at int) bool {
	if at+len(kinds) > len(args) {
		return false
	}
	for i := 0; i < len(kinds); i++ {
		if !matches(kinds[i], args[at+i]) {
			return false
		}
	}
	return true
}

func matches(kind byte, arg string) bool {
	switch kind {
	case 'i':
		_, err := strconv.ParseInt(arg, 10, 32)
		return err == nil
	case 'b':
		switch arg {
		case "True", "true", "1", "False", "false", "0":
			return true
		}
		return false
	case 'c':
		if len(arg) != 7 || arg[0] != '#' {
			return false
		}
		_, err := strconv.ParseUint(arg[1:], 16, 32)
		return err == nil
	case 'q':
		if arg == "N/A" {
			return true
		}
		for _, r := range arg {
			if (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
		return arg != ""
	}
	return false
}

func value(kind byte, arg string) any {
	switch kind {
	case 'i':
		n, _ := strconv.Atoi(arg)
		return n
	case 'b':
		return arg == "True" || arg == "true" || arg == "1"
	case 'c':
		return arg
	}
	return nil
}
