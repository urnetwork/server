package model

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Removes the fixture's network as an account deletion does and returns what
// the deletion handed to its scheduler.
func removeDeletedNetworkFixture(t testing.TB, fixture *Testing_DeletedNetworkFixture) *DeletedNetwork {
	t.Helper()
	ctx := t.Context()
	var deletedNetwork *DeletedNetwork
	outcome := RemoveNetworkWithRemovals(
		ctx,
		fixture.NetworkId,
		&fixture.UserId,
		&RemoveNetworkStoreSnapshot{},
		func(tx server.PgTx, scheduledNetwork *DeletedNetwork, userAuths map[string]bool) {
			deletedNetwork = scheduledNetwork
		},
	).Outcome
	if outcome != RemoveNetworkRemoved || deletedNetwork == nil {
		t.Fatalf("the deletion = %s with deleted network %v, want removed and handed to the scheduler", outcome, deletedNetwork)
	}
	return deletedNetwork
}

// The deactivate time the database stamped on the client.
func deletedNetworkTestDeactivateTime(t testing.TB, clientId server.Id) time.Time {
	t.Helper()
	ctx := t.Context()
	var deactivateTime time.Time
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT deactivate_time FROM network_client WHERE client_id = $1`, clientId).Scan(&deactivateTime))
	})
	return deactivateTime
}

// A deleted account leaves nothing but its financial records: the deletion
// hands its network and admin user to the cleanup in its own transaction; the
// first run deletes the network's and the user's own rows at once and
// deactivates the clients; the run after the client delay deletes the
// clients, every row keyed by them and the device. Before 2026-11-16 the
// deletion removed the network, its users and their sign-ins only, and every
// row below stayed. Another network's rows are never touched.
func TestDeletedNetworkCleanupRemovesEverythingButFinancialRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		liveRowsBefore := Testing_CountDeletedNetworkFixtureRows(ctx, live)
		keptBefore := Testing_CountDeletedNetworkFixtureKeptRows(ctx, fixture)
		rowsBefore := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)
		// every kind of table holds a fixture row before the deletion
		for _, table := range []string{"network_client", "device", "account_preferences", "account_api_key", "network_referral_code", "network_referral", "network_referral_referee", "network_referral_app_day", "auth_code", "auth_code_role", "user_auth_reset", "network_client_connection", "network_client_location", "provide_key", "client_tls_certificate", "provider_egress_health", "search_provider_stats", "audit_device_state", "audit_device_event", "audit_provider_state", "lag_drift_test", "lag_drift_run", "lag_drift_network"} {
			if rowsBefore[table] == 0 {
				t.Fatalf("the fixture has no %s row", table)
			}
		}

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		connect.AssertEqual(t, deletedNetwork.NetworkId, fixture.NetworkId)
		connect.AssertEqual(t, deletedNetwork.UserIds, []server.Id{fixture.UserId})
		// the deletion itself leaves the rows as it always did
		if rows := Testing_CountDeletedNetworkFixtureRows(ctx, fixture); rows["network_client_active"] != 2 || rows["account_preferences"] != 1 {
			t.Fatalf("after the deletion alone: %v", rows)
		}

		// the first run: the network's and the user's rows go, the clients go inactive
		now := server.NowUtc()
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, now, settings)
		if result.NetworkExists || result.Complete || result.More || result.NextClientDueTime == nil {
			t.Fatalf("first run = %+v, want clients waiting for the client delay", result)
		}
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupDeactivatedClients], int64(2))
		rows := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)
		for table := range rows {
			switch table {
			case "network_client", "device":
			default:
				if slices.ContainsFunc(deletedClientHistoryTables, func(t *deletedNetworkTable) bool { return t.table == table }) ||
					slices.Contains(deletedClientTableNames(), table) ||
					slices.ContainsFunc(deletedDeviceTables, func(t *deletedNetworkTable) bool { return t.table == table }) ||
					table == "network_client_connection" || table == "network_client_latency" || table == "network_client_speed" {
					// keyed by a client or device that waits
					continue
				}
				t.Fatalf("after the first run %s still has %d rows", table, rows[table])
			}
		}
		connect.AssertEqual(t, rows["network_client"], int64(2))
		connect.AssertEqual(t, rows["network_client_active"], int64(0))
		deactivateTime := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0])
		if !result.NextClientDueTime.Equal(deactivateTime.Add(settings.ClientReapAfterDeactivate)) {
			t.Fatalf("the clients are due at %s, want %s after their deactivation at %s", result.NextClientDueTime, settings.ClientReapAfterDeactivate, deactivateTime)
		}

		// before the delay nothing more goes
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(settings.ClientReapAfterDeactivate-time.Minute), settings)
		if result.Complete || 0 < result.RowCounts["network_client"] {
			t.Fatalf("a run before the client delay = %+v", result)
		}

		// after the delay: the clients, their rows and the device
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(settings.ClientReapAfterDeactivate+time.Minute), settings)
		if !result.Complete || result.More {
			t.Fatalf("the run after the client delay = %+v, want complete", result)
		}
		connect.AssertEqual(t, result.RowCounts["network_client"], int64(2))
		connect.AssertEqual(t, result.RowCounts["device"], int64(1))
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), map[string]int64{})

		// the financial records stay, and nothing of the live network changed
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureKeptRows(ctx, fixture), keptBefore)
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, live), liveRowsBefore)

		// a rerun finds nothing
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(48*time.Hour), settings)
		if !result.Complete || 0 < len(result.RowCounts) {
			t.Fatalf("a rerun = %+v, want complete with nothing deleted", result)
		}
	})
}

// Nothing that names a deleted network, or a device of it, stays in Redis but the short-lived marks that keep it refused:
// its devices were connected, one of them past the limit as the device that holds the network's storage. Another network's
// keys stay.
func TestDeletedNetworkLeavesNothingInRedis(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		Testing_ClearNetworkPeersEnabledCache()
		// a key that names one of them, by its text, its hex or its bytes
		named := func(fixture *Testing_DeletedNetworkFixture) []string {
			needles := [][]byte{}
			for _, id := range append([]server.Id{fixture.NetworkId, fixture.UserId}, append(slices.Clone(fixture.DeviceIds), fixture.ClientIds...)...) {
				needles = append(needles, []byte(id.String()), []byte(hex.EncodeToString(id.Bytes())), id.Bytes())
			}
			keys := []string{}
			for _, key := range testSocketStoreKeys(t, ctx) {
				contents := append(testSocketStoreContents(t, ctx, key), []byte(key))
				if slices.ContainsFunc(contents, func(content []byte) bool {
					return slices.ContainsFunc(needles, func(needle []byte) bool { return bytes.Contains(content, needle) })
				}) {
					keys = append(keys, key)
				}
			}
			slices.Sort(keys)
			return keys
		}
		for _, fixture := range []*Testing_DeletedNetworkFixture{fixture, live} {
			connectedId, storageId := server.NewId(), server.NewId()
			for _, clientId := range []server.Id{connectedId, storageId} {
				deviceId := server.NewId()
				Testing_CreateDevice(ctx, fixture.NetworkId, deviceId, clientId, "synthetic device", "synthetic spec")
				fixture.DeviceIds = append(fixture.DeviceIds, deviceId)
				fixture.ClientIds = append(fixture.ClientIds, clientId)
			}
			registerTestPeer(t, ctx, fixture.NetworkId, connectedId)
			storage := runNetworkPeerAdmission(ctx, fixture.NetworkId, storageId, 1, time.Minute, true)
			connect.AssertEqual(t, storage.Admitted && storage.Added, true)
			keys := named(fixture)
			for _, key := range []string{
				networkPeerStorePlaceKey(fixture.NetworkId), networkPeerConnectedKey(fixture.NetworkId), networkPeerMemberKey(fixture.NetworkId, connectedId),
			} {
				if !slices.Contains(keys, key) {
					t.Fatalf("Redis has no %s among %q", key, keys)
				}
			}
		}
		server.Redis(ctx, func(r server.RedisClient) {
			if ttl, err := r.TTL(ctx, networkPeerStorePlaceKey(fixture.NetworkId)).Result(); err != nil || ttl <= 0 || 7*24*time.Hour < ttl {
				t.Errorf("the storage's place is kept for %s, %v", ttl, err)
			}
		})
		liveKeys := named(live)

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		due := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0]).Add(settings.ClientReapAfterDeactivate + time.Minute)
		if result := RemoveDeletedNetworkData(ctx, deletedNetwork, due, settings); !result.Complete {
			t.Fatalf("the run after the client delay = %+v, want complete", result)
		}
		// what may stay keeps the network's tokens and connections refused, or a write from repeating, and ends by itself
		stays := map[string]time.Duration{
			fmt.Sprintf("{rv_%s_", fixture.NetworkId):    session.DefaultRevocationRecordSettings().KeyTtl,
			fmt.Sprintf("{np_%s}mr:", fixture.NetworkId): networkPeerMutationReceiptTtl,
		}
		for _, clientId := range fixture.ClientIds {
			stays[clientRemovedKey(clientId)] = DefaultClientRemovedSendSettings().FlagTtl
		}
		for _, key := range named(fixture) {
			most := time.Duration(0)
			for prefix, ttl := range stays {
				if strings.HasPrefix(key, prefix) {
					most = ttl
				}
			}
			server.Redis(ctx, func(r server.RedisClient) {
				if ttl, err := r.TTL(ctx, key).Result(); err != nil || ttl <= 0 || most < ttl {
					t.Errorf("Redis still names the deleted network or a device of it in %s for %s, %v", key, ttl, err)
				}
			})
		}
		connect.AssertEqual(t, named(live), liveKeys)
	})
}

// The existence check of a network set, one statement, finds gone exactly the
// networks that the check of each network finds gone: deleted networks and
// ids that no network ever had, in the order given, never a network that
// exists. An empty set finds none.
func TestGoneDeletedNetworkIdsMatchTheCheckOfEachNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		deleted := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		removeDeletedNetworkFixture(t, deleted)
		neverA, neverB := server.NewId(), server.NewId()
		networkIds := []server.Id{neverA, live.NetworkId, deleted.NetworkId, neverB}

		var gone, eachGone, emptyGone []server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			gone = goneDeletedNetworkIdsInTx(ctx, tx, networkIds)
			eachGone = []server.Id{}
			for _, networkId := range networkIds {
				if !deletedNetworkExistsInTx(ctx, tx, networkId) {
					eachGone = append(eachGone, networkId)
				}
			}
			emptyGone = goneDeletedNetworkIdsInTx(ctx, tx, []server.Id{})
		})
		connect.AssertEqual(t, gone, eachGone)
		connect.AssertEqual(t, gone, []server.Id{neverA, deleted.NetworkId, neverB})
		connect.AssertEqual(t, emptyGone, []server.Id{})
	})
}

// The dry run's counts take their client, extender and device sets as arrays
// (deletedNetworkKeyArray), which the planner reads through the key's index.
// On fixture data, with and without the count timeout, every count and the
// clients and devices come out exactly as with the IN (subquery) form they
// replaced, the counts of a network that exists included in neither.
func TestCountDeletedNetworkDataKeyArraysCountAsKeyIn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		deletedA := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-a-"+server.NewId().String()[24:])
		deletedB := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-b-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		// an extender, with an address, an activation and a queued revocation,
		// of a deleted network and of the live one
		for i, fixture := range []*Testing_DeletedNetworkFixture{deletedA, live} {
			extenderId := server.NewId()
			createTime := server.NowUtc().Add(-time.Hour)
			Testing_CreateNetworkExtender(ctx, &NetworkExtender{
				ExtenderId: extenderId, NetworkId: fixture.NetworkId, ClientId: fixture.ClientIds[0], PublicKey: extenderId.Bytes(), CreateTime: createTime,
				TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: connect.DefaultExtenderDnsTld, CountryCode: "au", Active: true, RecordIssueTime: &createTime,
			}, []*NetworkExtenderAddress{{ExtenderId: extenderId, IpVersion: 4, Ip: netip.AddrFrom4([4]byte{192, 0, 2, byte(110 + i)}), Carriers: []string{connect.ExtenderCarrierTcp}, ActivateTime: createTime, Active: true}})
			Testing_AddNetworkExtenderActivation(ctx, extenderId, 4, createTime)
			Testing_AddNetworkExtenderRevocation(ctx, extenderId, createTime)
		}
		removeDeletedNetworkFixture(t, deletedA)
		removeDeletedNetworkFixture(t, deletedB)
		networkIds := []server.Id{deletedA.NetworkId, deletedB.NetworkId, live.NetworkId}
		now := server.NowUtc()
		keyIn := func(column string, keySql string) string {
			return fmt.Sprintf("%s IN (%s)", column, keySql)
		}

		bounded := DefaultDeletedNetworkCleanupSettings()
		bounded.CountStatementTimeout = 10 * time.Second
		for _, settings := range []*DeletedNetworkCleanupSettings{DefaultDeletedNetworkCleanupSettings(), bounded} {
			arrays := countDeletedNetworkData(ctx, networkIds, nil, now, settings, deletedNetworkKeyArray)
			in := countDeletedNetworkData(ctx, networkIds, nil, now, settings, keyIn)
			connect.AssertEqual(t, arrays, in)
			connect.AssertEqual(t, arrays, CountDeletedNetworkData(ctx, networkIds, nil, now, settings))
		}

		// the fixture gives the keyed counts rows to compare: two clients and
		// a device for each deleted network, and an extender for one
		counts := CountDeletedNetworkData(ctx, networkIds, nil, now, DefaultDeletedNetworkCleanupSettings())
		for table, want := range map[string]int64{
			"provide_key":                         4,
			"client_tls_certificate":              4,
			"network_client_connection":           4,
			"network_client_location":             4,
			"network_client_location_reliability": 4,
			"search_provider_stats":               4,
			"audit_device_event":                  2,
			"audit_device_state":                  2,
			"audit_provider_state":                2,
			"network_extender":                    1,
			"network_extender_address":            1,
			"network_extender_activation":         1,
			"network_extender_publish":            1,
		} {
			connect.AssertEqual(t, counts.RowCounts[table], want)
		}
		connect.AssertEqual(t, counts.ActiveClientCount, int64(4))
		connect.AssertEqual(t, counts.DeviceCount, int64(2))
		// the live network counts nothing
		deletedOnly := CountDeletedNetworkData(ctx, []server.Id{deletedA.NetworkId, deletedB.NetworkId}, nil, now, DefaultDeletedNetworkCleanupSettings())
		connect.AssertEqual(t, counts, deletedOnly)
	})
}

// CountDeletedNetworkData leaves out the counts that CountSkipTables names, and
// only those. Every count it runs has a label in DeletedNetworkCountLabels (it
// refuses one that has not), so the dry run's --skip_counts can name any of
// them: with all of them skipped, nothing is counted.
func TestCountDeletedNetworkDataSkipsTheNamedCounts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		removeDeletedNetworkFixture(t, fixture)
		networkIds := []server.Id{fixture.NetworkId}
		now := server.NowUtc()

		baseline := CountDeletedNetworkData(ctx, networkIds, nil, now, DefaultDeletedNetworkCleanupSettings())
		if baseline.RowCounts["provide_key"] == 0 || baseline.RowCounts["account_preferences"] == 0 || baseline.DeviceCount == 0 {
			t.Fatalf("baseline = %+v, want provide_key and account_preferences rows and a device", baseline)
		}
		for _, bound := range []time.Duration{0, 10 * time.Second} {
			settings := DefaultDeletedNetworkCleanupSettings()
			settings.CountStatementTimeout = bound
			settings.CountSkipTables = map[string]bool{"provide_key": true, "account_preferences": true, "device": true}
			skipped := CountDeletedNetworkData(ctx, networkIds, nil, now, settings)
			wantRows := maps.Clone(baseline.RowCounts)
			delete(wantRows, "provide_key")
			delete(wantRows, "account_preferences")
			connect.AssertEqual(t, skipped.RowCounts, wantRows)
			connect.AssertEqual(t, skipped.DeviceCount, int64(0))
			connect.AssertEqual(t, skipped.ActiveClientCount, baseline.ActiveClientCount)
			connect.AssertEqual(t, skipped.TimedOutCounts, map[string]int{})
		}

		labels := DeletedNetworkCountLabels()
		if !slices.IsSorted(labels) || len(slices.Compact(slices.Clone(labels))) != len(labels) {
			t.Fatalf("the labels are not sorted and unique: %v", labels)
		}
		for _, label := range []string{"provide_key", "network_client", "device", "auth_code", DeletedNetworkCleanupUnlinkedCtfAwards, "network_extender_publish", "audit_device_event", "user_auth_reset"} {
			if !slices.Contains(labels, label) {
				t.Fatalf("the labels miss %s", label)
			}
		}
		all := DefaultDeletedNetworkCleanupSettings()
		all.CountSkipTables = map[string]bool{}
		for _, label := range labels {
			all.CountSkipTables[label] = true
		}
		connect.AssertEqual(t, CountDeletedNetworkData(ctx, networkIds, nil, now, all), &DeletedNetworkData{RowCounts: map[string]int64{}, TimedOutCounts: map[string]int{}})
	})
}

// The cleanup touches nothing of a network that exists, nor the rows of a
// user that exists, whatever it is handed.
func TestDeletedNetworkCleanupTouchesNothingThatExists(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		rowsBefore := Testing_CountDeletedNetworkFixtureRows(ctx, live)

		result := RemoveDeletedNetworkData(ctx, &DeletedNetwork{NetworkId: live.NetworkId, UserIds: []server.Id{live.UserId}}, server.NowUtc().Add(48*time.Hour), settings)
		if !result.NetworkExists || result.Complete || 0 < len(result.RowCounts) {
			t.Fatalf("a cleanup of a network that exists = %+v", result)
		}
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, live), rowsBefore)

		// a deleted network handed a user that exists: the user's rows stay
		deleted := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		deletedNetwork := removeDeletedNetworkFixture(t, deleted)
		deletedNetwork.UserIds = append(deletedNetwork.UserIds, live.UserId)
		RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, live), rowsBefore)
	})
}

// Every run is safe to stop and repeat: a run that stops at once leaves
// everything for the next; a client another transaction holds is skipped, not
// waited for, and goes in a later run; batches smaller than the network still
// remove it whole; and a run after the last finds nothing.
func TestDeletedNetworkCleanupResumesWhereItStopped(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.ClientBatchCount = 2
		settings.RowBatchCount = 1
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		// more children on the device, so the clients take three batches
		server.Tx(ctx, func(tx server.PgTx) {
			for range 3 {
				childClientId := server.NewId()
				fixture.ClientIds = append(fixture.ClientIds, childClientId)
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_client (client_id, network_id, device_id, description, create_time, auth_time, source_client_id)
						VALUES ($1, $2, $3, 'synthetic child', now(), now(), $4)
					`,
					childClientId, fixture.NetworkId, fixture.DeviceIds[0], fixture.ClientIds[0],
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO provide_key_change (client_id, change_time) VALUES ($1, now()), ($1, now() + interval '1 second')`,
					childClientId,
				))
			}
		})
		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		rowsBefore := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)

		// a run whose context is done stops before its first step
		stoppedCtx, cancel := context.WithCancel(ctx)
		cancel()
		result := RemoveDeletedNetworkData(stoppedCtx, deletedNetwork, server.NowUtc(), settings)
		if !result.More || result.Complete || 0 < len(result.RowCounts) {
			t.Fatalf("a stopped run = %+v, want more to do and nothing done", result)
		}
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), rowsBefore)

		result = RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupDeactivatedClients], int64(5))
		dueTime := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0]).Add(settings.ClientReapAfterDeactivate + time.Minute)

		// another transaction holds one client while the clients are due
		heldClientId := fixture.ClientIds[len(fixture.ClientIds)-1]
		locked := make(chan struct{})
		release := make(chan struct{})
		held := make(chan error, 1)
		go func() {
			held <- func() (returnErr error) {
				defer func() {
					if r := recover(); r != nil {
						returnErr = r.(error)
					}
				}()
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network_client WHERE client_id = $1 FOR UPDATE`, heldClientId))
					close(locked)
					<-release
				})
				return nil
			}()
		}()
		<-locked
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, dueTime, settings)
		close(release)
		if err := <-held; err != nil {
			t.Fatal(err)
		}
		if result.Complete || result.NextClientDueTime == nil {
			t.Fatalf("a run with a held client = %+v, want the held client left", result)
		}
		connect.AssertEqual(t, result.RowCounts["network_client"], int64(4))
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture)["network_client"], int64(1))

		result = RemoveDeletedNetworkData(ctx, deletedNetwork, dueTime, settings)
		if !result.Complete {
			t.Fatalf("the run after the hold = %+v, want complete", result)
		}
		connect.AssertEqual(t, result.RowCounts["network_client"], int64(1))
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), map[string]int64{})

		result = RemoveDeletedNetworkData(ctx, deletedNetwork, dueTime, settings)
		if !result.Complete || 0 < len(result.RowCounts) {
			t.Fatalf("a rerun = %+v, want complete with nothing deleted", result)
		}
	})
}

// A hosted proxy of a deleted network goes with its client: its device
// configuration, its rows on the proxy host and their change log.
func TestDeletedNetworkCleanupRemovesHostedProxies(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		// the proxy's network has no network row: it is a deleted one
		proxy := newHostedProxyReapTestProxy(t)
		proxyRows := func() (count int64) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							(SELECT count(*) FROM proxy_device_config WHERE proxy_id = $1) +
							(SELECT count(*) FROM proxy_client WHERE proxy_id = $1) +
							(SELECT count(*) FROM proxy_client_change WHERE proxy_id = $1)
					`,
					proxy.proxyId,
				).Scan(&count))
			})
			return
		}
		if proxyRows() < 2 {
			t.Fatal("the proxy fixture has no configuration and proxy client")
		}
		deletedNetwork := &DeletedNetwork{NetworkId: proxy.networkId}
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupDeactivatedClients], int64(1))
		dueTime := deletedNetworkTestDeactivateTime(t, proxy.clientId).Add(settings.ClientReapAfterDeactivate + time.Minute)
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, dueTime, settings)
		if !result.Complete {
			t.Fatalf("the run after the client delay = %+v, want complete", result)
		}
		connect.AssertEqual(t, proxyRows(), int64(0))
		connect.AssertEqual(t, retiredHostedTestClientExists(t, proxy.clientId), false)
	})
}

// The discovery of deleted networks finds every network id that a table the
// cleanup deletes from still names without a network row, through each kind
// of anchor (an indexed one paged a distinct id at a time, and a small one),
// and never a network that exists.
func TestDeletedNetworkDiscoveryFindsOnlyGoneNetworks(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		deleted := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		removeDeletedNetworkFixture(t, deleted)
		// a network that left only a client, only preferences, only an
		// outbox message (a small anchor)
		clientOnlyNetworkId := server.NewId()
		Testing_CreateDevice(ctx, clientOnlyNetworkId, server.NewId(), server.NewId(), "synthetic", "synthetic")
		preferencesOnlyNetworkId := server.NewId()
		outboxOnlyNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO account_preferences (network_id) VALUES ($1)`, preferencesOnlyNetworkId))
			messageId := server.NewId()
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO account_message_outbox (message_id, message_key, network_id, user_auth, template_name, template_json, create_time)
					VALUES ($1, $2, $3, 'synthetic@example.com', 'synthetic', '{}'::jsonb, now())
				`,
				messageId, messageId.String(), outboxOnlyNetworkId,
			))
		})

		want := []server.Id{deleted.NetworkId, clientOnlyNetworkId, preferencesOnlyNetworkId, outboxOnlyNetworkId}
		slices.SortFunc(want, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		for _, pageCount := range []int{1, 2, 10000} {
			found := Testing_FindAllDeletedNetworkIds(ctx, pageCount)
			if slices.Contains(found, live.NetworkId) {
				t.Fatalf("page %d: the discovery found a network that exists", pageCount)
			}
			connect.AssertEqual(t, found, want)
		}
	})
}

// The referral grant gives nothing to a deleted network, as referrer or as
// referee, and a deleted referee does not count toward its referrer's bonus.
// A referee keeps its own bonus when its referrer is deleted. Before
// 2026-11-16 the grant read every referral link, with no check that its
// networks exist, and granted the deleted ones each run.
func TestReferralGrantSkipsDeletedNetworks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		create := func(name string) server.Id {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String()[24:], server.NewId())
			return networkId
		}
		referrerId := create("referrer")
		refereeId := create("referee")
		// gone: deleted networks, whose links remain. The links are from
		// before the referral terms, which pay without app use.
		deletedRefereeId := server.NewId()
		deletedReferrerId := server.NewId()
		orphanRefereeId := create("orphan-referee")
		server.Tx(ctx, func(tx server.PgTx) {
			for _, link := range [][2]server.Id{
				{refereeId, referrerId},
				{deletedRefereeId, referrerId},
				{orphanRefereeId, deletedReferrerId},
			} {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_referral (network_id, referral_network_id, existing_link) VALUES ($1, $2, true)`,
					link[0],
					link[1],
				))
			}
		})
		startTime, endTime := ReferralGrantWindow(now)
		added := AddReferralBonusesToAllNetworks(ctx, startTime, endTime, ByteCount(100), ByteCount(10))
		for _, networkId := range []server.Id{deletedRefereeId, deletedReferrerId} {
			if _, granted := added[networkId]; granted {
				t.Fatalf("a deleted network was granted %d", added[networkId])
			}
		}
		connect.AssertEqual(t, added[refereeId], ByteCount(10))
		connect.AssertEqual(t, added[orphanRefereeId], ByteCount(10))
		// paid for the referral that exists alone
		connect.AssertEqual(t, added[referrerId], ByteCount(100)*ByteCount(ReferralBonusCount(1)))

		var deletedBalances int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*) FROM transfer_balance WHERE network_id = ANY($1)`,
				idStrings([]server.Id{deletedRefereeId, deletedReferrerId}),
			).Scan(&deletedBalances))
		})
		connect.AssertEqual(t, deletedBalances, 0)
	})
}

// The lag.dev guest expiry hands each guest it deletes to the cleanup in the
// removal's own transaction, and a guest kept because it was paid for is not
// handed over.
func TestLagGuestExpiryHandsTheGuestToTheCleanup(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		guest := CreateLagGuestNetwork(ctx, now, now.Add(time.Hour))
		scheduled := map[server.Id]*DeletedNetwork{}
		schedule := func(tx server.PgTx, deletedNetwork *DeletedNetwork, userAuths map[string]bool) {
			scheduled[deletedNetwork.NetworkId] = deletedNetwork
		}
		result := RemoveExpiredLagGuestsWithRemovals(ctx, now.Add(2*time.Hour), 100, schedule)
		connect.AssertEqual(t, result.Removed, 1)
		connect.AssertEqual(t, slices.Collect(maps.Keys(scheduled)), []server.Id{guest.NetworkId})
		connect.AssertEqual(t, scheduled[guest.NetworkId].UserIds, []server.Id{guest.UserId})
	})
}

// The kinds of rows a deleted account keeps.
const (
	// payments, purchases, balances, payouts and the records that tie them
	// to the account: kept for legal, tax and dispute reasons (owner decides
	// any retention limit)
	deletedNetworkKeepFinancial = "financial"
	// contracts, close reports, signed keys, consents and bindings, the
	// provider work journal and the epoch and SN25 records: kept as
	// settlement evidence, each under its own retention
	deletedNetworkKeepSettlement = "settlement evidence"
	// rows another retention already ends, or aggregates and statistics
	// that hold no more than an id
	deletedNetworkKeepRetention = "own retention or aggregate"
	// the prober's own system accounts, removed by the prober shard reap
	deletedNetworkKeepSystem = "system account"
	// the record that the account was deleted (deleted_network_model.go),
	// which a store purchase's move to its owner's new account reads
	deletedNetworkKeepDeletionRecord = "deletion record"
	// a deleted account's extender's directory row, a key-only stub naming no
	// network, so no network can claim the key its software still presents
	// (network_extender_account_deletion.go)
	deletedNetworkKeepExtenderStub = "retired extender stub"
	// a deleted account's extender's measurement request and certificates,
	// withdrawn at the deletion: the issuance chain revokes the certificates
	// at the CA, which needs their serials
	deletedNetworkKeepWithdrawnMeasurement = "withdrawn measurement certificates"
)

// Every table that names a network, user, client or device and keeps its rows
// when the account is deleted, with why, the sidecar's beside them
// (deletedNetworkKeptTableReasons). A contract's endpoints, source_id and
// destination_id, name clients. Every other such table is deleted from
// (deletedNetworkDeletedTableNames); TestEveryAccountTableIsClassified checks
// the schema against both, so a new table must be classified.
var deletedNetworkKeptTables = map[string]string{
	"account_balance":                  deletedNetworkKeepFinancial,
	"account_payment":                  deletedNetworkKeepFinancial,
	"account_payment_bonus":            deletedNetworkKeepFinancial,
	"account_point":                    deletedNetworkKeepFinancial,
	"account_wallet":                   deletedNetworkKeepFinancial,
	"apple_offer_code_binding":         deletedNetworkKeepFinancial,
	"apple_subscription_move":          deletedNetworkKeepFinancial,
	"apple_subscription_transaction":   deletedNetworkKeepFinancial,
	"circle_transfer_observation":      deletedNetworkKeepFinancial,
	"circle_transfer_request":          deletedNetworkKeepFinancial,
	"circle_uc":                        deletedNetworkKeepFinancial,
	"crypto_payment_intent":            deletedNetworkKeepFinancial,
	"gamma_account":                    deletedNetworkKeepFinancial,
	"gamma_deposit_hotkey":             deletedNetworkKeepFinancial,
	"gamma_payment_intent":             deletedNetworkKeepFinancial,
	"gift_order":                       deletedNetworkKeepFinancial,
	"legacy_settlement_intent":         deletedNetworkKeepFinancial,
	"operator_block_network_traffic":   deletedNetworkKeepFinancial,
	"payment_plan_assignment":          deletedNetworkKeepFinancial,
	"payment_plan_reliability_partial": deletedNetworkKeepFinancial,
	"payment_plan_sweep":               deletedNetworkKeepFinancial,
	"payment_reconciliation_event":     deletedNetworkKeepFinancial,
	"payout_wallet":                    deletedNetworkKeepFinancial,
	"play_purchase_binding":            deletedNetworkKeepFinancial,
	"play_purchase_move":               deletedNetworkKeepFinancial,
	"pro_grant_cycle":                  deletedNetworkKeepFinancial,
	"solana_payment_intent":            deletedNetworkKeepFinancial,
	"solana_unfulfilled_payment":       deletedNetworkKeepFinancial,
	"stripe_customer":                  deletedNetworkKeepFinancial,
	"stripe_invoice":                   deletedNetworkKeepFinancial,
	"stripe_invoice_payment_failure":   deletedNetworkKeepFinancial,
	"stripe_refund":                    deletedNetworkKeepFinancial,
	"subscription_payment":             deletedNetworkKeepFinancial,
	"subscription_renewal":             deletedNetworkKeepFinancial,
	"team_x402_period":                 deletedNetworkKeepFinancial,
	"test_balance_drain":               deletedNetworkKeepFinancial,
	"transfer_balance":                 deletedNetworkKeepFinancial,
	"transfer_balance_code":            deletedNetworkKeepFinancial,
	"transfer_escrow_sweep":            deletedNetworkKeepFinancial,
	"x402_purchase":                    deletedNetworkKeepFinancial,

	"audit_contract_event":           deletedNetworkKeepSettlement,
	"audit_extender_event":           deletedNetworkKeepSettlement,
	"client_reliability":             deletedNetworkKeepSettlement,
	"contract_close_report_evidence": deletedNetworkKeepSettlement,
	// a contract's access paths (contract_hot_close_schema.go): copies of
	// its transfer_contract columns, which stay, written by the capture in
	// every transaction that changes the contract. A contract leaves the open
	// set when its outcome is set and the close set when the reaper deletes
	// it, so neither outlives the contract. Deleting from them would hide a
	// contract from the readers that take its id from them.
	"contract_close_set":   deletedNetworkKeepSettlement,
	"contract_open_set":    deletedNetworkKeepSettlement,
	"contract_extender":    deletedNetworkKeepSettlement,
	"contract_participant": deletedNetworkKeepSettlement,
	// a capture the flag award, the payout's record, without its link to
	// the account, which the cleanup clears (deletedNetworkCtfAwardSql)
	"ctf_award":                           deletedNetworkKeepSettlement,
	"hotkey_network_delegation":           deletedNetworkKeepSettlement,
	"hotkey_network_delegation_challenge": deletedNetworkKeepSettlement,
	"hotkey_wallet_mapping_submitter":     deletedNetworkKeepSettlement,
	"network_wallet_mapping_challenge":    deletedNetworkKeepSettlement,
	"network_wallet_mapping_consent":      deletedNetworkKeepSettlement,
	"provider_client_verdict":             deletedNetworkKeepSettlement,
	"provider_work_owner":                 deletedNetworkKeepSettlement,
	"provider_work_request":               deletedNetworkKeepSettlement,
	"provider_work_reservation_original":  deletedNetworkKeepSettlement,
	"provider_work_session_event":         deletedNetworkKeepSettlement,
	"provider_work_session_head":          deletedNetworkKeepSettlement,
	"provider_work_session_receipt":       deletedNetworkKeepSettlement,
	"sn_fleet_binding":                    deletedNetworkKeepSettlement,
	"sn_top_fleet":                        deletedNetworkKeepSettlement,
	"sn_top_network":                      deletedNetworkKeepSettlement,
	"sn_top_network_daily":                deletedNetworkKeepSettlement,
	"sn_trail_hop":                        deletedNetworkKeepSettlement,
	// the client's delete starts their 7-day retention
	// (st_client_key_history_retention.go)
	"st_client_key_gone":         deletedNetworkKeepSettlement,
	"st_client_key_head":         deletedNetworkKeepSettlement,
	"st_client_key_history":      deletedNetworkKeepSettlement,
	"st_fleet_binding_original":  deletedNetworkKeepSettlement,
	"st_fleet_binding_signature": deletedNetworkKeepSettlement,
	// the epoch's extender census as captured and published (sn
	// WHITEPAPER.md §8.6.2), each row's client and coldkey in its blob
	"st_ledger_v2_extender_census": deletedNetworkKeepSettlement,
	// a payout hold's network's extender ids, which hold its census rows once
	// the deletion stubs the extenders, until 30 days after no hold names the
	// network (st_payout_hold_extender.go)
	"st_payout_hold_extender":        deletedNetworkKeepSettlement,
	"st_payout_leaf":                 deletedNetworkKeepSettlement,
	"st_payout_wallet_resolution":    deletedNetworkKeepSettlement,
	"st_platform_endpoint":           deletedNetworkKeepSettlement,
	"st_provider_wallet_history":     deletedNetworkKeepSettlement,
	"st_verified_wallet_consent":     deletedNetworkKeepSettlement,
	"st_wallet":                      deletedNetworkKeepSettlement,
	"transfer_contract":              deletedNetworkKeepSettlement,
	"verify_cohort_census":           deletedNetworkKeepSettlement,
	"verify_original_request_closed": deletedNetworkKeepSettlement,
	"wallet_mapping_challenge":       deletedNetworkKeepSettlement,
	"wallet_mapping_consent":         deletedNetworkKeepSettlement,

	// the network created and deleted events the network statistics replay
	"audit_network_event": deletedNetworkKeepRetention,
	// 180 days (AuditEventExpiration); no index leads with its device
	"audit_provider_event": deletedNetworkKeepRetention,
	// 24 hours after it completes (session.ExpireSessionReceipts)
	"network_session_operation":           deletedNetworkKeepRetention,
	"network_session_index_outbox":        deletedNetworkKeepRetention,
	"network_extender_block_report":       deletedNetworkKeepRetention,
	"network_extender_latency":            deletedNetworkKeepRetention,
	"provider_bandwidth_quota":            deletedNetworkKeepRetention,
	"provider_egress_country_site_tally":  deletedNetworkKeepRetention,
	"provider_egress_country_trial_tally": deletedNetworkKeepRetention,
	"provider_egress_h3_place":            deletedNetworkKeepRetention,
	"provider_egress_ipv6_place":          deletedNetworkKeepRetention,
	// the provider list's hourly transfer sums and the disputed contracts
	// they counted, the current UTC day and the two before it
	// (provider_transfer_rollup.go)
	"provider_transfer_day":        deletedNetworkKeepRetention,
	"provider_transfer_unresolved": deletedNetworkKeepRetention,
	// a closed contract's lingering origin, an access path the taskworker
	// sweep deletes at the contract's deadline, its expiration or an hour
	// after its creation (contract_origin_linger_schema.go)
	"contract_origin_linger": deletedNetworkKeepRetention,
	// the OAuth applications: its client_id names an application, not ours
	"oauth_client": deletedNetworkKeepRetention,
	// the daily free grant's progress, one row a day for all networks: its
	// network id is the walk's cursor, cleared when the day's walk ends
	// (transfer_balance_grant_progress_schema.go)
	"transfer_balance_grant_progress": deletedNetworkKeepRetention,
	// 30 days with its transition (VerifyOriginalRetention), deleted by the
	// retention alone
	"verify_original_request_lookup": deletedNetworkKeepRetention,
	// a payout wallet challenge names the network it was issued to; it lives
	// five minutes and the taskworker sweep deletes it once expired
	// (RemoveExpiredWalletAuthChallenges)
	"wallet_auth_challenge": deletedNetworkKeepRetention,
	// the gated tier's releases of a record to other clients, kept their
	// window, and the per-country counts, which name no client
	"network_extender_release":         deletedNetworkKeepRetention,
	"network_extender_release_country": deletedNetworkKeepRetention,
	"network_extender_block_country":   deletedNetworkKeepRetention,
	// the pings extenders took, partitioned by day and dropped with their days
	"network_ping":                   deletedNetworkKeepRetention,
	"network_ping_target_day":        deletedNetworkKeepRetention,
	"network_ping_target_hour_tally": deletedNetworkKeepRetention,
	// a census's objects, kept until well past publication and a finalized
	// root's coverage (ctf_model.go RemoveCtfCensusObjectsBefore)
	"ctf_census_object": deletedNetworkKeepRetention,

	"network_extender":                  deletedNetworkKeepExtenderStub,
	"network_extender_measurement":      deletedNetworkKeepWithdrawnMeasurement,
	"network_extender_measurement_cert": deletedNetworkKeepWithdrawnMeasurement,

	"prober_identity":  deletedNetworkKeepSystem,
	"prober_shard_run": deletedNetworkKeepSystem,

	"deleted_network": deletedNetworkKeepDeletionRecord,
}

// Every table a deleted account keeps rows in, with why: main's, and the sidecar's of the groups the binary links.
func deletedNetworkKeptTableReasons() map[string]string {
	reasons := map[string]string{}
	for table, reason := range deletedNetworkKeptTables {
		reasons[table] = reason
	}
	for end, reason := range map[deletedNetworkSidecarEnd]string{
		deletedNetworkSidecarRetained:  deletedNetworkKeepRetention,
		deletedNetworkSidecarFinancial: deletedNetworkKeepFinancial,
		deletedNetworkSidecarOwed:      deletedNetworkKeepOwed,
	} {
		for _, table := range deletedNetworkSidecarTableNames(end) {
			reasons[table] = reason
		}
	}
	return reasons
}

// The tables whose rows hold a network's or a client's id inside a blob, which
// no column name shows, with the blob's column. Each is classified as the
// tables named by column are: the census blobs hold a row per miner, with its
// client id and its coldkey (st_extender_census.go, ctf_census.go).
var deletedNetworkBlobTables = map[string]string{
	"st_ledger_v2_extender_census": "census",
	"ctf_census_object":            "data",
}

// Every table that names a network, user, client, device or extender, by a
// column (a contract's source_id or destination_id names a client) or inside a
// census blob, is either deleted from when its account is deleted or kept for
// a stated reason, so a table added later cannot keep a deleted account's rows
// unnoticed. Every table the classification names exists.
func TestEveryAccountTableIsClassified(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		accountTables := map[string]bool{}
		allTables := map[string]bool{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						c.relname,
						bool_or(
							a.attname ~ '(network_id|client_id|user_id|device_id|extender_id)s?$' OR
							(a.attname IN ('source_id', 'destination_id') AND a.atttypid = 'uuid'::regtype)
						)
					FROM pg_class c
					JOIN pg_namespace n ON n.oid = c.relnamespace
					JOIN pg_attribute a ON a.attrelid = c.oid AND 0 < a.attnum AND NOT a.attisdropped
					WHERE
						n.nspname = 'public' AND
						c.relkind IN ('r', 'p') AND
						NOT c.relispartition
					GROUP BY c.relname
				`,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var table string
					var keyed bool
					server.Raise(result.Scan(&table, &keyed))
					allTables[table] = true
					if keyed {
						accountTables[table] = true
					}
				}
			})
		})
		if len(accountTables) < 100 {
			t.Fatalf("found only %d account tables", len(accountTables))
		}
		for table, column := range deletedNetworkBlobTables {
			var exists bool
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT EXISTS (
							SELECT 1 FROM pg_attribute
							WHERE attrelid = to_regclass('public.' || $1) AND attname = $2 AND 0 < attnum AND NOT attisdropped
						)
					`,
					table,
					column,
				).Scan(&exists))
			})
			if !exists {
				t.Errorf("the census blob %s.%s does not exist", table, column)
			}
			accountTables[table] = true
		}
		deletedTables := deletedNetworkDeletedTableNames()
		keptTables := deletedNetworkKeptTableReasons()
		for table := range accountTables {
			_, kept := keptTables[table]
			switch {
			case kept && deletedTables[table]:
				t.Errorf("%s is both deleted from and kept", table)
			case !kept && !deletedTables[table]:
				t.Errorf("%s names a network, user, client or device but is neither deleted from nor kept on account deletion", table)
			}
		}
		for table := range deletedTables {
			if !allTables[table] {
				t.Errorf("the cleanup deletes from %s, which does not exist", table)
			}
		}
		for table := range keptTables {
			if !allTables[table] {
				t.Errorf("the kept table %s does not exist", table)
			}
		}
	})
}

// A deactivation batch takes a deleted network's newest clients first, so a
// hosted proxy's windows, minted after the proxy, go in batches before it, and
// no batch pulls the proxy's whole tree of windows into one transaction.
func TestDeletedNetworkCleanupDeactivatesInBoundedBatches(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.ClientBatchCount = 2
		// the parent's id is the least, as a minted parent's is
		clientIds := []server.Id{}
		for range 6 {
			clientIds = append(clientIds, server.NewId())
		}
		slices.SortFunc(clientIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		parentId := clientIds[0]
		networkId := server.NewId()
		deviceId := server.NewId()
		Testing_CreateDevice(ctx, networkId, deviceId, parentId, "synthetic proxy", "synthetic")
		server.Tx(ctx, func(tx server.PgTx) {
			for _, childId := range clientIds[1:] {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_client (client_id, network_id, device_id, description, create_time, auth_time, source_client_id)
						VALUES ($1, $2, $3, 'synthetic window', now(), now(), $4)
					`,
					childId, networkId, deviceId, parentId,
				))
			}
		})
		activeCount := func() (n int64) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1 AND active`, networkId).Scan(&n))
			})
			return
		}

		batchCount, deactivatedCount := deactivateDeletedNetworkClients(ctx, networkId, settings)
		connect.AssertEqual(t, batchCount, int64(2))
		connect.AssertEqual(t, deactivatedCount, int64(2))
		connect.AssertEqual(t, activeCount(), int64(4))

		result := RemoveDeletedNetworkData(ctx, &DeletedNetwork{NetworkId: networkId}, server.NowUtc(), settings)
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupDeactivatedClients], int64(4))
		connect.AssertEqual(t, activeCount(), int64(0))
	})
}

// The dry run's counts under CountStatementTimeout: a count that runs past the
// timeout is reported for its table and the counting goes on with the next
// table. Another session holds provide_key's table lock, so that one count
// waits past the timeout; every other count matches the unbounded baseline.
// Unbounded, the same count waits for the lock until LockTimeout and the whole
// count fails.
func TestCountDeletedNetworkDataReportsTimedOutCounts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		removeDeletedNetworkFixture(t, fixture)
		networkIds := []server.Id{fixture.NetworkId}
		now := server.NowUtc()

		baseline := CountDeletedNetworkData(ctx, networkIds, nil, now, DefaultDeletedNetworkCleanupSettings())
		if baseline.RowCounts["provide_key"] == 0 || len(baseline.TimedOutCounts) != 0 {
			t.Fatalf("baseline = %+v, want provide_key rows and no timeouts", baseline)
		}

		locked := make(chan struct{})
		release := make(chan struct{})
		unlocked := make(chan struct{})
		go func() {
			defer close(unlocked)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE provide_key IN ACCESS EXCLUSIVE MODE`))
				close(locked)
				<-release
			})
		}()
		<-locked
		// the lock goes as soon as the count returns, and also if it panics,
		// so no other test waits behind it
		var releaseOnce sync.Once
		unlock := func() {
			releaseOnce.Do(func() { close(release) })
			<-unlocked
		}
		defer unlock()
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.CountStatementTimeout = 200 * time.Millisecond
		start := time.Now()
		bounded := CountDeletedNetworkData(ctx, networkIds, nil, now, settings)
		elapsed := time.Since(start)
		unlock()

		connect.AssertEqual(t, bounded.TimedOutCounts, map[string]int{"provide_key": 1})
		wantRows := maps.Clone(baseline.RowCounts)
		delete(wantRows, "provide_key")
		connect.AssertEqual(t, bounded.RowCounts, wantRows)
		connect.AssertEqual(t, bounded.ActiveClientCount, baseline.ActiveClientCount)
		connect.AssertEqual(t, bounded.DueClientCount, baseline.DueClientCount)
		connect.AssertEqual(t, bounded.WaitingClientCount, baseline.WaitingClientCount)
		connect.AssertEqual(t, bounded.DeviceCount, baseline.DeviceCount)
		// the locked count gave up at the statement timeout, well before the lock timeout
		if settings.LockTimeout <= elapsed {
			t.Fatalf("the bounded count took %s, want under the lock timeout %s", elapsed, settings.LockTimeout)
		}
	})
}
