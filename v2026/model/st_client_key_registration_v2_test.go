package model

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The next registration input: a later boundary, and the key, nil for a
// withdrawal.
func stClientKeyV2TestNext(input StClientKeyRegistrationInput, block uint64, key []byte, v2 bool) StClientKeyRegistrationInput {
	next := input
	next.Boundary.Block = block
	next.Boundary.Hash = [32]byte{byte(block)}
	next.PublicKey = key
	next.RegistrationV2 = v2
	return next
}

func stClientKeyV2TestStore(tb testing.TB, input StClientKeyRegistrationInput) (*StClientKeyHistoryRecord, bool) {
	tb.Helper()
	record, unchanged, err := StoreStClientKeyRegistrationReportingRetry(tb.Context(), input)
	if err != nil {
		tb.Fatal(err)
	}
	return record, unchanged
}

// The head's first v2 generation, nil while the history is v1.
func stClientKeyV2TestHead(tb testing.TB, clientID server.Id) (generation int64, v2Generation *int64, v2Time *time.Time) {
	tb.Helper()
	server.Db(tb.Context(), func(conn server.PgConn) {
		server.Raise(conn.QueryRow(tb.Context(), `SELECT generation, v2_generation, v2_time FROM st_client_key_head WHERE client_id = $1 AND is_current`, clientID).Scan(&generation, &v2Generation, &v2Time))
	})
	return
}

func stClientKeyV2TestRows(tb testing.TB, clientID server.Id) (count int64) {
	tb.Helper()
	server.Db(tb.Context(), func(conn server.PgConn) {
		server.Raise(conn.QueryRow(tb.Context(), `SELECT COUNT(*) FROM st_client_key_history WHERE client_id = $1`, clientID).Scan(&count))
	})
	return
}

// One statement in its own transaction, and the error it raised.
func stClientKeyV2TestExec(tb testing.TB, settings []string, sql string, args ...any) error {
	tb.Helper()
	return stClientKeyRaised(server.HandleError(func() {
		server.Tx(tb.Context(), func(tx server.PgTx) {
			for _, setting := range settings {
				server.RaisePgResult(tx.Exec(tb.Context(), setting))
			}
			server.RaisePgResult(tx.Exec(tb.Context(), sql, args...))
		}, server.TxReadCommitted)
	}))
}

// A v1 history steps to v2 once, by a generation that re-states its head, and
// stays on v2 even with the switch off; it is served from the step.
func TestStClientKeyRegistrationV2StepsAV1History(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		input := newStClientKeyHistoryTestInput(tb)
		first, _ := stClientKeyV2TestStore(tb, input)
		key2 := bytes.Repeat([]byte{21}, 32)
		second, _ := stClientKeyV2TestStore(tb, stClientKeyV2TestNext(input, 101, key2, false))
		if first.Registration.IsV2() || second.Registration.IsV2() || second.Registration.Generation != 2 {
			tb.Fatal("registrations before the switch are not v1")
		}
		if _, v2Generation, _ := stClientKeyV2TestHead(tb, input.ClientID); v2Generation != nil {
			tb.Fatal("a v1 head names a v2 generation")
		}

		// the switch: the same key steps the head to v2 and writes nothing else
		step, unchanged := stClientKeyV2TestStore(tb, stClientKeyV2TestNext(input, 102, key2, true))
		if unchanged || !step.Registration.IsV2() || step.Registration.Generation != 3 || !step.Registration.Present || !bytes.Equal(step.Registration.PublicKey[:], key2) || step.Registration.NetworkID != ([16]byte{}) {
			tb.Fatalf("the step is not a v2 re-statement of the v1 head: %+v", step.Registration)
		}
		if bytes.Contains(step.RegistrationBytes, []byte("network_id")) {
			tb.Fatal("the step names the client's network")
		}
		if err := step.Registration.Follows(&second.Registration); err != nil {
			tb.Fatal(err)
		}
		generation, v2Generation, v2Time := stClientKeyV2TestHead(tb, input.ClientID)
		if generation != 3 || v2Generation == nil || *v2Generation != 3 || v2Time == nil || !v2Time.Equal(input.CreatedAt) {
			tb.Fatalf("head %d, first v2 generation %v at %v", generation, v2Generation, v2Time)
		}
		// an exact retry of the stepped head is unchanged
		if retried, unchanged := stClientKeyV2TestStore(tb, stClientKeyV2TestNext(input, 103, key2, true)); !unchanged || retried.Registration.Generation != 3 {
			tb.Fatal("an exact retry of a v2 head wrote a generation")
		}
		key3 := bytes.Repeat([]byte{31}, 32)
		fourth, _ := stClientKeyV2TestStore(tb, stClientKeyV2TestNext(input, 104, key3, true))
		// with the switch off a client on v2 stays on v2
		fifth, _ := stClientKeyV2TestStore(tb, stClientKeyV2TestNext(input, 105, nil, false))
		if !fourth.Registration.IsV2() || !fifth.Registration.IsV2() || fifth.Registration.Generation != 5 || fifth.Registration.Present {
			tb.Fatal("a client on v2 wrote a v1 registration")
		}
		if _, v2Generation, _ := stClientKeyV2TestHead(tb, input.ClientID); v2Generation == nil || *v2Generation != 3 {
			tb.Fatal("the head's first v2 generation moved")
		}

		history, err := LoadStClientKeyHistory(tb.Context(), input.Domain, input.ClientID, MaxStClientKeyHistoryRegistrations, MaxStClientKeyHistoryBytes)
		if err != nil || len(history) != 3 || history[0].Registration.Generation != 3 || history[2].Registration.Generation != 5 {
			tb.Fatalf("served %d generations from the step: %v", len(history), err)
		}
		for _, record := range history {
			if !record.Registration.IsV2() {
				tb.Fatal("a v1 generation was served after the step")
			}
		}
		if rows := stClientKeyV2TestRows(tb, input.ClientID); rows != 5 {
			tb.Fatalf("%d rows kept, want the v1 generations kept until the purge", rows)
		}
		// the current projection reads the v2 head
		publicKey, found, err := stClientKeyCurrent(tb.Context(), input.ClientID)
		if err != nil || !found || publicKey != nil {
			tb.Fatalf("current projection of a v2 withdrawal: %x %t %v", publicKey, found, err)
		}
	})
}

// A new key under the switch writes the step and then the key, in one
// transaction; a client first registered under v2 starts at generation one.
func TestStClientKeyRegistrationV2StepsAndRotatesAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		input := newStClientKeyHistoryTestInput(tb)
		first, _ := stClientKeyV2TestStore(tb, input)
		key2 := bytes.Repeat([]byte{22}, 32)
		rotated, unchanged := stClientKeyV2TestStore(tb, stClientKeyV2TestNext(input, 101, key2, true))
		if unchanged || rotated.Registration.Generation != 3 || !bytes.Equal(rotated.Registration.PublicKey[:], key2) {
			tb.Fatalf("the step and the rotation: generation %d", rotated.Registration.Generation)
		}
		history, err := LoadStClientKeyHistory(tb.Context(), input.Domain, input.ClientID, MaxStClientKeyHistoryRegistrations, MaxStClientKeyHistoryBytes)
		if err != nil || len(history) != 2 {
			tb.Fatalf("served %d: %v", len(history), err)
		}
		step := history[0].Registration
		if step.Generation != 2 || step.PublicKey != first.Registration.PublicKey || step.Present != first.Registration.Present {
			tb.Fatal("the step does not re-state the v1 head")
		}
		if err := step.Follows(&first.Registration); err != nil {
			tb.Fatal(err)
		}

		fresh := newStClientKeyHistoryTestInput(tb)
		fresh.RegistrationV2 = true
		native, _ := stClientKeyV2TestStore(tb, fresh)
		if !native.Registration.IsV2() || native.Registration.Generation != 1 || native.Registration.StartsServedHistory() != nil {
			tb.Fatal("a client first registered under v2 does not start at a v2 generation one")
		}
		if _, v2Generation, _ := stClientKeyV2TestHead(tb, fresh.ClientID); v2Generation == nil || *v2Generation != 1 {
			tb.Fatal("a v2 history's head does not name generation one")
		}
	})
}

// The re-issue steps live v1 heads, a withdrawal included, once each, and
// leaves v2, retired and absent histories alone.
func TestStClientKeyReissueV2(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		live := newStClientKeyHistoryTestInput(tb)
		stClientKeyV2TestStore(tb, live)
		withdrawn := newStClientKeyHistoryTestInput(tb)
		stClientKeyV2TestStore(tb, withdrawn)
		stClientKeyV2TestStore(tb, stClientKeyV2TestNext(withdrawn, 101, nil, false))
		retired := newStClientKeyHistoryTestInput(tb)
		stClientKeyV2TestStore(tb, retired)
		retireStClientKeyHistory(tb.Context(), retired.ClientID)
		absent := newStClientKeyHistoryTestInput(tb)

		domainHash, err := live.Domain.Digest()
		if err != nil {
			tb.Fatal(err)
		}
		heads, _, done, err := ListStClientKeyV1Heads(tb.Context(), domainHash, server.Id{}, 1000)
		if err != nil || !done {
			tb.Fatal(err)
		}
		listed := map[server.Id]bool{}
		for _, clientID := range heads {
			listed[clientID] = true
		}
		if !listed[live.ClientID] || !listed[withdrawn.ClientID] || listed[retired.ClientID] || listed[absent.ClientID] {
			tb.Fatalf("v1 heads listed %v", heads)
		}

		reissue := func(input StClientKeyRegistrationInput) (*StClientKeyHistoryRecord, bool) {
			next := stClientKeyV2TestNext(input, 200, input.PublicKey, false)
			record, reissued, err := ReissueStClientKeyHistoryV2(tb.Context(), next)
			if err != nil {
				tb.Fatal(err)
			}
			return record, reissued
		}
		record, reissued := reissue(live)
		if !reissued || !record.Registration.IsV2() || record.Registration.Generation != 2 || !bytes.Equal(record.Registration.PublicKey[:], live.PublicKey) {
			tb.Fatal("a live v1 head was not re-stated as v2")
		}
		if _, again := reissue(live); again {
			tb.Fatal("a v2 head was re-issued")
		}
		record, reissued = reissue(withdrawn)
		if !reissued || !record.Registration.IsV2() || record.Registration.Present || record.Registration.Generation != 3 {
			tb.Fatal("a withdrawn v1 head was not re-stated as a v2 withdrawal")
		}
		for _, input := range []StClientKeyRegistrationInput{retired, absent} {
			if record, reissued := reissue(input); reissued || record != nil {
				tb.Fatal("a retired or absent history was re-issued")
			}
		}
		heads, _, _, err = ListStClientKeyV1Heads(tb.Context(), domainHash, server.Id{}, 1000)
		if err != nil {
			tb.Fatal(err)
		}
		for _, clientID := range heads {
			if clientID == live.ClientID || clientID == withdrawn.ClientID {
				tb.Fatal("a re-issued head is still listed as v1")
			}
		}
		if count, err := CountStClientKeyV1Heads(tb.Context(), domainHash, 1000); err != nil || count != 0 {
			tb.Fatalf("%d live v1 heads left: %v", count, err)
		}
	})
}

// The purge deletes a stepped history's v1 generations once the step is past
// the floor, and the guards refuse every other delete and any change to the
// head's first v2 generation.
func TestStClientKeyV1PurgeDeletesOnlyOldV1Generations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		// stepped at the fixture's creation time, years before the floor
		old := newStClientKeyHistoryTestInput(tb)
		stClientKeyV2TestStore(tb, old)
		stClientKeyV2TestStore(tb, stClientKeyV2TestNext(old, 101, bytes.Repeat([]byte{41}, 32), false))
		stClientKeyV2TestStore(tb, stClientKeyV2TestNext(old, 102, bytes.Repeat([]byte{41}, 32), true))
		// stepped now, inside the floor
		recent := newStClientKeyHistoryTestInput(tb)
		recent.CreatedAt = server.NowUtc()
		stClientKeyV2TestStore(tb, recent)
		stClientKeyV2TestStore(tb, stClientKeyV2TestNext(recent, 101, recent.PublicKey, true))
		// still v1
		v1 := newStClientKeyHistoryTestInput(tb)
		stClientKeyV2TestStore(tb, v1)

		purgeSetting := []string{`SET LOCAL urnetwork.client_key_history_v1_purge = 'on'`}
		// without the opt-in, or for a step inside the floor, or for the step
		// itself, the guard refuses
		for name, test := range map[string]struct {
			settings []string
			clientID server.Id
			where    string
		}{
			"without the opt-in":   {nil, old.ClientID, `generation = 1`},
			"inside the floor":     {purgeSetting, recent.ClientID, `generation = 1`},
			"the step itself":      {purgeSetting, old.ClientID, `generation = 3`},
			"an unstepped history": {purgeSetting, v1.ClientID, `generation = 1`},
		} {
			if err := stClientKeyV2TestExec(tb, test.settings, `DELETE FROM st_client_key_history WHERE client_id = $1 AND `+test.where, test.clientID); err == nil || !strings.Contains(err.Error(), "immutable") {
				tb.Fatalf("%s: the guard admitted a delete: %v", name, err)
			}
		}
		if err := stClientKeyV2TestExec(tb, nil, `UPDATE st_client_key_head SET v2_generation = 2 WHERE client_id = $1`, old.ClientID); err == nil {
			tb.Fatal("the head guard admitted a changed first v2 generation")
		}
		if err := stClientKeyV2TestExec(tb, nil, `UPDATE st_client_key_head SET v2_generation = 9, v2_time = now() WHERE client_id = $1`, v1.ClientID); err == nil {
			tb.Fatal("the head guard admitted a first v2 generation past the head")
		}

		// a clock inside the floor deletes nothing
		report, _, err := PurgeStClientKeyHistoryV1(tb.Context(), old.CreatedAt.Add(24*time.Hour), StClientKeyV1PurgeCursor{}, 1000)
		if err != nil || report.PurgedRowCount != 0 || !report.Done {
			tb.Fatalf("purge inside the floor: %+v %v", report, err)
		}
		report, _, err = PurgeStClientKeyHistoryV1(tb.Context(), server.NowUtc(), StClientKeyV1PurgeCursor{}, 1000)
		if err != nil || report.PurgedRowCount != 2 || report.DueHeadCount != 1 {
			tb.Fatalf("purge: %+v %v", report, err)
		}
		if rows := stClientKeyV2TestRows(tb, old.ClientID); rows != 1 {
			tb.Fatalf("%d rows left of the stepped history, want its step", rows)
		}
		if rows := stClientKeyV2TestRows(tb, recent.ClientID); rows != 2 {
			tb.Fatal("the purge deleted a history stepped inside the floor")
		}
		if rows := stClientKeyV2TestRows(tb, v1.ClientID); rows != 1 {
			tb.Fatal("the purge deleted an unstepped history")
		}
		// the stepped history is still served whole from its step
		history, err := LoadStClientKeyHistory(tb.Context(), old.Domain, old.ClientID, MaxStClientKeyHistoryRegistrations, MaxStClientKeyHistoryBytes)
		if err != nil || len(history) != 1 || history[0].Registration.Generation != 3 {
			tb.Fatalf("served after the purge: %d %v", len(history), err)
		}
		// a second pass finds nothing more
		if report, _, err := PurgeStClientKeyHistoryV1(tb.Context(), server.NowUtc(), StClientKeyV1PurgeCursor{}, 1000); err != nil || report.PurgedRowCount != 0 {
			tb.Fatalf("second purge pass: %+v %v", report, err)
		}
	})
}

// Pure: the purge's floor is the guard's.
func TestStClientKeyV1PurgeFloorIsTheGuards(t *testing.T) {
	if StClientKeyHistoryV1PurgeFloor != 22*24*time.Hour || !strings.Contains(server.ClientKeyRegistrationV2HistoryGuardBodySql(), "interval '22 days'") {
		t.Fatal("the purge's floor and the history guard's differ")
	}
}
