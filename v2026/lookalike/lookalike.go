// Package lookalike folds text so that names drawn alike compare as one.
//
// A name can pass for another without being equal to it: a digit drawn like a
// letter (0 for o, 1 for l), a pair of letters drawn like one (rn for m, vv
// for w), or a letter of another script drawn like a latin one (cyrillic a).
// Rules that refuse a name for reading as another one compare the names after
// folding these, so each spelling of a name is caught by the same rule.
//
// The folds are used by the OAuth client-name rule (oauth/client_trust.go) and
// the network-name rules (model/network_name_lookalike.go). They are pure
// functions, safe for concurrent use.
package lookalike

import (
	"strings"
	"unicode"
)

// Collapses the characters and pairs drawn alike: 0 and o; 1, i and l; the
// digits used as letters; rn and m; vv and w. The word is expected in
// lowercase, with letters of other scripts already folded (Latin).
func Skeleton(word string) string {
	folded := strings.Map(func(c rune) rune {
		switch c {
		case '0':
			return 'o'
		case '1', 'i':
			return 'l'
		case '3':
			return 'e'
		case '4':
			return 'a'
		case '5':
			return 's'
		case '6', '8':
			return 'b'
		case '7':
			return 't'
		case '9':
			return 'g'
		}
		return c
	}, word)
	return skeletonPairs.Replace(folded)
}

var skeletonPairs = strings.NewReplacer("rn", "m", "vv", "w")

// Whether the text reads as starting with the prefix, both compared by their
// skeleton. A prefix whose last letter starts a pair with the text's next one
// is still whole: "bringyournetwork" starts with "bringyour", though its
// skeleton folds the r and n after "bringyou" into an m.
func HasPrefix(text string, prefix string) bool {
	prefixSkeleton := Skeleton(prefix)
	// each character of the prefix's skeleton is one or two of the text's
	for end := len(prefixSkeleton); end <= len(text) && end <= 2*len(prefixSkeleton); end += 1 {
		if Skeleton(text[:end]) == prefixSkeleton {
			return true
		}
	}
	return false
}

// The latin letter that a letter of another script is drawn like.
func Latin(c rune) (latin rune, ok bool) {
	latin, ok = lookalikes[c]
	return
}

// Letters of other scripts drawn like a latin letter, by the letter: a curated
// subset of unicode's confusables (uts 39) covering the cyrillic, greek,
// armenian, cherokee and lisu forms, small capitals and barred letters. Each
// letter's other case passes for the same latin letter unless it is listed
// itself (greek eta is drawn as H, its small form as n).
var lookalikeLetters = map[rune]string{
	'a': "\u0430\u0410\u03b1\u0391\u0251\u1d00\u13aa\ua4ee",
	'b': "\u0432\u0412\u044c\u042c\u03b2\u0392\u0299\u0180\u13f4\ua4d0",
	'c': "\u0441\u0421\u1d04\u13df\ua4da",
	'd': "\u0501\u13a0\u1d05\ua4d3\u0111",
	'e': "\u0435\u0415\u0454\u03b5\u0395\u1d07\u13ac\ua4f0",
	'f': "\ua730\ua4dd",
	'g': "\u0261\u0262\u0581\u050c\u13c0\ua4d6",
	'h': "\u04bb\u04ba\u043d\u041d\u0397\u029c\u0570\u13bb\ua4e7\u0127",
	'i': "\u0456\u0406\u03b9\u0399\u0131\u026a\u0269\u0268\ua4f2",
	'j': "\u0458\u0408\u03f3\u037f\u0237\u1d0a\u13ab\ua4d9",
	'k': "\u043a\u041a\u03ba\u039a\u1d0b\u13e6\ua4d7",
	'l': "\u04cf\u04c0\u029f\u053c\u13de\ua4e1\u0142",
	'm': "\u043c\u041c\u039c\u1d0d\u13b7\ua4df",
	'n': "\u043f\u03b7\u039d\u0274\u0578\u057c\u014b\u019e\u0272\ua4e0",
	'o': "\u043e\u041e\u03bf\u039f\u0585\u0555\u1d0f\u00f8\u0275\ua4f3",
	'p': "\u0440\u0420\u03c1\u03a1\u1d18\u13e2\ua4d1",
	'q': "\u051b\u051a\u0566",
	'r': "\u0433\u0280\u027e\u027c\u027d\u024d\u044f\u042f\u13a1\ua4e3",
	's': "\u0455\u0405\ua731\u13da\ua4e2",
	't': "\u0442\u0422\u03c4\u03a4\u1d1b\u0167\u13a2\ua4d4",
	'u': "\u057d\u054d\u03c5\u03bc\u1d1c\u028a\u028b\u0289\u0446\u045f\ua4f4",
	'v': "\u03bd\u1d20\u13d9\ua4e6",
	'w': "\u051d\u051c\u0448\u03c9\u1d21\u0561\u026f\u13b3\ua4ea",
	'x': "\u0445\u0425\u03c7\u03a7\ua4eb",
	'y': "\u0443\u0423\u04af\u04ae\u03b3\u03a5\u028f\u13a9\ua4ec",
	'z': "\u0396\u1d22\u13c3\ua4dc",
}

// Each lookalike by the latin letter it passes for.
var lookalikes = func() map[rune]rune {
	lookalikes := map[rune]rune{}
	for latin, letters := range lookalikeLetters {
		for _, c := range letters {
			lookalikes[c] = latin
		}
	}
	for latin, letters := range lookalikeLetters {
		for _, c := range letters {
			for _, other := range []rune{unicode.ToLower(c), unicode.ToUpper(c)} {
				if _, ok := lookalikes[other]; !ok && other != c {
					lookalikes[other] = latin
				}
			}
		}
	}
	return lookalikes
}()
