package model

// The audit rows cut to what the device lifecycle needs (owner, 2026-12-10):
// a provider's events, which name its device with the city, region and
// country of each transition, are kept for the 90-day stats window and the
// reassert interval (AuditProviderEventExpiration), the network events for
// the stats window (AuditNetworkEventExpiration), and a provider's offline
// state, the latest per device, for a day. Needs the test database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func TestAuditRetentionIsCutToTheStatsWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		count := func(sql string, args ...any) (c int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&c))
			})
			return
		}

		// provider events: kept while the 90-day stats read them, 121 days
		providerEvent := func(age time.Duration) server.Id {
			eventId := server.NewId()
			exec(
				`INSERT INTO audit_provider_event
					(event_id, event_time, network_id, device_id, event_type, country_name, region_name, city_name)
					VALUES ($1, $2, $3, $4, 'provider_online_not_superspeed', 'Japan', 'Tokyo', 'Tokyo')`,
				eventId, now.Add(-age), server.NewId(), server.NewId(),
			)
			return eventId
		}
		connect.AssertEqual(t, AuditProviderEventExpiration, 121*day)
		expiredProviderEvents := []server.Id{
			providerEvent(AuditProviderEventExpiration + time.Hour),
			// a 180-day retention kept this one
			providerEvent(130 * day),
		}
		keptProviderEvents := []server.Id{
			providerEvent(115 * day),
			providerEvent(time.Hour),
		}
		RemoveOldAuditProviderEvents(ctx, now, 50000)
		connect.AssertEqual(t, count(`SELECT COUNT(*) FROM audit_provider_event WHERE event_id = ANY($1)`, expiredProviderEvents), 0)
		connect.AssertEqual(t, count(`SELECT COUNT(*) FROM audit_provider_event WHERE event_id = ANY($1)`, keptProviderEvents), 2)

		// network events: kept for the stats window and a day, 92 days
		networkEvent := func(age time.Duration) server.Id {
			event := NewAuditNetworkEvent(AuditEventTypeNetworkCreated)
			event.NetworkId = server.NewId()
			event.EventTime = now.Add(-age)
			AddAuditNetworkEvent(ctx, event)
			return event.EventId
		}
		connect.AssertEqual(t, AuditNetworkEventExpiration, 92*day)
		expiredNetworkEvents := []server.Id{
			networkEvent(AuditNetworkEventExpiration + time.Hour),
			// a 180-day retention kept this one
			networkEvent(100 * day),
		}
		keptNetworkEvents := []server.Id{
			networkEvent(91 * day),
			networkEvent(time.Hour),
		}
		RemoveOldAuditNetworkEvents(ctx, now, 50000)
		connect.AssertEqual(t, count(`SELECT COUNT(*) FROM audit_network_event WHERE event_id = ANY($1)`, expiredNetworkEvents), 0)
		connect.AssertEqual(t, count(`SELECT COUNT(*) FROM audit_network_event WHERE event_id = ANY($1)`, keptNetworkEvents), 2)

		// a provider's offline state is kept a day
		providerState := func(online bool, age time.Duration) server.Id {
			deviceId := server.NewId()
			exec(
				`INSERT INTO audit_provider_state
					(device_id, network_id, online, superspeed, country_name, region_name, city_name, event_time)
					VALUES ($1, $2, $3, false, 'Japan', 'Tokyo', 'Tokyo', $4)`,
				deviceId, server.NewId(), online, now.Add(-age),
			)
			return deviceId
		}
		expiredState := providerState(false, 2*day)
		keptState := providerState(false, time.Hour)
		SweepProviderAuditEvents(ctx)
		connect.AssertEqual(t, count(`SELECT COUNT(*) FROM audit_provider_state WHERE device_id = $1`, expiredState), 0)
		connect.AssertEqual(t, count(`SELECT COUNT(*) FROM audit_provider_state WHERE device_id = $1`, keptState), 1)
	})
}
