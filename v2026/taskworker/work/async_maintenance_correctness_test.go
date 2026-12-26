// Exercise maintenance bodies through real queue admission and completion.
// A successful cleanup must preserve live data and rearm exactly one successor.
package work

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// Typed production functions still pass through the real serialization adapter.
type asyncMaintenanceCase struct {
	target task.Target
	queue  func(*session.ClientSession) server.Id
}

// Keep fixture scheduling separate from each production Post's recurrence.
func newAsyncMaintenanceCase[A, R any](body func(A, *session.ClientSession) (R, error), post func(A, R, *session.ClientSession, server.PgTx) error, args A) asyncMaintenanceCase {
	target := task.NewTaskTargetWithPost(body, post)
	return asyncMaintenanceCase{target: target, queue: func(owner *session.ClientSession) server.Id {
		return task.ScheduleTask(body, args, owner, task.RunOnce("synthetic_maintenance_audit", target.TargetFunctionName()),
			task.RunAt(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))
	}}
}

// Retained compatibility targets are deliberate one-shot no-ops. They must
// complete old rows, including their Post, without reviving a retired chain.
func TestRetiredCompatibilityTasksCompleteWithoutSuccessors(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		for _, sample := range []asyncMaintenanceCase{
			newAsyncMaintenanceCase(RemoveLocationLookupResults, RemoveLocationLookupResultsPost, &RemoveLocationLookupResultsArgs{}),
			newAsyncMaintenanceCase(SetMissingConnectionLocations, SetMissingConnectionLocationsPost, &SetMissingConnectionLocationsArgs{}),
			newAsyncMaintenanceCase(UpdateClientReliabilityScores, UpdateClientReliabilityScoresPost, &UpdateClientReliabilityScoresArgs{}),
			newAsyncMaintenanceCase(UpdateNetworkReliabilityWindow, UpdateNetworkReliabilityWindowPost, &UpdateNetworkReliabilityWindowArgs{}),
			newAsyncMaintenanceCase(WarmNetworkGetProviderLocations, WarmNetworkGetProviderLocationsPost, &WarmNetworkGetProviderLocationsArgs{}),
			newAsyncMaintenanceCase(RefreshGeolocationSourcePins, RefreshGeolocationSourcePinsPost, &RefreshGeolocationSourcePinsArgs{}),
		} {
			worker := startupClosureWorker(ctx, sample.target)
			id := sample.queue(owner)
			finished, retried, posts, err := worker.EvalTasks(1)
			worker.Close()
			if err != nil || len(finished) != 1 || finished[0] != id || len(retried)+len(posts) != 0 {
				t.Fatal("compatibility task failed to drain", sample.target.TargetFunctionName(), finished, retried, posts, err)
			}
			server.Db(ctx, func(conn server.PgConn) {
				var completed bool
				var pending int
				server.Raise(conn.QueryRow(ctx, `SELECT post_completed FROM finished_task WHERE task_id=$1`, id).Scan(&completed))
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task`).Scan(&pending))
				if !completed || pending != 0 {
					t.Fatal("retired task revived work or skipped its Post", sample.target.TargetFunctionName(), pending)
				}
			})
		}
	})
}

// Old and retained rows coexist in every fixture. Calling the real task twice
// must remove only eligible data and keep one future normal successor.
func TestMaintenanceTasksCommitSelectiveCleanupAndRecurrence(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		for _, sample := range []struct {
			asyncMaintenanceCase
			seed   string
			verify string
		}{
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldProvideKeyChanges, RemoveOldProvideKeyChangesPost, &RemoveOldProvideKeyChangesArgs{}),
				seed:   `INSERT INTO provide_key_change(client_id,change_time) VALUES($1,'2000-01-01'),($2,'2099-01-01')`,
				verify: `SELECT count(*)=1 AND bool_and(client_id=$2) FROM provide_key_change WHERE client_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldSearchProviderStats, RemoveOldSearchProviderStatsPost, &RemoveOldSearchProviderStatsArgs{}),
				seed:   `INSERT INTO search_provider_stats(period_start,period_end,client_id,match_count) VALUES('2000-01-01','2000-01-02',$1,1),('2099-01-01','2099-01-02',$2,1)`,
				verify: `SELECT count(*)=1 AND bool_and(client_id=$2) FROM search_provider_stats WHERE client_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredBulkClientRemovalQuota, RemoveExpiredBulkClientRemovalQuotaPost, &RemoveExpiredBulkClientRemovalQuotaArgs{}),
				seed: `INSERT INTO bulk_client_removal_quota(bulk_client_removal_quota_id,network_id,client_count,bucket_start)
					VALUES($1,$1,5,'2000-01-01'),($2,$2,7,'2099-01-01')`,
				verify: `SELECT count(*)=1 AND sum(client_count)=7 FROM bulk_client_removal_quota WHERE network_id IN ($1,$2)`},
			// an unpaid intent is kept through its unique amount's hold (30
			// days past its expiry), so a late payment still finds it: one
			// expired 61 minutes ago (the old sweep's cutoff was an hour) and
			// one 29 days ago stay, one 31 days ago goes
			{asyncMaintenanceCase: newAsyncMaintenanceCase(CleanupExpiredPaymentIntents, CleanupExpiredPaymentIntentsPost, &CleanupExpiredPaymentIntentsArgs{}),
				seed: `INSERT INTO solana_payment_intent(payment_reference,network_id,expires_at,tx_signature)
					VALUES('synthetic-old',$1,'2000-01-01',NULL),('synthetic-paid',$1,'2000-01-01','synthetic-signature'),('synthetic-live',$2,'2099-01-01',NULL),
					('synthetic-late',$2,timezone('utc',now())-interval '61 minutes',NULL),('synthetic-held',$2,timezone('utc',now())-interval '29 days',NULL),
					('synthetic-past-hold',$1,timezone('utc',now())-interval '31 days',NULL)`,
				verify: `SELECT count(*)=4 AND bool_and(payment_reference IN ('synthetic-paid','synthetic-live','synthetic-late','synthetic-held'))
					FROM solana_payment_intent WHERE network_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredAuthCodes, RemoveExpiredAuthCodesPost, &RemoveExpiredAuthCodesArgs{}),
				seed: `WITH codes AS (
					INSERT INTO auth_code(auth_code_id,network_id,user_id,auth_code,create_time,end_time,uses,remaining_uses)
					VALUES($1,$1,$1,'synthetic-old','2000-01-01','2000-01-02',1,1),
					($2,$2,$2,'synthetic-live','2099-01-01','2099-01-02',1,1) RETURNING auth_code_id)
					INSERT INTO auth_code_role(auth_code_id,role) SELECT auth_code_id,'synthetic-role' FROM codes`,
				verify: `SELECT (SELECT count(*)=1 AND bool_and(auth_code_id=$2) FROM auth_code WHERE auth_code_id IN ($1,$2))
					AND (SELECT count(*)=1 AND bool_and(auth_code_id=$2) FROM auth_code_role WHERE auth_code_id IN ($1,$2))`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredAuthCodes, RemoveExpiredAuthCodesPost, &RemoveExpiredAuthCodesArgs{}),
				seed: `INSERT INTO user_auth_verify(user_auth_verify_id,user_id,verify_time,verify_code)
					VALUES($1,$1,'2000-01-01','old'),($2,$2,'2099-01-01','live')`,
				verify: `SELECT count(*)=1 AND bool_and(user_auth_verify_id=$2) FROM user_auth_verify WHERE user_auth_verify_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(CloseExpiredNetworkClientHandlers, CloseExpiredNetworkClientHandlersPost, &CloseExpiredNetworkClientHandlersArgs{}),
				seed:   `INSERT INTO network_client_handler(handler_id,heartbeat_time) VALUES($1,'2000-01-01'),($2,'2099-01-01')`,
				verify: `SELECT count(*)=1 AND bool_and(handler_id=$2) FROM network_client_handler WHERE handler_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldClientLocationReliabilities, RemoveOldClientLocationReliabilitiesPost, &RemoveOldClientLocationReliabilitiesArgs{}),
				seed: `INSERT INTO network_client_location_reliability(client_id,network_id,update_block_number)
					VALUES($1,$1,0),($2,$2,900000000000)`,
				verify: `SELECT count(*)=1 AND bool_and(client_id=$2) FROM network_client_location_reliability WHERE client_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldNetworkReliabilityWindow, RemoveOldNetworkReliabilityWindowPost, &RemoveOldNetworkReliabilityWindowArgs{}),
				seed:   `INSERT INTO network_connection_reliability_window(network_id,bucket_number) VALUES($1,0),($2,900000000000)`,
				verify: `SELECT count(*)=1 AND bool_and(network_id=$2) FROM network_connection_reliability_window WHERE network_id IN ($1,$2)`},
			// the contract task no longer deletes close evidence (2026-11-23)
			{asyncMaintenanceCase: newAsyncMaintenanceCase(MaintainContractPartitions, MaintainContractPartitionsPost, &MaintainContractPartitionsArgs{}),
				seed: `INSERT INTO contract_close_report_evidence(client_id,report_id,contract_id,party,acked_byte_count,unacked_byte_count,checkpoint,accepted_at)
					VALUES($1,$1,contract_id_floor('2000-01-01'),'source',1,0,false,'2000-01-01'),($2,$2,$2,'source',1,0,false,'2099-01-01')`,
				verify: `SELECT count(*)=2 FROM contract_close_report_evidence WHERE client_id IN ($1,$2)`},
			// its own chain does
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredCloseEvidence, RemoveExpiredCloseEvidencePost, &RemoveExpiredCloseEvidenceArgs{}),
				seed: `INSERT INTO contract_close_report_evidence(client_id,report_id,contract_id,party,acked_byte_count,unacked_byte_count,checkpoint,accepted_at)
					VALUES($1,$1,contract_id_floor('2000-01-01'),'source',1,0,false,'2000-01-01'),($2,$2,$2,'source',1,0,false,'2099-01-01')`,
				verify: `SELECT count(*)=1 AND bool_and(client_id=$2) FROM contract_close_report_evidence WHERE client_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldClientReliabilityStats, RemoveOldClientReliabilityStatsPost, &RemoveOldClientReliabilityStatsArgs{}),
				seed: `INSERT INTO client_reliability(block_number,client_address_hash,network_id,client_id)
					VALUES(0,'synthetic-old',$1,$1),(900000000000,'synthetic-live',$2,$2)`,
				verify: `SELECT count(*)=1 AND bool_and(client_id=$2) FROM client_reliability WHERE client_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldAuditNetworkEvents, RemoveOldAuditNetworkEventsPost, &RemoveOldAuditNetworkEventsArgs{}),
				seed: `INSERT INTO audit_network_event(event_id,event_time,network_id,event_type)
					VALUES($1,'2000-01-01',$1,'network_created'),($2,'2099-01-01',$2,'network_created')`,
				verify: `SELECT count(*)=1 AND bool_and(event_id=$2) FROM audit_network_event WHERE event_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredWalletNonces, RemoveExpiredWalletNoncesPost, &RemoveExpiredWalletNoncesArgs{}),
				seed:   `INSERT INTO auth_wallet_nonce(nonce,expire_time) VALUES($1::text,'2000-01-01'),($2::text,'2099-01-01')`,
				verify: `SELECT count(*)=1 AND bool_and(nonce=$2::text) FROM auth_wallet_nonce WHERE nonce IN ($1::text,$2::text)`},
			// a replaced OpenVPN profile goes once it has expired, and one still
			// in its 30 days stays (a current profile, which has no expire_time,
			// is in the model's test)
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredProxyOpenVpnProfiles, RemoveExpiredProxyOpenVpnProfilesPost, &RemoveExpiredProxyOpenVpnProfilesArgs{}),
				seed: `WITH proxies AS (INSERT INTO proxy_client(proxy_id,client_id,instance_id,proxy_host,block,proxy_client_json)
					VALUES($1,$1,$1,'synthetic','synthetic','{}'),($2,$2,$2,'synthetic','synthetic','{}') RETURNING proxy_id)
					INSERT INTO proxy_client_openvpn_profile(profile_id,proxy_id,proxy_host,block,transport,certificate_sha256,create_time,expire_time)
					SELECT proxy_id,proxy_id,'synthetic','synthetic','udp',sha256(proxy_id::text::bytea),'2000-01-01',
						CASE WHEN proxy_id=$1 THEN timestamp '2000-01-02' ELSE timestamp '2099-01-01' END FROM proxies`,
				verify: `SELECT count(*)=1 AND bool_and(profile_id=$2) FROM proxy_client_openvpn_profile WHERE proxy_id IN ($1,$2)`},
			// so does a replaced WireGuard peer, with its sealed secret and its
			// address, and one still in its 30 days stays
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredProxyWgPeers, RemoveExpiredProxyWgPeersPost, &RemoveExpiredProxyWgPeersArgs{}),
				seed: `WITH proxies AS (INSERT INTO proxy_client(proxy_id,client_id,instance_id,proxy_host,block,proxy_client_json)
					VALUES($1,$1,$1,'synthetic','synthetic','{}'),($2,$2,$2,'synthetic','synthetic','{}') RETURNING proxy_id)
					INSERT INTO proxy_client_wg_peer(proxy_id,client_public_key,proxy_host,block,client_ipv4,proxy_public_key,preshared_key_sealed,create_time,expire_time)
					SELECT proxy_id,'synthetic-'||proxy_id::text,'synthetic','synthetic',CASE WHEN proxy_id=$1 THEN 1 ELSE 2 END,'synthetic','synthetic-sealed','2000-01-01',
						CASE WHEN proxy_id=$1 THEN timestamp '2000-01-02' ELSE timestamp '2099-01-01' END FROM proxies`,
				verify: `SELECT count(*)=1 AND bool_and(proxy_id=$2) FROM proxy_client_wg_peer WHERE proxy_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveExpiredProviderEgressLocations, RemoveExpiredProviderEgressLocationsPost, &RemoveExpiredProviderEgressLocationsArgs{}),
				seed: `WITH locations AS (INSERT INTO provider_egress_location(client_id,location_id,country_code,observed_at,update_time)
					VALUES($1,$1,'US','2000-01-01','2000-01-01'),($2,$2,'US','2099-01-01','2099-01-01'))
					INSERT INTO provider_egress_probe_attempt(client_id,attempt_at,update_time)
					VALUES($1,'2000-01-01','2000-01-01'),($2,'2099-01-01','2099-01-01')`,
				verify: `SELECT (SELECT count(*)=1 AND bool_and(client_id=$2) FROM provider_egress_location WHERE client_id IN ($1,$2))
					AND (SELECT count(*)=1 AND bool_and(client_id=$2) FROM provider_egress_probe_attempt WHERE client_id IN ($1,$2))`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldExtenderLatencies, RemoveOldExtenderLatenciesPost, &RemoveOldExtenderLatenciesArgs{}),
				seed: `INSERT INTO network_extender_latency(latency_id,extender_id,client_id,probe_nonce,rtt_ms,probe_time,create_time)
					VALUES($1,$1,$1,'old',1,'2000-01-01','2000-01-01'),($2,$2,$2,'live',1,'2099-01-01','2099-01-01')`,
				verify: `SELECT count(*)=1 AND bool_and(latency_id=$2) FROM network_extender_latency WHERE latency_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveCompletedContracts, RemoveCompletedContractsPost, &RemoveCompletedContractsArgs{}),
				seed: `INSERT INTO transfer_contract(contract_id,source_id,source_network_id,destination_id,destination_network_id,transfer_byte_count,outcome,create_time,close_time,reap_time)
					VALUES($1,$1,$1,$1,$1,1,'canceled','2000-01-01','2000-01-01','2000-01-01'),($2,$2,$2,$2,$2,1,'canceled','2099-01-01','2099-01-01','2099-01-01')`,
				verify: `SELECT count(*)=1 AND bool_and(contract_id=$2) FROM transfer_contract WHERE contract_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveDisconnectedNetworkClients, RemoveDisconnectedNetworkClientsPost, &RemoveDisconnectedNetworkClientsArgs{}),
				seed: `INSERT INTO network_client(client_id,network_id,active,create_time,auth_time,deactivate_time)
					VALUES($1,$1,false,'2000-01-01','2000-01-01','2000-01-01'),($2,$2,true,'2099-01-01','2099-01-01',NULL)`,
				verify: `SELECT count(*)=1 AND bool_and(client_id=$2) FROM network_client WHERE client_id IN ($1,$2)`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(SweepOrphanNetworkClientData, SweepOrphanNetworkClientDataPost, &SweepOrphanNetworkClientDataArgs{}),
				seed: `WITH parent AS (INSERT INTO network_client_connection(connection_id,client_id,connect_time,connection_host,connection_service,connection_block)
					VALUES($2,$2,'2099-01-01','synthetic','synthetic','synthetic'))
					INSERT INTO network_client_speed(connection_id,bytes_per_second) VALUES($1,1),($2,1)`,
				verify: `SELECT count(*)=1 AND bool_and(connection_id=$2) FROM network_client_speed WHERE connection_id IN ($1,$2)`},
			// a closed connection's rows, which its disconnect leaves (owner
			// decision 65): the 30 s closed-connection sweep takes them
			{asyncMaintenanceCase: newAsyncMaintenanceCase(SweepClosedConnectionDependents, SweepClosedConnectionDependentsPost, &SweepClosedConnectionDependentsArgs{}),
				seed: `WITH parent AS (INSERT INTO network_client_connection(connection_id,client_id,connect_time,connection_host,connection_service,connection_block)
					VALUES($2,$2,'2099-01-01','synthetic','synthetic','synthetic')),
					latency AS (INSERT INTO network_client_latency(connection_id,latency_ms) VALUES($1,1),($2,1))
					INSERT INTO network_client_speed(connection_id,bytes_per_second) VALUES($1,1),($2,1)`,
				verify: `SELECT (SELECT count(*)=1 AND bool_and(connection_id=$2) FROM network_client_speed WHERE connection_id IN ($1,$2))
					AND (SELECT count(*)=1 AND bool_and(connection_id=$2) FROM network_client_latency WHERE connection_id IN ($1,$2))`},
			{asyncMaintenanceCase: newAsyncMaintenanceCase(RemoveOldAuditEvents, RemoveOldAuditEventsPost, &RemoveOldAuditEventsArgs{}),
				seed: `WITH providers AS (INSERT INTO audit_provider_event(event_id,event_time,network_id,device_id,event_type,country_name,region_name,city_name)
					VALUES($1,'2000-01-01',$1,$1,'provider_online','','',''),($2,'2099-01-01',$2,$2,'provider_online','','','')),
					extenders AS (INSERT INTO audit_extender_event(event_id,event_time,network_id,extender_id,event_type)
					VALUES($1,'2000-01-01',$1,$1,'extender_online'),($2,'2099-01-01',$2,$2,'extender_online')),
					devices AS (INSERT INTO audit_device_event(event_id,event_time,network_id,device_id,event_type)
					VALUES($1,'2000-01-01',$1,$1,'device_added'),($2,'2099-01-01',$2,$2,'device_added'))
					INSERT INTO audit_contract_event(event_id,event_time,contract_id,client_network_id,client_device_id,provider_network_id,provider_device_id,event_type)
					VALUES($1,'2000-01-01',$1,$1,$1,$1,$1,'contract_closed_success'),($2,'2099-01-01',$2,$2,$2,$2,$2,'contract_closed_success')`,
				verify: `SELECT count(*)=4 AND bool_and(event_id=$2) FROM (
					SELECT event_id FROM audit_provider_event WHERE event_id IN ($1,$2) UNION ALL
					SELECT event_id FROM audit_extender_event WHERE event_id IN ($1,$2) UNION ALL
					SELECT event_id FROM audit_device_event WHERE event_id IN ($1,$2) UNION ALL
					SELECT event_id FROM audit_contract_event WHERE event_id IN ($1,$2)) retained`},
		} {
			oldId, retainedId := server.NewId(), server.NewId()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, sample.seed, oldId, retainedId)) })
			worker := startupClosureWorker(ctx, sample.target)
			for range 2 {
				id := sample.queue(owner)
				finished, retried, posts, err := worker.EvalTasks(1)
				if err != nil || len(finished) != 1 || finished[0] != id || len(retried)+len(posts) != 0 {
					t.Fatal("maintenance body or Post failed", sample.target.TargetFunctionName(), finished, retried, posts, err)
				}
				server.Db(ctx, func(conn server.PgConn) {
					var correct, future bool
					var pending int
					server.Raise(conn.QueryRow(ctx, sample.verify, oldId, retainedId).Scan(&correct))
					server.Raise(conn.QueryRow(ctx, `SELECT count(*),COALESCE(bool_and(run_at>$2),false)
						FROM pending_task WHERE function_name=$1`, sample.target.TargetFunctionName(), server.NowUtc()).Scan(&pending, &future))
					if !correct || pending != 1 || !future {
						t.Fatal("successful cleanup lost live data or recurrence", sample.target.TargetFunctionName(), correct, pending, future)
					}
				})
			}
			worker.Close()
		}
	})
}
