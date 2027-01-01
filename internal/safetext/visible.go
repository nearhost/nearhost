package safetext

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// Visible returns an agent's text, such as the name or path of a file the user
// approves, safe to print on one line with nothing in it hidden: each character
// that doesn't show, such as a zero-width space, is its code point, <U+200B>,
// and a run of spaces is one. So is one that draws as blank though it counts as
// a letter, a mark or a symbol. The selectors, joiners and tags that make an
// emoji or join letters stay. Line, Clean, Lines and DropFormat leave the
// result as it is.
//
// The web app's agentText (src/lib/files/text.ts) and the Herdr panel's
// (mods/nearhost/text.js) have the same rules, and the tests of all three the
// same cases: change them together. Each goes by the version of Unicode it is built
// with, so a character newer than one of them is a code there alone.
func Visible(s string) string {
	t := text(s)
	var b strings.Builder
	for i, r := range t {
		if t.visible(i) {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "<U+%04X>", r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// Blank reports whether s has nothing in it to see: only spaces, and characters
// that Visible shows as codes on their own, such as U+3164.
func Blank(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return shows(r) && !unicode.IsSpace(r) })
}

// DropFormat returns s without the format characters that Visible shows as
// codes, such as a right-to-left override. The rest of s is as it was.
func DropFormat(s string) string {
	if !strings.ContainsFunc(s, isFormat) {
		return s
	}
	return replace(s, func(t text, i int) rune {
		if isFormat(t[i]) && !t.visible(i) {
			return -1
		}
		return t[i]
	})
}

func isFormat(r rune) bool { return unicode.Is(unicode.Cf, r) }

// text is a string's characters. Its methods say what the one at i does there,
// and take any i: outside the text is no character.
type text []rune

// replace is strings.Map for a function that sees the characters around each.
func replace(s string, f func(t text, i int) rune) string {
	t, i := text(s), -1
	return strings.Map(func(rune) rune {
		i++
		return f(t, i)
	}, s)
}

// at is the character at i, or -1, which is in no table, when there is none.
func (t text) at(i int) rune {
	if i < 0 || i >= len(t) {
		return -1
	}
	return t[i]
}

// visible reports whether something shows that the character at i is there.
func (t text) visible(i int) bool {
	if r := t.at(i); r == zwnj || r == zwj {
		return t.joins(i)
	}
	return shows(t.at(i)) || t.makesEmoji(i) || t.inFlag(i)
}

// blank are the characters that count as letters, marks or symbols, and draw
// as blank or not at all. The app and the Herdr panel have the same list. The
// marks that join letters, such as U+2D7F and U+17D2, aren't in it: most
// fonts have a sign to draw for one where the letters don't join.
var blank = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x034f, Hi: 0x034f, Stride: 1}, // combining grapheme joiner
		{Lo: 0x115f, Hi: 0x1160, Stride: 1}, // Hangul fillers
		{Lo: 0x17b4, Hi: 0x17b5, Stride: 1}, // Khmer inherent vowels
		{Lo: 0x180b, Hi: 0x180d, Stride: 1}, // Mongolian variation selectors
		{Lo: 0x180f, Hi: 0x180f, Stride: 1},
		{Lo: 0x2800, Hi: 0x2800, Stride: 1}, // blank Braille pattern
		{Lo: 0x3164, Hi: 0x3164, Stride: 1}, // Hangul fillers
		{Lo: 0xfe00, Hi: 0xfe0f, Stride: 1}, // variation selectors
		{Lo: 0xffa0, Hi: 0xffa0, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x13440, Hi: 0x13442, Stride: 1}, // mirror sign and blanks of the hieroglyphs
		{Lo: 0x16fe4, Hi: 0x16fe4, Stride: 1}, // Khitan small script filler
		{Lo: 0x1d159, Hi: 0x1d159, Stride: 1}, // musical null notehead
		{Lo: 0xe0100, Hi: 0xe01ef, Stride: 1}, // more variation selectors
	},
}

// shows reports whether r draws as something, or is a space, whatever is
// beside it.
func shows(r rune) bool { return unicode.IsGraphic(r) && !unicode.Is(blank, r) }

// pictograph reports whether r is an assigned character of Unicode's
// Extended_Pictographic, which Go has no table of. Text segmentation has one:
// it is what makes a character, U+200D and a pictograph one grapheme cluster
// (UAX #29, rule GB11). So the clusters the terminal is drawn with tell.
func pictograph(r rune) bool {
	if !shows(r) {
		return false
	}
	joined := string(r) + "\u200d©"
	cluster, _ := ansi.FirstGraphemeCluster(joined, ansi.GraphemeWidth)
	return cluster == joined
}

func isMark(r rune) bool { return shows(r) && unicode.IsMark(r) }

func isSkinTone(r rune) bool { return r >= 0x1f3fb && r <= 0x1f3ff }

// makesEmoji reports whether the character at i is the emoji selector and makes
// an emoji: of the pictograph before it, or of a keycap.
func (t text) makesEmoji(i int) bool {
	if t.at(i) != '\ufe0f' {
		return false
	}
	before := t.at(i - 1)
	keycap := before >= '0' && before <= '9' || before == '#' || before == '*'
	return pictograph(before) || keycap && t.at(i+1) == '\u20e3'
}

// flags are those of England, Scotland and Wales: a black flag, the region in
// tag characters, and an end.
var flags = []text{
	text("🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f"), // gbeng
	text("🏴\U000e0067\U000e0062\U000e0073\U000e0063\U000e0074\U000e007f"), // gbsct
	text("🏴\U000e0067\U000e0062\U000e0077\U000e006c\U000e0073\U000e007f"), // gbwls
}

// inFlag reports whether the character at i is a tag in one of flags, whole.
func (t text) inFlag(i int) bool {
	isTag := func(r rune) bool { return r >= 0xe0020 && r <= 0xe007f }
	if !isTag(t.at(i)) {
		return false
	}
	start := i
	for isTag(t.at(start)) && i-start < len(flags[0]) {
		start--
	}
	return slices.ContainsFunc(flags, func(flag text) bool {
		end := start + len(flag)
		return start >= 0 && i < end && end <= len(t) && slices.Equal(t[start:end], flag)
	})
}

// joined are the scripts whose letters U+200C and U+200D join or keep apart.
var joined = []*unicode.RangeTable{
	unicode.Arabic, unicode.Syriac, unicode.Mandaic, unicode.Nko, unicode.Mongolian, unicode.Phags_Pa,
	unicode.Adlam, unicode.Hanifi_Rohingya, unicode.Devanagari, unicode.Bengali, unicode.Gurmukhi,
	unicode.Gujarati, unicode.Oriya, unicode.Tamil, unicode.Telugu, unicode.Kannada, unicode.Malayalam,
	unicode.Sinhala, unicode.Khmer, unicode.Myanmar, unicode.Balinese, unicode.Javanese,
}

// joins reports whether the joiner at i does what it is for: it is between two
// pictographs (the first with its skin tone or selector), or between two
// letters of one script that uses joiners (with their marks). Not every joiner
// it keeps changes what is drawn: two pictographs that make no emoji together,
// or two letters that join anyway, look the same without it.
func (t text) joins(i int) bool {
	before, after := i-1, i+1
	if pictograph(t.at(after)) {
		if isSkinTone(t.at(before)) || t.makesEmoji(before) {
			before--
		}
		return pictograph(t.at(before))
	}
	for isMark(t.at(before)) {
		before--
	}
	for isMark(t.at(after)) {
		after++
	}
	a, b := t.at(before), t.at(after)
	return unicode.IsLetter(a) && unicode.IsLetter(b) && slices.ContainsFunc(joined, func(script *unicode.RangeTable) bool {
		return unicode.Is(script, a) && unicode.Is(script, b)
	})
}
