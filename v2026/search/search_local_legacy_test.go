package search

// The local search as it was before the flat blocks (see localBlock), for the
// tests to compare with. The index was a map for each value, variant and
// length, from the alias to its letter counts. The code is the old code with
// other names, without the log lines and the database.
//
// The old search read its maps in random order, and that order decided which
// one of equally close aliases it returned. possibleResults gives all the
// results it could return. sortedAroundIdsRaw is the same search with the maps
// read in order, which is the order that the flat index has.

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/urnetwork/server/v2026"
)

type legacyAliasHisto struct {
	alias int
	histo legacyRuneHistogram
}

type legacyRuneCount struct {
	rune  rune
	count int
}

// Sorted immutable counts avoid hash lookups and map iterators for every
// candidate alias. Counts remain rune-based, including raw Unicode queries.
type legacyRuneHistogram []legacyRuneCount

type legacyLocalProjection struct {
	value        string
	valueId      server.Id
	valueVariant int

	// byte length -> alias value -> histogram
	lenValueHistos map[int]map[string]legacyAliasHisto
}

// Safe for concurrent use.
type legacySearchLocal struct {
	searchType     SearchType
	minAliasLength int
	settings       *SearchLocalSettings

	stateLock sync.RWMutex
	// value id -> variant -> projection
	valueIdVariantProjections map[server.Id]map[int]*legacyLocalProjection
}

func newLegacySearchLocal(searchType SearchType, minAliasLength int, parallelCount int) *legacySearchLocal {
	settings := DefaultSearchLocalSettings()
	settings.ParallelCount = parallelCount
	return &legacySearchLocal{
		searchType:                searchType,
		minAliasLength:            minAliasLength,
		settings:                  settings,
		valueIdVariantProjections: map[server.Id]map[int]*legacyLocalProjection{},
	}
}

func (self *legacySearchLocal) index(update *SearchValueUpdate) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if update.Remove {
		delete(self.valueIdVariantProjections, update.ValueId)
	} else {
		// update the value

		lenValueHistos := map[int]map[string]legacyAliasHisto{}

		insertOne := func(value string, alias int) {
			valueHistos, ok := lenValueHistos[len(value)]
			if !ok {
				valueHistos = map[string]legacyAliasHisto{}
				lenValueHistos[len(value)] = valueHistos
			}
			_, ok = valueHistos[value]
			if !ok {
				valueHistos[value] = legacyAliasHisto{
					alias: alias,
					histo: legacyCreateHisto(value),
				}
			}
		}

		for _, searchAlias := range GenerateAliases(update.Value, self.searchType, self.minAliasLength) {
			insertOne(searchAlias.Value, searchAlias.Alias)
		}

		p := &legacyLocalProjection{
			value:          update.Value,
			valueId:        update.ValueId,
			valueVariant:   update.ValueVariant,
			lenValueHistos: lenValueHistos,
		}

		// Queries retain these maps after releasing stateLock. Publish a new
		// variant map for this value so both serial and parallel readers can
		// share an immutable snapshot without cloning the entire index.
		variantProjections := maps.Clone(self.valueIdVariantProjections[update.ValueId])
		if variantProjections == nil {
			variantProjections = map[int]*legacyLocalProjection{}
		}
		variantProjections[update.ValueVariant] = p
		self.valueIdVariantProjections[update.ValueId] = variantProjections
	}
}

func (self *legacySearchLocal) aroundIdsRawN(ctx context.Context, query string, distance int, n int, options ...any) map[server.Id]*SearchResult {
	stats := &SearchStats{}
	limit := &SearchLimit{}
	for _, option := range options {
		switch v := option.(type) {
		case *SearchStats:
			stats = v
		case *SearchLimit:
			limit = v
		}
	}

	queryHisto := legacyCreateHisto(query)

	resultsCtx, resultsCancel := context.WithCancel(ctx)
	defer resultsCancel()
	go server.HandleError(func() {
		defer resultsCancel()
		select {
		case <-resultsCtx.Done():
		case <-ctx.Done():
		}
	})

	add := func(results map[server.Id]*SearchResult, variantProjections map[int]*legacyLocalProjection) (candidateCount int) {
		var r *SearchResult

		addLen := func(i int, minD int) {
			for _, p := range variantProjections {
				for v, h := range p.lenValueHistos[i] {
					if legacyMinHistoDistance(queryHisto, h.histo, distance) {
						candidateCount += 1
						d := legacyEditDistance(query, v)
						if d <= distance && (r == nil || d < r.ValueDistance) {
							r = &SearchResult{
								Value:         p.value,
								ValueVariant:  p.valueVariant,
								Alias:         h.alias,
								AliasValue:    v,
								ValueId:       p.valueId,
								ValueDistance: d,
							}
							if d == minD {
								return
							}
						}
					}
				}
			}
		}

		addLen(len(query), 0)
		for i := 1; i <= distance && (r == nil || i < r.ValueDistance); i += 1 {
			if j := len(query) - i; 0 <= j {
				addLen(j, i)
			}
			addLen(len(query)+i, i)
		}

		if r != nil {
			results[r.ValueId] = r
			if 0 < n && n <= len(results) {
				resultsCancel()
			}
		}
		return
	}

	var partitions [][]map[int]*legacyLocalProjection
	func() {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()

		if 1 < self.settings.ParallelCount {
			// ceil
			n := (len(self.valueIdVariantProjections) + self.settings.ParallelCount - 1) / self.settings.ParallelCount
			partitions = make([][]map[int]*legacyLocalProjection, self.settings.ParallelCount)
			i := 0
			for _, variantProjections := range self.valueIdVariantProjections {
				if n <= len(partitions[i]) {
					i += 1
				}
				partitions[i] = append(partitions[i], variantProjections)
			}
		} else {
			partitions = [][]map[int]*legacyLocalProjection{
				slices.Collect(maps.Values(self.valueIdVariantProjections)),
			}
		}
	}()

	var resultsMutex sync.Mutex
	results := map[server.Id]*SearchResult{}

	var wg sync.WaitGroup

	for _, partition := range partitions {
		wg.Add(1)
		go server.HandleError(func() {
			defer wg.Done()

			localResults := map[server.Id]*SearchResult{}
			localCandidateCount := 0

			func() {
				for _, variantProjections := range partition {
					select {
					case <-resultsCtx.Done():
						return
					default:
					}
					localCandidateCount += add(localResults, variantProjections)
				}
			}()

			func() {
				resultsMutex.Lock()
				defer resultsMutex.Unlock()

				maps.Copy(results, localResults)
				stats.CandidateCount += localCandidateCount
			}()
		})
	}

	wg.Wait()

	if 0 < limit.MostLikely {
		results = mostLikely(query, results, limit.MostLikely)
	}

	return results
}

func legacyCreateHisto(v string) legacyRuneHistogram {
	h := map[rune]int{}
	for _, r := range v {
		h[r] += 1
	}
	counts := make(legacyRuneHistogram, 0, len(h))
	for r, count := range h {
		counts = append(counts, legacyRuneCount{rune: r, count: count})
	}
	slices.SortFunc(counts, func(a, b legacyRuneCount) int {
		if a.rune < b.rune {
			return -1
		}
		if b.rune < a.rune {
			return 1
		}
		return 0
	})
	return counts
}

func legacyMinHistoDistance(a legacyRuneHistogram, b legacyRuneHistogram, distance int) bool {
	minD := 0
	// a is the larger histo
	if len(a) < len(b) {
		a, b = b, a
	}
	j := 0
	for _, entry := range a {
		for j < len(b) && b[j].rune < entry.rune {
			j++
		}
		cb := 0
		if j < len(b) && b[j].rune == entry.rune {
			cb = b[j].count
		}
		ca := entry.count
		if cb < ca {
			// there must be deletion or change of these
			minD += ca - cb
			if distance < minD {
				return false
			}
		}
	}
	return true
}

// The lengths of the old search in its order: the query's, then one less, one
// more, two less, two more, and so on.
func legacyLengths(query string, distance int) []int {
	lengths := []int{len(query)}
	for i := 1; i <= distance; i += 1 {
		if j := len(query) - i; 0 <= j {
			lengths = append(lengths, j)
		}
		lengths = append(lengths, len(query)+i)
	}
	return lengths
}

// The aliases of one value id with one length, in order: variants upwards,
// then alias numbers upwards. Each is a result with no distance.
func (self *legacySearchLocal) sortedAliases(valueId server.Id, length int) []SearchResult {
	aliases := []SearchResult{}
	variantProjections := self.valueIdVariantProjections[valueId]
	for _, valueVariant := range slices.Sorted(maps.Keys(variantProjections)) {
		p := variantProjections[valueVariant]
		valueHistos := p.lenValueHistos[length]
		aliasValues := slices.SortedFunc(maps.Keys(valueHistos), func(a string, b string) int {
			return valueHistos[a].alias - valueHistos[b].alias
		})
		for _, aliasValue := range aliasValues {
			aliases = append(aliases, SearchResult{
				Value:        p.value,
				ValueVariant: p.valueVariant,
				Alias:        valueHistos[aliasValue].alias,
				AliasValue:   aliasValue,
				ValueId:      p.valueId,
			})
		}
	}
	return aliases
}

// Whether the old search computed the edit distance of the alias.
func (self *legacySearchLocal) isCandidate(queryHisto legacyRuneHistogram, alias SearchResult, distance int) bool {
	p := self.valueIdVariantProjections[alias.ValueId][alias.ValueVariant]
	return legacyMinHistoDistance(queryHisto, p.lenValueHistos[len(alias.AliasValue)][alias.AliasValue].histo, distance)
}

// The old search with its maps read in order, one value id after the other.
func (self *legacySearchLocal) sortedAroundIdsRaw(query string, distance int) (results map[server.Id]*SearchResult, candidateCount int) {
	results = map[server.Id]*SearchResult{}
	queryHisto := legacyCreateHisto(query)
	for valueId := range self.valueIdVariantProjections {
		var r *SearchResult

		addLen := func(i int, minD int) {
			for _, alias := range self.sortedAliases(valueId, i) {
				if self.isCandidate(queryHisto, alias, distance) {
					candidateCount += 1
					d := legacyEditDistance(query, alias.AliasValue)
					if d <= distance && (r == nil || d < r.ValueDistance) {
						alias.ValueDistance = d
						r = &alias
						if d == minD {
							return
						}
					}
				}
			}
		}

		addLen(len(query), 0)
		for i := 1; i <= distance && (r == nil || i < r.ValueDistance); i += 1 {
			if j := len(query) - i; 0 <= j {
				addLen(j, i)
			}
			addLen(len(query)+i, i)
		}

		if r != nil {
			results[valueId] = r
		}
	}
	return
}

// All the results that the old search could return for each value id: the
// closest aliases of the first length that has one.
func (self *legacySearchLocal) possibleResults(query string, distance int) map[server.Id][]SearchResult {
	possibleResults := map[server.Id][]SearchResult{}
	queryHisto := legacyCreateHisto(query)
	for valueId := range self.valueIdVariantProjections {
		bestDistance := distance + 1
		for _, length := range legacyLengths(query, distance) {
			closest := []SearchResult{}
			for _, alias := range self.sortedAliases(valueId, length) {
				if !self.isCandidate(queryHisto, alias, distance) {
					continue
				}
				alias.ValueDistance = legacyEditDistance(query, alias.AliasValue)
				if 0 < len(closest) && alias.ValueDistance < closest[0].ValueDistance {
					closest = nil
				}
				if len(closest) == 0 || alias.ValueDistance == closest[0].ValueDistance {
					closest = append(closest, alias)
				}
			}
			if 0 < len(closest) && closest[0].ValueDistance < bestDistance {
				bestDistance = closest[0].ValueDistance
				possibleResults[valueId] = closest
			}
		}
	}
	return possibleResults
}

// https://en.wikipedia.org/wiki/Levenshtein_distance
func legacyEditDistance(a string, b string) int {
	// TODO only need to use O(MIN(n, m)) memory by using omly current and previous

	n := len(a) + 1
	m := len(b) + 1

	index := func(alen int, blen int) int {
		return alen + n*blen
	}
	table := make([]int, n*m)
	table[index(0, 0)] = 0
	for alen := 1; alen <= len(a); alen += 1 {
		table[index(alen, 0)] = alen
	}
	for blen := 1; blen <= len(b); blen += 1 {
		table[index(0, blen)] = blen
	}
	for alen := 1; alen <= len(a); alen += 1 {
		for blen := 1; blen <= len(b); blen += 1 {
			if a[alen-1] == b[blen-1] {
				table[index(alen, blen)] = table[index(alen-1, blen-1)]
			} else {
				table[index(alen, blen)] = 1 + min(
					table[index(alen-1, blen)],
					table[index(alen, blen-1)],
					table[index(alen-1, blen-1)],
				)
			}
		}
	}
	return table[index(len(a), len(b))]
}
