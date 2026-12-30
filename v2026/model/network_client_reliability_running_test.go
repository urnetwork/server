package model

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// testingConnectClientWithLocation connects clientId from clientAddress with the
// given location and returns the client_address_hash. Two clients connected from
// the same ip (any port) share the hash, which drives valid_client_count > 1.
func testingConnectClientWithLocation(
	ctx context.Context,
	t testing.TB,
	networkId server.Id,
	clientId server.Id,
	clientAddress string,
	location *Location,
) [32]byte {
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
	handlerId := CreateNetworkClientHandler(ctx)
	connectionId, _, _, clientAddressHash, err := ConnectNetworkClient(ctx, clientId, clientAddress, handlerId)
	connect.AssertEqual(t, err, nil)
	err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{ArinQualityVerified: true})
	connect.AssertEqual(t, err, nil)
	return clientAddressHash
}

// testingSnapshotClientScores flattens client_connection_reliability_score into
// a map keyed by "lookback:client".
func testingSnapshotClientScores(ctx context.Context) map[string]ReliabilityScore {
	out := map[string]ReliabilityScore{}
	for lookbackIndex, clientScores := range GetAllClientReliabilityScores(ctx) {
		for clientId, s := range clientScores {
			out[fmt.Sprintf("%d:%s", lookbackIndex, clientId)] = s
		}
	}
	return out
}

// testingSnapshotWindowScores reads network_connection_reliability_window_score
// into a map keyed by "network:country".
func testingSnapshotWindowScores(ctx context.Context) map[string]ReliabilityScore {
	out := map[string]ReliabilityScore{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_id,
				country_location_id,
				independent_reliability_score,
				independent_reliability_weight,
				reliability_score,
				reliability_weight
			FROM network_connection_reliability_window_score
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var countryLocationId server.Id
				var s ReliabilityScore
				server.Raise(result.Scan(
					&networkId,
					&countryLocationId,
					&s.IndependentReliabilityScore,
					&s.IndependentReliabilityWeight,
					&s.ReliabilityScore,
					&s.ReliabilityWeight,
				))
				out[fmt.Sprintf("%s:%s", networkId, countryLocationId)] = s
			}
		})
	})
	return out
}

func testingReadRunningWindow(ctx context.Context, lookbackIndex int) (w reliabilityRunningWindow) {
	server.Tx(ctx, func(tx server.PgTx) {
		w = readReliabilityRunningWindow(ctx, tx, lookbackIndex)
	})
	return
}

func testingReadRunningWindowWriteToken(ctx context.Context, lookbackIndex int) (token string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT COALESCE(degraded_classification_write_token::text, '')
			 FROM client_reliability_running_window
			 WHERE lookback_index = $1`,
			lookbackIndex,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&token))
			}
		})
	})
	return
}

func testingAssertScoreEq(t testing.TB, label string, a ReliabilityScore, b ReliabilityScore) {
	const eps = 1e-9
	closeEq := func(x float64, y float64) bool {
		return math.Abs(x-y) <= eps
	}
	if !closeEq(a.IndependentReliabilityScore, b.IndependentReliabilityScore) ||
		!closeEq(a.IndependentReliabilityWeight, b.IndependentReliabilityWeight) ||
		!closeEq(a.ReliabilityScore, b.ReliabilityScore) ||
		!closeEq(a.ReliabilityWeight, b.ReliabilityWeight) {
		t.Fatalf(
			"%s mismatch:\n rolling=%+v\n recompute=%+v\n",
			label, a, b,
		)
	}
}

func testingAssertScoresEquivalent(
	t testing.TB,
	label string,
	rolling map[string]ReliabilityScore,
	recompute map[string]ReliabilityScore,
) {
	// same set of keys
	if len(rolling) != len(recompute) {
		t.Fatalf("%s: key count differs rolling=%d recompute=%d\n rolling=%v\n recompute=%v\n", label, len(rolling), len(recompute), rolling, recompute)
	}
	for key, r := range rolling {
		c, ok := recompute[key]
		if !ok {
			t.Fatalf("%s: key %s present in rolling but missing in recompute\n", label, key)
		}
		testingAssertScoreEq(t, label+" "+key, r, c)
	}
	for key := range recompute {
		if _, ok := rolling[key]; !ok {
			t.Fatalf("%s: key %s present in recompute but missing in rolling\n", label, key)
		}
	}
}

// The client windows re-anchor every four hours of blocks and the seven-day
// network window once a day, each at its own count and only when quiet. What
// rolling cannot repair re-anchors at once.
func TestReliabilityRunningRecomputeCadence(t *testing.T) {
	for _, lb := range reliabilityRunningLookbacks() {
		want := 4 * time.Hour
		if lb.lookbackIndex == networkWindowLookbackIndex {
			want = 24 * time.Hour
		}
		if got := time.Duration(lb.reanchorBlockCount) * ReliabilityBlockDuration; got != want {
			t.Fatalf("lookback %d: recompute cadence = %s, want %s", lb.lookbackIndex, got, want)
		}
	}
	clientBlockCount := clientReliabilityRunningLookbacks()[0].reanchorBlockCount
	networkBlockCount := networkReliabilityRunningLookback().reanchorBlockCount
	if got, want := reliabilityRunningMaintenanceDeferralAfter, 5*time.Minute; got != want {
		t.Fatalf("maintenance deferral floor = %s, want %s", got, want)
	}

	base := reliabilityRunningWindow{
		exists:                                  true,
		minBlockNumber:                          1000,
		maxBlockNumber:                          2000,
		lastRecomputeBlock:                      2000,
		degradedClassificationVersion:           reliabilityDegradedClassificationVersion,
		degradedClassificationWriteTokenPresent: true,
	}
	// seven days wide, so a day's step still overlaps it
	networkBase := base
	networkBase.maxBlockNumber = networkBase.minBlockNumber + int64(7*24*time.Hour/ReliabilityBlockDuration)
	networkBase.lastRecomputeBlock = networkBase.maxBlockNumber
	legacyClassification := base
	legacyClassification.degradedClassificationVersion = 0
	missingWriterToken := base
	missingWriterToken.degradedClassificationWriteTokenPresent = false
	// Trigger installation is a migration/audit prerequisite. Runtime repair
	// still requires the durable version and token from every supported writer.
	tests := []struct {
		name                    string
		prev                    reliabilityRunningWindow
		newMin                  int64
		newMax                  int64
		reanchorBlockCount      int64
		periodicReanchorAllowed bool
		recompute               bool
		deferred                bool
	}{
		{name: "missing state ignores maintenance", prev: reliabilityRunningWindow{}, newMin: 1001, newMax: 2001, recompute: true},
		{name: "classification upgrade ignores maintenance", prev: legacyClassification, newMin: 1001, newMax: 2001, recompute: true},
		{name: "missing writer token ignores maintenance", prev: missingWriterToken, newMin: 1001, newMax: 2001, recompute: true},
		{name: "one cycle rolls", prev: base, newMin: 1030, newMax: 2030, reanchorBlockCount: clientBlockCount, periodicReanchorAllowed: true},
		{name: "just below client cadence rolls", prev: base, newMin: 1000 + clientBlockCount - 1, newMax: 2000 + clientBlockCount - 1, reanchorBlockCount: clientBlockCount, periodicReanchorAllowed: true},
		{name: "client cadence boundary reanchors when quiet", prev: base, newMin: 1000 + clientBlockCount, newMax: 2000 + clientBlockCount, reanchorBlockCount: clientBlockCount, periodicReanchorAllowed: true, recompute: true},
		{name: "client cadence boundary defers during maintenance", prev: base, newMin: 1000 + clientBlockCount, newMax: 2000 + clientBlockCount, reanchorBlockCount: clientBlockCount, deferred: true},
		{name: "the network window rolls past the client cadence", prev: networkBase, newMin: networkBase.minBlockNumber + clientBlockCount, newMax: networkBase.maxBlockNumber + clientBlockCount, reanchorBlockCount: networkBlockCount, periodicReanchorAllowed: true},
		{name: "just below network cadence rolls", prev: networkBase, newMin: networkBase.minBlockNumber + networkBlockCount - 1, newMax: networkBase.maxBlockNumber + networkBlockCount - 1, reanchorBlockCount: networkBlockCount, periodicReanchorAllowed: true},
		{name: "network cadence boundary reanchors when quiet", prev: networkBase, newMin: networkBase.minBlockNumber + networkBlockCount, newMax: networkBase.maxBlockNumber + networkBlockCount, reanchorBlockCount: networkBlockCount, periodicReanchorAllowed: true, recompute: true},
		{name: "no cadence never reanchors for age", prev: networkBase, newMin: networkBase.minBlockNumber + networkBlockCount, newMax: networkBase.maxBlockNumber + networkBlockCount, periodicReanchorAllowed: true},
		{name: "backward max ignores maintenance", prev: base, newMin: 999, newMax: 1999, recompute: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recompute, deferred := reliabilityRunningNeedsRecompute(
				test.prev,
				test.newMin,
				test.newMax,
				test.reanchorBlockCount,
				test.periodicReanchorAllowed,
			)
			if recompute != test.recompute || deferred != test.deferred {
				t.Fatalf(
					"decision = (recompute=%t deferred=%t), want (recompute=%t deferred=%t)",
					recompute,
					deferred,
					test.recompute,
					test.deferred,
				)
			}
		})
	}
}

// A new CREATE INDEX CONCURRENTLY can finish its table scan before an optional
// reliability re-anchor that starts moments later. The re-anchor then owns an
// older snapshot and prevents index validation until its full-window scan ends.
func TestReliabilityRunningReanchorDefersForNewConcurrentIndex(t *testing.T) {
	if reliabilityRunningReanchorAllowedForMaintenance(false, true, false) {
		t.Fatal("new concurrent index build allowed an optional reliability re-anchor")
	}
}

// An index build waiting on an old snapshot in another database cannot wait
// on this database's full-window scan, so it leaves the optional re-anchor
// allowed; the same build in this database still defers it. Each build is held
// by a repeatable read snapshot until the gate has been read.
func TestReliabilityRunningReanchorIgnoresAnotherDatabasesIndexBuild(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		reanchorAllowed := func() (allowed bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				allowed = reliabilityRunningPeriodicReanchorAllowed(ctx, tx)
			}, server.TxReadCommitted, server.OptNoRetry())
			return
		}
		if !reanchorAllowed() {
			t.Fatal("fixture deferred the optional re-anchor before any index build")
		}
		otherDatabase := fmt.Sprintf("test_%d_%x", server.NowUtc().UnixMilli(), server.NewId().Bytes())
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `CREATE DATABASE `+otherDatabase))
		}, server.OptReadWrite())
		defer server.Db(context.WithoutCancel(ctx), func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(context.WithoutCancel(ctx), `DROP DATABASE IF EXISTS `+otherDatabase+` WITH (FORCE)`))
		}, server.OptReadWrite())
		// Holds a concurrent index build in its old-snapshot wait in database,
		// or in this test's database when database is empty.
		holdIndexBuild := func(database string) (release func()) {
			connect := func() *pgx.Conn {
				var config *pgx.ConnConfig
				server.Db(ctx, func(conn server.PgConn) {
					config = conn.Conn().Config().Copy()
				})
				if database != "" {
					config.Database = database
				}
				conn, err := pgx.ConnectConfig(ctx, config)
				server.Raise(err)
				return conn
			}
			snapshotConn, buildConn := connect(), connect()
			table := fmt.Sprintf("synthetic_reanchor_build_%x", server.NewId().Bytes())
			server.RaisePgResult(snapshotConn.Exec(ctx, `CREATE TABLE `+table+` (value integer)`))
			snapshot, err := snapshotConn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			server.Raise(err)
			var count int
			server.Raise(snapshot.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&count))
			buildPid := buildConn.PgConn().PID()
			built := make(chan error, 1)
			go func() {
				_, err := buildConn.Exec(ctx, `CREATE INDEX CONCURRENTLY `+table+`_value ON `+table+` (value)`)
				built <- err
			}()
			release = func() {
				server.Raise(snapshot.Rollback(ctx))
				if err := <-built; err != nil {
					t.Error("held index build failed", err)
				}
				buildConn.Close(context.WithoutCancel(ctx))
				snapshotConn.Close(context.WithoutCancel(ctx))
			}
			// the build cannot finish while the snapshot is held, so it stays
			// in its old-snapshot wait until release
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var waiting bool
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index
						WHERE pid = $1 AND phase = 'waiting for old snapshots')`, buildPid).Scan(&waiting))
				})
				if waiting {
					return release
				}
				select {
				case err := <-built:
					t.Fatal("index build finished before its held snapshot", err)
				case <-ctx.Done():
					t.Fatal("index build did not reach its old-snapshot wait", ctx.Err())
				case <-tick.C:
				}
			}
		}

		release := holdIndexBuild(otherDatabase)
		allowed := reanchorAllowed()
		release()
		if !allowed {
			t.Fatal("another database's index build deferred the optional re-anchor")
		}
		release = holdIndexBuild("")
		allowed = reanchorAllowed()
		release()
		if allowed {
			t.Fatal("this database's index build did not defer the optional re-anchor")
		}
	})
}

// Small routine vacuums should not suppress the periodic correction. The live
// catalog query classifies only vacuums older than the established-work floor.
func TestReliabilityRunningReanchorAllowsBriefVacuum(t *testing.T) {
	if !reliabilityRunningReanchorAllowedForMaintenance(false, false, false) {
		t.Fatal("brief vacuum suppressed an optional reliability re-anchor")
	}
	if reliabilityRunningReanchorAllowedForMaintenance(true, false, false) {
		t.Fatal("established vacuum allowed an optional reliability re-anchor")
	}
}

func TestReliabilityRunningReanchorDefersForBackupWithoutSuppressingRepair(t *testing.T) {
	allowed := reliabilityRunningReanchorAllowedForMaintenance(false, false, true)
	if allowed {
		t.Fatal("logical backup allowed an optional full-window re-anchor")
	}
	base := reliabilityRunningWindow{
		exists: true, minBlockNumber: 1000, maxBlockNumber: 2000, lastRecomputeBlock: 2000,
		degradedClassificationVersion:           reliabilityDegradedClassificationVersion,
		degradedClassificationWriteTokenPresent: true,
	}
	reanchorBlockCount := clientReliabilityRunningLookbacks()[0].reanchorBlockCount
	newMin, newMax := base.minBlockNumber+reanchorBlockCount, base.maxBlockNumber+reanchorBlockCount
	if recompute, deferred := reliabilityRunningNeedsRecompute(base, newMin, newMax, reanchorBlockCount, allowed); recompute || !deferred {
		t.Fatalf("optional backup decision=(%t,%t), want (false,true)", recompute, deferred)
	}
	for _, mutation := range []struct {
		name   string
		change func(*reliabilityRunningWindow)
	}{
		{"bootstrap", func(w *reliabilityRunningWindow) { w.exists = false }},
		{"classification", func(w *reliabilityRunningWindow) { w.degradedClassificationVersion = 0 }},
		{"writer token", func(w *reliabilityRunningWindow) { w.degradedClassificationWriteTokenPresent = false }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			prev := base
			mutation.change(&prev)
			if recompute, deferred := reliabilityRunningNeedsRecompute(prev, newMin, newMax, reanchorBlockCount, allowed); !recompute || deferred {
				t.Fatalf("mandatory backup decision=(%t,%t), want (true,false)", recompute, deferred)
			}
		})
	}
	for _, bounds := range [][2]int64{{999, 2001}, {1001, 1999}} {
		if recompute, deferred := reliabilityRunningNeedsRecompute(base, bounds[0], bounds[1], reanchorBlockCount, allowed); !recompute || deferred {
			t.Fatalf("backwards backup decision=(%t,%t), want (true,false)", recompute, deferred)
		}
	}
	if recompute, deferred := reliabilityRunningNeedsRecompute(base, newMin, newMax, reanchorBlockCount, true); !recompute || deferred {
		t.Fatalf("post-backup decision=(%t,%t), want (true,false)", recompute, deferred)
	}
}

// A current writer can finish one lookback while older Taskworkers are still
// eligible to claim the next recurring task. The old UPSERT does not mention
// either migration column. Prove the database guard resets version 1 even when
// that legacy write repeats identical bounds, then prove the decision forces a
// re-anchor and a current writer can publish a fresh token/version again.
func TestReliabilityRunningVersionGuardDetectsLegacyWriter(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		const lookbackIndex = 2
		const minBlock = int64(1000)
		const maxBlock = int64(1721)

		server.Tx(ctx, func(tx server.PgTx) {
			writeReliabilityRunningWindow(
				ctx,
				tx,
				lookbackIndex,
				minBlock,
				maxBlock,
				maxBlock,
			)
		})
		current := testingReadRunningWindow(ctx, lookbackIndex)
		currentToken := testingReadRunningWindowWriteToken(ctx, lookbackIndex)
		if current.degradedClassificationVersion != reliabilityDegradedClassificationVersion ||
			!current.degradedClassificationWriteTokenPresent ||
			currentToken == "" {
			t.Fatalf("current writer did not publish guarded version: window=%+v token_present=%t", current, currentToken != "")
		}

		server.Tx(ctx, func(tx server.PgTx) {
			// This is the exact pre-migration column list and conflict update. The
			// identical bounds are intentional: value comparison cannot detect it.
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO client_reliability_running_window (
					lookback_index, min_block_number, max_block_number, last_recompute_block
				 ) VALUES ($1, $2, $3, $4)
				 ON CONFLICT (lookback_index) DO UPDATE SET
					min_block_number = EXCLUDED.min_block_number,
					max_block_number = EXCLUDED.max_block_number,
					last_recompute_block = EXCLUDED.last_recompute_block`,
				lookbackIndex,
				minBlock,
				maxBlock,
				maxBlock,
			))
		})
		legacy := testingReadRunningWindow(ctx, lookbackIndex)
		legacyToken := testingReadRunningWindowWriteToken(ctx, lookbackIndex)
		if legacy.degradedClassificationVersion != 0 {
			t.Fatalf("legacy write retained trusted classification version: %+v", legacy)
		}
		if !legacy.degradedClassificationWriteTokenPresent {
			t.Fatalf("legacy write removed the prior token instead of revoking version: %+v", legacy)
		}
		if legacyToken != currentToken {
			t.Fatalf("legacy write unexpectedly rotated token: before=%q after=%q", currentToken, legacyToken)
		}
		recompute, deferred := reliabilityRunningNeedsRecompute(
			legacy,
			minBlock,
			maxBlock,
			0,
			false,
		)
		if !recompute || deferred {
			t.Fatalf("legacy marker decision=(recompute=%t deferred=%t), want (true false)", recompute, deferred)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			writeReliabilityRunningWindow(
				ctx,
				tx,
				lookbackIndex,
				minBlock,
				maxBlock,
				maxBlock,
			)
		})
		recovered := testingReadRunningWindow(ctx, lookbackIndex)
		recoveredToken := testingReadRunningWindowWriteToken(ctx, lookbackIndex)
		if recovered.degradedClassificationVersion != reliabilityDegradedClassificationVersion ||
			!recovered.degradedClassificationWriteTokenPresent ||
			recoveredToken == "" || recoveredToken == currentToken {
			t.Fatalf(
				"current rewrite did not restore guarded generation: window=%+v token_present=%t token_rotated=%t",
				recovered,
				recoveredToken != "",
				recoveredToken != currentToken,
			)
		}
	})
}

// A task timeout used to roll back every lookback because all four running
// aggregates shared one transaction. Inject a failure immediately after the
// first per-lookback commit and prove that marker remains durable, then resume
// the same operation and finish the next lookback.
func TestClientReliabilityRunningCheckpointSurvivesLaterFailure(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		maxTime := server.NowUtc()
		lookbacks := reliabilityRunningLookbacks()[:2]
		sentinel := "synthetic failure after committed lookback"
		panicked := false

		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					panicked = true
					if recovered != sentinel {
						t.Fatalf("unexpected panic: %v", recovered)
					}
				}
			}()
			updateClientReliabilityRunningCheckpointed(
				ctx,
				maxTime,
				lookbacks,
				func(lb reliabilityRunningLookback) {
					if lb.lookbackIndex == lookbacks[0].lookbackIndex {
						panic(sentinel)
					}
				},
			)
		}()
		if !panicked {
			t.Fatal("synthetic later-step failure did not fire")
		}

		first := testingReadRunningWindow(ctx, lookbacks[0].lookbackIndex)
		second := testingReadRunningWindow(ctx, lookbacks[1].lookbackIndex)
		if !first.exists {
			t.Fatal("first lookback checkpoint rolled back after later failure")
		}
		if second.exists {
			t.Fatalf("second lookback unexpectedly ran before injected failure: %+v", second)
		}

		updateClientReliabilityRunningCheckpointed(ctx, maxTime, lookbacks, nil)
		second = testingReadRunningWindow(ctx, lookbacks[1].lookbackIndex)
		if !second.exists {
			t.Fatal("retry did not resume and commit the remaining lookback")
		}
	})
}

// TestClientReliabilityRunningRollingEquivalence is the correctness proof for the
// rolling incremental reliability-score maintenance: driving the running sums
// forward block-by-block (the ROLLING path) produces the exact same client
// scores (#1) and network-window scores (#3) as a single FULL RECOMPUTE of the
// same final window. It also proves the add-then-subtract cancellation: a client
// whose only reported block has slid out of the short window (via the SUBTRACT
// path during a roll) is gone, exactly as a recompute that never counted it.
func TestClientReliabilityRunningRollingEquivalence(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		us := &Location{
			LocationType: LocationTypeCity,
			City:         "us_city",
			Region:       "us_region",
			Country:      "United States",
			CountryCode:  "us",
		}
		ca := &Location{
			LocationType: LocationTypeCity,
			City:         "ca_city",
			Region:       "ca_region",
			Country:      "Canada",
			CountryCode:  "ca",
		}
		CreateLocation(ctx, us)
		CreateLocation(ctx, ca)

		networkA := server.NewId()
		networkB := server.NewId()

		clientA1 := server.NewId()
		clientA2 := server.NewId()
		clientA3 := server.NewId()
		clientB1 := server.NewId()

		// A1 and A2 share one ip -> valid_client_count = 2 (each contributes 1/2
		// per block). A3 is alone on its ip. B1 is a different network/country.
		hashA12 := testingConnectClientWithLocation(ctx, t, networkA, clientA1, "192.0.2.1:20001", us)
		testingConnectClientWithLocation(ctx, t, networkA, clientA2, "192.0.2.1:20002", us)
		hashA3 := testingConnectClientWithLocation(ctx, t, networkA, clientA3, "192.0.2.17:20003", us)
		hashB1 := testingConnectClientWithLocation(ctx, t, networkB, clientB1, "192.0.2.33:20004", ca)

		stats := &ClientReliabilityStats{
			ConnectionEstablishedCount: 1,
			ProvideEnabledCount:        1,
			ReceiveMessageCount:        1,
			ReceiveByteCount:           1024,
			SendMessageCount:           1,
			SendByteCount:              1024,
		}

		// K blocks of data. A1, A2, B1 report in every block; A3 reports only in
		// block a3Block, so it enters the short window during the rolling drive and
		// then slides out (exercising the subtract path).
		const k = 24
		const a3Block = 10
		startTime := server.NowUtc()
		blockTime := func(i int) time.Time {
			return startTime.Add(time.Duration(i) * ReliabilityBlockDuration)
		}

		for i := 0; i < k; i += 1 {
			AddClientReliabilityStats(ctx, networkA, clientA1, hashA12, blockTime(i), stats)
			AddClientReliabilityStats(ctx, networkA, clientA2, hashA12, blockTime(i), stats)
			AddClientReliabilityStats(ctx, networkB, clientB1, hashB1, blockTime(i), stats)
		}
		AddClientReliabilityStats(ctx, networkA, clientA3, hashA3, blockTime(a3Block), stats)

		// populate network_client_location_reliability for the connected clients
		// (the score writers join it at write time for location; it is maintained
		// separately from the score/running tables, exactly as UpdateReliabilities
		// does in production). All four clients are connected with one ip and one
		// location, so all four are location-valid.
		UpdateClientLocationReliabilities(ctx, startTime, blockTime(k))

		// ROLLING: drive maxTime forward one block at a time. The first call (no
		// prior running window) recomputes; every later call rolls the window
		// forward by the entering/leaving blocks. The short lookback (5 blocks)
		// slides across the data, so A3's single block enters and then leaves.
		const firstM = a3Block // first window already contains A3's block
		const lastM = k - 1
		for m := firstM; m <= lastM; m += 1 {
			maxTime := blockTime(m)
			UpdateClientReliabilityScores(ctx, maxTime, false)
			UpdateNetworkReliabilityWindowScores(ctx, maxTime, false)
		}
		finalMaxTime := blockTime(lastM)

		// Prove the drive actually ROLLED (did not just recompute every step): the
		// last-recompute marker for the short lookback must still sit at the first
		// call's max, well below the current window max.
		lookback0Window := testingReadRunningWindow(ctx, 0)
		connect.AssertEqual(t, lookback0Window.exists, true)
		if !(lookback0Window.lastRecomputeBlock < lookback0Window.maxBlockNumber) {
			t.Fatalf(
				"expected rolling (lastRecomputeBlock < maxBlockNumber), got window=%+v -- the drive recomputed every step and did not exercise the rolling path",
				lookback0Window,
			)
		}

		rollingClientScores := testingSnapshotClientScores(ctx)
		rollingWindowScores := testingSnapshotWindowScores(ctx)

		// A3's only block (block 10) has slid out of the short (5-block) window by
		// the final step, so it must be gone from lookback 0 -- removed by the
		// SUBTRACT path during a roll, not just excluded by a recompute. It is
		// still inside the 60-block lookback 1, so it must still have a score there.
		if _, ok := rollingClientScores[fmt.Sprintf("0:%s", clientA3)]; ok {
			t.Fatalf("clientA3 should have left the short lookback-0 window (add-then-subtract must cancel), but a score row remains")
		}
		if _, ok := rollingClientScores[fmt.Sprintf("1:%s", clientA3)]; !ok {
			t.Fatalf("clientA3 should still be inside the longer lookback-1 window")
		}

		// FORCE FULL RECOMPUTE of the same final window: push the recompute marker
		// far enough back that the next checkpoint re-anchors every lookback with a
		// fresh full scan of [min, max) instead of rolling. The score transactions
		// leave that optional re-anchor to the checkpoint.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE client_reliability_running_window SET last_recompute_block = last_recompute_block - $1`,
				networkReliabilityRunningLookback().reanchorBlockCount+1000,
			))
		})
		UpdateClientReliabilityScoresCheckpointed(ctx, finalMaxTime)
		UpdateNetworkReliabilityRunningCheckpointed(ctx, finalMaxTime)
		UpdateNetworkReliabilityWindowScores(ctx, finalMaxTime, false)

		// the marker moved forward again to the window max -> that pass recomputed
		recomputedWindow := testingReadRunningWindow(ctx, 0)
		connect.AssertEqual(t, recomputedWindow.lastRecomputeBlock, recomputedWindow.maxBlockNumber)

		recomputeClientScores := testingSnapshotClientScores(ctx)
		recomputeWindowScores := testingSnapshotWindowScores(ctx)

		// EQUIVALENCE: rolling == recompute for both score tables.
		testingAssertScoresEquivalent(t, "client scores", rollingClientScores, recomputeClientScores)
		testingAssertScoresEquivalent(t, "network window scores", rollingWindowScores, recomputeWindowScores)

		// sanity on the actual values of the final short window: A1 and B1 both
		// reported in every block of the window, so their independent counts match;
		// A1 shares its ip with A2 (valid_client_count 2) so its per-block
		// reliability is exactly 1/2 of independent, while B1 is alone so its
		// reliability equals its independent count. 1.0 and 0.5 are exactly
		// representable, so rolling and recompute agree bit-for-bit.
		eps := 1e-9
		a1 := recomputeClientScores[fmt.Sprintf("0:%s", clientA1)]
		b1 := recomputeClientScores[fmt.Sprintf("0:%s", clientB1)]
		if a1.IndependentReliabilityScore <= 0 {
			t.Fatalf("clientA1 lookback0 has no data: %+v", a1)
		}
		if math.Abs(a1.IndependentReliabilityScore-b1.IndependentReliabilityScore) > eps {
			t.Fatalf("clientA1 and clientB1 reported every block, so independent counts should match: a1=%+v b1=%+v", a1, b1)
		}
		if math.Abs(a1.ReliabilityScore-a1.IndependentReliabilityScore/2) > eps {
			t.Fatalf("clientA1 shares its ip so reliability should be half of independent: %+v", a1)
		}
		if math.Abs(b1.ReliabilityScore-b1.IndependentReliabilityScore) > eps {
			t.Fatalf("clientB1 is alone on its ip so reliability should equal independent: %+v", b1)
		}
	})
}

// A fleet-wide step down can make a moving 12-hour median flip hours after the
// event. The old classifier then put previously omitted blocks back into the
// denominator without putting them back into the materialized running sum.
// This compact 61-block fixture reproduces that boundary: 41 healthy blocks
// followed by 31 low blocks, with the score first anchored after 20 low blocks
// and then rolled across the median flip. Rolling and a fresh re-anchor must
// both retain a perfect provider weight because the one client reported in
// every non-excused block.
func TestReliabilityRunningKeepsDegradedClassificationAcrossMedianFlip(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		location := &Location{
			LocationType: LocationTypeCity,
			City:         "median_flip_city",
			Region:       "median_flip_region",
			Country:      "Median Flip Country",
			CountryCode:  "mf",
		}
		CreateLocation(ctx, location)

		networkId := server.NewId()
		clientId := server.NewId()
		clientAddressHash := testingConnectClientWithLocation(
			ctx,
			t,
			networkId,
			clientId,
			"192.0.2.44:20001",
			location,
		)

		stats := &ClientReliabilityStats{
			ConnectionEstablishedCount: 1,
			ProvideEnabledCount:        1,
			ReceiveMessageCount:        1,
		}
		startTime := server.NowUtc().UTC().Truncate(ReliabilityBlockDuration).Add(-24 * time.Hour)
		blockTime := func(i int) time.Time {
			return startTime.Add(time.Duration(i) * ReliabilityBlockDuration)
		}

		const blockCount = 72
		for i := 0; i < blockCount; i++ {
			AddClientReliabilityStats(
				ctx,
				networkId,
				clientId,
				clientAddressHash,
				blockTime(i),
				stats,
			)
		}
		UpdateClientLocationReliabilities(ctx, startTime, blockTime(blockCount))

		startBlock := reliabilityBlockNumber(startTime)
		server.Tx(ctx, func(tx server.PgTx) {
			server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
				for i := 0; i < blockCount; i++ {
					validClientCount := int64(1000)
					if 41 <= i {
						validClientCount = 300
					}
					batch.Queue(
						`INSERT INTO client_reliability_block (block_number, client_count, valid_client_count)
						 VALUES ($1, $2, $3)`,
						startBlock+int64(i),
						1200,
						validClientCount,
					)
				}
			})
		})

		// [0,61): 41 high blocks and 20 locally degraded blocks.
		UpdateClientReliabilityScores(ctx, blockTime(60), false)
		initial := testingSnapshotClientScores(ctx)[fmt.Sprintf("1:%s", clientId)]
		if math.Abs(initial.IndependentReliabilityWeight-1) > 1e-9 {
			t.Fatalf("initial anchored weight = %v, want 1: %+v", initial.IndependentReliabilityWeight, initial)
		}

		// [11,72): 30 high blocks, 30 blocks that retain their degraded
		// classification, and one low block after the trailing median adapts.
		UpdateClientReliabilityScores(ctx, blockTime(71), false)
		rolling := testingSnapshotClientScores(ctx)[fmt.Sprintf("1:%s", clientId)]
		if math.Abs(rolling.IndependentReliabilityWeight-1) > 1e-9 {
			t.Fatalf("rolling weight crossed the median flip = %v, want 1: %+v", rolling.IndependentReliabilityWeight, rolling)
		}

		window := testingReadRunningWindow(ctx, 1)
		if window.degradedClassificationVersion != reliabilityDegradedClassificationVersion {
			t.Fatalf("classification version = %d, want %d", window.degradedClassificationVersion, reliabilityDegradedClassificationVersion)
		}
		if !(window.lastRecomputeBlock < window.maxBlockNumber) {
			t.Fatalf("fixture did not exercise rolling state: %+v", window)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE client_reliability_running_window
				 SET last_recompute_block = last_recompute_block - $1
				 WHERE lookback_index = 1`,
				networkReliabilityRunningLookback().reanchorBlockCount+1000,
			))
		})
		// the checkpoint owns the optional re-anchor
		UpdateClientReliabilityScoresCheckpointed(ctx, blockTime(71))
		recomputed := testingSnapshotClientScores(ctx)[fmt.Sprintf("1:%s", clientId)]
		testingAssertScoreEq(t, "median-flip rolling/recompute", rolling, recomputed)
	})
}
