package model

import (
	"context"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// Real producers for the audit stats feed (see ComputeStats in audit_model.go).
//
// Historically the only writer of audit_provider_event and audit_contract_event
// was the sample generator (`controller.AddSampleEventsForTesting`, hardcoded
// "Palo Alto"), so the provider/city/region/country and transfer series served
// by /stats/last-90 were fake. The functions here emit events from the real
// state tables:
//
//   - SweepProviderAuditEvents: periodic state diff. A provider is online when
//     it is an active top-level client with a ProvideModePublic provide key and
//     a connected connection owned by a live handler: a fresh heartbeat, or a
//     stale handler judged live (network_client_handler_liveness.go), so a
//     failing heartbeat path is not every provider going offline. The sweep diffs that
//     live set against
//     audit_provider_state (the last emitted state per device) and appends
//     online/offline transition events with the client's real geo
//     (network_client_location -> location names). Because it diffs observed
//     state rather than hooking call sites, no provider path (clean
//     disconnect, handler crash sweep, provide toggle, proxy clients) can
//     skip it; resolution is the sweep cadence, which is far finer than the
//     daily resolution of the stats aggregation.
//
//   - BackfillProviderAuditEvents: one-shot reconstruction of recent history
//     from client_reliability blocks (per-minute rows with
//     provide_enabled_count recorded only while a client was connected AND
//     provide-public). Only top-level client rows are reconstructed; derivative
//     clients carry provide keys for return traffic but are not provider
//     devices. Reach is bounded by that table's retention
//     (ClientReliabilityRetention, 10 days).
//
//   - RollupTransferAuditEvents: one aggregate audit_contract_event per UTC
//     day, summing the bytes each closed contract counts
//     (contract_counted_byte_count.go, as the provider stats do). Reach going
//     backward is bounded by contract retention (CompletedContractExpiration
//     after payout, StragglerContractExpiration otherwise).
//
// Every emitted event carries a provenance marker in event_details so fake
// (NULL-details) legacy sample rows are distinguishable and purgeable
// (PurgeSampleAuditEvents).
const (
	AuditEventDetailsProviderSweep    = "sweep:v1"
	AuditEventDetailsProviderBackfill = "backfill:v1"
	AuditEventDetailsTransferRollup   = "transfer-rollup:v1"
	AuditEventDetailsSample           = "sample:v1"
)

// re-emit an online event for a continuously-online provider at least this
// often, so its latest event never ages out of the audit retention window
// (AuditProviderEventExpiration) while it is still online. ComputeStats carries
// pre-window state in via the "older than lookback" union, which only works
// while the provider's latest event is still in the table.
const auditProviderReassertInterval = 30 * 24 * time.Hour

// How long a provider's offline state row is kept (SweepProviderAuditEvents).
const AuditProviderOfflineStateExpiration = 24 * time.Hour

// providerAuditEvent is one pending audit_provider_event row.
type providerAuditEvent struct {
	eventTime   time.Time
	networkId   server.Id
	deviceId    server.Id
	eventType   AuditEventType
	details     string
	countryName string
	regionName  string
	cityName    string
}

func insertProviderAuditEventsInTx(
	ctx context.Context,
	tx server.PgTx,
	events []providerAuditEvent,
) {
	// event ids are time-ordered (monotonic within a process), and the stats
	// aggregation picks the per-day latest event via MAX(event_id). Assign ids
	// in event-time order so id order matches event-time order.
	sort.SliceStable(events, func(i int, j int) bool {
		return events[i].eventTime.Before(events[j].eventTime)
	})
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		for _, event := range events {
			batch.Queue(
				`
				INSERT INTO audit_provider_event (
					event_id,
					event_time,
					network_id,
					device_id,
					event_type,
					event_details,
					country_name,
					region_name,
					city_name
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				`,
				server.NewId(),
				event.eventTime,
				event.networkId,
				event.deviceId,
				event.eventType,
				event.details,
				event.countryName,
				event.regionName,
				event.cityName,
			)
		}
	})
}

type providerAuditState struct {
	networkId   server.Id
	online      bool
	superspeed  bool
	countryName string
	regionName  string
	cityName    string
	eventTime   time.Time
}

// SweepProviderAuditEvents appends real provider online/offline transitions to
// the audit_provider_event feed. See the package comment above for the online
// definition. Emission is transitions-only (plus a low-frequency online
// re-assert), so a provider that stays online across days emits nothing and
// stays counted by the day-carrying aggregation in ComputeStats.
//
// Superspeed: there is no wired real superspeed signal, so every online event
// is provider_online_not_superspeed. (The superspeed series was removed from
// the public payload; the event-type distinction remains only as table
// vocabulary, and the aggregation counts both online variants the same.)
//
// Geo: the located connected connection's network_client_location resolved to
// location names. A provider whose location lookup has not landed yet gets
// empty names (the aggregation does not count empty names as places); the
// sweep upgrades it to a located online event once the geo appears, and never
// overwrites known geo with empty geo.
//
// The first run on an empty state table emits an online event for every
// currently-providing client — that IS the day-one snapshot seed; no separate
// seed mechanism exists. Runs are idempotent: a run with no state change
// emits nothing.
func SweepProviderAuditEvents(ctx context.Context) (onlineCount int, offlineCount int) {
	// judged before the transaction: the judgement reads Redis
	liveStaleHandlerIds := readLiveStaleNetworkClientHandlerIds(ctx)
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx retries
		onlineCount = 0
		offlineCount = 0

		now := server.NowUtc()
		minHandlerHeartbeatTime := now.Add(-2 * NetworkClientHandlerHeartbeatTimeout)

		// the live provider set, one row per client, preferring a located
		// connection and then the newest connection
		type currentProvider struct {
			networkId   server.Id
			countryName string
			regionName  string
			cityName    string
		}
		current := map[server.Id]*currentProvider{}

		result, err := tx.Query(
			ctx,
			`
			SELECT DISTINCT ON (network_client.client_id)
				network_client.client_id,
				network_client.network_id,
				COALESCE(country_location.location_name, '') AS country_name,
				COALESCE(region_location.location_name, '') AS region_name,
				COALESCE(city_location.location_name, '') AS city_name
			FROM provide_key
			INNER JOIN network_client ON
				network_client.client_id = provide_key.client_id
			INNER JOIN network_client_connection ON
				network_client_connection.client_id = provide_key.client_id AND
				network_client_connection.connected
			INNER JOIN network_client_handler ON
				network_client_handler.handler_id = network_client_connection.handler_id AND
				(network_client_handler.heartbeat_time >= @minHandlerHeartbeatTime OR
					network_client_handler.handler_id = ANY(@liveStaleHandlerIds::uuid[]))
			LEFT JOIN network_client_location ON
				network_client_location.connection_id = network_client_connection.connection_id
			LEFT JOIN location city_location ON
				city_location.location_id = network_client_location.city_location_id
			LEFT JOIN location region_location ON
				region_location.location_id = network_client_location.region_location_id
			LEFT JOIN location country_location ON
				country_location.location_id = network_client_location.country_location_id
			WHERE
				network_client.active = true AND
				network_client.source_client_id IS NULL AND
				provide_key.provide_mode = @provideModePublic
			ORDER BY
				network_client.client_id,
				network_client_location.country_location_id ASC NULLS LAST,
				network_client_connection.connect_time DESC
			`,
			server.PgNamedArgs{
				"minHandlerHeartbeatTime": minHandlerHeartbeatTime,
				"liveStaleHandlerIds":     liveStaleHandlerIds,
				"provideModePublic":       ProvideModePublic,
			},
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				p := &currentProvider{}
				server.Raise(result.Scan(
					&clientId,
					&p.networkId,
					&p.countryName,
					&p.regionName,
					&p.cityName,
				))
				current[clientId] = p
			}
		})

		// the last emitted state per device
		states := map[server.Id]*providerAuditState{}
		result, err = tx.Query(
			ctx,
			`
			SELECT
				device_id,
				network_id,
				online,
				superspeed,
				country_name,
				region_name,
				city_name,
				event_time
			FROM audit_provider_state
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var deviceId server.Id
				s := &providerAuditState{}
				server.Raise(result.Scan(
					&deviceId,
					&s.networkId,
					&s.online,
					&s.superspeed,
					&s.countryName,
					&s.regionName,
					&s.cityName,
					&s.eventTime,
				))
				states[deviceId] = s
			}
		})

		events := []providerAuditEvent{}
		stateUpserts := map[server.Id]*providerAuditState{}

		for clientId, p := range current {
			state, hasState := states[clientId]

			countryName := p.countryName
			regionName := p.regionName
			cityName := p.cityName
			if countryName == "" && hasState && state.countryName != "" {
				// keep the last known real geo instead of erasing it with an
				// unlocated connection
				countryName = state.countryName
				regionName = state.regionName
				cityName = state.cityName
			}

			emit := false
			switch {
			case !hasState || !state.online:
				// offline (or never seen) -> online
				emit = true
			case state.countryName != countryName ||
				state.regionName != regionName ||
				state.cityName != cityName:
				// geo change: re-emit online with the new geo, which replaces
				// the provider's state in the aggregation
				emit = true
			case auditProviderReassertInterval <= now.Sub(state.eventTime):
				// keep a continuously-online provider's latest event inside
				// the audit retention window
				emit = true
			}
			if emit {
				events = append(events, providerAuditEvent{
					eventTime:   now,
					networkId:   p.networkId,
					deviceId:    clientId,
					eventType:   AuditEventTypeProviderOnlineNotSuperspeed,
					details:     AuditEventDetailsProviderSweep,
					countryName: countryName,
					regionName:  regionName,
					cityName:    cityName,
				})
				stateUpserts[clientId] = &providerAuditState{
					networkId:   p.networkId,
					online:      true,
					superspeed:  false,
					countryName: countryName,
					regionName:  regionName,
					cityName:    cityName,
					eventTime:   now,
				}
				onlineCount += 1
			}
		}

		for deviceId, state := range states {
			if _, stillOnline := current[deviceId]; state.online && !stillOnline {
				events = append(events, providerAuditEvent{
					eventTime:   now,
					networkId:   state.networkId,
					deviceId:    deviceId,
					eventType:   AuditEventTypeProviderOffline,
					details:     AuditEventDetailsProviderSweep,
					countryName: state.countryName,
					regionName:  state.regionName,
					cityName:    state.cityName,
				})
				stateUpserts[deviceId] = &providerAuditState{
					networkId:   state.networkId,
					online:      false,
					superspeed:  false,
					countryName: state.countryName,
					regionName:  state.regionName,
					cityName:    state.cityName,
					eventTime:   now,
				}
				offlineCount += 1
			}
		}

		insertProviderAuditEventsInTx(ctx, tx, events)
		upsertProviderAuditStatesInTx(ctx, tx, stateUpserts, true)

		// housekeeping: drop offline state rows after a day. The state is the
		// latest per device, which the sweep alone reads: an online row is
		// what a removal and the reassert need, and an offline row only keeps
		// the place a provider that comes back is shown at until its
		// connection is located (owner, 2026-12-10: the audit rows are cut to
		// what the device lifecycle needs)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM audit_provider_state
			WHERE online = false AND event_time < $1
			`,
			now.Add(-AuditProviderOfflineStateExpiration),
		))
	})
	return
}

// Offline and absent state produce the same added transition. Only prior
// online state is needed for removals and periodic online reassertion.
const auditDeviceSweepStatesSql = `
	SELECT device_id, network_id, online, event_time
	FROM audit_device_state
	WHERE online
`

// SweepDeviceAuditEvents is the devices analog of SweepProviderAuditEvents:
// it appends device_added / device_removed transitions to audit_device_event
// for every top-level client with a connected connection — not just
// providers. The public devices series measures reach (pure consumers
// included), with connected-per-day semantics: a device counts on day D iff it
// had at least one connection that day (see computeStatsDevice's
// touched-union). A device with many simultaneous connections is one device;
// it goes removed only when its LAST connection is gone.
//
// A derived client (source_client_id set: a hosted proxy's window client, an
// app's per-stream window) is not a device (owner, 2026-11-16): its top-level
// client is. The device and client limits count the same top-level clients.
// A derived client still online in audit_device_state from before goes
// removed at the next sweep, like any device whose last connection is gone.
//
// Route note: this rides the audit tables because network_client_connection
// rows are deleted as their connections close (DisconnectNetworkClient), so
// the 90-day lookback can never be computed from connection windows directly.
// The daily counts are kept in audit_device_day, and the raw events only as
// long as the rollup needs them (AuditDeviceEventRetention once partitioned).
//
// Resolution is the sweep cadence: a session that starts and ends entirely
// between two sweeps (< ~15 min) is missed. Like the provider sweep, the
// first run seeds the current snapshot, online is re-asserted every
// auditProviderReassertInterval so a long-lived device never ages out of
// retention, and a no-change run emits nothing.
func SweepDeviceAuditEvents(ctx context.Context) (addedCount int, removedCount int) {
	return sweepDeviceAuditEventsAt(ctx, server.NowUtc)
}

// The sweep with its clock, read once per attempt; tests sweep at fixed times.
func sweepDeviceAuditEventsAt(ctx context.Context, clock func() time.Time) (addedCount int, removedCount int) {
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx retries
		addedCount = 0
		removedCount = 0

		now := clock()

		current := map[server.Id]server.Id{}
		result, err := tx.Query(
			ctx,
			`
			SELECT DISTINCT ON (network_client_connection.client_id)
				network_client_connection.client_id,
				network_client.network_id
			FROM network_client_connection
			INNER JOIN network_client ON
				network_client.client_id = network_client_connection.client_id
			WHERE network_client_connection.connected AND
				network_client.source_client_id IS NULL
			ORDER BY network_client_connection.client_id
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var networkId server.Id
				server.Raise(result.Scan(&clientId, &networkId))
				current[clientId] = networkId
			}
		})

		type deviceAuditState struct {
			networkId server.Id
			online    bool
			eventTime time.Time
		}
		// Offline state acts like absent state for a current device, and only
		// online state can emit a removal. Leave offline history in PostgreSQL.
		states := map[server.Id]*deviceAuditState{}
		result, err = tx.Query(
			ctx,
			auditDeviceSweepStatesSql,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var deviceId server.Id
				s := &deviceAuditState{}
				server.Raise(result.Scan(&deviceId, &s.networkId, &s.online, &s.eventTime))
				states[deviceId] = s
			}
		})

		type deviceAuditEvent struct {
			networkId server.Id
			deviceId  server.Id
			eventType AuditEventType
		}
		events := []deviceAuditEvent{}
		// the devices added that were not online at the read: the device day
		// rollup counts each the first time it is touched in a day
		firstAddIds := []server.Id{}

		for deviceId, networkId := range current {
			state, hasState := states[deviceId]
			if !hasState || !state.online ||
				auditProviderReassertInterval <= now.Sub(state.eventTime) {
				events = append(events, deviceAuditEvent{
					networkId: networkId,
					deviceId:  deviceId,
					eventType: AuditEventTypeDeviceAdded,
				})
				addedCount += 1
				if !hasState || !state.online {
					firstAddIds = append(firstAddIds, deviceId)
				}
			}
		}
		for deviceId, state := range states {
			if _, stillOnline := current[deviceId]; state.online && !stillOnline {
				events = append(events, deviceAuditEvent{
					networkId: state.networkId,
					deviceId:  deviceId,
					eventType: AuditEventTypeDeviceRemoved,
				})
				removedCount += 1
			}
		}

		// before the events and state below: the rollup reads the state as the
		// sweep found it
		updateAuditDeviceDayInTx(ctx, tx, now, len(states), firstAddIds)

		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for _, event := range events {
				online := event.eventType == AuditEventTypeDeviceAdded
				batch.Queue(
					`
					INSERT INTO audit_device_event (
						event_id,
						event_time,
						network_id,
						device_id,
						event_type,
						event_details
					)
					VALUES ($1, $2, $3, $4, $5, $6)
					`,
					server.NewId(),
					now,
					event.networkId,
					event.deviceId,
					event.eventType,
					AuditEventDetailsProviderSweep,
				)
				batch.Queue(
					`
					INSERT INTO audit_device_state (
						device_id,
						network_id,
						online,
						event_time
					)
					VALUES ($1, $2, $3, $4)
					ON CONFLICT (device_id) DO UPDATE
					SET
						network_id = EXCLUDED.network_id,
						online = EXCLUDED.online,
						event_time = EXCLUDED.event_time
					`,
					event.deviceId,
					event.networkId,
					online,
					now,
				)
			}
		})

		// housekeeping, as in the provider sweep
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM audit_device_state
			WHERE online = false AND event_time < $1
			`,
			now.Add(-AuditEventExpiration),
		))
	})
	return
}

// BackfillDeviceAuditEvents reconstructs recent device-day history from
// client_reliability blocks. Under the connected-per-day semantics a single
// added+removed PAIR inside a day marks the device as connected that day
// without carrying state forward, so the reconstruction is one pair per
// device-day (added at the day's first recorded block, removed at its last) —
// no run/trailing logic needed.
//
// Honesty: client_reliability rows are recorded only for clients that were
// providing or had a provide change (the announce path skips pure consumers),
// so BACKFILLED device history covers roughly the provider population; pure
// consumers and proxy child clients enter the devices series from live sweep
// deployment forward. This is the only recorded per-day evidence —
// network_client_connection retains disconnected rows for just 8 hours, and
// network_client.auth_time is a single last-seen marker, not history. The
// devices backfill reach therefore matches the providers backfill
// (ClientReliabilityRetention) but its coverage within those days is narrower.
//
// Idempotent by replacement of "backfill:v1"-marked rows in the window, which
// is clamped exactly like the provider backfill (whole UTC days strictly
// before live sweep emission and before today).
func BackfillDeviceAuditEvents(
	ctx context.Context,
	startTime time.Time,
	endTime time.Time,
) (eventCount int) {
	blockMs := int64(ReliabilityBlockDuration / time.Millisecond)

	server.Tx(ctx, func(tx server.PgTx) {
		// an operator backfill over the retained window outlasts the
		// application role's 15-minute transaction bound
		server.SetTransactionTimeoutInTx(ctx, tx, 0)
		eventCount = 0

		// partitioned, the table keeps 7 days, and the device day rollup has
		// counted the days the backfill would rewrite
		if auditDeviceEventPartitionedInConn(ctx, tx) {
			panic(errors.New("audit_device_event is partitioned: its days are counted by the device day rollup and kept 7 days, so a backfill would neither land nor count"))
		}

		endDay := startOfUtcDay(server.NowUtc())
		result, err := tx.Query(
			ctx,
			`
			SELECT MIN(event_time)
			FROM audit_device_event
			WHERE event_details = $1
			`,
			AuditEventDetailsProviderSweep,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var firstSweepTime *time.Time
				server.Raise(result.Scan(&firstSweepTime))
				if firstSweepTime != nil {
					sweepDay := startOfUtcDay(*firstSweepTime)
					if sweepDay.Before(endDay) {
						endDay = sweepDay
					}
				}
			}
		})
		effectiveEnd := endDay
		if endTime.Before(effectiveEnd) {
			effectiveEnd = startOfUtcDay(endTime)
		}
		if !startTime.Before(effectiveEnd) {
			return
		}

		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM audit_device_event
			WHERE
				event_details = $1 AND
				$2 <= event_time AND event_time < $3
			`,
			AuditEventDetailsProviderBackfill,
			startTime,
			effectiveEnd,
		))

		// any client_reliability row is connection evidence for that minute
		// block (the announce sync that wrote it required a connection),
		// regardless of the provide counters
		type deviceDay struct {
			clientId  server.Id
			networkId server.Id
			firstMs   int64
			lastMs    int64
		}
		deviceDays := []deviceDay{}
		result, err = tx.Query(
			ctx,
			`
			SELECT
				client_reliability.client_id,
				client_reliability.network_id,
				MIN(block_number) * @blockMs AS first_ms,
				MAX(block_number) * @blockMs + @blockMs AS last_ms
			FROM client_reliability
			WHERE
				@startBlock <= block_number AND
				block_number < @endBlock
			GROUP BY
				client_id,
				network_id,
				to_char(
					to_timestamp(block_number * @blockSeconds) AT TIME ZONE 'UTC',
					'YYYY-MM-DD'
				)
			`,
			server.PgNamedArgs{
				"blockSeconds": blockMs / 1000,
				"blockMs":      blockMs,
				"startBlock":   startTime.UTC().UnixMilli() / blockMs,
				"endBlock":     effectiveEnd.UTC().UnixMilli() / blockMs,
			},
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				d := deviceDay{}
				server.Raise(result.Scan(&d.clientId, &d.networkId, &d.firstMs, &d.lastMs))
				deviceDays = append(deviceDays, d)
			}
		})

		// sort by event time so the monotonic ids order like the times
		sort.Slice(deviceDays, func(i int, j int) bool {
			return deviceDays[i].firstMs < deviceDays[j].firstMs
		})
		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for _, d := range deviceDays {
				// added at the first recorded minute, removed after the last:
				// a same-day pair touches the day without carrying state
				batch.Queue(
					`
					INSERT INTO audit_device_event (
						event_id, event_time, network_id, device_id, event_type, event_details
					)
					VALUES ($1, $2, $3, $4, $5, $6)
					`,
					server.NewId(),
					time.UnixMilli(d.firstMs).UTC(),
					d.networkId,
					d.clientId,
					AuditEventTypeDeviceAdded,
					AuditEventDetailsProviderBackfill,
				)
				batch.Queue(
					`
					INSERT INTO audit_device_event (
						event_id, event_time, network_id, device_id, event_type, event_details
					)
					VALUES ($1, $2, $3, $4, $5, $6)
					`,
					server.NewId(),
					time.UnixMilli(d.lastMs).UTC(),
					d.networkId,
					d.clientId,
					AuditEventTypeDeviceRemoved,
					AuditEventDetailsProviderBackfill,
				)
			}
		})
		eventCount = 2 * len(deviceDays)
	}, server.TxLockTimeout(auditBackfillLockTimeout))
	return
}

// An operator backfill is one transaction over the retained window, so a
// single row wait past the main pool's 2 s bound would discard the whole run.
// One operator runs it at a time.
const auditBackfillLockTimeout = 30 * time.Second

// upsertProviderAuditStatesInTx writes emitted state. overwrite=false is the
// backfill path: it must never clobber fresher live sweep state
// (ON CONFLICT DO NOTHING).
func upsertProviderAuditStatesInTx(
	ctx context.Context,
	tx server.PgTx,
	states map[server.Id]*providerAuditState,
	overwrite bool,
) {
	conflict := `ON CONFLICT (device_id) DO NOTHING`
	if overwrite {
		conflict = `
		ON CONFLICT (device_id) DO UPDATE
		SET
			network_id = EXCLUDED.network_id,
			online = EXCLUDED.online,
			superspeed = EXCLUDED.superspeed,
			country_name = EXCLUDED.country_name,
			region_name = EXCLUDED.region_name,
			city_name = EXCLUDED.city_name,
			event_time = EXCLUDED.event_time
		`
	}
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		for deviceId, state := range states {
			batch.Queue(
				`
				INSERT INTO audit_provider_state (
					device_id,
					network_id,
					online,
					superspeed,
					country_name,
					region_name,
					city_name,
					event_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				`+conflict,
				deviceId,
				state.networkId,
				state.online,
				state.superspeed,
				state.countryName,
				state.regionName,
				state.cityName,
				state.eventTime,
			)
		}
	})
}

// BackfillProviderAuditEvents reconstructs recent provider online/offline
// history from client_reliability blocks and appends it to
// audit_provider_event with the "backfill:v1" provenance marker.
//
// This is a labeled snapshot reconstruction, NOT recorded history — history
// that was never recorded cannot be recovered. Stated approximations:
//
//   - reach: client_reliability retention is ClientReliabilityRetention (10
//     days), so nothing older is reconstructable, whatever the requested
//     start.
//   - geo: a client's CURRENT location (network_client_location_reliability)
//     is applied to its whole reconstructed history; a client that moved is
//     misattributed for the days before the move, and a client with no
//     current location row gets empty geo.
//   - granularity: one online event per provider-day (at the first providing
//     minute of the day) and one offline event when a run of consecutive
//     providing days ends. Intra-day flaps are not reconstructed; the stats
//     aggregation is daily so nothing is lost.
//   - the window is clamped to whole UTC days strictly before live sweep
//     emission (and before today), so backfilled rows never share a stats day
//     with live rows. A client still providing on the last backfilled day gets
//     no trailing offline; instead its state row is seeded (without
//     overwriting live state) so the next sweep records a real offline if it
//     is gone.
//
// Idempotent by replacement: rerunning first deletes prior backfill-marked
// events in the window.
func BackfillProviderAuditEvents(
	ctx context.Context,
	startTime time.Time,
	endTime time.Time,
) (eventCount int) {
	blockMs := int64(ReliabilityBlockDuration / time.Millisecond)

	server.Tx(ctx, func(tx server.PgTx) {
		// an operator backfill over the retained window outlasts the
		// application role's 15-minute transaction bound
		server.SetTransactionTimeoutInTx(ctx, tx, 0)
		eventCount = 0

		// clamp the end to the start of the first day with live sweep events,
		// and to the start of today, so backfill days and live days never mix
		endDay := startOfUtcDay(server.NowUtc())
		result, err := tx.Query(
			ctx,
			`
			SELECT MIN(event_time)
			FROM audit_provider_event
			WHERE event_details = $1
			`,
			AuditEventDetailsProviderSweep,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var firstSweepTime *time.Time
				server.Raise(result.Scan(&firstSweepTime))
				if firstSweepTime != nil {
					sweepDay := startOfUtcDay(*firstSweepTime)
					if sweepDay.Before(endDay) {
						endDay = sweepDay
					}
				}
			}
		})
		effectiveEnd := endDay
		if endTime.Before(effectiveEnd) {
			effectiveEnd = startOfUtcDay(endTime)
		}
		if !startTime.Before(effectiveEnd) {
			return
		}
		lastDay := effectiveEnd.Add(-24 * time.Hour).Format("2006-01-02")

		// idempotence: replace prior backfill output in the window
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM audit_provider_event
			WHERE
				event_details = $1 AND
				$2 <= event_time AND event_time < $3
			`,
			AuditEventDetailsProviderBackfill,
			startTime,
			effectiveEnd,
		))

		// current geo per client (approximation applied to the whole window)
		type clientGeo struct {
			countryName string
			regionName  string
			cityName    string
		}
		geo := map[server.Id]*clientGeo{}
		result, err = tx.Query(
			ctx,
			`
			SELECT
				network_client_location_reliability.client_id,
				COALESCE(country_location.location_name, '') AS country_name,
				COALESCE(region_location.location_name, '') AS region_name,
				COALESCE(city_location.location_name, '') AS city_name
			FROM network_client_location_reliability
			LEFT JOIN location city_location ON
				city_location.location_id = network_client_location_reliability.city_location_id
			LEFT JOIN location region_location ON
				region_location.location_id = network_client_location_reliability.region_location_id
			LEFT JOIN location country_location ON
				country_location.location_id = network_client_location_reliability.country_location_id
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				g := &clientGeo{}
				server.Raise(result.Scan(
					&clientId,
					&g.countryName,
					&g.regionName,
					&g.cityName,
				))
				geo[clientId] = g
			}
		})

		// per client-day providing envelope from the reliability blocks.
		// provide_enabled_count is recorded only while connected AND
		// provide-public, so 1 <= provide_enabled_count is exactly
		// "provider online during this minute block".
		type providerDay struct {
			clientId  server.Id
			networkId server.Id
			day       string
			firstMs   int64
			lastMs    int64
		}
		providerDays := []providerDay{}
		result, err = tx.Query(
			ctx,
			`
			SELECT
				client_reliability.client_id,
				client_reliability.network_id,
				to_char(
					to_timestamp(block_number * @blockSeconds) AT TIME ZONE 'UTC',
					'YYYY-MM-DD'
				) AS day,
				MIN(block_number) * @blockMs AS first_ms,
				MAX(block_number) * @blockMs + @blockMs AS last_ms
			FROM client_reliability
			INNER JOIN network_client ON
				network_client.client_id = client_reliability.client_id
			WHERE
				network_client.source_client_id IS NULL AND
				1 <= client_reliability.provide_enabled_count AND
				@startBlock <= client_reliability.block_number AND
				client_reliability.block_number < @endBlock
			GROUP BY client_reliability.client_id, client_reliability.network_id, day
			ORDER BY client_reliability.client_id, day ASC
			`,
			server.PgNamedArgs{
				"blockSeconds": blockMs / 1000,
				"blockMs":      blockMs,
				"startBlock":   startTime.UTC().UnixMilli() / blockMs,
				"endBlock":     effectiveEnd.UTC().UnixMilli() / blockMs,
			},
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				d := providerDay{}
				server.Raise(result.Scan(
					&d.clientId,
					&d.networkId,
					&d.day,
					&d.firstMs,
					&d.lastMs,
				))
				providerDays = append(providerDays, d)
			}
		})

		events := []providerAuditEvent{}
		stateSeeds := map[server.Id]*providerAuditState{}

		flushOffline := func(d providerDay, g clientGeo) {
			if d.day == lastDay {
				// still providing at the window cap: no fabricated trailing
				// offline. Seed the sweep state (never overwriting live
				// state) so the next sweep emits a real offline if the
				// client is gone.
				stateSeeds[d.clientId] = &providerAuditState{
					networkId:   d.networkId,
					online:      true,
					superspeed:  false,
					countryName: g.countryName,
					regionName:  g.regionName,
					cityName:    g.cityName,
					eventTime:   time.UnixMilli(d.firstMs).UTC(),
				}
				return
			}
			events = append(events, providerAuditEvent{
				eventTime:   time.UnixMilli(d.lastMs).UTC(),
				networkId:   d.networkId,
				deviceId:    d.clientId,
				eventType:   AuditEventTypeProviderOffline,
				details:     AuditEventDetailsProviderBackfill,
				countryName: g.countryName,
				regionName:  g.regionName,
				cityName:    g.cityName,
			})
		}

		// rows are ordered (client_id, day). Emit one online per provider-day
		// and close each run of consecutive days with an offline.
		var prev *providerDay
		prevGeo := clientGeo{}
		for i := range providerDays {
			d := providerDays[i]
			g := clientGeo{}
			if knownGeo, ok := geo[d.clientId]; ok {
				g = *knownGeo
			}

			if prev != nil &&
				(prev.clientId != d.clientId || nextDay(prev.day) != d.day) {
				flushOffline(*prev, prevGeo)
			}

			events = append(events, providerAuditEvent{
				eventTime:   time.UnixMilli(d.firstMs).UTC(),
				networkId:   d.networkId,
				deviceId:    d.clientId,
				eventType:   AuditEventTypeProviderOnlineNotSuperspeed,
				details:     AuditEventDetailsProviderBackfill,
				countryName: g.countryName,
				regionName:  g.regionName,
				cityName:    g.cityName,
			})

			prev = &providerDays[i]
			prevGeo = g
		}
		if prev != nil {
			flushOffline(*prev, prevGeo)
		}

		insertProviderAuditEventsInTx(ctx, tx, events)
		upsertProviderAuditStatesInTx(ctx, tx, stateSeeds, false)
		eventCount = len(events)
	}, server.TxLockTimeout(auditBackfillLockTimeout))
	return
}

func startOfUtcDay(t time.Time) time.Time {
	year, month, day := t.UTC().Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// RollupTransferAuditEvents writes one aggregate audit_contract_event per
// complete UTC day in [minTime, maxTime), summing the bytes each closed
// contract counts (contract_counted_byte_count.go), as the provider stats do.
// The single daily row satisfies the stats aggregation (it SUMs per day) without
// mirroring the very high volume per-contract close feed into the audit table.
//
// The party/network/device ids on a rollup row are zero ids — it is an
// aggregate, marked "transfer-rollup:v1" in event_details, not a per-contract
// record. transfer_packets is 0: no real packet count is recorded anywhere,
// and this feed does not fabricate one (the packets series reads zero).
//
// Idempotent by replacement per day. Days on/after today are skipped (still
// accumulating); rerun a recent day to pick up late closes. Days before
// TransferAuditRollupFirstDay keep their rows. Each day is read in bounded
// chunks and runs to completion here; the task checkpoints a day across runs
// with AdvanceTransferAuditRollupDay instead.
func RollupTransferAuditEvents(
	ctx context.Context,
	minTime time.Time,
	maxTime time.Time,
) (dayCount int) {
	dayCount = 0
	now := server.NowUtc()
	today := startOfUtcDay(now)
	end := startOfUtcDay(maxTime)
	if today.Before(end) {
		end = today
	}
	start := startOfUtcDay(minTime)
	if firstDay := TransferAuditRollupFirstDay(now); start.Before(firstDay) {
		glog.Infof("[audit]transfer rollup keeps the rows of the days before %s: the contract horizon reaper can reach their contracts\n", firstDay.Format(time.DateOnly))
		start = firstDay
	}
	for dayStart := start; dayStart.Before(end); dayStart = dayStart.Add(24 * time.Hour) {
		AdvanceTransferAuditRollupDay(ctx, NewTransferAuditRollupDay(dayStart), math.MaxInt)
		dayCount += 1
	}
	return
}

// A day a rollup writes stays this far inside the contract horizon reaper's
// floor: one day's read can take most of a day at Main's churn, plus a backup
// deferral, and the reaper's horizon advances meanwhile.
const transferAuditRollupReaperMargin = 2 * 24 * time.Hour

// The first UTC day a transfer rollup may write at now. The contract horizon
// reaper can delete the contracts minted and closed before now -
// ContractHorizonFloor, whatever its control says now, so a day before that,
// rolled again, would replace the row written while all of its contracts
// were present with a sum of what the reaper left. The periodic rollup reads
// the last three days and a CLI backfill the last 21 by default, so only an
// explicit start older than this is held back.
func TransferAuditRollupFirstDay(now time.Time) time.Time {
	return transferAuditRollupFirstDayAt(now, ContractHorizonFloor)
}

// The first UTC day whose contracts a reaper that deletes at horizon leaves
// whole at now, with the margin of a day's read. Pure.
func transferAuditRollupFirstDayAt(now time.Time, horizon time.Duration) time.Time {
	reach := now.UTC().Add(-horizon + transferAuditRollupReaperMargin)
	day := startOfUtcDay(reach)
	if day.Before(reach) {
		day = day.Add(24 * time.Hour)
	}
	return day
}

// The first UTC day a rollup chain that stopped at minTime writes at now. A day
// TransferAuditRollupFirstDay holds back keeps the row it has, but one that was
// never written has none to lose: the chain writes it late while the horizon
// the reaper runs at leaves its contracts whole. So a chain that fails for days
// loses no day until the reaper is about to reach it. An unreadable control
// leaves the floor.
//
// The horizon is the control's of now, which says nothing of a shorter one the
// reaper ran at before. transferAuditRollupReaperMargin covers a control that was
// lengthened by up to that margin; for a longer step see
// SetContractHorizonControl.
func TransferAuditRollupResumeDay(ctx context.Context, minTime time.Time, now time.Time) time.Time {
	firstDay := TransferAuditRollupFirstDay(now)
	day := startOfUtcDay(minTime)
	if !day.Before(firstDay) {
		return firstDay
	}
	control, err := GetContractHorizonControl(ctx, DefaultContractHorizonSettings())
	if err != nil {
		glog.Infof("[audit]transfer rollup resumes at the reaper's floor: its control is unreadable: %s\n", err)
		return firstDay
	}
	// the reaper has held no horizon longer than ContractHorizonSnHold, so a
	// control above it vouches for no day more
	reachedDay := transferAuditRollupFirstDayAt(now, min(control.Horizon, ContractHorizonSnHold))
	if day.Before(reachedDay) {
		day = reachedDay
	}
	for ; day.Before(firstDay); day = day.Add(24 * time.Hour) {
		if !hasTransferAuditRollupDay(ctx, day) {
			return day
		}
	}
	return firstDay
}

// Whether the UTC day at dayStart has its rollup row.
func hasTransferAuditRollupDay(ctx context.Context, dayStart time.Time) (exists bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT EXISTS (
				SELECT 1 FROM audit_contract_event
				WHERE
					event_details = $1 AND
					$2 <= event_time AND event_time < $3
			)
			`,
			AuditEventDetailsTransferRollup,
			dayStart,
			dayStart.Add(24*time.Hour),
		).Scan(&exists))
	})
	return
}

// Marks the rollup's chunk statements in pg_stat_activity.
const transferAuditRollupDayMarker = "transfer_audit_rollup_day"

// Starts the sum of the UTC day that contains dayStart. Every contract closed
// in the day counts, including closed contracts whose outcome is still NULL.
func NewTransferAuditRollupDay(dayStart time.Time) *TransferCloseByteSum {
	dayStart = startOfUtcDay(dayStart)
	return &TransferCloseByteSum{
		Start: dayStart,
		End:   dayStart.Add(24 * time.Hour),
	}
}

// Reports whether a checkpoint is the all-outcome sum of the UTC day that
// contains dayStart, so a task never resumes a sum for another window.
func IsTransferAuditRollupDay(day *TransferCloseByteSum, dayStart time.Time) bool {
	want := NewTransferAuditRollupDay(dayStart)
	return day != nil &&
		day.Start.Equal(want.Start) &&
		day.End.Equal(want.End) &&
		!day.TerminalOnly
}

// Reads up to chunkCount more chunks of the day and, once its sum is complete,
// replaces the day's rollup row in one short transaction. Reports whether the
// row was written. The chunks run outside any transaction, so neither the
// scan nor the replacement holds a snapshot across the day.
func AdvanceTransferAuditRollupDay(
	ctx context.Context,
	day *TransferCloseByteSum,
	chunkCount int,
) bool {
	if !day.advance(ctx, transferAuditRollupDayMarker, chunkCount) {
		return false
	}

	dayStart := day.Start
	dayEnd := day.End
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM audit_contract_event
			WHERE
				event_details = $1 AND
				$2 <= event_time AND event_time < $3
			`,
			AuditEventDetailsTransferRollup,
			dayStart,
			dayEnd,
		))

		zeroId := server.Id{}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO audit_contract_event (
				event_id,
				event_time,
				contract_id,
				client_network_id,
				client_device_id,
				provider_network_id,
				provider_device_id,
				extender_network_id,
				extender_id,
				event_type,
				event_details,
				transfer_byte_count,
				transfer_packets
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			`,
			server.NewId(),
			// noon keeps the row unambiguously inside the day for the
			// per-day stats grouping
			dayStart.Add(12*time.Hour),
			zeroId,
			zeroId,
			zeroId,
			zeroId,
			zeroId,
			nil,
			nil,
			AuditEventTypeContractClosedSuccess,
			AuditEventDetailsTransferRollup,
			day.ByteCount,
			0,
		))
	})
	return true
}

// PurgeSampleAuditEvents deletes fake sample-generator rows from the provider
// and contract audit feeds. Two fake populations exist: legacy rows written
// before provenance markers (the sample generator was historically the ONLY
// writer of these two tables, and it wrote NULL event_details — in production
// that NULL population is exactly the fake "Palo Alto" data), and newer
// guarded sample rows marked "sample:v1". Every real producer writes a
// different marker and is untouched. Operator-invoked
// (`bringyourctl stats purge-samples`), batched.
func PurgeSampleAuditEvents(ctx context.Context) (providerCount int64, contractCount int64) {
	limit := 50000
	purge := func(deleteSql string) (total int64) {
		for {
			var removedCount int64
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(ctx, deleteSql, limit, AuditEventDetailsSample))
				removedCount = tag.RowsAffected()
			})
			total += removedCount
			if removedCount < int64(limit) {
				return
			}
		}
	}
	providerCount = purge(`
		DELETE FROM audit_provider_event
		USING (
		    SELECT event_id FROM audit_provider_event
		    WHERE event_details IS NULL OR event_details = $2
		    LIMIT $1
		) t
		WHERE audit_provider_event.event_id = t.event_id
	`)
	contractCount = purge(`
		DELETE FROM audit_contract_event
		USING (
		    SELECT event_id FROM audit_contract_event
		    WHERE event_details IS NULL OR event_details = $2
		    LIMIT $1
		) t
		WHERE audit_contract_event.event_id = t.event_id
	`)
	if 0 < providerCount || 0 < contractCount {
		glog.Infof(
			"[audit]purged %d sample provider events and %d sample contract events\n",
			providerCount,
			contractCount,
		)
	}
	return
}
