package safetext

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode"
)

// tags is s in tag characters, and flagOf the flag of a region made of them.
func tags(s string) string {
	return strings.Map(func(r rune) rune { return 0xe0000 + r }, s)
}

func flagOf(region string) string { return "🏴" + tags(region) + "\U000e007f" }

// The web app's agentText (src/lib/files/text.ts) and the Herdr panel's
// (mods/nearhost/text.js) have these cases too, so that the three agree.
func TestVisible(t *testing.T) {
	england, scotland, wales := flagOf("gbeng"), flagOf("gbsct"), flagOf("gbwls")
	cases := []struct{ why, in, want string }{
		{"a plain name", "hero.png", "hero.png"},
		{"other scripts and an emoji", "Café 日本語 ❤\ufe0f.png", "Café 日本語 ❤\ufe0f.png"},
		{"an override", "a\u202egnp.exe", "a<U+202E>gnp.exe"},
		{"a zero-width space", "a\u200bb\u200d.png", "a<U+200B>b<U+200D>.png"},
		{"controls", "a\x1b[2J\nb", "a<U+001B>[2J<U+000A>b"},
		{"a tab", "a\tb", "a<U+0009>b"},
		// What Clean drops though it is no control or format character: a
		// line separator, a private-use character and an unassigned one.
		{"a separator, private use and unassigned", "a\u2028b\ue000c\U000e0080", "a<U+2028>b<U+E000>c<U+E0080>"},

		// A run of spaces is one.
		{"spaces", "  a   b.png ", "a b.png"},
		{"many spaces", "hero.png" + strings.Repeat(" ", 60) + "Nearhost", "hero.png Nearhost"},
		{"other spaces", "a\u00a0\u3000 b", "a b"},

		// Blank, though they count as letters, marks or symbols.
		{"a grapheme joiner and Hangul fillers", "a\u034fb\u115fc\u1160", "a<U+034F>b<U+115F>c<U+1160>"},
		{"Khmer vowels and blank Braille", "a\u17b4b\u17b5c\u2800", "a<U+17B4>b<U+17B5>c<U+2800>"},
		{"more Hangul fillers", "a\u3164b\uffa0.png", "a<U+3164>b<U+FFA0>.png"},
		{"blank hieroglyphs", "a\U00013441b\U00013442.png", "a<U+13441>b<U+13442>.png"},
		{"a mirrored hieroglyph", "\U00013000\U00013440", "\U00013000<U+13440>"},
		{"the Khitan filler and the null notehead", "a\U00016fe4b\U0001d159.png", "a<U+16FE4>b<U+1D159>.png"},
		// Shown by a mark of their own where the letters around them don't join.
		{"joiners that are marks", "ⵜ\u2d7fⵜ 𑁤\U0001107f𑁕 ក\u17d2ក", "ⵜ\u2d7fⵜ 𑁤\U0001107f𑁕 ក\u17d2ក"},
		{"a lost hieroglyph", "\U00013443", "\U00013443"},
		{"Mongolian selectors", "a\u180bb\u180cc\u180dd\u180f", "a<U+180B>b<U+180C>c<U+180D>d<U+180F>"},
		{"selectors", "a\ufe00b\ufe0fc\U000e0100d\U000e01ef", "a<U+FE00>b<U+FE0F>c<U+E0100>d<U+E01EF>"},

		// One selector makes an emoji; another after it, or another kind,
		// does nothing to see.
		{"an emoji's selector", "🖼\ufe0f 🎨 hero.png", "🖼\ufe0f 🎨 hero.png"},
		{"keycaps", "1\ufe0f\u20e3 #\ufe0f\u20e3 *\ufe0f\u20e3.png", "1\ufe0f\u20e3 #\ufe0f\u20e3 *\ufe0f\u20e3.png"},
		{"no keycap", "1\ufe0f a\ufe0f\u20e3", "1<U+FE0F> a<U+FE0F>\u20e3"},
		{"a second selector, and another kind", "❤\ufe0f\ufe0f ❤\ufe0e", "❤\ufe0f<U+FE0F> ❤<U+FE0E>"},
		// Set aside for a pictograph, but not one yet: nobody can say what
		// it draws as, if anything.
		{"a pictograph to be", "a\U0001fc00\ufe0f", "a<U+1FC00><U+FE0F>"},
		{"one joined", "👩\u200d\U0001fc00 \U0001fc00\u200d👩", "👩<U+200D><U+1FC00> <U+1FC00><U+200D>👩"},

		// Three flags are made of tag characters. Any other tag is hidden.
		{"the three flags", england + " " + scotland + wales + ".png", england + " " + scotland + wales + ".png"},
		{"another region", flagOf("ustx"), "🏴<U+E0075><U+E0073><U+E0074><U+E0078><U+E007F>"},
		{"no end", "🏴" + tags("gbeng"), "🏴<U+E0067><U+E0062><U+E0065><U+E006E><U+E0067>"},
		{"no flag", "a" + tags("gbeng") + "\U000e007f", "a<U+E0067><U+E0062><U+E0065><U+E006E><U+E0067><U+E007F>"},
		{"a tag after a flag", england + tags("x"), england + "<U+E0078>"},
		{"a second end", england + "\U000e007f", england + "<U+E007F>"},
		{"a joiner after a flag", england + "\u200d💻", england + "<U+200D>💻"},

		{"an emoji of two", "👩\u200d💻.png", "👩\u200d💻.png"},
		{"of four", "👨\u200d👩\u200d👧\u200d👦", "👨\u200d👩\u200d👧\u200d👦"},
		{"after a skin tone", "👩🏽\u200d💻", "👩🏽\u200d💻"},
		{"after a selector, and one after the second", "🏳\ufe0f\u200d🌈 🏃\u200d♀\ufe0f", "🏳\ufe0f\u200d🌈 🏃\u200d♀\ufe0f"},
		{"after both a skin tone and a selector", "👁\ufe0f\u200d🗨\ufe0f 🧔🏻\u200d♂\ufe0f", "👁\ufe0f\u200d🗨\ufe0f 🧔🏻\u200d♂\ufe0f"},
		{"Persian", "می\u200cخواهم.png", "می\u200cخواهم.png"},
		{"Persian, after a vowel mark", "مِ\u200cخ", "مِ\u200cخ"},
		{"Syriac", "ܐܒ\u200cܓ", "ܐܒ\u200cܓ"},
		{"Devanagari, after a virama", "क्\u200dष क्\u200cष", "क्\u200dष क्\u200cष"},
		{"Bengali, before a virama", "র\u200d্য", "র\u200d্য"},
		{"Sinhala", "ශ්\u200dර", "ශ්\u200dර"},
		{"Mongolian", "ᠠ\u200dᠨ", "ᠠ\u200dᠨ"},
		{"between Latin letters", "ab\u200dc\u200cd", "ab<U+200D>c<U+200C>d"},
		{"between Han", "日\u200d本", "日<U+200D>本"},
		{"at either end", "\u200d👩 می\u200c", "<U+200D>👩 می<U+200C>"},
		{"beside a space", "👩\u200d 💻", "👩<U+200D> 💻"},
		{"two together", "👩\u200d\u200d💻 می\u200c\u200cخ", "👩<U+200D><U+200D>💻 می<U+200C><U+200C>خ"},
		{"between an emoji and a letter", "👩\u200da می\u200c👩", "👩<U+200D>a می<U+200C>👩"},
		{"between two scripts", "م\u200cक", "م<U+200C>क"},
		{"after a digit or a keycap", "१\u200d२ 1\ufe0f\u20e3\u200d👩", "१<U+200D>२ 1\ufe0f\u20e3<U+200D>👩"},
		{"after a skin tone alone", "a🏽\u200d💻", "a🏽<U+200D>💻"},
		{"after a selector that shows as a code", "❤\ufe0e\u200d🔥", "❤<U+FE0E><U+200D>🔥"},
		{"beside a mark that shows as a code", "م\u034f\u200cخ م\u200c\u034fخ", "م<U+034F><U+200C>خ م<U+200C><U+034F>خ"},

		{"nothing", "", ""},
		// strings in Go can hold bytes that are not UTF-8.
		{"a byte that is not UTF-8", "a\xffb", "a\ufffdb"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) { checkVisible(t, tc.in, tc.want) })
	}
}

// checkVisible checks that Visible makes want of in, and that neither it nor
// what else cleans text changes that.
func checkVisible(t *testing.T, in, want string) {
	t.Helper()
	if got := Visible(in); got != want {
		t.Errorf("Visible(%q) = %q, want %q", in, got, want)
	}
	for name, again := range map[string]func(string) string{"Visible": Visible, "Line": Line, "Clean": Clean, "Lines": Lines, "DropFormat": DropFormat} {
		if got := again(want); got != want {
			t.Errorf("%s(%q) = %q, want it unchanged", name, want, got)
		}
	}
}

func TestVisibleKeepsJoinersInEachScript(t *testing.T) {
	for _, tc := range []struct{ script, a, b string }{
		{"Arabic", "\u0628", "\u062a"},
		{"Syriac", "\u0710", "\u0712"},
		{"Mandaic", "\u0840", "\u0841"},
		{"Nko", "\u07ca", "\u07cb"},
		{"Mongolian", "\u1820", "\u1828"},
		{"Phags_Pa", "\ua840", "\ua841"},
		{"Adlam", "\U0001e900", "\U0001e901"},
		{"Hanifi_Rohingya", "\U00010d00", "\U00010d01"},
		{"Devanagari", "\u0915", "\u0916"},
		{"Bengali", "\u0995", "\u0996"},
		{"Gurmukhi", "\u0a15", "\u0a16"},
		{"Gujarati", "\u0a95", "\u0a96"},
		{"Oriya", "\u0b15", "\u0b16"},
		{"Tamil", "\u0b95", "\u0b99"},
		{"Telugu", "\u0c15", "\u0c16"},
		{"Kannada", "\u0c95", "\u0c96"},
		{"Malayalam", "\u0d15", "\u0d16"},
		{"Sinhala", "\u0d9a", "\u0d9b"},
		{"Khmer", "\u1780", "\u1781"},
		{"Myanmar", "\u1000", "\u1001"},
		{"Balinese", "\u1b13", "\u1b14"},
		{"Javanese", "\ua98f", "\ua990"},
	} {
		for _, joiner := range []string{"\u200c", "\u200d"} {
			code := fmt.Sprintf("<U+%04X>", []rune(joiner)[0])
			checkVisible(t, tc.a+joiner+tc.b, tc.a+joiner+tc.b)
			checkVisible(t, tc.a+joiner+"x", tc.a+code+"x")
		}
	}
}

// The pictographs come from the terminal's grapheme clusters, so this fails if
// those stop telling them apart. None is unassigned, whatever version of
// Unicode either is at.
func TestPictograph(t *testing.T) {
	for _, r := range "©®‼™ℹ↔⌚▶☀❤➕⬛〰㊙🀄🃏🅰🈁🌀🏳🏴👁👩💻🗨🚀🟰🤌🧔🩷🫠" {
		if !pictograph(r) {
			t.Errorf("%U %c is a pictograph", r, r)
		}
	}
	// The digits of keycaps, skin tones, and the halves of most flags are
	// emoji characters, and no pictographs.
	for _, r := range "a1#*é日م\u0301\u0600\u200d\ufe0f\u20e3🏽🇬\U000e0067\U0001fc00\U0001f8ff" {
		if pictograph(r) {
			t.Errorf("%U is no pictograph", r)
		}
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !unicode.IsGraphic(r) && pictograph(r) {
			t.Fatalf("%U, which isn't graphic, is a pictograph", r)
		}
	}
}

// Each character is looked at a few times, whatever is beside it.
func TestVisibleIsLinear(t *testing.T) {
	const n = 100_000
	for name, s := range map[string]string{
		"joiners":             strings.Repeat("\u200d", n),
		"marks":               "م" + strings.Repeat("\u0650", n) + "\u200cخ",
		"joiners and marks":   strings.Repeat("\u200c\u0650", n),
		"letters and joiners": strings.Repeat("م\u200c", n),
		"marks at each end":   strings.Repeat("\u0650", n) + strings.Repeat("\u200c", n) + strings.Repeat("\u0650", n),
		"emoji":               strings.Repeat("👩\u200d", n),
		"selectors":           "❤" + strings.Repeat("\ufe0f", n),
		"tags":                "🏴" + strings.Repeat(tags("gbeng"), n/5),
		"flags":               strings.Repeat("🏴", n),
	} {
		start := time.Now()
		once := Visible(s)
		// Quadratic, this takes minutes. Linear, well under a second.
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s: %v", name, took)
		}
		if Visible(once) != once || Line(once) != once || DropFormat(once) != once {
			t.Errorf("%s: what Visible gives is changed again", name)
		}
	}
}

func TestDropFormat(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"hero.png", "hero.png"},
		// It looks at format characters alone: the rest is the caller's.
		{"a\x1b[2J\n \ue0b0 \u3164", "a\x1b[2J\n \ue0b0 \u3164"},
		{"a\u202egnp.\u200bexe\ufeff", "agnp.exe"},
		{"a\u200db👩\u200d💻", "ab👩\u200d💻"},
		{"می\u200cخواهم\u200c", "می\u200cخواهم"},
		{flagOf("gbwls") + tags("x"), flagOf("gbwls")},
	} {
		if got := DropFormat(tc.in); got != tc.want {
			t.Errorf("DropFormat(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBlank(t *testing.T) {
	for _, s := range []string{"", "  ", "\u00a0\u3000", "\u3164", "\u2800 \uffa0", "\U00013441\U00016fe4\U0001d159", "\u200b\u200d\ufe0f\n", tags("gbeng")} {
		if !Blank(s) {
			t.Errorf("%q is blank", s)
		}
	}
	for _, s := range []string{"a", " . ", "\u3164a", "❤\ufe0f", "\u0301", "가", "⠁", flagOf("gbeng")} {
		if Blank(s) {
			t.Errorf("%q is not blank", s)
		}
	}
}
