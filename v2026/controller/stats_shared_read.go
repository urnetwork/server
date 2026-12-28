// A statistic that one collector process reads for the whole fleet.
//
// Every taskworker runs the stats collector, and each exported the same values
// from its own copy of the same database reads. A shared read keeps its result
// in Redis for ValueTtl. The process that takes the fill lease reads the
// database and publishes; the others export the stored value, with the source
// read's own times. It is the hourly contract window's exchange
// (stats_contract_hour_cache.go), for any result that survives JSON.
//
//   - A hit never renews a value: its age counts from its read's start.
//   - A process that finds the lease taken and no value keeps its gauges and
//     asks again on its next minute tick.
//   - A failed read keeps its lease as backoff, so the fleet does not repeat it
//     one process after another. A holder that stops delays the next read by at
//     most LeaseTtl.
//   - When Redis does not answer, nobody reads: the statistic waits, the
//     database never takes the whole fleet's reads instead.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
)

type statsSharedReadSettings struct {
	// a stored value answers for this long from its read's start: the
	// collector's five-minute db cadence
	ValueTtl time.Duration
	// a read and its publication must end within this
	FillTimeout time.Duration
	// The lease outlives a read that starts within LeaseTtl-FillTimeout of
	// taking it, so two processes never read at once.
	LeaseTtl time.Duration
	// how far ahead of this host's clock another host's may be
	ClockSkew time.Duration
	// A process that got no newer value for this long no longer stands by the
	// last one, where the statistic is withdrawn when it is unavailable: two
	// cadences, more than a value's life and a stopped holder's lease.
	HoldTimeout time.Duration
	// a larger stored value is refused
	MaxWireByteCount int
}

func defaultStatsSharedReadSettings() *statsSharedReadSettings {
	return &statsSharedReadSettings{
		ValueTtl:         5 * time.Minute,
		FillTimeout:      2 * time.Minute,
		LeaseTtl:         3 * time.Minute,
		ClockSkew:        5 * time.Second,
		HoldTimeout:      10 * time.Minute,
		MaxWireByteCount: 1024 * 1024,
	}
}

var (
	// another process is reading, and no value is stored yet
	errStatsSharedReadBusy = errors.New("shared stats read in progress")
	// Redis did not answer, or the stored value is not one
	errStatsSharedReadUnavailable = errors.New("shared stats unavailable")
)

// This process held the lease and its own read failed. It unwraps to the
// read's cause, so a canceled collector is still told from a failure.
type statsSharedReadError struct {
	cause error
}

func (self *statsSharedReadError) Error() string {
	return fmt.Sprintf("shared stats read failed: %v", self.cause)
}

func (self *statsSharedReadError) Unwrap() error {
	return self.cause
}

func isStatsSharedReadError(err error) bool {
	var readErr *statsSharedReadError
	return errors.As(err, &readErr)
}

// One stored result with its source read's times.
type statsSharedSnapshot[T any] struct {
	Value       T
	StartedAt   time.Time
	CompletedAt time.Time
}

// The scope of a statistic that has one value for the whole fleet.
const statsSharedReadFleetScope = "fleet"

type statsSharedWire[T any] struct {
	StartedAt   int64 `json:"s"`
	CompletedAt int64 `json:"c"`
	Value       T     `json:"v"`
}

// One statistic's exchange, with what this process last got of it. Used only
// from the collector goroutine.
type statsSharedRead[T any] struct {
	// The statistic and the version of T's fields: a change to T renames it,
	// so processes of two releases never read each other's values.
	name     string
	store    statsProviderEgressCacheStore
	settings *statsSharedReadSettings
	now      func() time.Time
	newToken func() string

	lastScope     string
	lastStartedAt time.Time
}

func newStatsSharedRead[T any](name string) *statsSharedRead[T] {
	return &statsSharedRead[T]{
		name:     name,
		store:    redisStatsProviderEgressCacheStore{},
		settings: defaultStatsSharedReadSettings(),
		now:      time.Now,
		newToken: func() string { return server.NewId().String() },
	}
}

// Both keys share a slot. Values of different scopes are different values.
func (self *statsSharedRead[T]) keys(scope string) statsProviderEgressCacheKeys {
	prefix := "stats_shared_read:{" + self.name + ":" + scope + "}"
	return statsProviderEgressCacheKeys{value: prefix + ":value", fill: prefix + ":fill"}
}

func (self *statsSharedRead[T]) fresh(snapshot *statsSharedSnapshot[T], now time.Time) bool {
	return now.Sub(snapshot.StartedAt) < self.settings.ValueTtl
}

func (self *statsSharedRead[T]) encode(snapshot *statsSharedSnapshot[T]) (string, error) {
	wire, err := json.Marshal(statsSharedWire[T]{
		StartedAt:   snapshot.StartedAt.UnixMilli(),
		CompletedAt: snapshot.CompletedAt.UnixMilli(),
		Value:       snapshot.Value,
	})
	if err != nil {
		return "", err
	}
	if self.settings.MaxWireByteCount < len(wire) {
		return "", fmt.Errorf("the shared value has %d bytes", len(wire))
	}
	return string(wire), nil
}

func (self *statsSharedRead[T]) decode(value string, now time.Time) (*statsSharedSnapshot[T], error) {
	if self.settings.MaxWireByteCount < len(value) {
		return nil, errStatsSharedReadUnavailable
	}
	var wire statsSharedWire[T]
	if err := json.Unmarshal([]byte(value), &wire); err != nil {
		return nil, errStatsSharedReadUnavailable
	}
	// round-trip equality refuses missing, unknown and duplicate fields
	canonical, err := json.Marshal(wire)
	if err != nil || string(canonical) != value {
		return nil, errStatsSharedReadUnavailable
	}
	snapshot := &statsSharedSnapshot[T]{
		Value:       wire.Value,
		StartedAt:   time.UnixMilli(wire.StartedAt),
		CompletedAt: time.UnixMilli(wire.CompletedAt),
	}
	if wire.StartedAt <= 0 ||
		snapshot.CompletedAt.Before(snapshot.StartedAt) ||
		self.settings.FillTimeout < snapshot.CompletedAt.Sub(snapshot.StartedAt) ||
		snapshot.CompletedAt.After(now.Add(self.settings.ClockSkew)) {
		return nil, errStatsSharedReadUnavailable
	}
	return snapshot, nil
}

// The stored value while it is fresh, nil for none.
func (self *statsSharedRead[T]) stored(ctx context.Context, keys statsProviderEgressCacheKeys) (*statsSharedSnapshot[T], error) {
	value, exists, err := self.store.get(ctx, keys.value)
	if err != nil || ctx.Err() != nil {
		return nil, errStatsSharedReadUnavailable
	}
	if !exists {
		return nil, nil
	}
	now := self.now()
	snapshot, err := self.decode(value, now)
	if err != nil {
		return nil, err
	}
	if !self.fresh(snapshot, now) {
		return nil, nil
	}
	return snapshot, nil
}

// The value of the scope: the stored one, or this process's own read when
// there is none and it takes the lease. read gets the read's start and a
// context that ends with FillTimeout; an error or a panic of it is a
// statsSharedReadError. Any other error means there is no value to export yet.
func (self *statsSharedRead[T]) get(ctx context.Context, scope string, read func(ctx context.Context, startedAt time.Time) (T, error)) (snapshot *statsSharedSnapshot[T], returnErr error) {
	defer func() {
		// the store's Redis client may raise
		if r := recover(); r != nil {
			snapshot, returnErr = nil, errStatsSharedReadUnavailable
		}
		if returnErr == nil {
			self.lastScope = scope
			self.lastStartedAt = snapshot.StartedAt
		}
	}()
	if ctx.Err() != nil {
		return nil, errStatsSharedReadUnavailable
	}
	keys := self.keys(scope)
	if snapshot, err := self.stored(ctx, keys); err != nil || snapshot != nil {
		return snapshot, err
	}
	token, leaseStartedAt := self.newToken(), self.now()
	acquired, err := self.store.acquire(ctx, keys.fill, token, self.settings.LeaseTtl)
	if err != nil {
		// the reply was lost: the lease is ours if it carries our token
		owner, exists, err := self.store.get(ctx, keys.fill)
		if err != nil || !exists || owner != token || ctx.Err() != nil {
			return nil, errStatsSharedReadUnavailable
		}
		acquired = true
	}
	// the previous holder may have published between the miss and the lease
	if snapshot, err := self.stored(ctx, keys); err != nil {
		return nil, err
	} else if snapshot != nil {
		if acquired {
			// a lease that is not released ends by itself
			_ = self.store.release(ctx, keys.fill, token)
		}
		return snapshot, nil
	}
	if !acquired {
		return nil, errStatsSharedReadBusy
	}
	// a delayed lease cannot start a read that outlives it
	if self.settings.LeaseTtl-self.settings.FillTimeout <= self.now().Sub(leaseStartedAt) {
		return nil, errStatsSharedReadUnavailable
	}
	return self.fill(ctx, keys, token, read)
}

// Reads the source and publishes it under the lease this process holds.
func (self *statsSharedRead[T]) fill(ctx context.Context, keys statsProviderEgressCacheKeys, token string, read func(ctx context.Context, startedAt time.Time) (T, error)) (*statsSharedSnapshot[T], error) {
	fillCtx, cancel := context.WithTimeout(ctx, self.settings.FillTimeout)
	defer cancel()
	// the wire carries milliseconds
	startedAt := self.now().Truncate(time.Millisecond)
	value, err := func() (value T, err error) {
		defer func() {
			if r := recover(); r != nil {
				cause, ok := r.(error)
				if !ok {
					cause = fmt.Errorf("%v", r)
				}
				err = cause
			}
		}()
		return read(fillCtx, startedAt)
	}()
	if err == nil {
		err = fillCtx.Err()
	}
	completedAt := self.now().Truncate(time.Millisecond)
	if err == nil && (completedAt.Before(startedAt) || self.settings.FillTimeout < completedAt.Sub(startedAt)) {
		err = fmt.Errorf("the read ran from %s to %s", startedAt, completedAt)
	}
	if err != nil {
		return nil, &statsSharedReadError{cause: err}
	}
	snapshot := &statsSharedSnapshot[T]{Value: value, StartedAt: startedAt, CompletedAt: completedAt}
	wire, err := self.encode(snapshot)
	if err != nil {
		return nil, &statsSharedReadError{cause: err}
	}
	valueTtl := self.settings.ValueTtl - self.now().Sub(startedAt)
	published, err := self.store.publish(fillCtx, keys, token, wire, valueTtl)
	if err == nil && published {
		return snapshot, nil
	}
	// a lost reply, or a lease that passed to another process: only a stored
	// value is the fleet's
	if stored, err := self.stored(fillCtx, keys); err == nil && stored != nil {
		return stored, nil
	}
	return nil, errStatsSharedReadUnavailable
}

// Whether the last value this process got was of the scope.
func (self *statsSharedRead[T]) got(scope string) bool {
	return !self.lastStartedAt.IsZero() && self.lastScope == scope
}

// Whether the gauges stay as they are after get failed with err, for a
// statistic that is withdrawn when it is unavailable: another process may still
// bring the next value, and the last one is not older than HoldTimeout. A
// process that never got a value has none to withdraw.
func (self *statsSharedRead[T]) holds(err error) bool {
	if isStatsSharedReadError(err) {
		return false
	}
	return self.lastStartedAt.IsZero() || self.now().Sub(self.lastStartedAt) < self.settings.HoldTimeout
}
