package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The stored times and id of a network's connect.day events, oldest first.
type connectDayStoredEvent struct {
	eventId    server.Id
	at         time.Time
	receivedAt time.Time
}

func readConnectDayStoredEvents(t testing.TB, ctx context.Context, networkId server.Id) []connectDayStoredEvent {
	t.Helper()
	events := []connectDayStoredEvent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT event_id, at, received_at FROM network_onboarding_event WHERE network_id = $1 AND name = $2 ORDER BY at`,
			networkId,
			EventConnectDay,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var event connectDayStoredEvent
				server.Raise(result.Scan(&event.eventId, &event.at, &event.receivedAt))
				events = append(events, event)
			}
		})
	})
	return events
}

// Whether an event keeps its day alone: both times at the day's start, and an
// id that leads with the day's first millisecond.
func connectDayEventKeepsTheDayAlone(event connectDayStoredEvent, day time.Time) bool {
	floor := server.ContractIdFloor(day)
	return event.at.UTC().Equal(day) && event.receivedAt.UTC().Equal(day) &&
		[6]byte(event.eventId[:6]) == [6]byte(floor[:6]) && event.eventId != floor
}

// The root case: a connection's connect.day keeps its UTC day and nothing
// finer, in at, received_at and the event id.
func TestRecordConnectDayKeepsTheDayAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		clientId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id, active) VALUES ($1, $2, true)`, clientId, networkId))
		})
		connectAt := time.Date(2026, 9, 14, 15, 4, 5, 0, time.UTC)
		waitConnectDayWrites(recordConnectDayForTest(ctx, networkId, clientId, connectAt))
		events := readConnectDayStoredEvents(t, ctx, networkId)
		connect.AssertEqual(t, 1, len(events))
		if !connectDayEventKeepsTheDayAlone(events[0], ConnectDayStart(connectAt)) {
			t.Fatalf("stored %+v, want only the day %s", events[0], ConnectDayStart(connectAt))
		}
	})
}

// The nightly coarsening rewrites the events written with a time of day,
// leaves the ones that keep only their day, and finds nothing on a rerun.
func TestCoarsenConnectDayEventsKeepsTheDayAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networkId := server.NewId()
		legacyAts := []time.Time{
			ConnectDayStart(now).Add(-3*24*time.Hour + 9*time.Hour + 17*time.Minute),
			ConnectDayStart(now).Add(-2*24*time.Hour + 23*time.Hour + 59*time.Minute),
			ConnectDayStart(now).Add(-1*24*time.Hour + time.Millisecond),
		}
		coarseDay := ConnectDayStart(now).Add(-5 * 24 * time.Hour)
		coarseId := connectDayEventId(coarseDay)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, at := range legacyAts {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_onboarding_event (event_id, network_id, name, at, received_at)
					VALUES ($1, $2, $3, $4, $5)`, server.NewId(), networkId, EventConnectDay, at, at.Add(time.Second)))
			}
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_onboarding_event (event_id, network_id, name, at, received_at)
				VALUES ($1, $2, $3, $4, $4)`, coarseId, networkId, EventConnectDay, coarseDay))
			// another event name is never touched
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_onboarding_event (event_id, network_id, name, at, received_at)
				VALUES ($1, $2, $3, $4, $4)`, server.NewId(), networkId, EventConnectFirst, legacyAts[0]))
		})

		// a chunk smaller than a day's events still finishes every day
		coarsened := CoarsenConnectDayEvents(ctx, now, 100, 1, time.Minute)
		connect.AssertEqual(t, int64(len(legacyAts)), coarsened)
		events := readConnectDayStoredEvents(t, ctx, networkId)
		connect.AssertEqual(t, 4, len(events))
		if events[0].eventId != coarseId || !events[0].at.UTC().Equal(coarseDay) {
			t.Fatalf("an event that kept its day alone was rewritten: %+v", events[0])
		}
		for i, at := range legacyAts {
			if !connectDayEventKeepsTheDayAlone(events[i+1], ConnectDayStart(at)) {
				t.Errorf("event at %s stored %+v, want only the day", at, events[i+1])
			}
		}
		connect.AssertEqual(t, int64(0), CoarsenConnectDayEvents(ctx, now, 100, 10, time.Minute))

		var firstAt time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT at FROM network_onboarding_event WHERE network_id = $1 AND name = $2`,
				networkId, EventConnectFirst).Scan(&firstAt))
		})
		if !firstAt.UTC().Equal(legacyAts[0]) {
			t.Fatalf("connect.first rewritten to %s", firstAt)
		}

		// the limit bounds a call
		otherNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, at := range legacyAts {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_onboarding_event (event_id, network_id, name, at, received_at)
					VALUES ($1, $2, $3, $4, $4)`, server.NewId(), otherNetworkId, EventConnectDay, at))
			}
		})
		connect.AssertEqual(t, int64(2), CoarsenConnectDayEvents(ctx, now, 2, 10, time.Minute))
		connect.AssertEqual(t, int64(1), CoarsenConnectDayEvents(ctx, now, 100, 10, time.Minute))
	})
}

// The activation rule counts the day a network was created: its connect.day
// keeps the day's start, which is before the network's creation time.
func TestNetworkConnectDaysCountsTheCreationDay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		createdAt := ConnectDayStart(server.NowUtc()).Add(-2*24*time.Hour + 14*time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, day := range []time.Time{ConnectDayStart(createdAt), ConnectDayStart(createdAt).Add(24 * time.Hour)} {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_onboarding_event (event_id, network_id, name, at, received_at)
					VALUES ($1, $2, $3, $4, $4)`, connectDayEventId(day), networkId, EventConnectDay, day))
			}
		})
		days, connected := NetworkConnectDays(ctx, networkId, createdAt)
		connect.AssertEqual(t, 2, days)
		connect.AssertEqual(t, true, connected)
		days, _ = NetworkConnectDays(ctx, networkId, ConnectDayStart(createdAt).Add(24*time.Hour))
		connect.AssertEqual(t, 1, days)
	})
}
