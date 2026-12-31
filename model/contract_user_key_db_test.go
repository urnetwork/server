// The keys of the contracts' user side across processes and a real table, by
// injected clocks: nothing here waits.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The database's clock and, beside it, the clocks of the test's processes.
type contractUserKeyTestClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func (self *contractUserKeyTestClock) read() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *contractUserKeyTestClock) advance(d time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(d)
}

// One process: its own clock is off by skew.
func (self *contractUserKeyTestClock) process(purpose contractUserKeyPurpose, settings *ContractUserKeySettings, skew time.Duration) *contractUserKeyring {
	keyring := newContractUserKeyring(purpose, settings)
	keyring.now = func() time.Time { return self.read().Add(skew) }
	keyring.databaseTime = func(context.Context, server.PgCanQuery) time.Time { return self.read() }
	return keyring
}

func (self *contractUserKeyTestClock) sweep(ctx context.Context) *ContractUserKeySweep {
	return sweepContractUserKeys(ctx, func(context.Context, server.PgCanQuery) time.Time { return self.read() })
}

func readTestContractUserKeys(t testing.TB, ctx context.Context) (keys []*contractUserKey) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		keys = selectContractUserKeys(ctx, conn, contractUserKeySeal, contractUserKeyJudge)
	})
	return
}

func readTestContractUserKeyFile(t testing.TB, ctx context.Context) (file int64) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT pg_relation_filenode('contract_user_key')::bigint`).Scan(&file))
	})
	return
}

func runContractUserKeyTest(t *testing.T, test func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock)) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		// two hours before a midnight, so every walk crosses one
		test(t, t.Context(), &contractUserKeyTestClock{now: time.Date(2027, 1, 1, 22, 0, 30, 0, time.UTC)})
	})
}

// What one process sealed, and with which key.
type contractUserKeyTestValue struct {
	process *contractUserKeyring
	// nil once the process is dead, and its memory with it
	key    *contractUserKey
	keyId  server.Id
	mark   [32]byte
	sealed time.Time
}

// Five hours, a minute at a time, across midnight, of four processes: one with
// the right clock, one 7 minutes behind, one 9 minutes ahead, and one that
// starts in the middle of a rotation, crashes and starts again. At every minute
// all of them seal with one key, the one of the database's hour; what any of
// them sealed every one can open until the key's end, and after it nobody can,
// the table included.
func TestContractUserKeysRotateAcrossProcesses(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		processes := []*contractUserKeyring{
			clock.process(contractUserKeySeal, settings, 0),
			clock.process(contractUserKeySeal, settings, -7*time.Minute),
			clock.process(contractUserKeySeal, settings, 9*time.Minute),
		}
		id := server.NewId()
		values := []*contractUserKeyTestValue{}
		keyIds := map[server.Id]time.Time{}
		for minute := range 5 * 60 {
			switch minute {
			case 118: // 23:58: a process starts just before midnight
				processes = append(processes, clock.process(contractUserKeySeal, settings, 3*time.Minute))
			case 121: // and is killed and started again just after it
				for _, value := range values {
					if value.process == processes[3] {
						value.key = nil
					}
				}
				processes[3] = clock.process(contractUserKeySeal, settings, 3*time.Minute)
			}
			databaseTime := clock.read()
			var minuteKey *contractUserKey
			for i, process := range processes {
				server.Raise(process.refresh(ctx, settings.RefreshInterval))
				key, err := process.sealKey(ctx)
				if err != nil {
					t.Fatalf("%s: process %d seals with no key: %v", databaseTime, i, err)
				}
				if !key.sealStart.Equal(databaseTime.Truncate(time.Hour)) {
					t.Fatalf("%s: process %d seals with the key of %s", databaseTime, i, key.sealStart)
				}
				if minuteKey != nil && key.id != minuteKey.id {
					t.Fatalf("%s: process %d seals with another key", databaseTime, i)
				}
				minuteKey = key
				keyIds[key.id] = key.sealStart
				mark, err := key.mark("test", id)
				server.Raise(err)
				values = append(values, &contractUserKeyTestValue{process: process, key: key, keyId: key.id, mark: mark, sealed: databaseTime})
			}
			clock.sweep(ctx)
			stored := map[server.Id]bool{}
			for _, key := range readTestContractUserKeys(t, ctx) {
				stored[key.id] = true
			}
			for _, value := range values {
				end := value.sealed.Truncate(time.Hour).Add(2 * time.Hour)
				gone := !databaseTime.Before(end)
				if stored[value.keyId] == gone {
					t.Fatalf("%s: the table holds the key of %s: %t", databaseTime, value.sealed, stored[value.keyId])
				}
				for i, process := range processes {
					key := process.heldKey(value.keyId)
					if (key == nil) != gone {
						t.Fatalf("%s: process %d holds the key of %s: %t", databaseTime, i, value.sealed, key != nil)
					}
					if key != nil {
						if mark, err := key.mark("test", id); err != nil || mark != value.mark {
							t.Fatalf("%s: process %d opens what was sealed at %s: %v", databaseTime, i, value.sealed, err)
						}
					}
				}
				if gone && value.key != nil {
					// also where a caller still has the key in hand
					if _, err := value.key.mark("test", id); !errors.Is(err, errContractUserKeyGone) {
						t.Fatalf("%s: a key of %s still marks: %v", databaseTime, value.sealed, err)
					}
				}
			}
			if minute%20 == 0 {
				// done with the ones that are over
				values = slices.DeleteFunc(values, func(value *contractUserKeyTestValue) bool {
					return !databaseTime.Before(value.sealed.Truncate(time.Hour).Add(2*time.Hour + time.Minute))
				})
			}
			clock.advance(time.Minute)
		}
		if len(keyIds) != 5 {
			t.Fatalf("5 hours were sealed with %d keys", len(keyIds))
		}
	})
}

// Many processes that find no key at the same moment draw one between them, for
// the hour and for the next one, whether they start on an empty table or meet
// at a rotation.
func TestContractUserKeysAreDrawnOnce(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		processes := []*contractUserKeyring{}
		for i := range 8 {
			processes = append(processes, clock.process(contractUserKeySeal, settings, time.Duration(i-4)*time.Minute))
		}
		together := func() {
			t.Helper()
			start := make(chan struct{})
			errs := make([]error, len(processes))
			var running sync.WaitGroup
			for i, process := range processes {
				running.Go(func() {
					<-start
					errs[i] = process.refresh(ctx, 0)
				})
			}
			close(start)
			running.Wait()
			server.Raise(errors.Join(errs...))
		}
		together()
		if keys := readTestContractUserKeys(t, ctx); len(keys) != 1 {
			t.Fatalf("%d keys were drawn for one hour", len(keys))
		}
		clock.advance(50 * time.Minute) // 22:50:30, the next hour's is due
		together()
		keys := readTestContractUserKeys(t, ctx)
		if len(keys) != 2 || !keys[1].sealStart.Equal(keys[0].sealEnd) {
			t.Fatalf("%d keys after the next hour's was due", len(keys))
		}
		for i, process := range processes {
			if key := process.heldKey(keys[1].id); key == nil || !key.secret.equal(keys[1].secret) {
				t.Fatalf("process %d does not hold the drawn key", i)
			}
		}
	})
}

// A crash of the primary empties the table. The processes that hold the keys
// store them again, each under its own id with the same bytes, whoever comes
// first; a process that started in between and drew a key of its own keeps it
// too. No key is replaced, nothing sealed before or after the crash is lost,
// and all processes then seal with the same one.
func TestContractUserKeysSurviveACrashOfTheDatabase(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		first, second := clock.process(contractUserKeySeal, settings, 0), clock.process(contractUserKeySeal, settings, 5*time.Minute)
		server.Raise(first.refresh(ctx, 0))
		clock.advance(time.Hour) // two keys are in use
		server.Raise(first.refresh(ctx, 0))
		server.Raise(second.refresh(ctx, 0))
		before := readTestContractUserKeys(t, ctx)
		if len(before) != 2 {
			t.Fatalf("%d keys before the crash", len(before))
		}
		crash := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `TRUNCATE contract_user_key`))
			})
		}
		crash()
		// a process that starts before any holder came back
		third := clock.process(contractUserKeySeal, settings, -5*time.Minute)
		drawn, err := third.sealKey(ctx)
		server.Raise(err)
		clock.advance(settings.RefreshInterval)
		for _, process := range []*contractUserKeyring{second, first, third} {
			server.Raise(process.refresh(ctx, settings.RefreshInterval))
		}
		clock.advance(settings.RefreshInterval)
		for _, process := range []*contractUserKeyring{second, first, third} {
			server.Raise(process.refresh(ctx, settings.RefreshInterval))
		}
		after := map[server.Id]*contractUserKey{}
		for _, key := range readTestContractUserKeys(t, ctx) {
			after[key.id] = key
		}
		if len(after) != 3 {
			t.Fatalf("%d keys after the crash, want the two from before and the one drawn since", len(after))
		}
		sealIds := map[server.Id]bool{}
		for i, process := range []*contractUserKeyring{first, second, third} {
			for _, key := range append(slices.Clone(before), drawn) {
				held := process.heldKey(key.id)
				if held == nil || !held.secret.equal(key.secret) || after[key.id] == nil || !after[key.id].secret.equal(key.secret) {
					t.Fatalf("process %d or the table lost the key of %s", i, key.sealStart)
				}
			}
			key, err := process.sealKey(ctx)
			server.Raise(err)
			sealIds[key.id] = true
		}
		if len(sealIds) != 1 {
			t.Fatalf("the processes seal with %d keys after the crash", len(sealIds))
		}

		// a key whose end is near is not brought back: its row may be gone
		// because its time was over
		clock.advance(before[0].openEnd.Add(-settings.RestoreMargin).Sub(clock.read()))
		server.Raise(first.refresh(ctx, 0))
		if first.heldKey(before[0].id) == nil {
			t.Fatal("the key went before its end")
		}
		crash()
		server.Raise(first.refresh(ctx, 0))
		for _, key := range readTestContractUserKeys(t, ctx) {
			if key.id == before[0].id {
				t.Fatal("a key a minute from its end was stored again")
			}
		}
	})
}

// A database that does not answer leaves the held keys to their end and no
// longer. A process without a key then seals nothing, and says so.
func TestContractUserKeysWithoutTheDatabase(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		process := clock.process(contractUserKeySeal, settings, 0)
		key, err := process.sealKey(ctx)
		server.Raise(err)
		away := errors.New("the database is away")
		process.databaseTime = func(context.Context, server.PgCanQuery) time.Time { panic(away) }

		clock.advance(30 * time.Minute)
		if err := process.refresh(ctx, 0); err == nil {
			t.Fatal("a refresh without the database reports nothing")
		}
		if held, err := process.sealKey(ctx); err != nil || held.id != key.id {
			t.Fatalf("the held key was given up: %v", err)
		}
		clock.advance(time.Hour) // its hour is over
		if _, err := process.sealKey(ctx); err == nil {
			t.Fatal("a key sealed after its hour")
		}
		if held, err := process.openKey(ctx, key.id); err != nil || held.id != key.id {
			t.Fatalf("a key does not open after its hour: %v", err)
		}
		clock.advance(key.openEnd.Sub(clock.read()))
		if held := process.heldKey(key.id); held != nil {
			t.Fatal("a key outlived its end while the database was away")
		}
		process.expire()
		if err := key.secret.use(func([]byte) error { return nil }); !errors.Is(err, errContractUserKeyGone) {
			t.Fatalf("the key is still in memory: %v", err)
		}
	})
}

// A key goes two hours after its hour began, neither a moment earlier nor later,
// from the table and from the process. The sweep before says when that is, so
// the next one comes then. The removal leaves the table in a new file with the
// keys still in use.
func TestContractUserKeyGoesAtItsEnd(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		process := clock.process(contractUserKeySeal, settings, 4*time.Minute)
		key, err := process.sealKey(ctx)
		server.Raise(err)
		file := readTestContractUserKeyFile(t, ctx)
		clock.advance(key.sealStart.Add(2*time.Hour - time.Millisecond).Sub(clock.read()))
		server.Raise(process.refresh(ctx, 0))
		sweep := clock.sweep(ctx)
		if sweep.Removed != 0 || sweep.NextEnd != time.Millisecond || readTestContractUserKeyFile(t, ctx) != file {
			t.Fatalf("a millisecond before its end: %+v", sweep)
		}
		if process.heldKey(key.id) == nil {
			t.Fatal("the process gave the key up early")
		}
		clock.advance(sweep.NextEnd)
		if process.heldKey(key.id) != nil {
			t.Fatal("the process holds a key past its end")
		}
		if sweep := clock.sweep(ctx); sweep.Removed != 1 {
			t.Fatalf("at its end: %+v", sweep)
		}
		if readTestContractUserKeyFile(t, ctx) == file {
			t.Fatal("the removed key's bytes stay in the table's file")
		}
		left := readTestContractUserKeys(t, ctx)
		if len(left) == 0 {
			t.Fatal("the keys in use went with it")
		}
		for _, other := range left {
			if other.id == key.id {
				t.Fatal("the key is still in the table")
			}
			if held := process.heldKey(other.id); held == nil || !held.secret.equal(other.secret) {
				t.Fatalf("the key of %s changed when another was removed", other.sealStart)
			}
		}
	})
}

// Without a taskworker any process that reads an ended key's row removes it.
func TestContractUserKeysEndWithoutTheTaskworker(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		process := clock.process(contractUserKeySeal, settings, 0)
		key, err := process.sealKey(ctx)
		server.Raise(err)
		holds := func() bool {
			return slices.ContainsFunc(readTestContractUserKeys(t, ctx), func(stored *contractUserKey) bool { return stored.id == key.id })
		}
		clock.advance(key.openEnd.Add(settings.OverdueTime - 1).Sub(clock.read()))
		server.Raise(process.refresh(ctx, 0))
		if !holds() {
			t.Fatal("the taskworker was given no time")
		}
		clock.advance(1)
		server.Raise(process.refresh(ctx, 0))
		if holds() {
			t.Fatal("an ended key stays while no taskworker runs")
		}
	})
}

// Two purposes never share a key, and a value whose key is gone does not make
// every caller read the table.
func TestContractUserKeysOfTwoPurposes(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		seal := clock.process(contractUserKeySeal, DefaultContractUserKeySettings(), 0)
		judge := clock.process(contractUserKeyJudge, defaultContractUserJudgeKeySettings(), 0)
		sealKey, err := seal.sealKey(ctx)
		server.Raise(err)
		judgeKey, err := judge.sealKey(ctx)
		server.Raise(err)
		if sealKey.id == judgeKey.id || sealKey.secret.equal(judgeKey.secret) || !judgeKey.openEnd.Equal(judgeKey.sealStart.Add(24*time.Hour)) {
			t.Fatal("the judge's key is not one of its own day")
		}
		clock.advance(time.Minute)
		reads := 0
		seal.databaseTime = func(context.Context, server.PgCanQuery) time.Time {
			reads++
			return clock.read()
		}
		for range 100 {
			if _, err := seal.openKey(ctx, judgeKey.id); !errors.Is(err, errContractUserKeyGone) {
				t.Fatalf("a key opened for another purpose: %v", err)
			}
		}
		if reads != 1 {
			t.Fatalf("100 values without a key read the table %d times", reads)
		}
	})
}

// For the race detector: processes refresh, seal, open and end keys at once
// while the clock runs through two rotations.
func TestContractUserKeyringIsSafeForConcurrentUse(t *testing.T) {
	runContractUserKeyTest(t, func(t testing.TB, ctx context.Context, clock *contractUserKeyTestClock) {
		settings := DefaultContractUserKeySettings()
		processes := []*contractUserKeyring{clock.process(contractUserKeySeal, settings, 0), clock.process(contractUserKeySeal, settings, time.Minute)}
		id := server.NewId()
		var running sync.WaitGroup
		errs := make(chan error, 64)
		for range 200 {
			for _, process := range processes {
				running.Go(func() {
					key, err := process.sealKey(ctx)
					if err != nil {
						errs <- err
						return
					}
					if _, err := key.mark("test", id); err != nil {
						errs <- fmt.Errorf("the key that seals now is gone: %w", err)
					}
				})
				running.Go(func() {
					if err := process.refresh(ctx, settings.RefreshInterval); err != nil {
						errs <- err
					}
					process.heldKeys()
				})
			}
			running.Wait()
			clock.advance(time.Minute)
			select {
			case err := <-errs:
				t.Fatal(err)
			default:
			}
		}
	})
}
