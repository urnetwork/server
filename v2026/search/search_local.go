package search

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"maps"
	// "golang.org/x/sync/semaphore"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// search local provides a local search implementation around an upstream index
// the implementation is basic with parallel scans and fast rejects
//
// A search for whole values within one edit (SearchTypeFull) does not scan them
// all: it looks up the few texts it can match (see localNearIndex), and gives the
// same results.
//
// A folding search (NewSearchLocalWithFold) also keeps each value's folded form
// in its index, under its own variant (foldedVariant), when the fold changes
// the value. Its searches then match a query against the values and their
// folded forms alike, so a search for a folded query finds every value whose
// folded form is near it. The folded forms are made in memory only, from the
// values the index loads and the records it reads: the database index and its
// update log keep the values alone, so a fold needs no stored entries and no
// backfill. Until the first load is done, a search goes to the database index,
// as every search does, and finds only the values themselves there.
//
// A load that fails is tried again, from where it stopped, and the searches stay
// at the database index until one is done. A search there can read a large part
// of the realm, so requests of many processes that start at once must not each
// make one: they wait for the load (WaitForInitialSync), as the network name
// rule does (model/network_name_load.go).

func DefaultSearchLocalSettings() *SearchLocalSettings {
	return &SearchLocalSettings{
		UpdatePollTimeout: 15 * time.Second,
		ParallelCount:     8,
		BlockValueCount:   64,
		NearBucketCount:   1 << 18,
	}
}

type SearchLocalSettings struct {
	UpdatePollTimeout time.Duration
	ParallelCount     int
	// The most values in one block of the index (see localBlock). A write makes
	// one block anew, so a smaller count makes writes cheaper, and a larger one
	// leaves fewer objects in memory. Below 1, each value id has its own block.
	BlockValueCount int
	// How many buckets hold the values by their text, for a search of whole
	// values (see localNearIndex). An empty bucket takes 24 bytes, and each
	// value about 4 more. A search reads the buckets of the texts it looks up
	// in full, so they should not hold more than some hundred values each.
	// Below 1, there are none, and every search scans all the values.
	NearBucketCount int
}

type runeCount struct {
	rune  rune
	count int
}

// The runes of a text and how often each one is in it, in rune order.
type runeHistogram []runeCount

type SearchLocal struct {
	ctx    context.Context
	cancel context.CancelFunc

	impl     Search
	settings *SearchLocalSettings

	initialSync context.Context

	stateLock sync.RWMutex
	// a scan of all the values reads a copy of the list, so that it holds the
	// lock only to copy
	blocks localBlocks
	// the values by their text; nil when every search scans them all
	near *localNearIndex

	// the update poll's position in the update log; read and written only by
	// the update loop: its load, then pollUpdates
	updatePosition SearchUpdatePosition

	// folds a value to the form the index keeps beside it; nil keeps the values
	// alone. Pure, and safe for concurrent use
	fold func(value string) string
}

// The most records one poll of the update log reads past its position.
const searchLocalUpdateLimit = 10000

func NewSearchLocalWithDefaults(ctx context.Context, impl Search) *SearchLocal {
	return NewSearchLocal(ctx, impl, DefaultSearchLocalSettings())
}

func NewSearchLocal(ctx context.Context, impl Search, settings *SearchLocalSettings) *SearchLocal {
	return NewSearchLocalWithFold(ctx, impl, settings, nil)
}

// A local search whose index keeps, beside each value, its form under the fold
// when the fold changes it (see the file header). The values of a folding
// search's realm have variants of 0 and above. A nil fold keeps the values
// alone, as NewSearchLocal does.
func NewSearchLocalWithFold(ctx context.Context, impl Search, settings *SearchLocalSettings, fold func(value string) string) *SearchLocal {
	cancelCtx, cancel := context.WithCancel(ctx)

	initialSync, initialSyncDone := context.WithCancel(cancelCtx)
	searchLocal := &SearchLocal{
		ctx:         cancelCtx,
		cancel:      cancel,
		impl:        impl,
		initialSync: initialSync,
		settings:    settings,
		near:        newSearchLocalNear(impl.SearchType(), settings),
		fold:        fold,
	}
	go server.HandleError(func() {
		searchLocal.update(initialSyncDone)
	}, cancel)

	return searchLocal
}

// The index of the values by their text, for a search whose aliases are whole
// values. The aliases of the other types are parts of values, too many to look
// up, and their searches allow more edits: nil.
func newSearchLocalNear(searchType SearchType, settings *SearchLocalSettings) *localNearIndex {
	if searchType != SearchTypeFull || settings.NearBucketCount < 1 {
		return nil
	}
	return newLocalNearIndex(settings.NearBucketCount, localNearRefBits)
}

// Loads the index, then keeps it on the update log until the search closes. A
// read that fails ends its load or poll alone, and the next try goes on after
// UpdatePollTimeout. It used to end the updates for the life of the process and
// close the search, which then answered from the part it had loaded.
//
// The polls start at the log's position from before the load. They used to
// start at the log's first record and read it all again, a limited part each
// time: with millions of records, a process did not see the names other
// processes took until about an hour after its start.
func (self *SearchLocal) update(initialSyncDone context.CancelFunc) {
	defer self.cancel()

	startTime := time.Now()
	valueCount := 0
	positioned := false
	var startValueId server.Id
	load := func() {
		if !positioned {
			self.updatePosition = self.impl.CurrentSearchUpdatePosition(self.ctx)
			positioned = true
		}
		for {
			values := self.OrderedSearchValues(self.ctx, startValueId, searchLocalUpdateLimit)
			if len(values) == 0 {
				return
			}
			self.indexPage(values)
			valueCount += len(values)
			startValueId = values[len(values)-1].ValueId
		}
	}
	for server.HandleError(load) != nil {
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.UpdatePollTimeout):
		}
	}
	initialSyncDone()
	glog.Infof("[s][%s]loaded %d values in %s\n", self.Realm(), valueCount, time.Since(startTime).Round(time.Millisecond))

	for {
		server.HandleError(func() {
			self.pollUpdates(searchLocalUpdateLimit)
		})

		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.UpdatePollTimeout):
		}
	}
}

// Indexes the update log's records past the poll's position, at most limit
// of them, and the records of the transactions the position lists that have
// since finished, then moves the position (see SearchUpdatePosition). It
// waits on no transaction: one still in progress is read by a later poll.
// Called by the update loop on its timer, and directly by tests.
func (self *SearchLocal) pollUpdates(limit int) {
	updates, nextPosition := self.impl.OrderedSearchRecordsAfter(self.ctx, self.updatePosition, limit)
	for _, update := range updates {
		self.index(update)
	}
	self.updatePosition = nextPosition
}

func (self *SearchLocal) WaitForInitialSync(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-self.initialSync.Done():
		return true
	}
}

func (self *SearchLocal) Close() {
	self.cancel()
}

// Makes the change of one record in the index. A search that has started goes
// on with the index as it was.
func (self *SearchLocal) index(update *SearchValueUpdate) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.indexWithLock(update)
}

func (self *SearchLocal) indexWithLock(update *SearchValueUpdate) {
	if update.Remove {
		if glog.V(1) {
			glog.Infof("[s][%s][%s]index update[%d] remove\n", self.Realm(), update.ValueId, update.UpdateId)
		}
		self.changed(self.blocks.remove(update.ValueId))
	} else {
		// update the value

		if glog.V(1) {
			// the value is not logged, even masked: a network name's first and
			// last characters are part of the person's own name for it
			glog.Infof("[s][%s][%s/%d]index update[%d] add\n", self.Realm(), update.ValueId, update.ValueVariant, update.UpdateId)
		}

		if self.blocks.has(&update.SearchValue) {
			// the polls read again what was written while the first load ran,
			// and what this process wrote itself
			return
		}
		self.changed(self.blocks.set(&update.SearchValue, self.aliases(update.Value), self.settings.BlockValueCount))

		if self.fold != nil && 0 <= update.ValueVariant {
			if folded := self.folded(&update.SearchValue); folded.Value == update.Value {
				// the value is its own folded form; a folded form kept for
				// an earlier value of the variant goes
				self.changed(self.blocks.removeVariant(folded.ValueId, folded.ValueVariant))
			} else {
				self.changed(self.blocks.set(folded, self.aliases(folded.Value), self.settings.BlockValueCount))
			}
		}
	}
}

// Adds a page of the first load, with the folded forms, and leaves the index as
// it is when each value is added alone (see index). The pages come in value id
// order, so nearly every value goes after all that the index has, and those are
// added together, which makes each block once.
func (self *SearchLocal) indexPage(values []*SearchValue) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	isAfter := func(value *SearchValue) bool {
		if len(self.blocks) == 0 {
			return true
		}
		last := self.blocks[len(self.blocks)-1]
		return last.values[len(last.values)-1].valueId.Cmp(value.ValueId) < 0
	}

	afterValues := make([]*SearchValue, 0, 2*len(values))
	for _, value := range values {
		if !isAfter(value) {
			// this process wrote a later value id while the load ran
			self.indexWithLock(&SearchValueUpdate{
				SearchValue: *value,
			})
			continue
		}
		if self.fold != nil && 0 <= value.ValueVariant {
			if folded := self.folded(value); folded.Value != value.Value {
				afterValues = append(afterValues, folded)
			}
		}
		afterValues = append(afterValues, value)
	}
	slices.SortFunc(afterValues, func(a *SearchValue, b *SearchValue) int {
		if d := a.ValueId.Cmp(b.ValueId); d != 0 {
			return d
		}
		return cmp.Compare(a.ValueVariant, b.ValueVariant)
	})
	runsOf := func(value string) []localRun {
		return newLocalRuns(value, self.aliases(value))
	}
	self.changed(self.blocks.addAfter(afterValues, runsOf, self.settings.BlockValueCount))
}

// Makes the change of a write to the blocks in the values by their text.
func (self *SearchLocal) changed(change localChange) {
	if self.near != nil {
		self.near.change(change)
	}
}

func (self *SearchLocal) aliases(value string) []SearchAlias {
	return GenerateAliases(value, self.SearchType(), self.MinAliasLength())
}

// The value's folded form, under its own variant.
func (self *SearchLocal) folded(value *SearchValue) *SearchValue {
	return &SearchValue{
		Value:        self.fold(value.Value),
		ValueId:      value.ValueId,
		ValueVariant: foldedVariant(value.ValueVariant),
	}
}

// The variant under which a folding search keeps the folded form of a
// value's variant: below 0, where no value is added, one for each variant.
func foldedVariant(valueVariant int) int {
	return -1 - valueVariant
}

func (self *SearchLocal) Realm() string {
	return self.impl.Realm()
}

func (self *SearchLocal) SearchType() SearchType {
	return self.impl.SearchType()
}

func (self *SearchLocal) MinAliasLength() int {
	return self.impl.MinAliasLength()
}

func (self *SearchLocal) AnyAround(ctx context.Context, query string, distance int) bool {
	select {
	case <-self.initialSync.Done():
		results := self.aroundIdsRawN(ctx, query, distance, 1)
		return 0 < len(results)
	default:
		return self.impl.AnyAround(ctx, query, distance)
	}

}

func (self *SearchLocal) Around(ctx context.Context, query string, distance int, options ...any) []*SearchResult {
	return self.AroundRaw(ctx, NormalizeForSearch(query), distance, options...)
}

func (self *SearchLocal) AroundRaw(ctx context.Context, query string, distance int, options ...any) []*SearchResult {

	select {
	case <-self.initialSync.Done():
		results := self.aroundIdsRawN(ctx, query, distance, 0, options...)
		return slices.Collect(maps.Values(results))
	default:
		return self.impl.AroundRaw(ctx, query, distance, options...)
	}
}

func (self *SearchLocal) AroundIds(ctx context.Context, query string, distance int, options ...any) map[server.Id]*SearchResult {
	return self.AroundIdsRaw(ctx, NormalizeForSearch(query), distance, options...)
}

func (self *SearchLocal) AroundIdsRaw(ctx context.Context, query string, distance int, options ...any) map[server.Id]*SearchResult {

	select {
	case <-self.initialSync.Done():
		return self.aroundIdsRawN(ctx, query, distance, 0, options...)
	default:
		return self.impl.AroundIdsRaw(ctx, query, distance, options...)
	}

}

func (self *SearchLocal) aroundIdsRawN(ctx context.Context, query string, distance int, n int, options ...any) map[server.Id]*SearchResult {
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

	var results map[server.Id]*SearchResult
	if blocks, ok := self.nearBlocks(query, distance); ok {
		scan := newLocalScan(query, distance)
		results = map[server.Id]*SearchResult{}
		for _, block := range blocks {
			if ctx.Err() != nil || 0 < n && n <= len(results) {
				break
			}
			scan.scan(block, results)
		}
		stats.CandidateCount += scan.candidateCount
	} else {
		results = self.scanAll(ctx, query, distance, n, stats)
	}

	if 0 < limit.MostLikely {
		results = mostLikely(query, results, limit.MostLikely)
	}

	return results
}

// The blocks that can have a value within the distance, when the values by their
// text can tell. All of them are from one state of the index.
func (self *SearchLocal) nearBlocks(query string, distance int) (blocks []*localBlock, ok bool) {
	if self.near == nil {
		return nil, false
	}

	self.stateLock.RLock()
	defer self.stateLock.RUnlock()

	return self.near.near(query, distance)
}

// Scans every value of the index, with ParallelCount goroutines. Adds what it
// compared to the stats.
func (self *SearchLocal) scanAll(ctx context.Context, query string, distance int, n int, stats *SearchStats) map[server.Id]*SearchResult {
	resultsCtx, resultsCancel := context.WithCancel(ctx)
	defer resultsCancel()
	go server.HandleError(func() {
		defer resultsCancel()
		select {
		case <-resultsCtx.Done():
		case <-ctx.Done():
		}
	})

	blocks := func() localBlocks {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()

		return slices.Clone(self.blocks)
	}()

	var partitions []localBlocks
	if 0 < len(blocks) {
		// ceil
		parallelCount := max(1, self.settings.ParallelCount)
		n := (len(blocks) + parallelCount - 1) / parallelCount
		partitions = slices.Collect(slices.Chunk(blocks, n))
	}

	localScan := newLocalScan(query, distance)

	var resultsMutex sync.Mutex
	results := map[server.Id]*SearchResult{}

	var wg sync.WaitGroup

	for _, partition := range partitions {
		wg.Add(1)
		go server.HandleError(func() {
			defer wg.Done()

			localResults := map[server.Id]*SearchResult{}
			scan := *localScan

			func() {
				for _, block := range partition {
					select {
					case <-resultsCtx.Done():
						return
					default:
					}
					scan.scan(block, localResults)
					if 0 < n && n <= len(localResults) {
						resultsCancel()
					}
				}
			}()

			func() {
				resultsMutex.Lock()
				defer resultsMutex.Unlock()

				maps.Copy(results, localResults)
				stats.CandidateCount += scan.candidateCount
			}()
		})
	}

	wg.Wait()

	return results
}

func (self *SearchLocal) Add(ctx context.Context, value string, valueId server.Id, valueVariant int) {
	self.AddRaw(ctx, NormalizeForSearch(value), valueId, valueVariant)
}

func (self *SearchLocal) AddRaw(ctx context.Context, value string, valueId server.Id, valueVariant int) {
	self.index(&SearchValueUpdate{
		SearchValue: SearchValue{
			Value:        value,
			ValueId:      valueId,
			ValueVariant: valueVariant,
		},
	})
	self.impl.AddRaw(ctx, value, valueId, valueVariant)
}

func (self *SearchLocal) AddInTx(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx) {
	self.AddRawInTx(ctx, NormalizeForSearch(value), valueId, valueVariant, tx)
}

func (self *SearchLocal) AddRawInTx(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx) {
	self.index(&SearchValueUpdate{
		SearchValue: SearchValue{
			Value:        value,
			ValueId:      valueId,
			ValueVariant: valueVariant,
		},
	})
	self.impl.AddRawInTx(ctx, value, valueId, valueVariant, tx)
}

// Writes the value's entries in the caller's transaction, as AddInTx does, and
// returns the post that updates the local index, for the caller to run once
// the transaction commits (server.RunPosts). AddInTx updates the local index
// at the call, so a transaction that then rolls back leaves it on a value the
// database never kept, which the update poll does not correct: it replays only
// newer committed update records.
func (self *SearchLocal) AddInTxPost(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx) server.PostFunction {
	value = NormalizeForSearch(value)
	self.impl.AddRawInTx(ctx, value, valueId, valueVariant, tx)
	return func() any {
		self.index(&SearchValueUpdate{
			SearchValue: SearchValue{
				Value:        value,
				ValueId:      valueId,
				ValueVariant: valueVariant,
			},
		})
		return nil
	}
}

func (self *SearchLocal) Remove(ctx context.Context, valueId server.Id) {
	self.index(&SearchValueUpdate{
		Remove: true,
		SearchValue: SearchValue{
			ValueId: valueId,
		},
	})
	self.impl.Remove(ctx, valueId)
}

func (self *SearchLocal) RemoveInTx(ctx context.Context, valueId server.Id, tx server.PgTx) {
	self.index(&SearchValueUpdate{
		Remove: true,
		SearchValue: SearchValue{
			ValueId: valueId,
		},
	})
	self.impl.RemoveInTx(ctx, valueId, tx)
}

// Removes the value's entries in the caller's transaction, as RemoveInTx does,
// and returns the post that removes it from the local index, for the caller
// to run once the transaction commits (server.RunPosts). See AddInTxPost.
func (self *SearchLocal) RemoveInTxPost(ctx context.Context, valueId server.Id, tx server.PgTx) server.PostFunction {
	self.impl.RemoveInTx(ctx, valueId, tx)
	return func() any {
		self.index(&SearchValueUpdate{
			Remove: true,
			SearchValue: SearchValue{
				ValueId: valueId,
			},
		})
		return nil
	}
}

func (self *SearchLocal) OrderedSearchRecordsAfter(ctx context.Context, position SearchUpdatePosition, limit int) ([]*SearchValueUpdate, SearchUpdatePosition) {
	return self.impl.OrderedSearchRecordsAfter(ctx, position, limit)
}

func (self *SearchLocal) CurrentSearchUpdatePosition(ctx context.Context) SearchUpdatePosition {
	return self.impl.CurrentSearchUpdatePosition(ctx)
}

func (self *SearchLocal) OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) []*SearchValue {
	return self.impl.OrderedSearchValues(ctx, startValueId, limit)
}

func createHisto(v string) runeHistogram {
	h := map[rune]int{}
	for _, r := range v {
		h[r] += 1
	}
	counts := make(runeHistogram, 0, len(h))
	for r, count := range h {
		counts = append(counts, runeCount{rune: r, count: count})
	}
	slices.SortFunc(counts, func(a, b runeCount) int {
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

func minHistoDistance(a runeHistogram, b runeHistogram, distance int) bool {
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
