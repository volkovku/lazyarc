package main

import (
	"strings"
	"unicode"

	"lazyarc/pkg/gocui"
)

const latinKeys = "qwertyuiop[]asdfghjklzxcvbnm"

var russianKeys = []rune("йцукенгшщзхъфывапролдячсмить")

func shortcutKeys(key gocui.Key) []gocui.Key {
	keys := []gocui.Key{key}
	if len(key.Str()) != 1 {
		return keys
	}

	char := rune(key.Str()[0])
	var aliases string
	switch char {
	case '/':
		aliases = "."
	case '?':
		aliases = ","
	case '|':
		// In Russian-PC, Shift+backslash can produce the search key '/'.
		aliases = "Ё\\"
	default:
		if index := strings.IndexRune(latinKeys, unicode.ToLower(char)); index >= 0 {
			alias := russianKeys[index]
			if unicode.IsUpper(char) {
				alias = unicode.ToUpper(alias)
			}
			aliases = string(alias)
		}
	}
	for _, alias := range aliases {
		keys = append(keys, gocui.NewKeyStrMod(string(alias), key.Mod()))
	}
	if key.Mod() == gocui.ModNone && (unicode.IsUpper(char) || char == '?' || char == '|') {
		for _, match := range keys {
			keys = append(keys, gocui.NewKeyStrMod(match.Str(), gocui.ModShift))
			if lower := strings.ToLower(match.Str()); lower != match.Str() {
				keys = append(keys, gocui.NewKeyStrMod(lower, gocui.ModShift))
			}
		}
		if char == '?' {
			keys = append(keys, gocui.NewKeyStrMod("/", gocui.ModShift))
		}
	}
	return keys
}

func (a *app) bindShortcut(view string, key gocui.Key, handler func(*gocui.Gui, *gocui.View) error) {
	for _, match := range shortcutKeys(key) {
		a.gui.SetKeybinding(view, match, handler)
	}
}
