package sidecarrestore

// A due network whose log does not read (no entry of it does, or it is not at its head row): nothing of it is shredded
// or deleted, and no later run changes that until somebody repairs the log. Two things follow:
//
//   - a chain doesn't read it again at every look. The process remembers it and waits longer each time
//     (UnreadRecheckInterval, doubled up to UnreadRecheckMax), so it neither lists the same objects nor writes the same
//     line for ever. A restart forgets, and starts at the first wait again. Any other error, a cluster that does not
//     answer for one, passes by itself and is read again at the next look.
//   - the operator's count names it: SurveyDowngradeGraceUnread, which `sidecarctl network deleted-storage` prints.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Whether err says that a network's log does not read, which no retry changes.
func downgradeGraceLogUnread(err error) bool {
	return errors.Is(err, model.ErrDowngradeGraceLogUnread) || errors.Is(err, model.ErrDowngradeGraceLogOffHead)
}

// One fall of one network, as one cluster's chain looks at it.
type downgradeGraceUnreadKey struct {
	clusterId   string
	networkId   server.Id
	downgradeMs int64
	suspension  bool
}

type downgradeGraceUnreadLook struct {
	wait time.Duration
	next time.Time
}

// The networks whose log did not read and when a chain of this process looks at each again. The zero value is ready;
// a nil one remembers nothing.
type DowngradeGraceUnreadLogs struct {
	stateLock sync.Mutex
	looks     map[downgradeGraceUnreadKey]*downgradeGraceUnreadLook
}

// Whether the network still waits for its next look at now.
func (self *DowngradeGraceUnreadLogs) waits(key downgradeGraceUnreadKey, now time.Time) bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	look := self.looks[key]
	return look != nil && now.Before(look.next)
}

// Its log did not read at now: how long until the next look, twice the last wait up to the bound. Zero, nothing
// remembered, while as many others as settings allow wait.
func (self *DowngradeGraceUnreadLogs) failed(key downgradeGraceUnreadKey, now time.Time, settings *DowngradeGraceDeleteSettings) time.Duration {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	look := self.looks[key]
	if look == nil {
		if settings.UnreadMemoryCount <= len(self.looks) {
			// those long past their look are no longer due, or their cluster's chain ended
			for other, otherLook := range self.looks {
				if otherLook.next.Add(settings.UnreadRecheckMax).Before(now) {
					delete(self.looks, other)
				}
			}
			if settings.UnreadMemoryCount <= len(self.looks) {
				return 0
			}
		}
		if self.looks == nil {
			self.looks = map[downgradeGraceUnreadKey]*downgradeGraceUnreadLook{}
		}
		look = &downgradeGraceUnreadLook{wait: settings.UnreadRecheckInterval}
		self.looks[key] = look
	} else {
		look.wait *= 2
	}
	look.wait = min(look.wait, settings.UnreadRecheckMax)
	look.next = now.Add(look.wait)
	return look.wait
}

// Its log read: a later failure starts at the first wait again.
func (self *DowngradeGraceUnreadLogs) read(key downgradeGraceUnreadKey) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.looks, key)
}

// A network whose grace is over and whose log does not read, so that its deletion stands still.
type DowngradeGraceUnread struct {
	NetworkId server.Id
	EndTime   time.Time
	Err       error
}

// How many graces are over at now with their deletion still to do, and those of them whose log does not read. It reads
// the rows and each such network's log, and changes nothing.
func SurveyDowngradeGraceUnread(ctx context.Context, sequencer *model.ConfigLogSequencer, now time.Time, settings *DowngradeGraceDeleteSettings) (dueCount int, unread []*DowngradeGraceUnread, err error) {
	if settings == nil {
		settings = DefaultDowngradeGraceDeleteSettings()
	}
	if err := settings.validate(); err != nil {
		return 0, nil, err
	}
	var after *model.DowngradeGraceDueCursor
	for {
		var dues []*model.DowngradeGraceDue
		dues, after, err = model.ListDowngradeGraceDeleteDue(ctx, now, after, settings.DuePageCount, settings.Due)
		if err != nil {
			return 0, nil, err
		}
		for _, due := range dues {
			dueCount += 1
			_, err := model.DowngradeGraceRepoIds(ctx, sequencer, due)
			if err := ctx.Err(); err != nil {
				return 0, nil, err
			}
			if err != nil {
				unread = append(unread, &DowngradeGraceUnread{NetworkId: due.NetworkId, EndTime: due.EndTime, Err: err})
			}
		}
		if after == nil {
			return dueCount, unread, nil
		}
	}
}
