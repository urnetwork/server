package server

import "strings"

func CompetitionEpochThreeFinaleMigrationVersions() (roundGuard, review int) {
	reviewSql := competitionEpochThreeFinaleReviewMigration()
	for i, migration := range migrations {
		if value, ok := migration.(*SqlMigration); ok {
			switch value.sql {
			case competitionEpochThreeFinaleSql:
				roundGuard = i + 1
			case reviewSql:
				review = i + 1
			}
		}
	}
	if roundGuard == 0 || review <= roundGuard {
		panic("finale migrations are not registered in order")
	}
	return
}

func CompetitionEpochThreeFinaleBodiesSql() (roundGuard, reviewMatch, requestAuthorized, authorizationGuard string) {
	body := func(sql, tag string) string {
		parts := strings.Split(sql, "$"+tag+"$")
		if len(parts) != 3 {
			panic("finale migration body absent or ambiguous: " + tag)
		}
		return parts[1]
	}
	review := competitionEpochThreeFinaleReviewMigration()
	return body(competitionEpochThreeFinaleSql, "finale"), body(review, "finale_review"),
		body(review, "official_authorized"), body(review, "official_grant")
}

// Reuse the exact official import gates for actor, digest, election and seal.
// The additional branch changes only which expired checkpoint is admissible.
func competitionEpochThreeFinaleReviewMigration() string {
	replace := func(sql, old, next string) string {
		if strings.Count(sql, old) != 1 {
			panic("finale review migration anchor absent or ambiguous")
		}
		return strings.Replace(sql, old, next, 1)
	}
	rewrite := func(tag, old, next string) string {
		parts := strings.Split(competitionOfficialReviewEpochTwoMigration(), "$"+tag+"$")
		if len(parts) != 3 || strings.Count(parts[1], old) != 1 {
			panic("finale review migration predecessor changed: " + tag)
		}
		start := strings.LastIndex(parts[0], "CREATE OR REPLACE FUNCTION")
		if start < 0 {
			panic("finale review migration function absent: " + tag)
		}
		return parts[0][start:] + "$" + tag + "$" + strings.Replace(parts[1], old, next, 1) + "$" + tag + "$;\n"
	}
	authorized := rewrite("official_authorized",
		"r.epoch_number IN (1,2) AND NOT r.staging",
		"r.epoch_number IN (1,2,3) AND NOT r.staging")
	authorized = replace(authorized,
		"ELSE competition_official_review_epoch_two_findings_valid(request) AND competition_official_review_epoch_two_binding(round_uuid,request,a.created_at)",
		"WHEN r.epoch_number=3 THEN competition_epoch_three_finale_review_matches(round_uuid,request,a.created_at) ELSE competition_official_review_epoch_two_findings_valid(request) AND competition_official_review_epoch_two_binding(round_uuid,request,a.created_at)")
	grant := rewrite("official_grant", "r.epoch_number NOT IN (1,2)", "r.epoch_number NOT IN (1,2,3)")
	grant = replace(grant,
		"ELSE competition_official_review_epoch_two_findings_valid(request) AND competition_official_review_epoch_two_binding(NEW.round_id,request,NEW.created_at)",
		"WHEN r.epoch_number=3 THEN competition_epoch_three_finale_review_matches(NEW.round_id,request,NEW.created_at) ELSE competition_official_review_epoch_two_findings_valid(request) AND competition_official_review_epoch_two_binding(NEW.round_id,request,NEW.created_at)")
	return competitionEpochThreeFinaleReviewSql + authorized + grant
}

const competitionEpochThreeFinaleReviewSql = `
SET LOCAL lock_timeout = '5s';
CREATE UNIQUE INDEX competition_epoch_three_finale_review_once
 ON competition_official_review_authorization(round_id)
 WHERE round_id='01a1f4d0-47c9-ac2d-ce45-55ef159a9b41'::uuid;

CREATE FUNCTION competition_epoch_three_finale_review_matches(round_uuid uuid,request jsonb,imported_at timestamp)
RETURNS boolean LANGUAGE sql STABLE AS $finale_review$
 SELECT COALESCE(EXISTS(
  SELECT 1 FROM competition_round r JOIN competition_evaluation_seal s USING(round_id)
  JOIN LATERAL(SELECT transition_json AS transition FROM competition_supervisor_transition
   WHERE environment='main' AND competition_id=r.competition_id
    AND season_id='sim-latency-production-20261028-r2' AND target_epoch=4
   ORDER BY revision DESC LIMIT 1) t ON true
  WHERE r.round_id=round_uuid AND round_uuid='01a1f4d0-47c9-ac2d-ce45-55ef159a9b41'::uuid
   AND r.epoch_number=3 AND NOT r.staging AND r.competition_id='sim-latency-season-1'
   AND r.policy_json->'automation_policy'->>'environment'='main'
   AND r.policy_json->'automation_policy'->>'season_id'='sim-latency-production-20261028-r2'
   AND s.seal_json->>'seal_sha256'='8d1402364c363664b873ad46173c1978f912b75340f660facf5b8ebd6c70c311'
   AND request->>'job_id'='01a21712-aef2-fb67-3198-1cec20eef34a'
   AND request->>'expected_revision'='1'
   AND request->>'expected_decision_sha256'='b18415e123f50d48a7a716eac296ea4cba89bc1ec442d7050df93271dac8c332'
   AND request->>'reward_disposition'='approved' AND request->>'source_disposition'='deferred'
   AND request->>'reviewer_model'='gpt-6.2-astra'
   AND competition_official_review_epoch_two_findings_valid(request)
   AND request->>'criteria_version'=r.policy_json->'automation_policy'->>'review_criteria_version'
   AND EXISTS(SELECT 1 FROM jsonb_array_elements(s.seal_json->'entries') e
    WHERE e->>'job_id'=request->>'job_id' AND e->>'state'='succeeded'
     AND (e->>'completed_at')::timestamp<=(request->'official_review_override'->>'completed_at')::timestamp)
   AND transition->>'state' IN ('winner_review_blocked','complete')
   AND transition->'winner_review'->>'round_id'=round_uuid::text
   AND transition->'winner_review'->>'job_id'=request->>'job_id'
   AND transition->'winner_review'->>'reward_revision'=request->>'expected_revision'
   AND transition->'winner_review'->>'reward_decision_sha256'=request->>'expected_decision_sha256'
   AND imported_at>=(transition->'winner_review'->>'deadline')::timestamp
 ),false);
$finale_review$;
`

// Fence the first production competition at the round table as well as in
// the supervisor. Older binaries and alternate round entry points must not
// be able to start a successor after the final result becomes public.
const competitionEpochThreeFinaleSql = `
SET LOCAL lock_timeout = '5s';

CREATE FUNCTION competition_epoch_three_finale_guard() RETURNS trigger
LANGUAGE plpgsql AS $finale$
BEGIN
 IF NOT NEW.staging AND NEW.competition_id='sim-latency-season-1' AND NEW.epoch_number>3 THEN
  RAISE EXCEPTION 'the production sim-latency competition ended at epoch 3'
   USING ERRCODE='check_violation';
 END IF;
 RETURN NEW;
END $finale$;

CREATE TRIGGER competition_epoch_three_finale_before_insert
 BEFORE INSERT ON competition_round
 FOR EACH ROW EXECUTE FUNCTION competition_epoch_three_finale_guard();
`
