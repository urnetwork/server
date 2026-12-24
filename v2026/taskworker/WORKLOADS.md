# Taskworker workload profiles

The ordinary production `RunOptions` zero value and the existing `InitTasks`,
`InitTaskWorker`, and `InitTaskWorkerWithSettings` entry points retain the complete
production workload. `WorkloadProfileSubnetOperator` (`subnet-operator`) is an
explicit workload selection used by sim-testnet's two operator workers. It shares
production readiness, execution, post hooks, advisory claims, drain, retry and
finalization behavior. It changes neither task outcomes nor log severity.

The profile schedules and registers the task definitions in
`subnetOperatorTasks`. Canonical names and all legacy aliases come from the
ordinary registry. Definitions with no startup schedule are still registered:
the ST parent schedules epoch work; API/controller flows enqueue
`model.RemoveNetworkClientsTask`. Every queue claim applies the registry filter
before the candidate limit. This also covers excluded jobs enqueued independently
by API/controller flows after startup, without changing those flows or deleting
their pending rows. Restarting applies the same selection.

`RunPost` needs its own boundary because its name does not identify the original
workload. A scoped claim joins the referenced finished task and admits only a
registered original target. Malformed and orphaned wrappers remain untouched for
an ordinary worker; permitted wrappers still use the existing post executor.
The query uses PostgreSQL's validated JSON input check (available in PostgreSQL
16 and later; the simulator already pins PostgreSQL 18). Ordinary workers retain
the original claim query and unknown-target retry behavior.

## Required task dependencies

| Task family | Why the operator profile keeps it |
| --- | --- |
| `SnClaimRelay` | The settlement v2 claim relay: one chain, at most one pass at a time. With no relayer key a pass only says so. |
| `StSyncChain`, `StEpochClose`, `StCommitRoot`, `StDeposit`, `StFinalizePoke` | Contract epoch/event mirror, payout root, operator commit/deposit and finalization. Every parent/child and post retry remains available. |
| `SweepVerifyTrails`, `RollupVerifyProviderStats`, `RemoveOldVerifyProviderStats`, `RefreshVerifyProxyEgress` | Full `/verify` trail lifecycle, provider statistics, and proxy egress index refresh. |
| `RollupSearchProviderStats`, `RemoveOldSearchProviderStats` | Provider search evidence and retention. |
| `RollupProviderTransfer` | The hourly per-provider transfer rollup the api's provider list reads, its backfill and retention. |
| `CloseExpiredContracts`, `SweepOrphanContractData`, `RemoveCompletedContracts`, `ReconcileNetEscrow`, `FlushTransferDebits`, `ApplyLegacyNetEscrowMirror` | Transfer finalization, contract retention, and escrow reconciliation. Legacy mirror work is enqueued by the financial transaction and coalesces by balance. |
| `CloseExpiredNetworkClientHandlers`, `RemoveDisconnectedNetworkClients`, `SweepOrphanNetworkClientData`, `RemoveNetworkClientsTask`, `RemoveEndedAgentKeyClients` | Connection lifecycle, API-enqueued client removal and the clients of an ended agent key. |
| `BackfillInitialTransferBalance`, `RefreshFreeTransferBalances`, `CheckFreeTransferBalances`, `RebuildPointsLeaderboard` | Transfer grants and accounting-derived provider/account state. |
| `IndexSearchLocations`, `WarmNetworkGetProviderLocations`, `UpdateClientLocations`, `UpdateClientScores`, `RemoveExpiredProviderEgressLocations` | Local provider discovery, location/score indices and egress expiry. |
| `RollupClientReliabilityStats`, `UpdateReliabilities`, `UpdateNetworkReliabilities`, `RemoveOldClientReliabilityStats`, `RemoveOldClientLocationReliabilities`, `RemoveOldNetworkReliabilityWindow`, `RemoveOldProvideKeyChanges`, `UpdateClientReliabilityScores`, `UpdateNetworkReliabilityWindow` | Existing reliability maintenance, including registered legacy tasks whose current schedules are inert. |
| `ExportStats`, `ExportProvidersMap`, `BackfillClock`, `SweepProviderAuditEvents`, `RollupTransferAuditEvents`, `RemoveOldAuditNetworkEvents`, `RemoveOldAuditEvents` | Evidence/statistics export, usage clock reconciliation, audit rollups and retention. |
| `MaintainNetworkSessions`, `RemoveExpiredAuthCodes`, `RemoveExpiredAuthAttempts`, `RemoveExpiredWalletAuthChallenges`, `RemoveExpiredWalletNonces`, `RemoveExpiredBulkClientRemovalQuota` | Authentication and client-removal resource maintenance. |
| `TaskCleanup`, `DbMaintenance` | Existing terminal task retention and database maintenance. The profile does not introduce a purge of excluded pending work. |

API artifact publication, immutable attempt history, admission, and relay stream
readers do not execute through the task registry and are unchanged. Stats
collection, queue metrics and stream retention still start through the ordinary
taskworker runtime.

`ApplyLegacyNetEscrowMirror` has one claim per worker in both production and
subnet-operator profiles. Its cold census and fenced Redis write hold no
financial or pending-task row lock. The short finishing transaction re-arms a
changed source revision after deleting the completed owner, preserving closes
that race with repair. Pending scope is immutable and private; older workers
retain an unsupported target for normal retry. Keep a compatible worker until
these obligations have drained during rollback.

## Excluded workloads

The retired USDC payout targets, subscription renewal, store reconciliation,
payment intent cleanup, wallet population, pro/referral grants, product-update
and onboarding/email campaigns are separate customer workloads. The ST task
family above performs subnet settlement independently of the retired retail
`Payout`, which USDC provider payouts ended with (owner decisions 2026-11-12
and 2026-11-13).

Public geolocation pin refresh, `ProberBootstrap`, `ProviderEgressProbe`,
`CapabilityProbe`, `ExtenderProbe`, `ExtenderPublish`, and web analytics are
separate external discovery/analytics workloads. Simulator
`renderOperatorProviderEgressProbeIsolation` already authenticates an
`enabled: false` provider probe configuration and removes its ingest credential;
its bounded miner/validator scenarios supply provider traffic. Simulator
`operatorSimulationSiteSettings` supplies location metadata for those peers.
Geolocation pin reads serve `/network/geolocation-source-pins` for
qualityprobe's independent prober (`qualityprobe/ingest/pins.go`); `/verify` does not read
that table. `RefreshVerifyProxyEgress`, the verification index maintenance that
the campaign does need, remains enabled and registered.

The profile also leaves obsolete/no-op location-lookup targets and removed
targets to ordinary production workers/cleanup. Neither startup nor claims
delete their retained pending rows. The simulator must not use this profile for
a campaign that intends to exercise retail payments or the external prober;
those require their own explicit workload scope.

`FlushTransferDebits` schedules 16 independent partition keys, each with a durable balance cursor. A call visits at most 64 balances and 512 journal rows per balance within 15 seconds (task owner: 30 seconds). Successful full pages continue immediately; caught-up, failed, or busy partitions return on the two-second cadence. Partition count does not establish actual running worker capacity.

`MaintainNetworkSessions` runs 32 independent index shards, up to 32 networks and five seconds per task, rearming after 30 seconds. Shard zero sweeps first, then expires up to 128 terminal receipts, repairs up to 64 SQL outbox records, and resumes up to 32 durable revocation operations. Those four stages each receive an independent one-second budget under the five-second task deadline; an earlier stage error does not skip later work. Optional backlog metrics run last with a 100ms budget. Cleanup deactivates at most 128 clients per operation per pass with the session predicate rechecked under row locks. Expiry uses the fleet acceptance horizon; markers retain their longer retention deadline. Index publication lowers deadlines and refreshes a revision; review raises/removes only by matching revision. Normal maintenance never scans Redis keyspace.
