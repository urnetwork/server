package search

// Values, queries and changes for the tests of the local search.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// Makes values and queries that are hard for a search. The seed is fixed so
// that a failure comes back on every run. Not safe for concurrent use.
type searchCorpus struct {
	rand *rand.Rand
	// the most bytes of a value
	maxValueLength int
	valueIds       []server.Id
}

func newSearchCorpus(seed uint64, valueIdCount int, maxValueLength int) *searchCorpus {
	corpus := &searchCorpus{
		rand:           rand.New(rand.NewPCG(seed, 0)),
		maxValueLength: maxValueLength,
	}
	for range valueIdCount {
		var valueId server.Id
		// few different bytes, so that ids have common prefixes
		for i := range valueId {
			valueId[i] = byte(corpus.rand.IntN(3))
		}
		corpus.valueIds = append(corpus.valueIds, valueId)
	}
	return corpus
}

var searchCorpusWords = []string{
	"san", "santa", "saint", "new", "york", "jose", "juan", "alpha", "beta", "port",
	"north", "south", "of", "the", "united", "states", "kingdom", "(us)", "(gb)", "ny",
}

func (self *searchCorpus) oneOf(texts ...string) string {
	return texts[self.rand.IntN(len(texts))]
}

// Text with letters of the alphabet.
func (self *searchCorpus) letters(alphabet string, length int) string {
	letters := make([]byte, length)
	for i := range letters {
		letters[i] = alphabet[self.rand.IntN(len(alphabet))]
	}
	return string(letters)
}

func (self *searchCorpus) words(count int) string {
	words := []string{}
	for range count {
		words = append(words, self.oneOf(searchCorpusWords...))
	}
	return strings.Join(words, " ")
}

func (self *searchCorpus) value() string {
	var value string
	switch self.rand.IntN(16) {
	case 0:
		value = ""
	case 1:
		value = self.letters("ab", 1)
	case 2, 3, 4:
		// a place
		value = self.words(1+self.rand.IntN(3)) + ", " + self.words(1)
	case 5, 6:
		// a network name
		value = self.letters("abcdefghijklmnopqrstuvwxyz0123456789-", 5+self.rand.IntN(16))
	case 7, 8, 9:
		// few different letters, for equal distances and equal aliases
		value = self.letters("aab ", self.rand.IntN(15))
	case 10:
		// repeated words
		word := self.oneOf(searchCorpusWords...)
		value = strings.Repeat(word+" ", 1+self.rand.IntN(4)) + word
	case 11:
		// spaces at the ends
		value = strings.Repeat(" ", self.rand.IntN(3)) + self.words(2) + strings.Repeat(" ", self.rand.IntN(3))
	case 12, 13:
		// more than ascii
		value = self.oneOf("café", "é", "界a界", "áb", "ab🙂", "a b", "ÅB", " x") +
			self.oneOf("", " ", "a") + self.oneOf("", "é", "san", "界界", "ab")
	case 14:
		// not text at all
		value = self.oneOf("\xff", "\xffab", "a\xc3", "\xe7\x95", "a\xffa\xff", "\x00a\x7f") + self.letters("ab", self.rand.IntN(3))
	case 15:
		// long
		value = self.words(1 + self.rand.IntN(1+self.maxValueLength/4))
	}
	return value[:min(len(value), self.maxValueLength)]
}

// Changes one byte or rune of the text.
func (self *searchCorpus) edit(text string) string {
	i := self.rand.IntN(len(text) + 1)
	letter := self.oneOf("a", "b", "n", "s", "z", " ", "-", "é", "界", "\xff", "A")
	switch self.rand.IntN(4) {
	case 0:
		return text[:i] + letter + text[i:]
	case 1:
		if i < len(text) {
			return text[:i] + text[i+1:]
		}
	case 2:
		if i < len(text) {
			return text[:i] + letter + text[i+1:]
		}
	case 3:
		if i+1 < len(text) {
			return text[:i] + text[i+1:i+2] + text[i:i+1] + text[i+2:]
		}
	}
	return text
}

// A query for an index with the values.
func (self *searchCorpus) query(values []string) string {
	query := self.value()
	if 0 < len(values) && self.rand.IntN(8) != 0 {
		query = values[self.rand.IntN(len(values))]
	}
	switch self.rand.IntN(12) {
	case 0:
		return ""
	case 1:
		return strings.Repeat(query+"a", 1+self.rand.IntN(40))
	case 2:
		return self.letters("aab ", self.rand.IntN(6))
	case 3:
		// all of it
	case 4, 5, 6:
		// the start of it
		query = query[:self.rand.IntN(len(query)+1)]
	default:
		start := self.rand.IntN(len(query) + 1)
		query = query[start : start+self.rand.IntN(len(query)-start+1)]
		// most people type few letters
		query = query[:min(len(query), 12)]
	}
	for range self.rand.IntN(4) {
		query = self.edit(query)
	}
	return query
}

func (self *searchCorpus) distance() int {
	distances := []int{-1, 0, 0, 1, 1, 1, 2, 2, 2, 2, 3, 3, 4, 8}
	return distances[self.rand.IntN(len(distances))]
}

// A change to the index: mostly a value added or changed, else a value id
// removed.
func (self *searchCorpus) update() *SearchValueUpdate {
	valueId := self.valueIds[self.rand.IntN(len(self.valueIds))]
	if self.rand.IntN(6) == 0 {
		return &SearchValueUpdate{
			Remove: true,
			SearchValue: SearchValue{
				ValueId: valueId,
			},
		}
	}
	return &SearchValueUpdate{
		SearchValue: SearchValue{
			Value:        self.value(),
			ValueId:      valueId,
			ValueVariant: self.rand.IntN(4) - 1,
		},
	}
}

// The values that the changes leave in an index, in value id order and variant
// order.
func valuesAfter(updates []*SearchValueUpdate) []SearchValue {
	values := []SearchValue{}
	for _, update := range updates {
		values = slices.DeleteFunc(values, func(value SearchValue) bool {
			return value.ValueId == update.ValueId && (update.Remove || value.ValueVariant == update.ValueVariant)
		})
		if !update.Remove {
			values = append(values, update.SearchValue)
		}
	}
	slices.SortFunc(values, func(a SearchValue, b SearchValue) int {
		if d := a.ValueId.Cmp(b.ValueId); d != 0 {
			return d
		}
		return a.ValueVariant - b.ValueVariant
	})
	return values
}

// Made-up places with their search strings, as model.Location.SearchStrings
// makes them: about 28 aliases for each string.
func syntheticPlaces(count int) [][]string {
	// a fixed seed, so that every run measures the same places
	r := rand.New(rand.NewPCG(1, 0))
	syllables := []string{
		"ka", "lo", "ri", "ven", "ta", "mar", "del", "san", "bo", "ne", "wil", "ton", "ham", "ber", "gra", "vi",
	}
	word := func(syllableCount int) string {
		text := ""
		for range syllableCount {
			text += syllables[r.IntN(len(syllables))]
		}
		return text
	}
	countries := []string{}
	for range 200 {
		countries = append(countries, word(3))
	}
	places := [][]string{}
	for range count {
		city := word(2 + r.IntN(2))
		if r.IntN(3) == 0 {
			city += " " + word(2)
		}
		region := word(3)
		country := countries[r.IntN(len(countries))]
		places = append(places, []string{
			fmt.Sprintf("%s, %s", city, country),
			fmt.Sprintf("%s (%s)", city, country[:2]),
			fmt.Sprintf("%s, %s", city, region),
		})
	}
	return places
}

// Made-up network names.
func syntheticNetworkNames(count int) []string {
	// a fixed seed, so that every run measures the same names
	r := rand.New(rand.NewPCG(2, 0))
	names := []string{}
	for range count {
		letters := make([]byte, 6+r.IntN(14))
		for i := range letters {
			letters[i] = "abcdefghijklmnopqrstuvwxyz0123456789-"[r.IntN(37)]
		}
		names = append(names, string(letters))
	}
	return names
}

// Ids in order, as a first load reads them.
func syntheticValueId(i int) server.Id {
	var valueId server.Id
	for j := range 8 {
		valueId[j] = byte(i >> (8 * (7 - j)))
	}
	return valueId
}
