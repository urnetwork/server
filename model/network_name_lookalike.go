package model

// Network names that read as URnetwork's own, or as its staff or support, are
// reserved: no network may take one. Network names are public: the points
// leaderboard and payment by name show them to anyone, so a name such as
// "urnetwork-support" or "official-support" could pass for URnetwork's
// support. The near-duplicate rule (networkNameNearAnotherNetwork) refuses a
// reserved name on every path that names a network: network create,
// /auth/network-check, an X sign-up's name and every rename. A network keeps
// the name it has: a rename to its own name is set already (NetworkUpdate).
//
// The words of a name are its parts between dashes. A word may be made of
// vocabulary words run together ("ursupport" is ur and support). Every
// comparison is by skeleton (lookalike.Skeleton), so a digit drawn as a
// letter, rn for m and vv for w do not make a different name. A name is
// reserved when:
//   - after leading words made of staff words, "the" and "real", it starts
//     with URnetwork, its words run together ("urnetwork", "ur-network",
//     "urnetvvork", "official-urnetwork"), or its first remaining word starts
//     with BringYour ("bringyour-home"). BringYour is one word, since "bring
//     your own" is a common name;
//   - after those leading words, the rest is UR or ur.io ("the-ur", "ur-io");
//   - it names URnetwork, BringYour or UR in a word, and a word is made of
//     words that include a staff word ("contact-urnetwork-support", "ur-team",
//     "support-ur", "ursupport");
//   - it is made of staff words, "the" and "real" alone, with a staff word
//     other than "team" ("official-support", "security-staff", "admin").
//
// The staff words are support, help, admin, official, team, security and
// staff.

import (
	"slices"
	"strings"

	"github.com/urnetwork/server/lookalike"
)

// URnetwork's names. A name may not start with one, nor name one beside a
// staff word.
var reservedNetworkNameBrands = []string{"urnetwork", "bringyour"}

// URnetwork's short name, and the word after it in ur.io.
const (
	reservedNetworkNameShortBrand = "ur"
	reservedNetworkNameDomainWord = "io"
)

// Words that read as URnetwork's staff or support beside one of its names.
var reservedNetworkNameStaffWords = []string{"support", "help", "admin", "official", "security", "staff", "team"}

// The staff word that does not make a name of staff words alone read as
// URnetwork's staff.
const reservedNetworkNameWeakStaffWord = "team"

// Words that add nothing to whose name it is.
var reservedNetworkNameFillerWords = []string{"the", "real"}

// Whether the network name reads as URnetwork's own, or as its staff or
// support (see the file header). The name is a validated network name
// (ValidateNetworkName): lowercase letters, digits and dashes.
func reservedNetworkName(networkName string) bool {
	if slurNetworkName(networkName) {
		return true
	}
	words := strings.FieldsFunc(networkName, func(c rune) bool {
		return c == '-'
	})
	vocabulary := slices.Concat(
		reservedNetworkNameBrands,
		[]string{reservedNetworkNameShortBrand, reservedNetworkNameDomainWord},
		reservedNetworkNameStaffWords,
		reservedNetworkNameFillerWords,
	)
	staffOrFiller := slices.Concat(reservedNetworkNameStaffWords, reservedNetworkNameFillerWords)
	names := slices.Concat(reservedNetworkNameBrands, []string{reservedNetworkNameShortBrand})
	// each of the words is in the list
	madeOf := func(parts []string, list []string) bool {
		if parts == nil {
			return false
		}
		for _, part := range parts {
			if !slices.Contains(list, part) {
				return false
			}
		}
		return true
	}
	// whether one of the words is in the list
	includes := func(parts []string, list []string) bool {
		return slices.ContainsFunc(parts, func(part string) bool {
			return slices.Contains(list, part)
		})
	}

	// runs[i][end]: the vocabulary words that make up the first end bytes of
	// word i, nil when none do; runs[i][len(words[i])] is the whole word's
	runs := make([][][]string, len(words))
	for i, word := range words {
		runs[i] = networkNameWordRuns(word, vocabulary)
	}
	// whether word i starts with URnetwork, its words run together, or with
	// BringYour, after vocabulary words run into it that are all in the list
	startsWithBrand := func(i int, list []string) bool {
		for start, run := range runs[i] {
			if run == nil || (0 < len(run) && !madeOf(run, list)) {
				continue
			}
			if lookalike.HasPrefix(words[i][start:]+strings.Join(words[i+1:], ""), "urnetwork") {
				return true
			}
			if lookalike.HasPrefix(words[i][start:], "bringyour") {
				return true
			}
		}
		return false
	}

	// the leading words made of staff words and fillers
	first := 0
	for first < len(words) && madeOf(runs[first][len(words[first])], staffOrFiller) {
		first += 1
	}
	if first == len(words) {
		// staff words and fillers alone
		for i := range words {
			for _, part := range runs[i][len(words[i])] {
				if part != reservedNetworkNameWeakStaffWord && slices.Contains(reservedNetworkNameStaffWords, part) {
					return true
				}
			}
		}
		return false
	}
	if startsWithBrand(first, staffOrFiller) {
		return true
	}
	// the rest is UR or ur.io
	rest := []string{}
	for i := first; i < len(words); i += 1 {
		whole := runs[i][len(words[i])]
		if whole == nil {
			// a word that is not made of vocabulary words
			rest = nil
			break
		}
		rest = append(rest, whole...)
	}
	if slices.Equal(rest, []string{reservedNetworkNameShortBrand}) ||
		slices.Equal(rest, []string{reservedNetworkNameShortBrand, reservedNetworkNameDomainWord}) {
		return true
	}

	// one of URnetwork's names beside a staff word
	namesBrand := false
	hasStaffWord := false
	for i, word := range words {
		whole := runs[i][len(word)]
		if includes(whole, names) || startsWithBrand(i, vocabulary) {
			namesBrand = true
		}
		if includes(whole, reservedNetworkNameStaffWords) {
			hasStaffWord = true
		}
	}
	return namesBrand && hasStaffWord
}

// The vocabulary words that make up each start of the word, run together and
// each read by its skeleton: runs[end] is the words that make up the first end
// bytes, or nil when no run of vocabulary words does. runs[0] is empty, and
// runs[len(word)] is the whole word's ("ursupport" is ur and support,
// "5upport" is support).
func networkNameWordRuns(word string, vocabulary []string) [][]string {
	runs := make([][]string, len(word)+1)
	runs[0] = []string{}
	for start := 0; start < len(word); start += 1 {
		if runs[start] == nil {
			continue
		}
		for _, vocabularyWord := range vocabulary {
			skeleton := lookalike.Skeleton(vocabularyWord)
			// each character of the skeleton is one or two of the word's
			for end := start + len(skeleton); end <= len(word) && end <= start+2*len(skeleton); end += 1 {
				if runs[end] == nil && lookalike.Skeleton(word[start:end]) == skeleton {
					runs[end] = append(slices.Clone(runs[start]), vocabularyWord)
				}
			}
		}
	}
	return runs
}
