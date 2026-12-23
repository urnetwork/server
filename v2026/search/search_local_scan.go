package search

import (
	"math"
	"math/bits"
	"unicode/utf8"

	"github.com/urnetwork/server/v2026"
)

// A search over blocks of a local index. Not safe for concurrent use: each
// goroutine of a search has its own copy.
//
// A scan of a block has two steps. The first one reads the text of each run
// once and lists the candidates, which are the aliases whose letter counts are
// near enough to the query's (see minHistoDistance). Most runs have none. The
// second one computes the edit distance of the candidates and keeps the best
// match of each value id.
type localScan struct {
	query    string
	distance int

	// the lengths an alias can have to be within the distance
	minLength int
	maxLength int

	queryHisto     runeHistogram
	queryRuneCount int
	// For each ascii letter, how many of the query's are left for the alias
	// that is being read: less than 0 when the alias has more of them. Between
	// runs these are the letter counts of the query.
	remainingCounts [utf8.RuneSelf]int32

	// the candidates of the block that is being scanned
	candidates     []localCandidate
	candidateCount int

	editTable []int
}

// An alias of a block: the run and the length.
type localCandidate struct {
	runIndex uint32
	length   uint32
}

func newLocalScan(query string, distance int) *localScan {
	lengthDistance := min(max(0, distance), math.MaxInt32)
	scan := &localScan{
		query:      query,
		distance:   distance,
		minLength:  max(0, len(query)-lengthDistance),
		maxLength:  len(query) + lengthDistance,
		queryHisto: createHisto(query),
	}
	for _, runeCount := range scan.queryHisto {
		scan.queryRuneCount += runeCount.count
		if runeCount.rune < utf8.RuneSelf {
			scan.remainingCounts[runeCount.rune] = int32(runeCount.count)
		}
	}
	return scan
}

// Adds the best match of each value id of the block to the results.
func (self *localScan) scan(block *localBlock, results map[server.Id]*SearchResult) {
	self.candidates = self.candidates[:0]
	for runIndex := range block.runs {
		run := &block.runs[runIndex]
		minLength := max(self.minLength, int(run.shortestLength))
		maxLength := min(self.maxLength, int(run.longestLength))
		if maxLength < minLength {
			continue
		}
		self.addCandidates(block, runIndex, minLength, maxLength)
	}

	// the candidates of one value id are next to each other
	valueIdOf := func(candidate localCandidate) server.Id {
		return block.values[block.runs[candidate.runIndex].valueIndex].valueId
	}
	for i := 0; i < len(self.candidates); {
		valueId := valueIdOf(self.candidates[i])
		j := i + 1
		for j < len(self.candidates) && valueIdOf(self.candidates[j]) == valueId {
			j += 1
		}
		if result := self.bestMatch(block, self.candidates[i:j]); result != nil {
			results[valueId] = result
		}
		i = j
	}
}

// Lists the run's candidates with a length from minLength to maxLength.
//
// It counts two things as it reads: over, the letters that the alias has and
// the query lacks, and under, the letters that the query has and the alias
// lacks. One more letter of the text makes the next longer alias, so one read
// covers all lengths. Gives what minHistoDistance gives for each length.
func (self *localScan) addCandidates(block *localBlock, runIndex int, minLength int, maxLength int) {
	text := block.text[block.runs[runIndex].textStart:][:maxLength]
	distance := max(0, self.distance)
	// with more letters over than this, no length is near
	maxOver := distance + max(0, maxLength-self.queryRuneCount)

	over := 0
	length := 0
	for {
		// here the alias is ascii, so each byte is a rune
		if minLength <= length {
			under := over + self.queryRuneCount - length
			near := under <= distance
			if near != (over <= distance) && len(self.queryHisto) < asciiRuneCount(text[:length]) {
				// the side with more different letters decides
				near = !near
			}
			if near {
				self.candidates = append(self.candidates, localCandidate{
					runIndex: uint32(runIndex),
					length:   uint32(length),
				})
			}
		}
		if length == maxLength {
			break
		}
		c := text[length]
		if utf8.RuneSelf <= c {
			self.addRuneCandidates(block, runIndex, max(minLength, length+1), maxLength)
			break
		}
		length += 1
		self.remainingCounts[c] -= 1
		if self.remainingCounts[c] < 0 {
			over += 1
			if maxOver < over {
				break
			}
		}
	}

	for i := 0; i < length; i += 1 {
		self.remainingCounts[text[i]] += 1
	}
}

// Lists the run's candidates with a length from minLength to maxLength, for
// aliases that are not ascii. Very few are: see NormalizeForSearch.
func (self *localScan) addRuneCandidates(block *localBlock, runIndex int, minLength int, maxLength int) {
	text := block.text[block.runs[runIndex].textStart:][:maxLength]
	for length := minLength; length <= maxLength; length += 1 {
		if minHistoDistance(self.queryHisto, createHisto(text[:length]), self.distance) {
			self.candidates = append(self.candidates, localCandidate{
				runIndex: uint32(runIndex),
				length:   uint32(length),
			})
		}
	}
}

// The best match among the candidates of one value id. Nil when none is within
// the distance.
//
// The alias with the smallest edit distance wins. When some are equal, the
// order is the one of the comparisons, and the first one wins:
//  1. the length: the query's, then one less, one more, two less, two more, ...
//  2. the lowest variant
//  3. the lowest alias number
func (self *localScan) bestMatch(block *localBlock, candidates []localCandidate) *SearchResult {
	var best localCandidate
	bestDistance := -1

	compareLength := func(length int, minDistance int) {
		for _, candidate := range candidates {
			if int(candidate.length) != length {
				continue
			}
			self.candidateCount += 1
			alias := block.text[block.runs[candidate.runIndex].textStart:][:length]
			var d int
			d, self.editTable = editDistanceWithTable(self.query, alias, self.editTable)
			if d <= self.distance && (bestDistance < 0 || d < bestDistance) {
				best = candidate
				bestDistance = d
				if d == minDistance {
					return
				}
			}
		}
	}

	compareLength(len(self.query), 0)
	for i := 1; i <= self.distance && (bestDistance < 0 || i < bestDistance); i += 1 {
		if j := len(self.query) - i; 0 <= j {
			compareLength(j, i)
		}
		compareLength(len(self.query)+i, i)
	}

	if bestDistance < 0 {
		return nil
	}
	run := &block.runs[best.runIndex]
	value := &block.values[run.valueIndex]
	length := int(best.length)
	return &SearchResult{
		Value:         block.value(int(run.valueIndex)),
		ValueVariant:  value.valueVariant,
		Alias:         run.alias(length),
		AliasValue:    block.text[run.textStart:][:length],
		ValueId:       value.valueId,
		ValueDistance: bestDistance,
	}
}

// How many different runes the ascii text has.
func asciiRuneCount(text string) int {
	var seen [utf8.RuneSelf / 64]uint64
	for i := 0; i < len(text); i += 1 {
		seen[text[i]/64] |= 1 << (text[i] % 64)
	}
	return bits.OnesCount64(seen[0]) + bits.OnesCount64(seen[1])
}
