package model

// `bringyourctl network reindex-names` (network_name_index_backfill.go). The
// near-duplicate name rule (networkNameNearAnotherNetwork) sees only the names
// in the network name search, and renames before IndexNetworkNameInTx left a
// network's entry on its old name, or none: the rule missed the network's
// current name, so another network could take a name one character from it.
// The backfill indexes each such network under its current name with the
// database write of the rename's IndexNetworkNameInTx, and leaves the networks
// no path indexes. Each DB test uses an in-memory network name search that never
// loads or polls (Testing_InMemoryNetworkNameSearch), so the rule sees exactly
// the entries the test writes; the rule after the backfill is read through an
// in-memory index loaded afresh from the database, as every process's index is
// once it has taken the update log (withLoadedNetworkNameSearch).

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	bip39 "github.com/tyler-smith/go-bip39"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/search"
	"github.com/urnetwork/server/v2026/session"
)

// Small ranges and batches, so a census reads several ranges and an apply
// writes several batches, with no pauses.
func testNetworkNameIndexBackfillSettings() *NetworkNameIndexBackfillSettings {
	settings := DefaultNetworkNameIndexBackfillSettings()
	settings.ScanSize = 2
	settings.ScanPause = 0
	settings.BatchSize = 2
	settings.BatchPause = 0
	return settings
}

// Renames the network as the renames before IndexNetworkNameInTx did: the
// name only, the search left as it was.
func renameNetworkByOldPath(ctx context.Context, networkId server.Id, networkName string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network SET network_name = $2 WHERE network_id = $1`,
			networkId,
			networkName,
		))
	})
}

// A network whose admin user has the auth type and no sign-in rows: shaped as
// the seedphrase sign-up and the prober make theirs (seedphrase), and the
// sim-latency fleet its own (guest), as far as the backfill's class reads them.
func createNetworkWithAdminAuthType(ctx context.Context, networkId server.Id, networkName string, authType AuthType) (userId server.Id) {
	userId = server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, $2, $3)`,
			userId,
			networkName,
			authType,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
			networkId,
			networkName,
			userId,
		))
	})
	return
}

// The network's stored entries in the network name search, as value variant ->
// alias -> value.
func networkNameStoredValues(ctx context.Context, networkId server.Id) (storedValues map[int]map[int]string) {
	server.Tx(ctx, func(tx server.PgTx) {
		storedValues = networkNameIndexStoredValuesInTx(ctx, tx, []server.Id{networkId})[networkId]
	})
	return
}

// Runs do with the network name search replaced by an in-memory index loaded
// afresh from the database: the index every process has once its poll has
// taken the update log, or after a restart.
func withLoadedNetworkNameSearch(ctx context.Context, do func()) {
	loadedSearch := search.NewSearchLocalWithDefaults(ctx, newNetworkNameSearchDb())
	defer loadedSearch.Close()
	loadedSearch.WaitForInitialSync(ctx)
	previousNetworkNameSearch := networkNameSearch
	networkNameSearch = func() *search.SearchLocal {
		return loadedSearch
	}
	defer func() {
		networkNameSearch = previousNetworkNameSearch
	}()
	do()
}

// The rows of the network's entry in the network name search, as text, in
// order: its search_value and search_projection rows and its update log record.
func networkNameIndexRows(ctx context.Context, networkId server.Id) []string {
	rows := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, sql := range []string{
			`SELECT 'value ' || value_variant || ' ' || alias || ' ' || value || ' ' || vlen FROM search_value WHERE realm = $1 AND value_id = $2`,
			`SELECT 'projection ' || dim || ' ' || elen || ' ' || dord || ' ' || dlen || ' ' || vlen || ' ' || value_variant || ' ' || alias FROM search_projection WHERE realm = $1 AND value_id = $2`,
			`SELECT 'update ' || COALESCE(value_variant::text, '') || ' ' || COALESCE(value, '') || ' ' || remove FROM search_value_update WHERE realm = $1 AND value_id = $2`,
		} {
			result, err := conn.Query(ctx, sql, newNetworkNameSearchDb().Realm(), networkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row string
					server.Raise(result.Scan(&row))
					rows = append(rows, row)
				}
			})
		}
	})
	slices.Sort(rows)
	return rows
}

// The network's record in the search's update log, the record every process's
// poll takes (search.SearchLocal): its update id and value. 0 and "" when it
// has none.
func networkNameUpdateRecord(ctx context.Context, networkId server.Id) (updateId int64, value string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT update_id, COALESCE(value, '') FROM search_value_update
				WHERE realm = $1 AND value_id = $2 AND value_variant = 0
			`,
			newNetworkNameSearchDb().Realm(),
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&updateId, &value))
			}
		})
	})
	return
}

// The root cause: a network renamed by a rename before renames reindexed, one
// created when network create indexed the request's text, and a seedphrase
// sign-up that claimed a name then are missed by the near-duplicate rule under
// their current names. The backfill indexes each one, after which the rule
// finds each one and the old entries are gone, in this process, in the
// database index loaded afresh and in the update log the other processes poll.
// A network indexed under its name already is not written, and a rerun writes
// nothing.
func TestNetworkNameIndexBackfillIndexesNetworksTheSearchMissed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()
		settings := testNetworkNameIndexBackfillSettings()

		// renamed by a rename that left the search on the name the network
		// was created with
		renamedId := server.NewId()
		Testing_CreateNetwork(ctx, renamedId, "backfill-created-name", server.NewId())
		networkNameSearch.Add(ctx, "backfill-created-name", renamedId, 0)
		renameNetworkByOldPath(ctx, renamedId, "backfill-renamed-name")

		// created when network create indexed the request's text, with spaces,
		// while the network stored dashes
		spacedId := server.NewId()
		Testing_CreateNetwork(ctx, spacedId, "backfill-spaced-name", server.NewId())
		networkNameSearch.Add(ctx, "Backfill Spaced Name", spacedId, 0)

		// a seedphrase sign-up, whose drawn name the sign-up does not index,
		// that claimed a name with a rename that indexed nothing
		claimedId := server.NewId()
		createNetworkWithAdminAuthType(ctx, claimedId, "abandon-ability-7", AuthTypeSeedphrase)
		renameNetworkByOldPath(ctx, claimedId, "backfill-claimed-name")

		// indexed under their names: as network create and every rename since
		// index them, and a name from before validation, which the search
		// normalizes
		currentId := server.NewId()
		Testing_CreateNetwork(ctx, currentId, "backfill-current-name", server.NewId())
		networkNameSearch.Add(ctx, "backfill-current-name", currentId, 0)
		legacyId := server.NewId()
		Testing_CreateNetwork(ctx, legacyId, "Backfill Légacy Name", server.NewId())
		networkNameSearch.Add(ctx, "Backfill Légacy Name", legacyId, 0)
		currentUpdateId, _ := networkNameUpdateRecord(ctx, currentId)
		legacyUpdateId, _ := networkNameUpdateRecord(ctx, legacyId)

		missed := []struct {
			name        string
			networkId   server.Id
			networkName string
			// one edit from the current name
			nearName string
			// the entry the search held
			oldName string
		}{
			{
				name:        "renamed",
				networkId:   renamedId,
				networkName: "backfill-renamed-name",
				nearName:    "backfill-renamed-namx",
				oldName:     "backfill-created-name",
			},
			{
				name:        "spaced",
				networkId:   spacedId,
				networkName: "backfill-spaced-name",
				nearName:    "backfill-spaced-namx",
				oldName:     "backfill spaced name",
			},
			{
				name:        "claimed",
				networkId:   claimedId,
				networkName: "backfill-claimed-name",
				nearName:    "backfill-claimed-namx",
			},
		}

		// the gap: the rule misses each current name
		for _, c := range missed {
			if networkNameNearAnotherNetwork(ctx, c.nearName, nil) {
				t.Fatalf("%s: before the backfill the rule already finds a name one edit from the current name", c.name)
			}
		}

		census, err := CensusNetworkNameIndex(ctx, nil, legacyId, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(census.NetworkIds, []server.Id{renamedId, spacedId, claimedId}) ||
			!slices.Equal(census.Classes, []NetworkNameIndexClass{NetworkNameIndexClassStale, NetworkNameIndexClassStale, NetworkNameIndexClassMissing}) {
			t.Fatalf("the census indexes %v as %v", census.NetworkIds, census.Classes)
		}
		wantCounts := map[NetworkNameIndexClass]int{
			NetworkNameIndexClassCurrent: 2,
			NetworkNameIndexClassStale:   2,
			NetworkNameIndexClassMissing: 1,
			NetworkNameIndexClassGuest:   0,
			NetworkNameIndexClassDrawn:   0,
			NetworkNameIndexClassProber:  0,
		}
		for class, count := range wantCounts {
			if census.ClassCounts[class] != count {
				t.Errorf("the census counts %d %s networks, want %d", census.ClassCounts[class], class, count)
			}
		}
		if census.ValueRowCount != 3 || census.UpdateRowCount != 3 {
			t.Errorf("the census writes %d search_value rows and %d update log records, want 3 and 3", census.ValueRowCount, census.UpdateRowCount)
		}

		result, err := ApplyNetworkNameIndexBackfill(ctx, nil, legacyId, census.Digest, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.IndexedCount != 3 || result.LastNetworkId == nil || *result.LastNetworkId != claimedId || result.StoppedAtMax {
			t.Fatalf("the apply indexed %d networks through %v (stopped at max %t), want 3 through the last", result.IndexedCount, result.LastNetworkId, result.StoppedAtMax)
		}
		// the rows the census said the apply writes
		missedIds := []server.Id{renamedId, spacedId, claimedId}
		for _, table := range []struct {
			name  string
			count int
		}{
			{"search_value", census.ValueRowCount},
			{"search_projection", census.ProjectionRowCount},
			{"search_value_update", census.UpdateRowCount},
		} {
			var count int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*) FROM `+table.name+` WHERE realm = $1 AND value_id = ANY($2::uuid[])`,
					newNetworkNameSearchDb().Realm(),
					missedIds,
				).Scan(&count))
			})
			if count != table.count {
				t.Errorf("the apply left %d %s rows, the census said %d", count, table.name, table.count)
			}
		}

		withLoadedNetworkNameSearch(ctx, func() {
			for _, c := range missed {
				// the rule finds the current name, and leaves the network's
				// own name to it
				if !networkNameNearAnotherNetwork(ctx, c.nearName, nil) {
					t.Errorf("%s: after the backfill the rule misses a name one edit from the current name", c.name)
				}
				if networkNameNearAnotherNetwork(ctx, c.nearName, &c.networkId) {
					t.Errorf("%s: the rule refuses the network a name one edit from its own", c.name)
				}
				if c.oldName != "" && networkNameNearAnotherNetwork(ctx, c.oldName, nil) {
					t.Errorf("%s: the rule still finds the old name", c.name)
				}
			}
		})
		for _, c := range missed {
			// the database index, loaded afresh as another process loads it,
			// holds the current name and not the old one
			if stored, loaded := networkNameIndexed(ctx, c.networkName, c.networkId); !stored || !loaded {
				t.Errorf("%s: the search holds the current name in the database %t and loaded in memory %t, want both", c.name, stored, loaded)
			}
			if c.oldName != "" {
				if stored, loaded := networkNameIndexed(ctx, c.oldName, c.networkId); stored || loaded {
					t.Errorf("%s: the search holds the old name in the database %t and loaded in memory %t, want neither", c.name, stored, loaded)
				}
			}
			// the update log the other processes poll holds the current name
			if _, value := networkNameUpdateRecord(ctx, c.networkId); value != search.NormalizeForSearch(c.networkName) {
				t.Errorf("%s: the update log holds %q", c.name, value)
			}
		}
		// the networks indexed under their names were not written
		if updateId, _ := networkNameUpdateRecord(ctx, currentId); updateId != currentUpdateId {
			t.Errorf("the current network's entry was written again: update %d, was %d", updateId, currentUpdateId)
		}
		if updateId, _ := networkNameUpdateRecord(ctx, legacyId); updateId != legacyUpdateId {
			t.Errorf("the legacy network's entry was written again: update %d, was %d", updateId, legacyUpdateId)
		}

		// a rerun finds nothing to index and writes nothing
		updateIds := map[server.Id]int64{}
		for _, c := range missed {
			updateIds[c.networkId], _ = networkNameUpdateRecord(ctx, c.networkId)
		}
		rerunCensus, err := CensusNetworkNameIndex(ctx, nil, legacyId, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rerunCensus.NetworkIds) != 0 || rerunCensus.ClassCounts[NetworkNameIndexClassCurrent] != 5 {
			t.Fatalf("the rerun's census indexes %v and counts %d current networks, want none and 5", rerunCensus.NetworkIds, rerunCensus.ClassCounts[NetworkNameIndexClassCurrent])
		}
		rerunResult, err := ApplyNetworkNameIndexBackfill(ctx, nil, legacyId, rerunCensus.Digest, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rerunResult.IndexedCount != 0 || rerunResult.LastNetworkId != nil {
			t.Fatalf("the rerun indexed %d networks through %v", rerunResult.IndexedCount, rerunResult.LastNetworkId)
		}
		for _, c := range missed {
			if updateId, _ := networkNameUpdateRecord(ctx, c.networkId); updateId != updateIds[c.networkId] {
				t.Errorf("%s: the rerun wrote the entry again: update %d, was %d", c.name, updateId, updateIds[c.networkId])
			}
		}
	})
}

// The backfill writes what the rename's IndexNetworkNameInTx writes for the
// same name, row for row: the entry, its projection rows and its update log
// record, for a validated name, a name from before validation with capitals,
// spaces and an accent, and over an entry under another name.
func TestNetworkNameIndexBackfillWritesTheRenamesRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		for _, networkName := range []string{"rows-equal-name-1", "Rows  Équal Name", "rows-equal-name-2"} {
			renamedId := server.NewId()
			backfilledId := server.NewId()
			for _, networkId := range []server.Id{renamedId, backfilledId} {
				// a stored name of its own: the rows under test are the ones
				// written for networkName
				Testing_CreateNetwork(ctx, networkId, "rows-network-"+networkId.String(), server.NewId())
				networkNameSearch.Add(ctx, "rows-earlier-name", networkId, 0)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				// the post moves this process's in-memory index only
				IndexNetworkNameInTx(ctx, tx, renamedId, networkName)
			})
			server.Tx(ctx, func(tx server.PgTx) {
				writeNetworkNameIndexInTx(ctx, tx, backfilledId, networkName)
			})
			renamedRows := networkNameIndexRows(ctx, renamedId)
			backfilledRows := networkNameIndexRows(ctx, backfilledId)
			if len(renamedRows) < 3 || !slices.Equal(renamedRows, backfilledRows) {
				t.Errorf("%q: the rename wrote\n%s\nand the backfill\n%s", networkName, strings.Join(renamedRows, "\n"), strings.Join(backfilledRows, "\n"))
			}
		}
	})
}

// The networks no path indexes stay as they are: guests (the retired guest
// sign-up, lag.dev's guests, the sim-latency fleet's networks), a seedphrase
// sign-up on the name it drew, and a prober's machine network. The same forms
// where a path did name or index the network are indexed: a chosen name of the
// drawn form, a seedphrase network named for another network's id, and a
// seedphrase network on a drawn name with an entry under another name.
func TestNetworkNameIndexBackfillLeavesTheNetworksNoPathIndexes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()
		settings := testNetworkNameIndexBackfillSettings()

		legacyGuestId := server.NewId()
		Testing_CreateLegacyGuestNetwork(ctx, legacyGuestId, server.NewId())
		lagGuest := CreateLagGuestNetwork(ctx, time.Now(), time.Now().Add(time.Hour))
		fleetId := server.NewId()
		createNetworkWithAdminAuthType(ctx, fleetId, fleetId.String(), AuthTypeGuest)
		drawnId := server.NewId()
		createNetworkWithAdminAuthType(ctx, drawnId, "zoo-abandon-99", AuthTypeSeedphrase)
		proberId := server.NewId()
		createNetworkWithAdminAuthType(ctx, proberId, proberNetworkNamePrefix+proberId.String(), AuthTypeSeedphrase)
		left := []server.Id{legacyGuestId, lagGuest.NetworkId, fleetId, drawnId, proberId}

		chosenDrawnFormId := server.NewId()
		Testing_CreateNetwork(ctx, chosenDrawnFormId, "zoo-abandon-98", server.NewId())
		otherProberFormId := server.NewId()
		createNetworkWithAdminAuthType(ctx, otherProberFormId, proberNetworkNamePrefix+server.NewId().String(), AuthTypeSeedphrase)
		drawnStaleId := server.NewId()
		createNetworkWithAdminAuthType(ctx, drawnStaleId, "zoo-abandon-97", AuthTypeSeedphrase)
		networkNameSearch.Add(ctx, "backfill-earlier-name", drawnStaleId, 0)

		census, err := CensusNetworkNameIndex(ctx, nil, drawnStaleId, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(census.NetworkIds, []server.Id{chosenDrawnFormId, otherProberFormId, drawnStaleId}) ||
			!slices.Equal(census.Classes, []NetworkNameIndexClass{NetworkNameIndexClassMissing, NetworkNameIndexClassMissing, NetworkNameIndexClassStale}) {
			t.Fatalf("the census indexes %v as %v", census.NetworkIds, census.Classes)
		}
		wantCounts := map[NetworkNameIndexClass]int{
			NetworkNameIndexClassCurrent: 0,
			NetworkNameIndexClassStale:   1,
			NetworkNameIndexClassMissing: 2,
			NetworkNameIndexClassGuest:   3,
			NetworkNameIndexClassDrawn:   1,
			NetworkNameIndexClassProber:  1,
		}
		for class, count := range wantCounts {
			if census.ClassCounts[class] != count {
				t.Errorf("the census counts %d %s networks, want %d", census.ClassCounts[class], class, count)
			}
		}

		result, err := ApplyNetworkNameIndexBackfill(ctx, nil, drawnStaleId, census.Digest, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.IndexedCount != 3 {
			t.Fatalf("the apply indexed %d networks, want 3", result.IndexedCount)
		}
		for _, networkId := range left {
			if storedValues := networkNameStoredValues(ctx, networkId); len(storedValues) != 0 {
				t.Errorf("the backfill indexed %s, which no path indexes", networkId)
			}
		}
		for networkId, networkName := range map[server.Id]string{
			chosenDrawnFormId: "zoo-abandon-98",
			drawnStaleId:      "zoo-abandon-97",
		} {
			if stored, loaded := networkNameIndexed(ctx, networkName, networkId); !stored || !loaded {
				t.Errorf("%s is indexed under its name in the database %t and loaded in memory %t, want both", networkId, stored, loaded)
			}
		}
	})
}

// A census that changed since the dry run is refused, and nothing is written:
// one of its networks was renamed through NetworkUpdate, which indexes the new
// name. A new dry run's digest applies to the networks as they are.
func TestNetworkNameIndexBackfillRefusesACensusThatChanged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()
		settings := testNetworkNameIndexBackfillSettings()

		renamedId := server.NewId()
		renamedUserId := server.NewId()
		Testing_CreateNetwork(ctx, renamedId, "refusal-created-name", renamedUserId)
		networkNameSearch.Add(ctx, "refusal-created-name", renamedId, 0)
		renameNetworkByOldPath(ctx, renamedId, "refusal-renamed-name")
		missingId := server.NewId()
		Testing_CreateNetwork(ctx, missingId, "refusal-missing-name", server.NewId())

		census, err := CensusNetworkNameIndex(ctx, nil, missingId, settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(census.NetworkIds, []server.Id{renamedId, missingId}) {
			t.Fatalf("the census indexes %v", census.NetworkIds)
		}

		// renamed again, through the rename that indexes the name
		updateResult, err := NetworkUpdate(
			NetworkUpdateArgs{
				NetworkName: "refusal-renamed-again",
			},
			session.Testing_CreateClientSession(ctx, &session.ByJwt{
				NetworkId: renamedId,
				UserId:    renamedUserId,
			}),
		)
		if err != nil || updateResult == nil || updateResult.Error != nil {
			t.Fatalf("the rename answered %+v, %v", updateResult, err)
		}

		result, err := ApplyNetworkNameIndexBackfill(ctx, nil, missingId, census.Digest, settings, nil)
		if !errors.Is(err, ErrNetworkNameIndexBackfillDigestMismatch) || result == nil || result.IndexedCount != 0 {
			t.Fatalf("the apply of the old digest answered %+v, %v", result, err)
		}
		if storedValues := networkNameStoredValues(ctx, missingId); len(storedValues) != 0 {
			t.Fatal("the refused apply indexed a network")
		}
		if !slices.Equal(result.Census.NetworkIds, []server.Id{missingId}) {
			t.Fatalf("the census as it is now indexes %v", result.Census.NetworkIds)
		}

		result, err = ApplyNetworkNameIndexBackfill(ctx, nil, missingId, result.Census.Digest, settings, nil)
		if err != nil || result.IndexedCount != 1 {
			t.Fatalf("the apply of the new digest answered %+v, %v", result, err)
		}
		if stored, loaded := networkNameIndexed(ctx, "refusal-missing-name", missingId); !stored || !loaded {
			t.Errorf("the missing network is indexed in the database %t and loaded in memory %t, want both", stored, loaded)
		}
		if stored, loaded := networkNameIndexed(ctx, "refusal-renamed-again", renamedId); !stored || !loaded {
			t.Errorf("the renamed network is indexed under its new name in the database %t and loaded in memory %t, want both", stored, loaded)
		}
	})
}

// The scope: the networks after `after` through `through` only, and an apply
// with MaxNetworks stops after that many. The scope a dry run takes when it is
// not given one ends SettleMargin before the database's now. Each transaction
// of a run has the settings' statement, lock and idle bounds.
func TestNetworkNameIndexBackfillScope(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restoreSearch := Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()
		settings := testNetworkNameIndexBackfillSettings()

		// minted 20 minutes ago, before the other networks
		settledId := server.ContractIdFloor(time.Now().Add(-20 * time.Minute))
		settledId[15] = 1
		Testing_CreateNetwork(ctx, settledId, "scope-settled-name", server.NewId())
		networkIds := []server.Id{}
		for _, networkName := range []string{"scope-first-name", "scope-second-name", "scope-third-name"} {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, networkName, server.NewId())
			networkIds = append(networkIds, networkId)
		}

		through, found, err := NetworkNameIndexBackfillDefaultThrough(ctx, settings)
		if err != nil || !found || through != settledId {
			t.Fatalf("the default scope ends at %s (found %t, %v), want the network created before the margin", through, found, err)
		}

		census, err := CensusNetworkNameIndex(ctx, &networkIds[0], networkIds[1], settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(census.NetworkIds, []server.Id{networkIds[1]}) {
			t.Fatalf("the census after the first through the second indexes %v", census.NetworkIds)
		}

		census, err = CensusNetworkNameIndex(ctx, nil, networkIds[2], settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		maxSettings := testNetworkNameIndexBackfillSettings()
		maxSettings.MaxNetworks = 3
		result, err := ApplyNetworkNameIndexBackfill(ctx, nil, networkIds[2], census.Digest, maxSettings, nil)
		if err != nil || result.IndexedCount != 3 || !result.StoppedAtMax || *result.LastNetworkId != networkIds[1] {
			t.Fatalf("the apply of at most 3 answered %+v, %v", result, err)
		}
		if storedValues := networkNameStoredValues(ctx, networkIds[2]); len(storedValues) != 0 {
			t.Fatal("the apply indexed past its maximum")
		}

		var statementTimeout, lockTimeout, idleTimeout string
		err = runNetworkNameIndexBackfillTx(ctx, DefaultNetworkNameIndexBackfillSettings(), func(tx server.PgTx) {
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT current_setting('statement_timeout'), current_setting('lock_timeout'), current_setting('idle_in_transaction_session_timeout')`,
			).Scan(&statementTimeout, &lockTimeout, &idleTimeout))
		}, server.TxReadCommitted)
		if err != nil || statementTimeout != "10s" || lockTimeout != "2s" || idleTimeout != "30s" {
			t.Fatalf("a run's transaction has statement_timeout %s, lock_timeout %s and idle_in_transaction_session_timeout %s (%v)", statementTimeout, lockTimeout, idleTimeout, err)
		}
	})
}

// Pure: the class of each kind of network.
func TestNetworkNameIndexClassOf(t *testing.T) {
	networkId := server.NewId()
	entry := func(value string) map[int]map[int]string {
		return map[int]map[int]string{0: {0: value}}
	}
	for _, c := range []struct {
		name          string
		networkName   string
		hasAdmin      bool
		adminAuthType AuthType
		stored        map[int]map[int]string
		class         NetworkNameIndexClass
	}{
		{"current", "class-current-name", true, AuthTypePassword, entry("class-current-name"), NetworkNameIndexClassCurrent},
		{"current, normalized", "Class Légacy Name", true, AuthTypePassword, entry("class legacy name"), NetworkNameIndexClassCurrent},
		{"stale", "class-renamed-name", true, AuthTypePassword, entry("class-created-name"), NetworkNameIndexClassStale},
		{"stale, the request's text", "class-spaced-name", true, AuthTypePassword, entry("class spaced name"), NetworkNameIndexClassStale},
		{"stale, not normalized", "class-upper-name", true, AuthTypePassword, entry("CLASS-UPPER-NAME"), NetworkNameIndexClassStale},
		{"stale, another variant", "class-variant-name", true, AuthTypePassword, map[int]map[int]string{0: {0: "class-variant-name"}, 1: {0: "class-variant-name"}}, NetworkNameIndexClassStale},
		{"stale, another alias", "class-alias-name", true, AuthTypePassword, map[int]map[int]string{0: {0: "class-alias-name", 1: "class"}}, NetworkNameIndexClassStale},
		{"stale, a seedphrase network's drawn name", "zoo-abandon-9", true, AuthTypeSeedphrase, entry("class-earlier-name"), NetworkNameIndexClassStale},
		{"missing", "class-missing-name", true, AuthTypePassword, nil, NetworkNameIndexClassMissing},
		{"missing, a seedphrase network's claimed name", "class-claimed-name", true, AuthTypeSeedphrase, nil, NetworkNameIndexClassMissing},
		{"missing, a chosen name of the drawn form", "zoo-abandon-9", true, AuthTypePassword, nil, NetworkNameIndexClassMissing},
		{"missing, named for another network's id", proberNetworkNamePrefix + server.NewId().String(), true, AuthTypeSeedphrase, nil, NetworkNameIndexClassMissing},
		{"guest", "g0123456789abcdef0123456789abcdef", true, AuthTypeGuest, nil, NetworkNameIndexClassGuest},
		{"no admin", "class-orphan-name", false, "", nil, NetworkNameIndexClassGuest},
		{"drawn", "zoo-abandon-9", true, AuthTypeSeedphrase, nil, NetworkNameIndexClassDrawn},
		{"drawn, 0", "zoo-abandon-0", true, AuthTypeSeedphrase, nil, NetworkNameIndexClassDrawn},
		{"not drawn, a leading zero", "zoo-abandon-09", true, AuthTypeSeedphrase, nil, NetworkNameIndexClassMissing},
		{"not drawn, 100", "zoo-abandon-100", true, AuthTypeSeedphrase, nil, NetworkNameIndexClassMissing},
		{"prober", proberNetworkNamePrefix + networkId.String(), true, AuthTypeSeedphrase, nil, NetworkNameIndexClassProber},
	} {
		class := networkNameIndexClassOf(networkId, c.networkName, c.hasAdmin, string(c.adminAuthType), c.stored)
		if class != c.class {
			t.Errorf("%s: the class is %s, want %s", c.name, class, c.class)
		}
		if class.Indexed() != (c.class == NetworkNameIndexClassStale || c.class == NetworkNameIndexClassMissing) {
			t.Errorf("%s: indexed %t", c.name, class.Indexed())
		}
	}
}

// Pure: every name the seedphrase sign-up draws has the drawn form, so the
// backfill leaves none of them: each BIP-39 English word is 3 to 8 lowercase
// letters, and the number is below 100 with no leading zero.
func TestDrawnNetworkNamePatternMatchesEveryDrawnName(t *testing.T) {
	for _, word := range bip39.GetWordList() {
		if len(word) < 3 || 8 < len(word) || strings.Trim(word, "abcdefghijklmnopqrstuvwxyz") != "" {
			t.Fatalf("the BIP-39 word %q is not 3 to 8 lowercase letters", word)
		}
	}
	for range 2000 {
		networkName, err := generateRandomNetworkName()
		if err != nil {
			t.Fatal(err)
		}
		if !drawnNetworkNamePattern.MatchString(networkName) {
			t.Fatalf("the drawn name %q does not have the drawn form", networkName)
		}
	}
}
