package lookalike

// Without the database: the folds of characters and pairs drawn alike.

import (
	"testing"
	"unicode"
)

// Digits drawn as letters and pairs drawn as one letter fold to that letter,
// so each spelling of a name has one skeleton.
func TestSkeletonFoldsCharactersAndPairsDrawnAlike(t *testing.T) {
	for _, c := range []struct {
		word     string
		skeleton string
	}{
		{word: "harbor-lantern", skeleton: "harbor-lantem"},
		{word: "harbor-lantem", skeleton: "harbor-lantem"},
		{word: "vvillow-crovvn", skeleton: "wlllow-crown"},
		{word: "willow-crown", skeleton: "wlllow-crown"},
		{word: "s1lent-m3adow", skeleton: "sllent-meadow"},
		{word: "silent-meadow", skeleton: "sllent-meadow"},
		{word: "0123456789", skeleton: "ol2easbtbg"},
		{word: "plain-text", skeleton: "plaln-text"},
	} {
		if skeleton := Skeleton(c.word); skeleton != c.skeleton {
			t.Errorf("the skeleton of %q is %q, want %q", c.word, skeleton, c.skeleton)
		}
	}
}

// A text reads as starting with a prefix when a start of the text has the
// prefix's skeleton, even when the prefix's last letter and the text's next one
// fold into one: "bringyournetwork" starts with "bringyour", though the
// skeleton of the whole text has an m where the prefix's r is.
func TestHasPrefixKeepsThePrefixWholeBeforeAFoldedPair(t *testing.T) {
	for _, c := range []struct {
		text      string
		prefix    string
		hasPrefix bool
	}{
		{text: "bringyournetwork", prefix: "bringyour", hasPrefix: true},
		{text: "bringyournow", prefix: "bringyour", hasPrefix: true},
		{text: "br1ngyour", prefix: "bringyour", hasPrefix: true},
		{text: "urnetwork", prefix: "urnetwork", hasPrefix: true},
		{text: "urnetvvork-support", prefix: "urnetwork", hasPrefix: true},
		{text: "umetwork", prefix: "urnetwork", hasPrefix: true},
		{text: "urnetw0rks", prefix: "urnetwork", hasPrefix: true},
		{text: "bringyou", prefix: "bringyour", hasPrefix: false},
		{text: "yournetwork", prefix: "urnetwork", hasPrefix: false},
		{text: "turnetwork", prefix: "urnetwork", hasPrefix: false},
		{text: "", prefix: "urnetwork", hasPrefix: false},
	} {
		if hasPrefix := HasPrefix(c.text, c.prefix); hasPrefix != c.hasPrefix {
			t.Errorf("%q reads as starting with %q: %t, want %t", c.text, c.prefix, hasPrefix, c.hasPrefix)
		}
	}
}

// A letter is drawn like one latin letter, so it is listed under one, and
// never is that latin letter itself.
func TestLookalikeLettersAreListedOnce(t *testing.T) {
	seen := map[rune]rune{}
	for latin, letters := range lookalikeLetters {
		for _, c := range letters {
			if c < unicode.MaxASCII {
				t.Errorf("%q is listed as a lookalike of %q", c, latin)
			}
			if previous, ok := seen[c]; ok {
				t.Errorf("%+q is listed under %q and %q", c, previous, latin)
			}
			seen[c] = latin
		}
	}
}

// Each listed letter folds to the latin letter it is listed under, in both
// its cases unless the other case is listed itself.
func TestLatinFoldsEachListedLetter(t *testing.T) {
	for latin, letters := range lookalikeLetters {
		for _, c := range letters {
			if folded, ok := Latin(c); !ok || folded != latin {
				t.Errorf("%+q folds to %q, %t, want %q", c, folded, ok, latin)
			}
		}
	}
	if _, ok := Latin('a'); ok {
		t.Errorf("a latin letter folds")
	}
}
