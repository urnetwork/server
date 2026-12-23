package search

// Without the database: the first load of a local search and its update poll,
// when a read of the database index fails.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

var errScriptedRead = errors.New("scripted read failed")

// A database index that serves one value a page. The reads the script names
// fail once or wait for the test.
type scriptedLoadSearch struct {
	*SearchDb
	values []*SearchValue

	// fails the read of the second page once
	failPage bool
	// closed when the second page is read again after it failed, and what that
	// read waits for
	pageAgain   chan struct{}
	pageRelease chan struct{}
	pageCount   int

	// fails the first poll
	failPoll bool
	// closed when the third poll starts
	thirdPoll chan struct{}
	pollCount int
	polled    []*SearchValueUpdate

	// the searches that came to the database index
	searchCount atomic.Int64
}

func (self *scriptedLoadSearch) CurrentSearchUpdatePosition(ctx context.Context) SearchUpdatePosition {
	return SearchUpdatePosition{}
}

func (self *scriptedLoadSearch) OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) []*SearchValue {
	for i, value := range self.values {
		if startValueId.Cmp(value.ValueId) < 0 {
			if i == 1 && self.failPage {
				self.pageCount += 1
				switch self.pageCount {
				case 1:
					panic(errScriptedRead)
				case 2:
					close(self.pageAgain)
					<-self.pageRelease
				}
			}
			return []*SearchValue{value}
		}
	}
	return nil
}

func (self *scriptedLoadSearch) OrderedSearchRecordsAfter(ctx context.Context, position SearchUpdatePosition, limit int) ([]*SearchValueUpdate, SearchUpdatePosition) {
	self.pollCount += 1
	switch self.pollCount {
	case 1:
		if self.failPoll {
			panic(errScriptedRead)
		}
	case 2:
		return self.polled, position
	case 3:
		close(self.thirdPoll)
	}
	return nil, position
}

func (self *scriptedLoadSearch) AnyAround(ctx context.Context, query string, distance int) bool {
	self.searchCount.Add(1)
	return true
}

func scriptedSearchValues(values ...string) (searchValues []*SearchValue) {
	for i, value := range values {
		valueId := server.Id{}
		valueId[15] = byte(i + 1)
		searchValues = append(searchValues, &SearchValue{Value: value, ValueId: valueId})
	}
	return
}

func scriptedLoadSettings() *SearchLocalSettings {
	settings := DefaultSearchLocalSettings()
	settings.UpdatePollTimeout = time.Millisecond
	return settings
}

// A read of the first load fails. The search stays open and at the database
// index, the load goes on from where it stopped, and the search then answers
// from every value. The failure used to close the search, which from then on
// answered from the part it had loaded: the near-duplicate name rule let every
// other name through until the process ended.
func TestSearchLocalLoadGoesOnAfterAFailedRead(t *testing.T) {
	ctx := context.Background()
	values := scriptedSearchValues("first value", "second value", "third value")
	scripted := &scriptedLoadSearch{
		SearchDb:    NewSearchDb("scripted_load", SearchTypeFull),
		values:      values,
		failPage:    true,
		pageAgain:   make(chan struct{}),
		pageRelease: make(chan struct{}),
		thirdPoll:   make(chan struct{}),
	}
	searchLocal := NewSearchLocal(ctx, scripted, scriptedLoadSettings())
	defer searchLocal.Close()

	select {
	case <-scripted.pageAgain:
	case <-searchLocal.ctx.Done():
		t.Fatalf("a failed read of the load closed the search")
	}
	if !searchLocal.AnyAround(ctx, "second value", 0) || scripted.searchCount.Load() != 1 {
		t.Errorf("before the load was done, a search did not go to the database index")
	}
	close(scripted.pageRelease)

	searchLocal.WaitForInitialSync(ctx)
	for _, value := range values {
		if _, ok := searchLocal.AroundIds(ctx, value.Value, 0)[value.ValueId]; !ok {
			t.Errorf("the loaded search does not hold %q", value.Value)
		}
	}
}

// A poll of the update log fails. The next one reads what it did not. The
// failure used to end the polls, so the process never saw another process's
// change again.
func TestSearchLocalPollGoesOnAfterAFailedRead(t *testing.T) {
	ctx := context.Background()
	values := scriptedSearchValues("first value", "polled value")
	scripted := &scriptedLoadSearch{
		SearchDb:  NewSearchDb("scripted_poll", SearchTypeFull),
		values:    values[:1],
		failPoll:  true,
		thirdPoll: make(chan struct{}),
		polled:    []*SearchValueUpdate{{SearchValue: *values[1]}},
	}
	searchLocal := NewSearchLocal(ctx, scripted, scriptedLoadSettings())
	defer searchLocal.Close()

	select {
	case <-scripted.thirdPoll:
	case <-searchLocal.ctx.Done():
		t.Fatalf("a failed poll closed the search")
	}
	if _, ok := searchLocal.AroundIds(ctx, "polled value", 0)[values[1].ValueId]; !ok {
		t.Errorf("the search does not hold the value the poll after the failed one read")
	}
}
