package model

// Without the database: name checks at processes that have not loaded their
// names yet, as after a deploy or a restart. Each such check used to go to the
// database index, twice for a name whose skeleton is another text, and each
// search there read about a million entries, so twelve processes that started
// together took the database's whole cpu and slowed every request.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/lookalike"
	"github.com/urnetwork/server/v2026/search"
)

// The network name search's database index with one name, read by the first
// load once the test releases it. It counts the searches that come to it.
type heldLoadSearch struct {
	search.Search
	value       *search.SearchValue
	release     chan struct{}
	searchCount atomic.Int64
}

func newHeldLoadSearch(networkName string) *heldLoadSearch {
	return &heldLoadSearch{
		Search:  newNetworkNameSearchDb(),
		value:   &search.SearchValue{Value: networkName, ValueId: server.NewId()},
		release: make(chan struct{}),
	}
}

func (self *heldLoadSearch) CurrentSearchUpdatePosition(ctx context.Context) search.SearchUpdatePosition {
	return search.SearchUpdatePosition{}
}

func (self *heldLoadSearch) OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) []*search.SearchValue {
	if startValueId != (server.Id{}) {
		return nil
	}
	select {
	case <-self.release:
		return []*search.SearchValue{self.value}
	case <-ctx.Done():
		panic(ctx.Err())
	}
}

func (self *heldLoadSearch) OrderedSearchRecordsAfter(ctx context.Context, position search.SearchUpdatePosition, limit int) ([]*search.SearchValueUpdate, search.SearchUpdatePosition) {
	return nil, position
}

func (self *heldLoadSearch) AnyAround(ctx context.Context, query string, distance int) bool {
	self.searchCount.Add(1)
	ctx.Done()
	return false
}

func (self *heldLoadSearch) AroundIdsRaw(ctx context.Context, query string, distance int, options ...any) map[server.Id]*search.SearchResult {
	self.searchCount.Add(1)
	ctx.Done()
	return nil
}

// Makes the process's network name search one over the index, until the test
// ends or the returned func is called.
func startNetworkNameSearch(ctx context.Context, index search.Search) (stop func()) {
	processSearch := search.NewSearchLocalWithFold(ctx, index, search.DefaultSearchLocalSettings(), lookalike.Skeleton)
	previousNetworkNameSearch := networkNameSearch
	networkNameSearch = func() *search.SearchLocal {
		return processSearch
	}
	return func() {
		networkNameSearch = previousNetworkNameSearch
		processSearch.Close()
	}
}

// A check's context. It reports once when the check asks when it ends, as a
// check does that waits and as the held index does for one that searches.
type observedContext struct {
	context.Context
	once     sync.Once
	observed func()
}

func (self *observedContext) Done() <-chan struct{} {
	self.once.Do(self.observed)
	return self.Context.Done()
}

// Many processes start and each gets checks before its names are loaded. No
// check searches the database index, and each is answered by all of the names
// once they are loaded: a free name, the held one, one within an edit of it,
// and one that only its skeleton shows, for a new network and for a rename.
func TestNameChecksWhileTheNamesLoadNeverSearchTheDatabase(t *testing.T) {
	ctx := context.Background()
	for process := range 12 {
		index := newHeldLoadSearch("harbor-lantem-7")
		stop := startNetworkNameSearch(ctx, index)

		var started sync.WaitGroup
		var ended sync.WaitGroup
		renamedNetworkId := server.NewId()
		for _, exceptNetworkId := range []*server.Id{nil, &renamedNetworkId} {
			for _, c := range []struct {
				networkName string
				near        bool
			}{
				{networkName: fmt.Sprintf("willow-cove-%d", process), near: false},
				{networkName: "harbor-lantem-7", near: true},
				{networkName: "harbor-lantem-8", near: true},
				{networkName: "harbor-lantern-7", near: true},
				{networkName: "harb0r-1antern-7", near: true},
			} {
				started.Add(1)
				ended.Add(1)
				checkCtx := &observedContext{Context: ctx, observed: started.Done}
				go func() {
					defer ended.Done()
					if near := networkNameNearAnotherNetwork(checkCtx, c.networkName, exceptNetworkId); near != c.near {
						t.Errorf("process %d: %q is near another network's name %t, want %t", process, c.networkName, near, c.near)
					}
				}()
			}
		}
		// every check waits for the names, or has searched the database
		started.Wait()
		close(index.release)
		ended.Wait()
		if searchCount := index.searchCount.Load(); searchCount != 0 {
			t.Errorf("process %d: the checks searched the database %d times, want 0", process, searchCount)
		}
		stop()
	}
}
