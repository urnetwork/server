package monitor

import "github.com/urnetwork/server/v2026"

var competitionEpochThreeFinaleMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	roundVersion, reviewVersion := server.CompetitionEpochThreeFinaleMigrationVersions()
	roundGuard, reviewMatch, authorized, grant := server.CompetitionEpochThreeFinaleBodiesSql()
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(roundVersion, "epoch-three terminal round guard",
			snMainnetMigrationFunction("competition_epoch_three_finale_guard()", "trigger", "plpgsql", "v", false, roundGuard),
			snMainnetMigrationTrigger("competition_round", "competition_epoch_three_finale_before_insert", "competition_epoch_three_finale_guard", 7)),
		migrationCurrentSuffix(reviewVersion, "epoch-three exact final reward review",
			snMainnetMigrationFunction("competition_epoch_three_finale_review_matches(uuid,jsonb,timestamp without time zone)",
				"boolean", "sql", "s", false, reviewMatch, "round_uuid", "request", "imported_at"),
			snMainnetMigrationFunction("competition_official_review_request_authorized(uuid,jsonb)", "boolean", "sql", "s", false, authorized, "round_uuid", "request"),
			snMainnetMigrationFunction("competition_official_review_authorization_guard()", "trigger", "plpgsql", "v", false, grant),
			`EXISTS (SELECT 1 FROM pg_index i WHERE i.indexrelid=to_regclass('public.competition_epoch_three_finale_review_once')
			 AND i.indrelid=to_regclass('public.competition_official_review_authorization')
			 AND i.indisunique AND i.indisvalid AND i.indisready AND i.indimmediate
			 AND i.indnatts=1 AND pg_get_indexdef(i.indexrelid,1,true)='round_id'
			 AND pg_get_expr(i.indpred,i.indrelid)='(round_id = ''01a1f4d0-47c9-ac2d-ce45-55ef159a9b41''::uuid)')`),
	}
})
