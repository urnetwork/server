package search

// The first load of a local search against the database: which values its pages
// read, and where in the update log its polls start.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A realm's pages hold every variant of every value, also where a page ends
// between the variants of one value. The next page starts after the value's id,
// so the variants past the end were left out of the load. The polls read them
// from the update log, up to an hour later on a long log.
func TestSearchDbPagesHoldEveryVariant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		searchDb := NewSearchDb("page_variants", SearchTypeFull)
		variantCount := 3
		values := map[server.Id][]int{}
		for range 5 {
			valueId := server.NewId()
			values[valueId] = nil
			for variant := range variantCount {
				searchDb.Add(ctx, "paged value", valueId, variant)
			}
		}
		for limit := 1; limit <= 2*variantCount; limit += 1 {
			pages := map[server.Id][]int{}
			var startValueId server.Id
			for {
				page := searchDb.OrderedSearchValues(ctx, startValueId, limit)
				if len(page) == 0 {
					break
				}
				for _, value := range page {
					pages[value.ValueId] = append(pages[value.ValueId], value.ValueVariant)
				}
				startValueId = page[len(page)-1].ValueId
			}
			for valueId := range values {
				variants := pages[valueId]
				slices.Sort(variants)
				if !slices.Equal(variants, []int{0, 1, 2}) {
					t.Errorf("pages of %d: a value has the variants %v, want each of the %d once", limit, variants, variantCount)
				}
			}
		}
	})
}

// The database index of a search whose load the test ends, and whose polls it
// watches.
type watchedLoadSearch struct {
	*SearchDb
	// runs once the load has read every value, before it is done
	loaded func()
	// each poll's start and what it read
	polls chan watchedPoll
}

type watchedPoll struct {
	position SearchUpdatePosition
	updates  []*SearchValueUpdate
}

func (self *watchedLoadSearch) OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) []*SearchValue {
	values := self.SearchDb.OrderedSearchValues(ctx, startValueId, limit)
	if len(values) == 0 {
		self.loaded()
	}
	return values
}

func (self *watchedLoadSearch) OrderedSearchRecordsAfter(ctx context.Context, position SearchUpdatePosition, limit int) ([]*SearchValueUpdate, SearchUpdatePosition) {
	updates, nextPosition := self.SearchDb.OrderedSearchRecordsAfter(ctx, position, limit)
	select {
	case self.polls <- watchedPoll{position: position, updates: updates}:
	case <-ctx.Done():
	}
	return updates, nextPosition
}

// The first poll starts where the log was when the load started. It reads the
// value a transaction wrote before the load and committed after it, and the
// value another process added while the load ran, so the search holds both. It
// used to start at the log's first record, so on a long log neither was read
// for many polls.
func TestSearchLocalPollsFromWhereTheLoadStarted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		realm := "load_position"
		searchDb := NewSearchDb(realm, SearchTypeFull)
		loadedValueId := server.NewId()
		searchDb.Add(ctx, "loaded value", loadedValueId, 0)

		openValueId := server.NewId()
		open := holdSearchTx(t, ctx, func(tx server.PgTx) {
			searchDb.AddInTx(ctx, "open value", openValueId, 0, tx)
		}, false)
		defer open.End()
		addedValueId := server.NewId()

		watched := &watchedLoadSearch{
			SearchDb: searchDb,
			polls:    make(chan watchedPoll),
		}
		watched.loaded = func() {
			searchDb.Add(ctx, "added value", addedValueId, 0)
			open.End()
		}
		settings := DefaultSearchLocalSettings()
		settings.UpdatePollTimeout = time.Millisecond
		searchLocal := NewSearchLocal(ctx, watched, settings)
		defer searchLocal.Close()

		first := <-watched.polls
		if first.position.xid == 0 || open.xid < first.position.xid {
			t.Errorf("the first poll starts at transaction %d, want one from 1 to the open transaction %d", first.position.xid, open.xid)
		}
		// the next poll starts once the first one's records are in the index
		<-watched.polls
		for _, c := range []struct {
			value   string
			valueId server.Id
		}{
			{value: "loaded value", valueId: loadedValueId},
			{value: "open value", valueId: openValueId},
			{value: "added value", valueId: addedValueId},
		} {
			if !searchHolds(ctx, searchLocal, c.value, c.valueId) {
				t.Errorf("after the first poll, the search does not hold %q", c.value)
			}
		}
	})
}
