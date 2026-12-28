package model

import (
	"context"
	"slices"

	"github.com/urnetwork/server/v2026"
)

// The ids of the location rows that the de-duplication merged away
// (location_deduplicate_model.go), each with the row it was merged into
// (server location_merge_schema.go).
//
// A device keeps the id of a place its user picked, and the server the places
// of hosted proxies, unique exits and agent keys, all as text that a merge does
// not rewrite. So an id is followed where it is asked for: a provider search
// follows the location directory's (findProviders2WithKeptLocations), and a
// read of a location row (GetLocations) and a draw of unique exits
// (drawUniqueExitCandidates) the table's own. An id that was never a
// location's is in neither and is answered as before.
//
// The rows merged before the table was added are not in it: their ids are only
// in the log lines of their merges. A process that runs before the table's
// migration answers every id as the releases without the table do, and merges
// nothing (locationReferenceDriftInTx).

// Whether the table is there. Not every service checks the database's migration
// head before it serves, so the reads of the table ask first.
func hasLocationMerges(ctx context.Context, conn server.PgConn) bool {
	exists := false
	server.Raise(conn.QueryRow(ctx, `SELECT to_regclass('location_merge') IS NOT NULL`).Scan(&exists))
	return exists
}

// Records the merged rows with the rows they are merged into, in the
// transaction that deletes them, or when a run finishes one that a version
// before the table left stopped after it deleted them. The ids that were merged
// into one of them before already name its kept row: they are repointed with
// every other reference (locationReferences). A pair whose kept row is gone is
// left out, so an id always leads to a row that exists.
func insertLocationMergesInTx(ctx context.Context, tx server.PgTx, memberIds []server.Id, canonicalIds []server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO location_merge (merged_id, location_id, merge_time)
			SELECT merged.member_id, merged.canonical_id, $3
			FROM unnest($1::uuid[], $2::uuid[]) AS merged(member_id, canonical_id)
			INNER JOIN location ON location.location_id = merged.canonical_id
			ON CONFLICT (merged_id) DO UPDATE SET
				location_id = EXCLUDED.location_id,
				merge_time = EXCLUDED.merge_time
		`,
		memberIds,
		canonicalIds,
		server.NowUtc(),
	))
}

// The kept row's id of each of the ids that was merged away. An id that was
// not is absent.
func getKeptLocationIds(ctx context.Context, locationIds []server.Id) map[server.Id]server.Id {
	keptLocationIds := map[server.Id]server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		if !hasLocationMerges(ctx, conn) {
			return
		}
		result, err := conn.Query(
			ctx,
			`SELECT merged_id, location_id FROM location_merge WHERE merged_id = ANY($1)`,
			locationIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var mergedId server.Id
				var locationId server.Id
				server.Raise(result.Scan(&mergedId, &locationId))
				keptLocationIds[mergedId] = locationId
			}
		})
	})
	return keptLocationIds
}

// Adds to each entry the ids that were merged into its row, for the directory's
// loads. A place the directory does not hold has no connected provider, so its
// merged ids are left out: neither its own id nor theirs finds one.
func addMergedLocationIds(ctx context.Context, conn server.PgConn, entries map[server.Id]*locationDirectoryEntry) {
	if !hasLocationMerges(ctx, conn) {
		return
	}
	locationIds := make([]server.Id, 0, len(entries))
	for locationId := range entries {
		locationIds = append(locationIds, locationId)
	}
	result, err := conn.Query(
		ctx,
		`SELECT merged_id, location_id FROM location_merge WHERE location_id = ANY($1)`,
		locationIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var mergedId server.Id
			var locationId server.Id
			server.Raise(result.Scan(&mergedId, &locationId))
			entry := entries[locationId]
			entry.MergedLocationIds = append(entry.MergedLocationIds, mergedId)
		}
	})
}

// The specs with each location that was merged away named by the row it was
// merged into. None is changed in place.
func keptLocationSpecs(specs []*ProviderSpec, keptLocationIds map[server.Id]server.Id) []*ProviderSpec {
	keptSpecs := slices.Clone(specs)
	for i, spec := range specs {
		if spec == nil || spec.LocationId == nil {
			continue
		}
		if keptLocationId, ok := keptLocationIds[*spec.LocationId]; ok {
			keptSpec := *spec
			keptSpec.LocationId = &keptLocationId
			keptSpecs[i] = &keptSpec
		}
	}
	return keptSpecs
}

// keptLocationSpecs by the table, for specs that the server stored.
func getKeptLocationSpecs(ctx context.Context, specs []*ProviderSpec) []*ProviderSpec {
	locationIds := []server.Id{}
	for _, spec := range specs {
		if spec != nil && spec.LocationId != nil {
			locationIds = append(locationIds, *spec.LocationId)
		}
	}
	if len(locationIds) == 0 {
		return specs
	}
	return keptLocationSpecs(specs, getKeptLocationIds(ctx, locationIds))
}

// The row each merged id leads to, as the process's location directory has it:
// from the directory's next load after a merge on, and empty before its first
// load. The load is left to the search's own read of the directory.
func directoryKeptLocationIds() map[server.Id]server.Id {
	if snapshot := currentLocationDirectory.snapshot.Load(); snapshot != nil {
		return snapshot.keptLocationIds
	}
	return nil
}

// The request as if it had named the row that each of its merged locations was
// merged into. The request is never changed in place.
func findProviders2WithKeptLocations(findProviders2 *FindProviders2Args) *FindProviders2Args {
	withKeptLocations := *findProviders2
	withKeptLocations.Specs = keptLocationSpecs(findProviders2.Specs, directoryKeptLocationIds())
	return &withKeptLocations
}
