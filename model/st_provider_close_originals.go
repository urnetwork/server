// The optional close component shares the exact original usage SQL statement.
// Bounded overflow omits the whole component; it never advertises a partial prefix.
package model

import "github.com/urfoundation/sn/payoutartifact"

// Each row costs at least 512 bytes against the 512 KiB window allowance, so
// 1025 rows prove overflow. Disjoint indexed prefixes can stop there; only a
// complete window is sorted and encoded. Usage itself still reads every owner.
// A window of more than MaxClosedWorkRecords owners never runs this statement:
// its census can hold no record, so the usage statement alone reads it.
//
// Once the evidence is partitioned by report_id (PARTITION-MAINTENANCE-PLAN.md
// C5), each contract's reports are read within the range of its report ids, so
// the read prunes to the partitions holding them. The contract's own receipts
// give that range exactly: every report retained beside a live contract has
// its receipt in contract_close_report (written in the same transaction,
// removed only with the contract), and a receipt carries the report id the
// client minted, whatever its clock. Its times alone could not bound the
// range: a client clock days off puts a report in another retained week, and
// the census must hold every report. A live contract with no receipts has no
// reports, and an archived one, whose receipts left with it, reads every
// partition. While the evidence is a plain table the bound could prune nothing,
// so every report of the contract is read, exactly as before.
//
// The user's reports are retained without the device (contract_user_cut.go). A
// contract that was open while that switch changed can have reports of one side
// in both forms, and a validator takes one side's reports from one client id:
// such a side is presented whole in the form without the device.
var stEpochProviderOriginalUsageSql = `
 WITH usage_rows AS MATERIALIZED (` + stEpochProviderUsageSql + `),
 window_rows AS MATERIALIZED (
  SELECT * FROM (
   (SELECT contract_id, 'credited'::text AS disposition, close_time, provider_usage FROM usage_rows LIMIT 1025)
   UNION ALL
   (SELECT contract_id, 'open'::text AS disposition, close_time, NULL::jsonb FROM transfer_contract
    WHERE outcome IS NULL AND create_time < $2 ORDER BY contract_id LIMIT 1025)
   UNION ALL
   (SELECT contract_id, 'unassigned_canceled'::text AS disposition, close_time, NULL::jsonb FROM transfer_contract
    WHERE outcome='canceled' AND close_time IS NULL ORDER BY close_time,contract_id LIMIT 1025)
   UNION ALL
   (SELECT contract_id, 'canceled'::text AS disposition, close_time, NULL::jsonb FROM transfer_contract
    WHERE outcome='canceled' AND $1<=close_time AND close_time<$2 ORDER BY close_time,contract_id LIMIT 1025)
  ) AS all_rows LIMIT 1025
 ), window_size AS MATERIALIZED (
  SELECT count(*) AS row_count,
    COALESCE(sum(512+octet_length(COALESCE(provider_usage::text,''))),0) AS byte_count FROM window_rows
 ), window_body AS MATERIALIZED (
  SELECT CASE WHEN row_count<=32768 AND byte_count<=524288
   THEN (SELECT jsonb_build_object('schema','urnetwork-closed-work-window-inventory-v1',
    'start',to_char($1::timestamp,'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    'end',to_char($2::timestamp,'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    'records',COALESCE(jsonb_agg(jsonb_build_object('contract_id',contract_id::text,'disposition',disposition,
       'closed_at',to_char(close_time,'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
       'original_snapshot',CASE WHEN provider_usage IS NULL THEN NULL ELSE encode(convert_to(provider_usage::text,'UTF8'),'base64') END)
      ORDER BY contract_id),'[]'::jsonb)) FROM window_rows)
   ELSE NULL END AS body FROM window_size
 )
 SELECT usage.*, CASE WHEN octet_length(combined.body)<=1048576 THEN combined.body ELSE originals.body END, false AS window_only
 FROM usage_rows AS usage CROSS JOIN window_body
 LEFT JOIN LATERAL (
  SELECT COALESCE((SELECT evidence_table.relkind='p' FROM pg_class evidence_table
     WHERE evidence_table.oid=to_regclass('public.contract_close_report_evidence')),false)
   AND EXISTS(SELECT 1 FROM transfer_contract live WHERE live.contract_id=usage.contract_id) AS bounded
 ) AS report_scope ON true
 LEFT JOIN LATERAL (
  SELECT
   CASE WHEN report_scope.bounded THEN (SELECT receipt.report_id FROM contract_close_report receipt WHERE receipt.contract_id=usage.contract_id ORDER BY receipt.report_id LIMIT 1)
    ELSE '00000000-0000-0000-0000-000000000000'::uuid END AS first_report_id,
   CASE WHEN report_scope.bounded THEN (SELECT receipt.report_id FROM contract_close_report receipt WHERE receipt.contract_id=usage.contract_id ORDER BY receipt.report_id DESC LIMIT 1)
    ELSE 'ffffffff-ffff-ffff-ffff-ffffffffffff'::uuid END AS last_report_id
 ) AS report_range ON true
 LEFT JOIN LATERAL (
  WITH selected AS MATERIALIZED (
   SELECT client_id,report_id,party,acked_byte_count,unacked_byte_count,checkpoint,original_report,original_key_registration,original_key_issue,original_inventory
   FROM contract_close_report_evidence WHERE contract_id=usage.contract_id
    AND report_range.first_report_id<=report_id AND report_id<=report_range.last_report_id
   ORDER BY client_id,report_id LIMIT 1025
  ), sides AS MATERIALIZED (
   SELECT party AS mixed_party,
    (array_agg(client_id ORDER BY client_id=` + contractNamelessIdSql(contractNamelessReporterUse, "usage.contract_id", "party") + ` DESC, original_report IS NOT NULL, client_id))[1] AS reporter_id
   FROM selected GROUP BY party HAVING count(DISTINCT client_id) > 1
  ), presented AS MATERIALIZED (
   SELECT COALESCE(sides.reporter_id,selected.client_id) AS client_id,report_id,party,acked_byte_count,unacked_byte_count,checkpoint,
    CASE WHEN sides.reporter_id IS NULL THEN original_report END AS original_report,
    CASE WHEN sides.reporter_id IS NULL THEN original_key_registration END AS original_key_registration,
    CASE WHEN sides.reporter_id IS NULL THEN original_key_issue END AS original_key_issue,
    CASE WHEN sides.reporter_id IS NULL THEN original_inventory END AS original_inventory
   FROM selected LEFT JOIN sides ON sides.mixed_party=selected.party
  )
  SELECT CASE WHEN (SELECT count(*) FROM selected) BETWEEN 1 AND 1024
    AND (SELECT COALESCE(sum(512+COALESCE(octet_length(original_report),0)+COALESCE(octet_length(original_key_registration),0)+COALESCE(octet_length(original_inventory),0)),0) FROM selected) <= 524288
   THEN (SELECT convert_to(jsonb_build_object('schema',CASE WHEN bool_or(original_inventory IS NOT NULL) THEN 'urnetwork-original-close-report-census-v2' ELSE 'urnetwork-original-close-report-census-v1' END,'count',count(*),
    'reports',jsonb_agg(jsonb_build_object(
     'client_id',client_id::text,'report_id',report_id::text,'party',party,
     'acked_bytes',acked_byte_count,'unacked_bytes',unacked_byte_count,'checkpoint',checkpoint,
     'original',encode(original_report,'base64'),'key_registration',encode(original_key_registration,'base64'),'key_issue',original_key_issue
    ) || CASE WHEN original_inventory IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('inventory',encode(original_inventory,'base64')) END ORDER BY client_id,report_id))::text,'UTF8') FROM presented)
   ELSE NULL END AS body
 ) AS originals ON true
 LEFT JOIN LATERAL (
  SELECT CASE WHEN usage.contract_id=(SELECT min(contract_id::text)::uuid FROM usage_rows) AND window_body.body IS NOT NULL
   THEN convert_to((COALESCE(convert_from(originals.body,'UTF8')::jsonb,jsonb_build_object('count',0,'reports','[]'::jsonb))
      || jsonb_build_object('schema','urnetwork-original-close-report-census-v2','window',window_body.body))::text,'UTF8')
   ELSE originals.body END AS body
 ) AS combined ON true
 UNION ALL
 SELECT '00000000-0000-0000-0000-000000000000'::uuid,NULL::jsonb,NULL::timestamp,false,
   convert_to(window_body.body::text,'UTF8'),true FROM window_body
`

// Keep the source's finite prefix contract aligned with the public decoder.
const stOriginalCloseReportLimit = payoutartifact.MaxClosedWorkReportsPerContract
