package model

// The network name search while a process loads it. The search keeps every
// network's name in memory and loads them in the background, for about a minute
// on ten million names. Until then its database index can answer, but each
// search there reads every projection entry that shares a character with the
// name, about a million, and it holds the names without their skeletons. When
// the processes of a deploy answered name checks from it, a few searches a
// second took the database's whole cpu, and every request of every process was
// slow for minutes.
//
// So the near-duplicate rule never searches the database: a check waits for the
// names, and ends unanswered when they do not come (awaitNetworkNames). It is
// never answered from less than all of the names, so a process that starts is
// no way around the rule. The api waits for the names before it serves, within
// a bound, so a check seldom has to (api/run.go).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/server"

	"github.com/urnetwork/server/search"
)

type NetworkNameLoadSettings struct {
	// The longest the start of a service that checks names waits for them
	// before it serves. A container that does not serve within two minutes of
	// its start is stopped, and the load is slower when many processes start
	// at once, so the wait is half of that: a process that has not loaded the
	// names by then serves everything but the name checks, which wait on.
	StartTimeout time.Duration
	// The longest one name check waits for the names, well under the api's
	// write timeout.
	CheckTimeout time.Duration
}

func DefaultNetworkNameLoadSettings() *NetworkNameLoadSettings {
	return &NetworkNameLoadSettings{
		StartTimeout: 60 * time.Second,
		CheckTimeout: 10 * time.Second,
	}
}

var networkNameLoadSettings = DefaultNetworkNameLoadSettings()

// Waits until this process's network name search holds every name, for at most
// StartTimeout. Whether it does.
func WaitForNetworkNames(ctx context.Context) bool {
	return waitForNetworkNames(ctx, networkNameLoadSettings.StartTimeout)
}

func waitForNetworkNames(ctx context.Context, timeout time.Duration) bool {
	waitCtx, waitCancel := context.WithTimeout(ctx, timeout)
	defer waitCancel()
	return networkNameSearch().WaitForInitialSync(waitCtx)
}

// Returns once this process's network name search holds every name. Raises when
// that takes longer than CheckTimeout or the caller is gone: the api answers a
// raised done error with 503, and the caller may try again.
func awaitNetworkNames(ctx context.Context) {
	if !waitForNetworkNames(ctx, networkNameLoadSettings.CheckTimeout) {
		server.Raise(fmt.Errorf("the network names are not loaded: %w", server.DbContextDoneError))
	}
}

// Testing_FailedNetworkNameLoad replaces the network name search with one that
// can read nothing from the database index, so its load fails for good, and
// makes the waits for the names short. Returns the func that restores both.
func Testing_FailedNetworkNameLoad(ctx context.Context) (restore func()) {
	failedSearch := search.NewSearchLocal(ctx, &failedLoadSearch{Search: newNetworkNameSearchDb()}, search.DefaultSearchLocalSettings())
	previousNetworkNameSearch, previousSettings := networkNameSearch, networkNameLoadSettings
	networkNameSearch = func() *search.SearchLocal {
		return failedSearch
	}
	networkNameLoadSettings = &NetworkNameLoadSettings{
		StartTimeout: 10 * time.Millisecond,
		CheckTimeout: 10 * time.Millisecond,
	}
	return func() {
		networkNameSearch, networkNameLoadSettings = previousNetworkNameSearch, previousSettings
		failedSearch.Close()
	}
}

var errFailedLoadSearch = errors.New("the test's database index fails every read")

type failedLoadSearch struct {
	search.Search
}

func (self *failedLoadSearch) CurrentSearchUpdatePosition(ctx context.Context) search.SearchUpdatePosition {
	panic(errFailedLoadSearch)
}

func (self *failedLoadSearch) OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) []*search.SearchValue {
	panic(errFailedLoadSearch)
}

func (self *failedLoadSearch) AnyAround(ctx context.Context, query string, distance int) bool {
	panic(errFailedLoadSearch)
}

func (self *failedLoadSearch) AroundIdsRaw(ctx context.Context, query string, distance int, options ...any) map[server.Id]*search.SearchResult {
	panic(errFailedLoadSearch)
}
