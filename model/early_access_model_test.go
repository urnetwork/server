package model

// The early access waitlist, members and pause (early_access_model.go) on the
// test database: request and leave, the place in line as rows ahead leave and
// new rows join behind, the admissions, the two caches' 60 s, and the account
// deletion's cleanup.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A program key no other test uses, so the process's caches keep nothing of
// another test's program.
func earlyAccessTestProgram() string {
	id := strings.ToLower(strings.ReplaceAll(server.NewId().String(), "-", ""))
	return "t" + id[len(id)-16:]
}

// Makes EarlyAccess() set program in mode until the test ends.
func earlyAccessTestOpenProgram(t testing.TB, program string, mode string) {
	t.Helper()
	config, err := ParseEarlyAccessConfig([]byte(`
programs:
  `+program+`:
    mode: `+mode+`
    daily_admit: 25
    random_share_bps: 1000
    max_members: 9000
    run_at_utc: "15:00"
`), DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Testing_SetEarlyAccessConfig(config))
}

// Require a fresh waitlist row when arranging a queue.
func earlyAccessTestRequest(t testing.TB, networkId server.Id, program string, now time.Time) *NetworkEarlyAccess {
	t.Helper()
	access, joined, err := RequestNetworkEarlyAccess(t.Context(), networkId, program, now)
	if err != nil || !joined || access == nil || access.State != EarlyAccessStateWaitlisted || access.RequestTime == nil {
		t.Fatalf("request of %s = %+v, %t, %v; want a new waitlisted row", networkId, access, joined, err)
	}
	return access
}

// Apply one fixture admission with the same transaction lock as the draw.
func earlyAccessTestAdmit(t testing.TB, networkId server.Id, program string, admitPath string, runDate time.Time, now time.Time) *NetworkEarlyAccess {
	t.Helper()
	var access *NetworkEarlyAccess
	var admitted bool
	var err error
	server.Tx(t.Context(), func(tx server.PgTx) {
		lockEarlyAccessProgramInTx(t.Context(), tx, program)
		access, admitted, err = admitNetworkEarlyAccessInTx(t.Context(), tx, networkId, program, admitPath, runDate, now)
	})
	if err != nil || !admitted || !access.Admitted() {
		t.Fatalf("admission of %s by %s = %+v, %t, %v", networkId, admitPath, access, admitted, err)
	}
	return access
}

// Asking again while on the list keeps the place. Leaving deletes the row, and
// asking again joins at the end, even when this host's clock reads earlier
// than every request on the list.
func TestEarlyAccessRequestKeepsThePlaceAndLeavingJoinsAtTheEnd(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeDryRun)
		settings := DefaultEarlyAccessSettings()
		now := server.NowUtc()
		a, b, c := server.NewId(), server.NewId(), server.NewId()

		// the clock does not move between the three: each still joins behind
		requestA := earlyAccessTestRequest(t, a, program, now)
		requestB := earlyAccessTestRequest(t, b, program, now)
		requestC := earlyAccessTestRequest(t, c, program, now)
		if !requestA.RequestTime.Equal(now) || !requestB.RequestTime.After(*requestA.RequestTime) || !requestC.RequestTime.After(*requestB.RequestTime) {
			t.Fatalf("request times %s, %s, %s do not follow each other from %s", requestA.RequestTime, requestB.RequestTime, requestC.RequestTime, now)
		}
		connect.AssertEqual(t, *requestB.RequestTime, requestA.RequestTime.Add(settings.RequestTimeStep))

		// asking again keeps the row and its place
		again, joined, err := RequestNetworkEarlyAccess(ctx, b, program, now.Add(time.Hour))
		if err != nil || joined || !again.RequestTime.Equal(*requestB.RequestTime) {
			t.Fatalf("asking again = %+v, %t, %v; want the row as it was", again, joined, err)
		}
		for index, networkId := range []server.Id{a, b, c} {
			place := GetEarlyAccessPlace(ctx, networkId, program, now)
			if place == nil || place.Position != int64(index+1) || place.Waiting != 3 {
				t.Fatalf("network %d's place = %+v, want %d of 3", index, place, index+1)
			}
		}
		stored := GetNetworkEarlyAccess(ctx, b, program)
		if stored == nil || !stored.RequestTime.Equal(*requestB.RequestTime) || stored.State != EarlyAccessStateWaitlisted {
			t.Fatalf("b's stored row = %+v", stored)
		}

		// leaving deletes the row, with no tombstone
		left := LeaveNetworkEarlyAccess(ctx, b, program)
		if left == nil || left.State != EarlyAccessStateWaitlisted || !left.RequestTime.Equal(*requestB.RequestTime) {
			t.Fatalf("leaving answered %+v", left)
		}
		if GetNetworkEarlyAccess(ctx, b, program) != nil || LeaveNetworkEarlyAccess(ctx, b, program) != nil {
			t.Fatal("the row outlived its leave")
		}
		if GetEarlyAccessPlace(ctx, b, program, now) != nil {
			t.Fatal("a network that left still has a place")
		}

		// asking again joins at the end, though this clock reads an hour earlier
		rejoined := earlyAccessTestRequest(t, b, program, now.Add(-time.Hour))
		if !rejoined.RequestTime.After(*requestC.RequestTime) {
			t.Fatalf("the rejoined request at %s is not behind c's at %s", rejoined.RequestTime, requestC.RequestTime)
		}
		later := now.Add(settings.WaitingCacheTtl)
		for index, networkId := range []server.Id{a, c, b} {
			place := GetEarlyAccessPlace(ctx, networkId, program, later)
			if place == nil || place.Position != int64(index+1) || place.Waiting != 3 {
				t.Fatalf("after the rejoin network %d's place = %+v, want %d of 3", index, place, index+1)
			}
		}
	})
}

// Requests to a program the config does not open are refused, and a key that
// is not one is refused before the database; leaving works whatever the config.
func TestEarlyAccessRequestRefusesAClosedProgram(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		networkId := server.NewId()
		program := earlyAccessTestProgram()

		// absent
		t.Cleanup(Testing_SetEarlyAccessConfig(&EarlyAccessConfig{}))
		if _, _, err := RequestNetworkEarlyAccess(ctx, networkId, program, now); !errors.Is(err, ErrEarlyAccessProgramClosed) {
			t.Fatalf("a request to an absent program = %v", err)
		}
		// off
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOff)
		if _, _, err := RequestNetworkEarlyAccess(ctx, networkId, program, now); !errors.Is(err, ErrEarlyAccessProgramClosed) {
			t.Fatalf("a request to a program that is off = %v", err)
		}
		if _, _, err := RequestNetworkEarlyAccess(ctx, networkId, "Not A Key", now); !errors.Is(err, ErrEarlyAccessProgramKey) {
			t.Fatalf("a request under a bad key = %v", err)
		}
		if GetNetworkEarlyAccess(ctx, networkId, program) != nil {
			t.Fatal("a refused request wrote a row")
		}

		// on takes requests; then off again, and the member can still leave
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		earlyAccessTestRequest(t, networkId, program, now)
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOff)
		if left := LeaveNetworkEarlyAccess(ctx, networkId, program); left == nil {
			t.Fatal("leaving a program that is off left nothing")
		}
	})
}

// Only a daily draw may change a waiting row. Manual admissions leave
// the queue intact. Repeating either admission preserves membership.
func TestEarlyAccessAdmissions(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		now := server.NowUtc()
		runDate := time.Date(now.Year(), now.Month(), now.Day(), 15, 30, 0, 0, time.UTC)
		waiting, stranger, handWaiting := server.NewId(), server.NewId(), server.NewId()
		request := earlyAccessTestRequest(t, waiting, program, now)
		handRequest := earlyAccessTestRequest(t, handWaiting, program, now)

		admitInTx := func(networkId server.Id, admitPath string) (access *NetworkEarlyAccess, admitted bool, err error) {
			server.Tx(ctx, func(tx server.PgTx) {
				lockEarlyAccessProgramInTx(ctx, tx, program)
				access, admitted, err = admitNetworkEarlyAccessInTx(ctx, tx, networkId, program, admitPath, runDate, now)
			})
			return
		}

		// a daily path refuses a network not on the list, and an unknown path
		if _, _, err := admitInTx(stranger, EarlyAccessAdmitPathDailyFifo); !errors.Is(err, ErrEarlyAccessNotWaitlisted) {
			t.Fatalf("a daily admission of a stranger = %v", err)
		}
		if _, _, err := admitInTx(waiting, "referral"); !errors.Is(err, ErrEarlyAccessAdmitPath) {
			t.Fatalf("an admission by an unknown path = %v", err)
		}

		// the random draw admits a waiting network and records its run's day
		// The same instant shown as tomorrow locally still belongs to today's UTC run.
		localDate := runDate.In(time.FixedZone("test", 10*60*60))
		access := earlyAccessTestAdmit(t, waiting, program, EarlyAccessAdmitPathDailyRandom, localDate, now)
		connect.AssertEqual(t, access.AdmitPath, EarlyAccessAdmitPathDailyRandom)
		stored := GetNetworkEarlyAccess(ctx, waiting, program)
		if !stored.Admitted() || !stored.RequestTime.Equal(*request.RequestTime) || !stored.AdmitTime.Equal(now) ||
			stored.AdmitPath != EarlyAccessAdmitPathDailyRandom || stored.AdmitRunDate == nil ||
			!stored.AdmitRunDate.Equal(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("the admitted row = %+v", stored)
		}
		// a member stays as it is
		again, admitted, err := admitInTx(waiting, EarlyAccessAdmitPathDailyFifo)
		if err != nil || admitted || again.AdmitPath != EarlyAccessAdmitPathDailyRandom {
			t.Fatalf("admitting a member again = %+v, %t, %v", again, admitted, err)
		}

		// by hand: a stranger has no request time and no run day
		earlyAccessTestAdmit(t, stranger, program, EarlyAccessAdmitPathManual, runDate, now)
		stored = GetNetworkEarlyAccess(ctx, stranger, program)
		if !stored.Admitted() || stored.RequestTime != nil || stored.AdmitPath != EarlyAccessAdmitPathManual || stored.AdmitRunDate != nil {
			t.Fatalf("the stranger's hand admission = %+v", stored)
		}
		if _, admitted, err := admitInTx(stranger, EarlyAccessAdmitPathManual); err != nil || admitted {
			t.Fatalf("a second hand admission = %t, %v", admitted, err)
		}
		if _, added, err := admitInTx(handWaiting, EarlyAccessAdmitPathManual); added || !errors.Is(err, errEarlyAccessWaitlisted) {
			t.Fatalf("a waiting network's manual admission = %t, %v", added, err)
		}
		stored = GetNetworkEarlyAccess(ctx, handWaiting, program)
		if stored.State != EarlyAccessStateWaitlisted || !stored.RequestTime.Equal(*handRequest.RequestTime) || stored.AdmitTime != nil || stored.AdmitRunDate != nil {
			t.Fatalf("manual refusal changed the waiting row = %+v", stored)
		}

		// a member asking again stays a member; leaving deletes the membership
		member, joined, err := RequestNetworkEarlyAccess(ctx, stranger, program, now)
		if err != nil || joined || !member.Admitted() {
			t.Fatalf("a member's request = %+v, %t, %v", member, joined, err)
		}
		if left := LeaveNetworkEarlyAccess(ctx, stranger, program); !left.Admitted() {
			t.Fatalf("the member's leave answered %+v", left)
		}
		if GetNetworkEarlyAccess(ctx, stranger, program) != nil {
			t.Fatal("the membership outlived its leave")
		}
	})
}

// The place in line is real and only goes down: rows ahead leave (admitted in
// order or by the draw, left, or deleted with their network) and new requests
// join behind; a hand admission of a network never on the list moves no one.
// At each step every waiting network's place is its rank in request order and
// the number waiting is the live count.
func TestEarlyAccessPlaceOnlyGoesDown(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		settings := DefaultEarlyAccessSettings()
		cleanupSettings := DefaultDeletedNetworkCleanupSettings()
		now := server.NowUtc()
		runDate := now

		deleted := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-early-"+server.NewId().String()[24:])
		order := []server.Id{server.NewId(), server.NewId(), deleted.NetworkId, server.NewId(), server.NewId(), server.NewId()}
		for _, networkId := range order {
			earlyAccessTestRequest(t, networkId, program, now)
		}

		lastPositions := map[server.Id]int64{}
		step := 0
		check := func(name string, waitingOrder []server.Id) {
			t.Helper()
			step += 1
			// past the waiting count's ttl, so each step reads it fresh
			at := now.Add(time.Duration(step) * settings.WaitingCacheTtl)
			for index, networkId := range waitingOrder {
				place := GetEarlyAccessPlace(ctx, networkId, program, at)
				if place == nil || place.Position != int64(index+1) || place.Waiting != int64(len(waitingOrder)) {
					t.Fatalf("%s: network %s's place = %+v, want %d of %d", name, networkId, place, index+1, len(waitingOrder))
				}
				if last, ok := lastPositions[networkId]; ok && last < place.Position {
					t.Fatalf("%s: network %s's place went up from %d to %d", name, networkId, last, place.Position)
				}
				lastPositions[networkId] = place.Position
			}
			if waiting, ok := GetEarlyAccessWaiting(ctx, program, at); !ok || waiting != int64(len(waitingOrder)) {
				t.Fatalf("%s: waiting = %d, %t; want %d", name, waiting, ok, len(waitingOrder))
			}
		}
		check("requested", order)

		// the front of the line admitted in order
		earlyAccessTestAdmit(t, order[0], program, EarlyAccessAdmitPathDailyFifo, runDate, now)
		if GetEarlyAccessPlace(ctx, order[0], program, now) != nil {
			t.Fatal("an admitted network has a place in line")
		}
		check("first admitted", order[1:])

		// the random draw admits one before it reached the front
		earlyAccessTestAdmit(t, order[4], program, EarlyAccessAdmitPathDailyRandom, runDate, now)
		check("drawn at random", []server.Id{order[1], order[2], order[3], order[5]})

		// one ahead leaves
		LeaveNetworkEarlyAccess(ctx, order[1], program)
		check("left", []server.Id{order[2], order[3], order[5]})

		// one ahead is deleted with its account, by the deletion's cleanup
		deletedNetwork := removeDeletedNetworkFixture(t, deleted)
		RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), cleanupSettings)
		if GetNetworkEarlyAccess(ctx, deleted.NetworkId, program) != nil {
			t.Fatal("the deleted network's row outlived the cleanup")
		}
		check("deleted", []server.Id{order[3], order[5]})

		// a new request joins behind, and a hand admission of a stranger moves no one
		newcomer := server.NewId()
		earlyAccessTestRequest(t, newcomer, program, now.Add(-time.Hour))
		earlyAccessTestAdmit(t, server.NewId(), program, EarlyAccessAdmitPathManual, runDate, now)
		check("joined behind", []server.Id{order[3], order[5], newcomer})
	})
}

// The number waiting is kept per program for its ttl, read again after; a
// kept count below a place is read again at once, so the place is never past
// the end of the line.
func TestEarlyAccessWaitingIsKeptPerProgramForItsTtl(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		other := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeDryRun)
		settings := DefaultEarlyAccessSettings()
		now := server.NowUtc()
		first := server.NewId()
		earlyAccessTestRequest(t, first, program, now)

		t0 := now.Add(time.Hour)
		if waiting, ok := GetEarlyAccessWaiting(ctx, program, t0); !ok || waiting != 1 {
			t.Fatalf("waiting = %d, %t; want 1", waiting, ok)
		}
		if waiting, ok := GetEarlyAccessWaiting(ctx, other, t0); !ok || waiting != 0 {
			t.Fatalf("the other program's waiting = %d, %t; want 0", waiting, ok)
		}
		// another process's request, written straight to the table
		second := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_early_access (network_id, program, state, request_time) VALUES ($1, $2, 'waitlisted', $3)`,
				second, program, now.Add(time.Minute),
			))
		})
		if waiting, ok := GetEarlyAccessWaiting(ctx, program, t0.Add(settings.WaitingCacheTtl-time.Second)); !ok || waiting != 1 {
			t.Fatalf("within the ttl waiting = %d, %t; want the kept 1", waiting, ok)
		}
		if waiting, ok := GetEarlyAccessWaiting(ctx, program, t0.Add(settings.WaitingCacheTtl)); !ok || waiting != 2 {
			t.Fatalf("at the ttl waiting = %d, %t; want 2", waiting, ok)
		}

		// a request after the count was kept: its place reads the count again
		t1 := t0.Add(settings.WaitingCacheTtl)
		third := server.NewId()
		earlyAccessTestRequest(t, third, program, now)
		if waiting, ok := GetEarlyAccessWaiting(ctx, program, t1); !ok || waiting != 2 {
			t.Fatalf("the kept count = %d, %t; want 2", waiting, ok)
		}
		place := GetEarlyAccessPlace(ctx, third, program, t1)
		if place == nil || place.Position != 3 || place.Waiting != 3 {
			t.Fatalf("the newcomer's place = %+v, want 3 of 3", place)
		}
		if waiting, ok := GetEarlyAccessWaiting(ctx, program, t1); !ok || waiting != 3 {
			t.Fatalf("after the place's read the kept count = %d, %t; want 3", waiting, ok)
		}
	})
}

// The pause is a database switch read through a cache: another process's
// change shows at the ttl and not before; this process's own change shows at
// once. Only the three reason keys pause.
func TestEarlyAccessPauseIsKeptForItsTtl(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		settings := DefaultEarlyAccessSettings()
		t0 := server.NowUtc()

		pause, ok := GetEarlyAccessPause(ctx, program, t0)
		if !ok || pause.Paused || pause.Reason != "" || !pause.UpdateTime.IsZero() {
			t.Fatalf("a program never paused = %+v, %t", pause, ok)
		}
		// another process pauses, straight in the table
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO early_access_state (program, paused, pause_reason, update_time) VALUES ($1, true, 'capacity', $2)`,
				program, t0,
			))
		})
		if pause, ok := GetEarlyAccessPause(ctx, program, t0.Add(settings.PauseCacheTtl-time.Second)); !ok || pause.Paused {
			t.Fatalf("within the ttl = %+v, %t; want the kept not paused", pause, ok)
		}
		if pause, ok := GetEarlyAccessPause(ctx, program, t0.Add(settings.PauseCacheTtl)); !ok || !pause.Paused || pause.Reason != EarlyAccessPauseReasonCapacity {
			t.Fatalf("at the ttl = %+v, %t; want paused for capacity", pause, ok)
		}
		var direct *EarlyAccessPause
		server.Tx(ctx, func(tx server.PgTx) {
			direct = GetEarlyAccessPauseInTx(ctx, tx, program)
		})
		if !direct.Paused || direct.Reason != EarlyAccessPauseReasonCapacity || !direct.UpdateTime.Equal(t0) {
			t.Fatalf("the switch read in a transaction = %+v", direct)
		}

		// this process's own change shows at once
		t1 := t0.Add(settings.PauseCacheTtl + time.Second)
		if err := PauseEarlyAccess(ctx, program, EarlyAccessPauseReasonFixing, t1); err != nil {
			t.Fatal(err)
		}
		if pause, ok := GetEarlyAccessPause(ctx, program, t1); !ok || !pause.Paused || pause.Reason != EarlyAccessPauseReasonFixing {
			t.Fatalf("after this process's pause = %+v, %t", pause, ok)
		}
		if err := ResumeEarlyAccess(ctx, program, t1); err != nil {
			t.Fatal(err)
		}
		if pause, ok := GetEarlyAccessPause(ctx, program, t1); !ok || pause.Paused || pause.Reason != "" || !pause.UpdateTime.Equal(t1) {
			t.Fatalf("after this process's resume = %+v, %t", pause, ok)
		}

		// only the reason keys, never free text
		for _, reason := range []string{"", "maintenance", "Capacity", "we are full"} {
			if err := PauseEarlyAccess(ctx, program, reason, t1); !errors.Is(err, ErrEarlyAccessPauseReason) {
				t.Errorf("a pause for %q = %v", reason, err)
			}
		}
		if err := PauseEarlyAccess(ctx, "Not A Key", EarlyAccessPauseReasonReview, t1); !errors.Is(err, ErrEarlyAccessProgramKey) {
			t.Fatalf("a pause under a bad key = %v", err)
		}
		if pause, ok := GetEarlyAccessPause(ctx, program, t1); !ok || pause.Paused {
			t.Fatalf("a refused pause = %+v, %t", pause, ok)
		}
	})
}

// Observe a failing cache without changing the process logger.
type earlyAccessWarningLog struct {
	connect.Logger
	warn func()
}

// Let the test check the cache lock from inside its warning callback.
func (self *earlyAccessWarningLog) Warningf(string, ...any) {
	self.warn()
}

// The cache without a database: a failed first read answers unknown until the
// retry interval, never a made-up value; a failed later read keeps what was
// read; one read at a time while the others keep what is kept; a read under
// way when the key is invalidated lands nothing.
func TestEarlyAccessCacheFailsClosedAndCoalesces(t *testing.T) {
	settings := DefaultEarlyAccessSettings()
	warnings := 0
	var cache *earlyAccessCache[int64]
	settings.Log = &earlyAccessWarningLog{Logger: connect.NewNoopLogger(), warn: func() {
		warnings++
		if !cache.stateLock.TryLock() {
			t.Fatal("warning held the cache lock")
		}
		cache.stateLock.Unlock()
	}}
	ttl := 60 * time.Second
	var stateLock sync.Mutex
	failing := true
	value := int64(7)
	readCount := 0
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	block := false
	cache = newEarlyAccessCache("synthetic count", ttl, settings, func(ctx context.Context, key string) int64 {
		stateLock.Lock()
		readCount += 1
		shouldFail, answer, shouldBlock := failing, value, block
		stateLock.Unlock()
		if shouldBlock {
			entered <- struct{}{}
			<-release
		}
		if shouldFail {
			panic(errors.New("synthetic read failure"))
		}
		return answer
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)

	if _, ok := cache.get(ctx, "p", t0); ok {
		t.Fatal("a failed first read answered a value")
	}
	if _, ok := cache.get(ctx, "p", t0.Add(settings.CacheRetryInterval-time.Second)); ok || readCount != 1 {
		t.Fatalf("within the retry interval: ok %t after %d reads; want unknown without a read", ok, readCount)
	}
	stateLock.Lock()
	failing = false
	stateLock.Unlock()
	if got, ok := cache.get(ctx, "p", t0.Add(settings.CacheRetryInterval)); !ok || got != 7 || readCount != 2 {
		t.Fatalf("after the retry interval = %d, %t after %d reads", got, ok, readCount)
	}

	// a failed later read keeps the value read before
	t1 := t0.Add(settings.CacheRetryInterval + ttl)
	stateLock.Lock()
	failing = true
	stateLock.Unlock()
	if got, ok := cache.get(ctx, "p", t1); !ok || got != 7 || readCount != 3 {
		t.Fatalf("a failed refresh = %d, %t after %d reads; want the kept 7", got, ok, readCount)
	}
	if got, ok := cache.get(ctx, "p", t1.Add(settings.CacheRetryInterval-time.Second)); !ok || got != 7 || readCount != 3 {
		t.Fatalf("within the retry interval after a failed refresh = %d, %t after %d reads", got, ok, readCount)
	}
	if warnings != 2 {
		t.Fatalf("two failed reads generated %d warnings", warnings)
	}

	// one read at a time: the others keep the kept value while it runs
	stateLock.Lock()
	failing = false
	value = 8
	block = true
	stateLock.Unlock()
	t2 := t1.Add(ttl)
	done := make(chan int64)
	go func() {
		got, _ := cache.get(ctx, "p", t2)
		done <- got
	}()
	<-entered
	if got, ok := cache.get(ctx, "p", t2); !ok || got != 7 {
		t.Fatalf("during another read = %d, %t; want the kept 7", got, ok)
	}
	// invalidated while the read runs: its value lands nothing
	cache.invalidate("p")
	stateLock.Lock()
	block = false
	value = 9
	stateLock.Unlock()
	release <- struct{}{}
	connect.AssertEqual(t, <-done, int64(8))
	if got, ok := cache.get(ctx, "p", t2); !ok || got != 9 {
		t.Fatalf("after the invalidation = %d, %t; want a new read's 9", got, ok)
	}
	if got, ok := cache.get(ctx, "p", t2.Add(ttl-time.Second)); !ok || got != 9 || readCount != 5 {
		t.Fatalf("kept after the new read = %d, %t after %d reads", got, ok, readCount)
	}
}

// The account deletion's cleanup deletes a deleted network's rows and no one
// else's.
func TestDeletedNetworkCleanupRemovesTheEarlyAccessRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		otherProgram := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		now := server.NowUtc()
		deleted := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-early-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-early-live-"+server.NewId().String()[24:])
		earlyAccessTestRequest(t, deleted.NetworkId, program, now)
		earlyAccessTestRequest(t, live.NetworkId, program, now)
		// a membership in a second program goes too
		earlyAccessTestAdmit(t, deleted.NetworkId, otherProgram, EarlyAccessAdmitPathManual, now, now)
		if rows := Testing_CountDeletedNetworkFixtureRows(ctx, deleted); rows["network_early_access"] != 2 {
			t.Fatalf("the fixture's early access rows = %d, want 2", rows["network_early_access"])
		}

		deletedNetwork := removeDeletedNetworkFixture(t, deleted)
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), DefaultDeletedNetworkCleanupSettings())
		connect.AssertEqual(t, result.RowCounts["network_early_access"], int64(2))
		if GetNetworkEarlyAccess(ctx, deleted.NetworkId, program) != nil || GetNetworkEarlyAccess(ctx, deleted.NetworkId, otherProgram) != nil {
			t.Fatal("the deleted network's rows outlived the cleanup")
		}
		if GetNetworkEarlyAccess(ctx, live.NetworkId, program) == nil {
			t.Fatal("the cleanup deleted a live network's row")
		}
	})
}

// A null key must fail the check just like an unrecognized key. In Postgres
// a check that evaluates to null passes, so an enum comparison alone is unsafe.
func TestEarlyAccessRequiresAdmissionPathAndPauseReason(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		server.Db(ctx, func(conn server.PgConn) {
			for _, statement := range []string{
				`INSERT INTO network_early_access(network_id,program,state,admit_time)
				 VALUES (gen_random_uuid(),'test','admitted',now())`,
				`INSERT INTO network_early_access(network_id,program,state,request_time,admit_time,admit_run_date)
				 VALUES (gen_random_uuid(),'test','admitted',now(),now(),current_date)`,
				`INSERT INTO network_early_access(network_id,program,state,request_time,admit_time,admit_path)
				 VALUES (gen_random_uuid(),'test','admitted',now(),now(),'manual')`,
				`INSERT INTO early_access_state(program,paused,update_time) VALUES ('test',true,now())`,
			} {
				_, err := conn.Exec(ctx, statement)
				var pgError *pgconn.PgError
				if !errors.As(err, &pgError) || pgError.Code != "23514" {
					t.Errorf("expected check violation for %s, got %v", statement, err)
				}
			}
		})
	})
}
