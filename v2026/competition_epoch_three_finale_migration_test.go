package server

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestCompetitionEpochThreeFinalePostgres(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		Db(tb.Context(), func(conn PgConn) {
			RaisePgResult(conn.Exec(tb.Context(), competitionEpochThreeFinaleFixtureSql+
				competitionEpochThreeFinaleSql+competitionEpochThreeFinaleAssertionsSql, pgx.QueryExecModeSimpleProtocol))
		}, OptReadWrite(), OptNoRetry())
	})
}

const competitionEpochThreeFinaleFixtureSql = `
CREATE TEMP TABLE competition_round(competition_id text NOT NULL, epoch_number integer NOT NULL, staging boolean NOT NULL);
`

const competitionEpochThreeFinaleAssertionsSql = `
INSERT INTO competition_round VALUES
 ('sim-latency-season-1',3,false),
 ('sim-latency-season-1',4,true),
 ('another-competition',4,false);
DO $test$
BEGIN
 BEGIN
  INSERT INTO competition_round VALUES ('sim-latency-season-1',4,false);
  RAISE EXCEPTION 'epoch 4 was admitted';
 EXCEPTION WHEN check_violation THEN
  IF SQLERRM <> 'the production sim-latency competition ended at epoch 3' THEN
   RAISE;
  END IF;
 END;
END $test$;
`

const competitionEpochThreeFinaleReviewAssertionsSql = `
DO $test$
DECLARE
 r uuid:='01a1f4d0-47c9-ac2d-ce45-55ef159a9b41';
 j text:='01a21712-aef2-fb67-3198-1cec20eef34a';
 d text:='b18415e123f50d48a7a716eac296ea4cba89bc1ec442d7050df93271dac8c332';
 imported timestamp:='2000-01-01 02:00:00';
 request jsonb;
 entry jsonb;
BEGIN
 SELECT s.request INTO request FROM synthetic_official_request s WHERE epoch=2;
 request:=request||jsonb_build_object('job_id',j,'expected_decision_sha256',d,'reviewer_model','gpt-6.2-astra','source_disposition','deferred');
 request:=jsonb_set(request,'{official_review_override,authorization_sha256}',to_jsonb(repeat('3',64)));
 request:=jsonb_set(request,'{official_review_override,completed_at}','"2000-01-01T01:45:00Z"');
 INSERT INTO competition_round
 SELECT r,'sim-latency-season-1',3,false,
  jsonb_set(jsonb_set(policy_json,'{automation_policy,environment}','"main"'),
   '{automation_policy,season_id}','"sim-latency-production-20261028-r2"')
 FROM competition_round WHERE epoch_number=2;
 SELECT seal_json->'entries'->0 INTO entry FROM competition_evaluation_seal WHERE round_id='00000000-0000-0000-0000-000000000102';
 INSERT INTO competition_evaluation_seal VALUES(r,jsonb_build_object(
  'seal_sha256','8d1402364c363664b873ad46173c1978f912b75340f660facf5b8ebd6c70c311',
  'publication_at','2000-01-01T01:00:00Z','baseline_sha256',request->>'baseline_sha256',
  'entries',jsonb_build_array(entry||jsonb_build_object('job_id',j))));
 INSERT INTO competition_reward_decision VALUES(r,1,jsonb_build_object('selected_job_id',j,'revision',1,'decision_sha256',d));
 INSERT INTO competition_supervisor_transition VALUES('main','sim-latency-season-1','sim-latency-production-20261028-r2',4,1,
  jsonb_build_object('state','winner_review_blocked','winner_review',jsonb_build_object(
   'round_id',r,'job_id',j,'reward_revision',1,'reward_decision_sha256',d,'deadline','2000-01-01T01:30:00Z')));
 IF NOT competition_epoch_three_finale_review_matches(r,request,imported)
  OR competition_epoch_three_finale_review_matches(r,request,imported-interval '1 hour')
  OR competition_epoch_three_finale_review_matches(r,jsonb_set(request,'{source_disposition}','"approved"'),imported)
  OR competition_official_review_request_authorized(r,request) THEN
  RAISE EXCEPTION 'finale identity, clock, source or authority predicate failed';
 END IF;
 PERFORM set_config('urnetwork.competition_official_review_actor','synthetic-operator',true);
 PERFORM set_config('urnetwork.competition_official_review_import_sha256',repeat('8',64),true);
 PERFORM set_config('urnetwork.competition_review_handoff_clock',imported::text,true);
 INSERT INTO competition_official_review_authorization
 VALUES(repeat('3',64),r,'synthetic-operator',repeat('8',64),jsonb_build_object('round_id',r,'review',request),imported);
 IF NOT competition_official_review_request_authorized(r,request)
  OR competition_official_review_request_authorized(r,jsonb_set(request,'{expected_revision}','2')) THEN
  RAISE EXCEPTION 'stored grant did not preserve exact finale request';
 END IF;
END $test$;
`
