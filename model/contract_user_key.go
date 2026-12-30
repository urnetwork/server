// The keys that seal and mark the user side of a contract.
//
// A contract's record must not say who used a provider once the contract is
// over, and neither may a backup, a log of the database or a copy of its files.
// What names the user is sealed under a key that exists for two hours, and
// what must be compared is a keyed mark. When the key is gone, nobody can open
// or test either again, whatever was copied meanwhile.
//
// Where a key is. In contract_user_key, an unlogged table
// (contract_user_key_schema.go), and in the memory of the processes that open,
// close and settle contracts. Nowhere else: a secret prints as a fixed word in
// every format, is never copied, and is overwritten when its time is over.
//
// A key's life. Time is cut into periods of SealTime, aligned to UTC midnight.
// The first process that finds no key for a period draws one, DrawAhead before
// it starts. A key seals during its period and opens OpenTime longer, the
// longest life of a contract, so a contract is always one of the key of this
// period or of the one before. It never gets more time, whatever is still open.
// Then each process overwrites its copy, and the taskworker removes the row; if
// it does not, any process that reads the row does.
//
// Clocks. Only the database's clock says which period it is and when a key
// ends. A process learns from it how much of a key's life is left and counts
// that down by its own monotonic clock, so neither a host whose clock is
// minutes off nor one whose clock is set changes when a key goes. It counts
// from before it asked, so it is early by the round trip, never late.
//
// Nothing is replaced. Every sealed value names its key by a random id. Two
// keys for one period, which a crash can leave, are two keys: both open what
// they sealed.
//
// A crash of the primary empties the table. Each process stores the keys it
// holds again at its next refresh. Only when the table and every process lose a
// key at once is it lost; what it sealed is then closed without it.
package model

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The key a value names is held by nobody any more, or by nobody yet.
var errContractUserKeyGone = errors.New("the key of a contract's user side is gone")

// What a key is for. Two purposes never share a key.
type contractUserKeyPurpose int16

const (
	// seals the user side of contracts and marks what finds an open one
	contractUserKeySeal contractUserKeyPurpose = 1
	// marks the users of a provider's contracts so coarsely that a mark names
	// nobody (contract_user_judge.go)
	contractUserKeyJudge contractUserKeyPurpose = 2
)

func (self contractUserKeyPurpose) String() string {
	switch self {
	case contractUserKeySeal:
		return "seal"
	case contractUserKeyJudge:
		return "judge"
	default:
		return "unknown"
	}
}

// The bounds of ContractUserKeySettings.SealTime.
const (
	ContractUserKeyMinSealTime = 15 * time.Minute
	ContractUserKeyMaxSealTime = 24 * time.Hour
)

type ContractUserKeySettings struct {
	// How long one key seals: the length of a period. It divides a day, so
	// periods start at UTC midnight.
	SealTime time.Duration
	// How long after its period a key still opens what it sealed.
	OpenTime time.Duration
	// How long before a period its key is drawn.
	DrawAhead time.Duration
	// How often a process reads the keys, and stores the ones the table lost.
	RefreshInterval time.Duration
	// Bounds one read or write of the table.
	RefreshTimeout time.Duration
	// How soon after a read a process reads again for a key it does not hold:
	// values whose key is gone must not each cost a read.
	MissInterval time.Duration
	// A held key this close to its end is not stored again: its row may be gone
	// because its time was over.
	RestoreMargin time.Duration
	// The longest the taskworker waits before it looks for keys that ended; it
	// looks when the next one does.
	SweepInterval time.Duration
	// How long past its end a key's row may stay before any process that reads
	// it removes it: the taskworker did not.
	OverdueTime time.Duration
}

// A contract lives at most an hour: a key goes two hours after its hour began.
func DefaultContractUserKeySettings() *ContractUserKeySettings {
	return &ContractUserKeySettings{
		SealTime:        time.Hour,
		OpenTime:        time.Hour,
		DrawAhead:       10 * time.Minute,
		RefreshInterval: 10 * time.Second,
		RefreshTimeout:  5 * time.Second,
		MissInterval:    time.Second,
		RestoreMargin:   time.Minute,
		SweepInterval:   30 * time.Second,
		OverdueTime:     time.Minute,
	}
}

// A judge's mark is written once, at a contract's close, and compared without
// its key, so the key goes with its day.
func defaultContractUserJudgeKeySettings() *ContractUserKeySettings {
	settings := DefaultContractUserKeySettings()
	settings.SealTime = 24 * time.Hour
	settings.OpenTime = 0
	return settings
}

// Refuses settings under which a key would live too long, end before what it
// sealed, or start at another time in every process.
func (self *ContractUserKeySettings) Validate() error {
	switch {
	case self.SealTime < ContractUserKeyMinSealTime || ContractUserKeyMaxSealTime < self.SealTime:
		return fmt.Errorf("a contract user key seals for %s to %s, not %s", ContractUserKeyMinSealTime, ContractUserKeyMaxSealTime, self.SealTime)
	case 24*time.Hour%self.SealTime != 0:
		return fmt.Errorf("a contract user key's time %s does not divide a day", self.SealTime)
	case self.OpenTime < 0:
		return fmt.Errorf("a contract user key ends %s before its period does", -self.OpenTime)
	case self.DrawAhead < 0 || self.SealTime <= self.DrawAhead:
		return fmt.Errorf("a contract user key is drawn %s ahead of a period of %s", self.DrawAhead, self.SealTime)
	case self.RefreshInterval <= 0 || self.RefreshTimeout <= 0:
		return fmt.Errorf("the contract user keys have no refresh interval or timeout")
	}
	return nil
}

// 32 secret bytes. It holds a lock, so vet refuses a copy, and it is only ever
// used inside use. Every way to print it prints a fixed word.
type contractUserSecret struct {
	stateLock sync.RWMutex
	// nil once wiped
	secret *[32]byte
}

func newContractUserSecret(secret []byte) (*contractUserSecret, error) {
	if len(secret) != 32 {
		return nil, fmt.Errorf("a contract user key has %d bytes, not 32", len(secret))
	}
	held := &contractUserSecret{secret: &[32]byte{}}
	copy(held.secret[:], secret)
	return held, nil
}

// Runs callback with the bytes, which it must not keep, or returns
// errContractUserKeyGone once they are wiped. A wipe waits for it.
func (self *contractUserSecret) use(callback func(secret []byte) error) error {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()
	if self.secret == nil {
		return errContractUserKeyGone
	}
	return callback(self.secret[:])
}

// Overwrites the bytes.
func (self *contractUserSecret) wipe() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.secret != nil {
		clear(self.secret[:])
		self.secret = nil
	}
}

const contractUserSecretWord = "[contract user key]"

func (self *contractUserSecret) String() string   { return contractUserSecretWord }
func (self *contractUserSecret) GoString() string { return contractUserSecretWord }
func (self *contractUserSecret) MarshalText() ([]byte, error) {
	return []byte(contractUserSecretWord), nil
}
func (self *contractUserSecret) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte(contractUserSecretWord))
}

// One key as its row holds it. The times are the database's; a key a process
// holds also has its end by that process's own clock.
type contractUserKey struct {
	id      server.Id
	purpose contractUserKeyPurpose
	secret  *contractUserSecret

	sealStart time.Time
	sealEnd   time.Time
	openEnd   time.Time

	// by the holding process's clock
	localSealStart time.Time
	localSealEnd   time.Time
	localOpenEnd   time.Time
}

// Never the secret, in any format.
func (self *contractUserKey) String() string {
	return fmt.Sprintf("contract user key %s [%s, %s)", self.id, self.sealStart.Format(time.RFC3339), self.sealEnd.Format(time.RFC3339))
}

// HMAC-SHA256 of ids under the key, for one use. A mark of one use never equals
// a mark of another, and without the key nobody can make one to compare.
func (self *contractUserKey) mark(use string, ids ...server.Id) (mark [32]byte, returnErr error) {
	returnErr = self.secret.use(func(secret []byte) error {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(use))
		mac.Write([]byte{0})
		for _, id := range ids {
			mac.Write(id.Bytes())
		}
		mac.Sum(mark[:0])
		return nil
	})
	return
}

var contractUserKeyEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_contract_user_key_events_total",
	Help: "What this process did with the keys of the contracts' user side, by purpose and event: drawn, restored (stored again after the table lost it), wiped, refresh_failed.",
}, []string{"purpose", "event"})

var contractUserKeyOldestSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_contract_user_key_oldest_seconds",
	Help: "The age of the oldest key of the contracts' user side this process holds, since its period began, by purpose; 0 without one.",
}, []string{"purpose"})

func init() {
	prometheus.MustRegister(contractUserKeyEvents, contractUserKeyOldestSeconds)
}

// The keys of one purpose that one process holds. Safe for concurrent use.
type contractUserKeyring struct {
	purpose  contractUserKeyPurpose
	settings *ContractUserKeySettings
	// this process's clock, and the database's; tests set both
	now          func() time.Time
	databaseTime func(ctx context.Context, query server.PgCanQuery) time.Time

	// one refresh at a time
	refreshLock sync.Mutex

	stateLock   sync.Mutex
	keys        map[server.Id]*contractUserKey
	refreshTime time.Time
}

func newContractUserKeyring(purpose contractUserKeyPurpose, settings *ContractUserKeySettings) *contractUserKeyring {
	if err := settings.Validate(); err != nil {
		panic(err)
	}
	return &contractUserKeyring{
		purpose:      purpose,
		settings:     settings,
		now:          time.Now,
		databaseTime: readContractUserKeyDatabaseTime,
		keys:         map[server.Id]*contractUserKey{},
	}
}

// The keys this process holds.
var (
	contractUserSealKeys  = newContractUserKeyring(contractUserKeySeal, DefaultContractUserKeySettings())
	contractUserJudgeKeys = newContractUserKeyring(contractUserKeyJudge, defaultContractUserJudgeKeySettings())
)

func readContractUserKeyDatabaseTime(ctx context.Context, query server.PgCanQuery) (databaseTime time.Time) {
	result, err := query.Query(ctx, `SELECT clock_timestamp() AT TIME ZONE 'UTC'`)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&databaseTime))
		}
	})
	return
}

// Drops and overwrites every key whose time is over, and measures the rest.
func (self *contractUserKeyring) expire() {
	now := self.now()
	gone := []*contractUserKey{}
	oldest := time.Duration(0)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for id, key := range self.keys {
			if !now.Before(key.localOpenEnd) {
				delete(self.keys, id)
				gone = append(gone, key)
			} else {
				oldest = max(oldest, now.Sub(key.localSealStart))
			}
		}
	}()
	for _, key := range gone {
		key.secret.wipe()
		contractUserKeyEvents.WithLabelValues(self.purpose.String(), "wiped").Inc()
	}
	contractUserKeyOldestSeconds.WithLabelValues(self.purpose.String()).Set(oldest.Seconds())
}

// The key that seals now, or nil. Of two for one period every process takes the
// same.
func (self *contractUserKeyring) heldSealKey() (sealKey *contractUserKey) {
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, key := range self.keys {
		if now.Before(key.localSealStart) || !now.Before(key.localSealEnd) {
			continue
		}
		if sealKey == nil || key.sealStart.Before(sealKey.sealStart) || key.sealStart.Equal(sealKey.sealStart) && key.id.Cmp(sealKey.id) < 0 {
			sealKey = key
		}
	}
	return
}

// The held key of id, or nil.
func (self *contractUserKeyring) heldKey(id server.Id) *contractUserKey {
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if key := self.keys[id]; key != nil && now.Before(key.localOpenEnd) {
		return key
	}
	return nil
}

// Every key held that can have sealed something still open, the newest first.
func (self *contractUserKeyring) heldKeys() []*contractUserKey {
	now := self.now()
	keys := []*contractUserKey{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, key := range self.keys {
			if !now.Before(key.localSealStart) && now.Before(key.localOpenEnd) {
				keys = append(keys, key)
			}
		}
	}()
	slices.SortFunc(keys, func(a, b *contractUserKey) int {
		if c := b.sealStart.Compare(a.sealStart); c != 0 {
			return c
		}
		return a.id.Cmp(b.id)
	})
	return keys
}

// Whether this process last read the table interval ago or longer.
func (self *contractUserKeyring) refreshDue(interval time.Duration) bool {
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refreshTime.IsZero() || interval <= now.Sub(self.refreshTime)
}

// The key that seals now. It is held in all but the first call of a process,
// which reads or draws it.
func (self *contractUserKeyring) sealKey(ctx context.Context) (*contractUserKey, error) {
	if key := self.heldSealKey(); key != nil {
		return key, nil
	}
	if err := self.refresh(ctx, 0); err != nil {
		return nil, err
	}
	if key := self.heldSealKey(); key != nil {
		return key, nil
	}
	return nil, errContractUserKeyGone
}

// The key of id, read when this process does not hold it: another process may
// have drawn it a moment ago. errContractUserKeyGone when the table does not
// have it either.
func (self *contractUserKeyring) openKey(ctx context.Context, id server.Id) (*contractUserKey, error) {
	if key := self.heldKey(id); key != nil {
		return key, nil
	}
	if err := self.refresh(ctx, self.settings.MissInterval); err != nil {
		return nil, err
	}
	if key := self.heldKey(id); key != nil {
		return key, nil
	}
	return nil, errContractUserKeyGone
}

// Makes this process hold every key of the table, the table every key this
// process holds, and both a key for the period now and soon for the next,
// unless it did so less than interval ago. The caller holds no connection.
func (self *contractUserKeyring) refresh(ctx context.Context, interval time.Duration) (returnErr error) {
	self.expire()
	self.refreshLock.Lock()
	defer self.refreshLock.Unlock()
	if !self.refreshDue(interval) {
		// a refresh this one waited for, or an earlier one, is recent enough
		return nil
	}
	refreshCtx, cancel := context.WithTimeout(ctx, self.settings.RefreshTimeout)
	defer cancel()
	server.HandleError(func() {
		// before the read, so that the time left counts from too early, not
		// too late
		localTime := self.now()
		var databaseTime time.Time
		var stored []*contractUserKey
		server.Db(refreshCtx, func(conn server.PgConn) {
			databaseTime = self.databaseTime(refreshCtx, conn)
			stored = self.selectKeys(refreshCtx, conn)
		}, server.OptNoRetry())
		missing := self.lostKeys(stored, databaseTime)
		draws := self.missingPeriods(append(slices.Clone(stored), missing...), databaseTime)
		if 0 < len(missing) || 0 < len(draws) {
			server.Tx(refreshCtx, func(tx server.PgTx) {
				// one process draws a period's key, and the others then read it
				server.RaisePgResult(tx.Exec(refreshCtx, `LOCK TABLE contract_user_key IN SHARE ROW EXCLUSIVE MODE`))
				localTime = self.now()
				databaseTime = self.databaseTime(refreshCtx, tx)
				stored = self.selectKeys(refreshCtx, tx)
				for _, key := range self.lostKeys(stored, databaseTime) {
					insertContractUserKey(refreshCtx, tx, key)
					contractUserKeyEvents.WithLabelValues(self.purpose.String(), "restored").Inc()
					glog.Infof("[contract]the %s key %s was gone from the table: stored again\n", self.purpose, key.id)
					stored = append(stored, key)
				}
				for _, sealStart := range self.missingPeriods(stored, databaseTime) {
					key := self.drawKey(sealStart)
					insertContractUserKey(refreshCtx, tx, key)
					contractUserKeyEvents.WithLabelValues(self.purpose.String(), "drawn").Inc()
					stored = append(stored, key)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
		}
		self.hold(stored, databaseTime, localTime)
		if slices.ContainsFunc(stored, func(key *contractUserKey) bool {
			return !databaseTime.Before(key.openEnd.Add(self.settings.OverdueTime))
		}) {
			sweepContractUserKeys(refreshCtx, self.databaseTime)
		}
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		contractUserKeyEvents.WithLabelValues(self.purpose.String(), "refresh_failed").Inc()
	}
	return
}

// Takes the table's keys and their ends. A key this process holds that the
// table lacks stays to its end: the table may have lost it.
func (self *contractUserKeyring) hold(stored []*contractUserKey, databaseTime time.Time, localTime time.Time) {
	unused := []*contractUserSecret{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refreshTime = localTime
		for _, key := range stored {
			key.localSealStart = localTime.Add(key.sealStart.Sub(databaseTime))
			key.localSealEnd = localTime.Add(key.sealEnd.Sub(databaseTime))
			key.localOpenEnd = localTime.Add(key.openEnd.Sub(databaseTime))
			if held := self.keys[key.id]; held != nil && held != key {
				// The same key, perhaps with more time. Callers may be using
				// the secret held, so it stays and the copy just read goes.
				unused = append(unused, key.secret)
				key.secret = held.secret
			}
			self.keys[key.id] = key
		}
	}()
	for _, secret := range unused {
		secret.wipe()
	}
	self.expire()
}

// The held keys the table lacks and still needs.
func (self *contractUserKeyring) lostKeys(stored []*contractUserKey, databaseTime time.Time) []*contractUserKey {
	storedIds := map[server.Id]bool{}
	for _, key := range stored {
		storedIds[key.id] = true
	}
	lost := []*contractUserKey{}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for id, key := range self.keys {
		if !storedIds[id] && databaseTime.Add(self.settings.RestoreMargin).Before(key.openEnd) {
			lost = append(lost, key)
		}
	}
	slices.SortFunc(lost, func(a, b *contractUserKey) int { return a.id.Cmp(b.id) })
	return lost
}

// The starts of the periods that need a key and have none: the one now, and the
// next once it is DrawAhead away.
func (self *contractUserKeyring) missingPeriods(keys []*contractUserKey, databaseTime time.Time) []time.Time {
	missing := []time.Time{}
	// a key of another length, from before the setting changed, may cover only
	// a part of a period
	seals := func(at time.Time) bool {
		return slices.ContainsFunc(keys, func(key *contractUserKey) bool {
			return !at.Before(key.sealStart) && at.Before(key.sealEnd)
		})
	}
	period := databaseTime.UTC().Truncate(self.settings.SealTime)
	if !seals(databaseTime) {
		missing = append(missing, period)
	}
	if next := period.Add(self.settings.SealTime); !databaseTime.Add(self.settings.DrawAhead).Before(next) && !seals(next) {
		missing = append(missing, next)
	}
	return missing
}

func (self *contractUserKeyring) drawKey(sealStart time.Time) *contractUserKey {
	drawn := make([]byte, 32)
	defer clear(drawn)
	if _, err := rand.Read(drawn); err != nil {
		panic(err)
	}
	secret, err := newContractUserSecret(drawn)
	server.Raise(err)
	sealEnd := sealStart.Add(self.settings.SealTime)
	return &contractUserKey{
		id:        server.NewId(),
		purpose:   self.purpose,
		secret:    secret,
		sealStart: sealStart,
		sealEnd:   sealEnd,
		openEnd:   sealEnd.Add(self.settings.OpenTime),
	}
}

func insertContractUserKey(ctx context.Context, tx server.PgTx, key *contractUserKey) {
	server.Raise(key.secret.use(func(secret []byte) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO contract_user_key (key_id, purpose, user_key, seal_start_time, seal_end_time, open_end_time)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (key_id) DO NOTHING
		`, key.id, int16(key.purpose), secret, key.sealStart, key.sealEnd, key.openEnd)
		return err
	}))
}

func (self *contractUserKeyring) selectKeys(ctx context.Context, query server.PgCanQuery) []*contractUserKey {
	return selectContractUserKeys(ctx, query, self.purpose)
}

// The table's keys of the purposes, in the order of their periods.
func selectContractUserKeys(ctx context.Context, query server.PgCanQuery, purposes ...contractUserKeyPurpose) []*contractUserKey {
	chosen := make([]int16, 0, len(purposes))
	for _, purpose := range purposes {
		chosen = append(chosen, int16(purpose))
	}
	keys := []*contractUserKey{}
	result, err := query.Query(ctx, `
		SELECT key_id, purpose, user_key, seal_start_time, seal_end_time, open_end_time
		FROM contract_user_key
		WHERE purpose = ANY($1)
		ORDER BY seal_start_time, key_id
	`, chosen)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			key := &contractUserKey{}
			var secret []byte
			server.Raise(result.Scan(&key.id, &key.purpose, &secret, &key.sealStart, &key.sealEnd, &key.openEnd))
			held, err := newContractUserSecret(secret)
			clear(secret)
			server.Raise(err)
			key.secret = held
			keys = append(keys, key)
		}
	})
	return keys
}

// Keeps this process's keys fresh until ctx is done, and overwrites each when
// its time is over. A failed refresh keeps the keys and is tried again.
func (self *contractUserKeyring) run(ctx context.Context) {
	for {
		if err := self.refresh(ctx, self.settings.RefreshInterval); err != nil && ctx.Err() == nil {
			glog.Infof("[contract]reading the %s keys failed, the held ones stay until their end: %s\n", self.purpose, server.ErrorJsonNoStack(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(self.untilNext()):
		}
	}
}

// How long until the next refresh or the next end of a key.
func (self *contractUserKeyring) untilNext() time.Duration {
	now := self.now()
	next := self.settings.RefreshInterval
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, key := range self.keys {
		next = min(next, key.localOpenEnd.Sub(now))
	}
	return max(next, time.Millisecond)
}

// Keeps the keys of the contracts' user side in this process until ctx is done.
// The api, connect and the taskworker run it from their start.
func RunContractUserKeys(ctx context.Context) {
	var running sync.WaitGroup
	for _, keyring := range []*contractUserKeyring{contractUserSealKeys, contractUserJudgeKeys} {
		running.Go(func() { keyring.run(ctx) })
	}
	running.Wait()
}

// What a pass over the table did.
type ContractUserKeySweep struct {
	Removed int
	// The age of the oldest seal key left, since its period began.
	OldestAge time.Duration
	// How long until the next key ends, 0 without one.
	NextEnd time.Duration
}

// Removes every key whose time is over from the table.
//
// A deleted row stays readable in the table's file until PostgreSQL reuses its
// place, so the table is truncated and the keys still in use are written again.
// The old file goes when the transaction commits. It locks the table, for
// milliseconds: readers wait. One process sweeps at a time, and another's sweep
// is nil.
func sweepContractUserKeys(ctx context.Context, databaseTimeOf func(ctx context.Context, query server.PgCanQuery) time.Time) (sweep *ContractUserKeySweep) {
	server.Tx(ctx, func(tx server.PgTx) {
		sweep = nil
		server.RaisePgResult(tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`))
		var alone bool
		server.Raise(tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('contract_user_key_sweep', 0))`).Scan(&alone))
		if !alone {
			return
		}
		sweep = &ContractUserKeySweep{}
		databaseTime := databaseTimeOf(ctx, tx)
		for _, key := range selectContractUserKeys(ctx, tx, contractUserKeySeal, contractUserKeyJudge) {
			key.secret.wipe()
			if !databaseTime.Before(key.openEnd) {
				sweep.Removed++
				continue
			}
			if left := key.openEnd.Sub(databaseTime); sweep.NextEnd == 0 || left < sweep.NextEnd {
				sweep.NextEnd = left
			}
			if key.purpose == contractUserKeySeal {
				sweep.OldestAge = max(sweep.OldestAge, databaseTime.Sub(key.sealStart))
			}
		}
		if sweep.Removed == 0 {
			return
		}
		// another process may have stored a key since the read above
		server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE contract_user_key IN ACCESS EXCLUSIVE MODE`))
		current := selectContractUserKeys(ctx, tx, contractUserKeySeal, contractUserKeyJudge)
		server.RaisePgResult(tx.Exec(ctx, `TRUNCATE contract_user_key`))
		for _, key := range current {
			if databaseTime.Before(key.openEnd) {
				insertContractUserKey(ctx, tx, key)
			}
			key.secret.wipe()
		}
	}, server.TxReadCommitted, server.OptNoRetry())
	return
}

var contractUserKeyTableOldestSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_contract_user_key_table_oldest_seconds",
	Help: "The age of the oldest seal key left in the table after this process's last sweep, since its period began.",
})

var contractUserKeySweeps = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_contract_user_key_sweep_keys_total",
	Help: "Keys of the contracts' user side this process removed from the table at their end (removed).",
}, []string{"result"})

func init() {
	prometheus.MustRegister(contractUserKeyTableOldestSeconds, contractUserKeySweeps)
	contractUserKeySweeps.WithLabelValues("removed")
}

// Ends the keys on time until ctx is done. The taskworker runs it beside
// RunContractUserKeys, outside the task queue: a queue that falls behind must
// not make a key live longer.
func RunContractUserKeySweeps(ctx context.Context) {
	settings := DefaultContractUserKeySettings()
	namedClosesSettings := DefaultContractNamedClosesSettings()
	var namedClosesTime time.Time
	for {
		wait := settings.SweepInterval
		server.HandleError(func() {
			sweep := sweepContractUserKeys(ctx, readContractUserKeyDatabaseTime)
			if sweep == nil {
				return
			}
			if 0 < sweep.NextEnd {
				wait = min(wait, sweep.NextEnd)
			}
			contractUserKeyTableOldestSeconds.Set(sweep.OldestAge.Seconds())
			contractUserKeySweeps.WithLabelValues("removed").Add(float64(sweep.Removed))
			// one process sweeps at a time, so few look at the closes too
			if namedClosesSettings.Interval <= time.Since(namedClosesTime) {
				namedClosesTime = time.Now()
				CollectContractNamedCloses(ctx, namedClosesSettings)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Whether two secrets are the same, for tests.
func (self *contractUserSecret) equal(other *contractUserSecret) (same bool) {
	_ = self.use(func(secret []byte) error {
		return other.use(func(otherSecret []byte) error {
			same = bytes.Equal(secret, otherSecret)
			return nil
		})
	})
	return
}

// Forgets the keys this process holds, as a restart does, for a test.
func Testing_ForgetContractUserKeys() {
	for _, keyring := range []*contractUserKeyring{contractUserSealKeys, contractUserJudgeKeys} {
		keyring.stateLock.Lock()
		keyring.keys = map[server.Id]*contractUserKey{}
		keyring.refreshTime = time.Time{}
		keyring.stateLock.Unlock()
	}
}
