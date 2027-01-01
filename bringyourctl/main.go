package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"strconv"

	"slices"
	"strings"
	"time"

	"maps"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/search"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/stats"
	"github.com/urnetwork/server/stats/sample"
	"github.com/urnetwork/server/task"

	"github.com/urnetwork/proxy"
)

// bringyourctlUsage is the docopt usage text, at package level so tests can
// parse a command line without running main.
const bringyourctlUsage = `BringYour control.

Usage:
    bringyourctl release-preflight
    bringyourctl sn-transition-status
    bringyourctl db version
    bringyourctl db migrate
    bringyourctl db vacuum [--exclude=<table>...]
    bringyourctl db maintenance (all|<epoch>) [--reindex] [--cleanup] [--analyze] [--include-large]
    bringyourctl db audit [--fix [--force-drop-indexes]]
    bringyourctl db backfill-sweep-destination-id [--batch=<n>]
    bringyourctl db backfill-contract-reap-time [--batch=<n>]
    bringyourctl db sweep-orphans [--slice=<n>]
    bringyourctl db scrub-client-addresses
    bringyourctl db replace-kept-places
    bringyourctl db scrub-network-create-secrets [--after=<event_id>] [--through=<event_id>] [--batch=<n>] [--batch-pause=<duration>] [(--apply --expect=<digest>)]
    bringyourctl db key-history-floor [--rollback | --restore]
    bringyourctl db close-evidence-retention [--mode=<mode>] [--max-rows-per-second=<n>] [--remove]
    bringyourctl db contract-origin-unlink [--mode=<mode>] [--max-rows-per-second=<n>] [--age-days=<n>] [--remove]
    bringyourctl db contract-horizon [--mode=<mode>] [--max-rows-per-second=<n>] [--horizon-days=<n>] [--past-published] [--final-usage=<mode>] [--remove]
    bringyourctl db contract-user-cut [--side-records=<switch>] [--unlink-at-close=<switch>]
    bringyourctl db usage-archive-export [--mode=<mode>] [--close-time-floor=<date>] [--max-weeks-per-pass=<n>] [--remove]
    bringyourctl db reindex-index <index> [--dry-run] [--lock-timeout=<duration>] [--timeout=<duration>] [--parallel=<n>]
    bringyourctl db drop-escrow-balance-index [--dry-run] [--lock-wait=<duration>] [--attempts=<n>] [--retry-interval=<duration>]
    bringyourctl db prepare-sweep-payment-index [--dry-run] [--max-leaves=<n>] [--partition=<partition>] [--restore-full] [--lock-wait=<duration>] [--attempts=<n>] [--retry-interval=<duration>]
    bringyourctl db drop-sweep-payment-index [--dry-run] [--lock-wait=<duration>] [--attempts=<n>] [--retry-interval=<duration>]
    bringyourctl db contract-legacy-compact [--dry-run] [--table=<table>] [--max-rows=<n>] [--count-timeout=<duration>] [--compact-timeout=<duration>]
    bringyourctl db contract-legacy-export <export_step> [--from-week=<date>] [--inputs=<path>] [--dry-run] [--horizon=<duration>] [--drop-within-horizon] [--min-close-age=<duration>] [--sn-amended-from-epoch=<n>] [--sn-margin=<duration>] [--max-keep=<n>] [--max-rows-per-second=<n>] [--export-batch-rows=<n>] [--max-duration=<duration>] [--cancel-routine-vacuums] [--swap-lock-timeout=<duration>] [--swap-work-timeout=<duration>] [--max-locked-check=<duration>] [--free-bytes=<n>] [--gates-at=<time>] [--deploy-lock=<owner>] [--validator-idle=<duration>] [--table=<table>] [--owner-go=<go>] [--confirm-table=<table>] [--confirm-rows=<n>]
    bringyourctl db contract-legacy-settle [--min-close-age=<duration>] [--max-contract-id=<contract_id>] [--max-contracts-per-second=<n>] [--max-contracts=<n>] [--charge-live-grants] [(--apply --expect=<digest>)]
    bringyourctl evidence move-flat [--checkpoint=<path>] [--journal=<path>] [--snapshot=<path>] [--objects-per-second=<n>] [--workers=<n>] [--batch-rows=<n>] [--max-moves=<n>] [--until-created=<time>] [--remove-created-before=<time>] [--journal-removed-every=<n>] [--sample=<n>] [--sample-in-history] [--dry-run]
    bringyourctl evidence snapshot-hashes --out=<path> [--pages-per-second=<n>] [--batch-pages=<n>]
    bringyourctl evidence move-flat-verify --journal=<path> [--checkpoint=<path>] [--fallback-sample=<n>]
    bringyourctl evidence flat-census [--sample-rows=<n>]
    bringyourctl evidence remove-verify --journal=<path> [--sample=<n>]
    bringyourctl search --realm=<realm> --type=<type> add <value>
    bringyourctl search --realm=<realm> --type=<type> around --distance=<distance> <value>
    bringyourctl search --realm=<realm> --type=<type> remove <value>
    bringyourctl search --realm=<realm> --type=<type> clear
    bringyourctl stats compute
    bringyourctl stats export
    bringyourctl stats export-samples [--days=<days>] [--out=<path>]
    bringyourctl stats export-samples-flat [--days=<days>] [--from=<dir>] [--out=<path>]
    bringyourctl stats diff-samples --a=<path> --b=<path> [--json] [--label-a=<label>] [--label-b=<label>]
    bringyourctl stats providers-map
    bringyourctl stats import
    bringyourctl stats migrate-202608
    bringyourctl stats sweep-providers
    bringyourctl stats rollup-transfer [--start=<date>] [--end=<date>]
    bringyourctl stats backfill [--start=<date>] [--end=<date>]
    bringyourctl stats purge-samples
    bringyourctl stats add-sample
    bringyourctl locations add-default [-a]
    bringyourctl network find [--user_auth=<user_auth>] [--network_name=<network_name>]
    bringyourctl network remove --network_id=<network_id> --user_id=<user_id> [--dry-run | --expect=<digest>]
    bringyourctl network cleanup-deleted [--network_ids=<network_ids>] [--ids_file=<path>] [--page=<count>] [--count_chunk=<count>] [--count_statement_timeout=<duration>] [--client_batch=<count>] [--row_batch=<count>] [--network_pause=<duration>] [--start_after=<network_id>] [--max_networks=<count>] [--run_tag=<tag>] [--skip_counts=<labels>] [(--commit --expect=<digest>)]
    bringyourctl network client-limit --network_id=<network_id> [--set=<limit> | --clear]
    bringyourctl network unban --network_id=<network_id> --reason=<reason> [(--commit --expect=<digest>)]
    bringyourctl network appsumo-pro --network_id=<network_id> --balance_id=<balance_id> [(--commit --expect=<digest>)]
    bringyourctl network founder --network_id=<network_id>
    bringyourctl network founder --network_id=<network_id> --grant [(--commit --expect=<digest>)]
    bringyourctl network embed --network_id=<network_id> [--enable [--client-limit=<limit>] | --disable]
    bringyourctl network embed-starter --network_id=<network_id>
    bringyourctl network embed-starter --network_id=<network_id> --monthly-bytes=<bytes> --client-limit=<limit> [--months=<months>] [(--commit --expect=<digest>)]
    bringyourctl network embed-starter --network_id=<network_id> --stop [(--commit --expect=<digest>)]
    bringyourctl network embed-requests [--status=<status>]
    bringyourctl network embed-approve --network_id=<network_id> [--client-limit=<limit>] [--monthly-bytes=<bytes>] [--months=<months>] [(--commit --expect=<digest>)]
    bringyourctl network embed-decline --network_id=<network_id> [(--commit --expect=<digest>)]
    bringyourctl network drift-test --network_id=<network_id> [--origins=<origins> | --clear] [--enable | --disable]
    bringyourctl lag drift-test --drift_test_id=<drift_test_id> [--revoke]
    bringyourctl network sign-out-all --network_id=<network_id> [--remove-clients] [(--commit --expect=<digest>)]
    bringyourctl network trim-proxies [--network_ids=<network_ids>] [--include_pro] [--keep=<keep>] [--keep_described] [--keep_used_since=<since>] [--rate=<rate>] [--list] [(--commit --expect=<digest>)]
    bringyourctl network keep-proxy-locations [(--commit --expect=<digest>)]
    bringyourctl network reindex-names [--after=<network_id>] [--through=<network_id>] [--batch=<n>] [--batch-pause=<duration>] [--max_networks=<count>] [(--commit --expect=<digest>)]
    bringyourctl health status
    bringyourctl acquisition report [--campaign=<campaign>]
    bringyourctl health degrade --reason=<reason> [--level=<level>]
    bringyourctl health recover
    bringyourctl balance-code create --duration=<duration> --balance=<balance> --cost=<usd> --email=<email> [--count=<count>]
    bringyourctl balance-code check --secret=<secret>
    bringyourctl balance move-redeemed --balance_id=<balance_id> --to_network_id=<network_id> [(--commit --expect=<digest>)]
    bringyourctl balance grant --network_id=<network_id> --balance=<balance> --end=<end> [(--commit --expect=<digest>)]
    bringyourctl pro cycle-grant (--network_id=<network_id> | --network_ids_file=<path>) [(--commit --expect=<digest>)]
    bringyourctl send network-welcome --user_auth=<user_auth>
    bringyourctl send auth-verify --user_auth=<user_auth>
    bringyourctl send auth-password-reset --user_auth=<user_auth>
    bringyourctl send auth-password-set --user_auth=<user_auth>
    bringyourctl send subscription-transfer-balance-code --user_auth=<user_auth>
    bringyourctl send payout-email --user_auth=<user_auth> --network_id=<network_id>
    bringyourctl onboarding status --network_id=<network_id>
    bringyourctl onboarding preview --network_id=<network_id> --step=<step>
    bringyourctl onboarding send-test --email=<email> --template=<template> [--variant=<variant>] [--locale=<locale>]
    bringyourctl onboarding webhook-ensure [--credential=<credential>]
    bringyourctl onboarding rollup [--from=<from>] [--to=<to>]
    bringyourctl onboarding experiments [--resume | --pause] [--experiment=<experiment>] [--variant=<variant>] [--reason=<reason>]
    bringyourctl reengagement status --network_id=<network_id>
    bringyourctl reengagement preview --network_id=<network_id> --step=<step>
    bringyourctl reengagement scan [--dry-run]
    bringyourctl reengagement rollup [--from=<from>] [--to=<to>]
    bringyourctl reengagement send-test --email=<email> --template=<template> [--variant=<variant>] [--locale=<locale>]
    bringyourctl reengagement mirror-suppressions
    bringyourctl reengagement suppress (--network_id=<network_id> | --network_ids_file=<path>) --reason=<reason> [(--apply --expect=<digest>)]
    bringyourctl reengagement winback-backfill --ended-from=<date> --ended-to=<date> [--include-play] [--dry-run]
    bringyourctl payments reconcile [--dry-run] [--store=<store>]
    bringyourctl payments stripe-dunning [--send]
    bringyourctl payments goodwill --network_id=<network_id> --transaction_id=<transaction_id> --until=<until> --reason=<reason> [(--commit --expect=<digest>)]
    bringyourctl payments goodwill --network_id=<network_id> --purchase_token=<purchase_token> --order_id=<order_id> --until=<until> --reason=<reason> [(--commit --expect=<digest>)]
    bringyourctl crypto list [--asset=<asset>] [--state=<state>] [--limit=<n>]
    bringyourctl crypto show --intent=<intent_id>
    bringyourctl crypto credit --intent=<intent_id> [--sanctions-cleared]
    bringyourctl crypto credit-usdc --intent=<intent_id> --tx=<signature> [(--commit --expect=<digest>)]
    bringyourctl payouts close-attempted [--forfeit=<payment_ids>] [(--commit --expect=<digest>)]
    bringyourctl crypto void --intent=<intent_id>
    bringyourctl crypto refund (--refund-code=<refund_code> | --intent=<intent_id> | --reference=<reference>) --address=<payout_address> [--return-tx=<return_tx>] [(--commit --expect=<digest>)]
    bringyourctl crypto return (--asset=<asset> --receipt=<receipt> | --usdc-tx=<signature>) --address=<payout_address> --return-tx=<return_tx> [--sanctions-cleared] [(--commit --expect=<digest>)]
    bringyourctl crypto not-a-payment --usdc-tx=<signature> [(--commit --expect=<digest>)]
    bringyourctl crypto alchemy-webhook [--signing-key-file=<path>]
    bringyourctl payins status
    bringyourctl payins events (shadow | live) [--limit=<n>]
    bringyourctl payins approve-config
    bringyourctl payins release --week=<week> --coin=<coin>
    bringyourctl payins (pause | resume)
    bringyourctl payins settle --transfer=<transfer> (--sent=<txid> | --not-sent)
    bringyourctl payins settle-swap --transfer=<transfer> --btc-tx=<txid> --btc-amount=<amount>
		bringyourctl wallets sync-circle
    bringyourctl wallets remove-refused-key --key=<key> [(--commit --expect=<digest>)]
    bringyourctl wallets disconnect --network_id=<network_id> [(--commit --expect=<digest>)]
    bringyourctl contracts repair-expiry-route-check
    bringyourctl contracts repair-expiry --private-stdin [--apply]
    bringyourctl contracts repair-redis-expiry --private-stdin [--apply]
    bringyourctl contracts queue-expiry
    bringyourctl contracts schedule-open-closures [--limit=<n>]
    bringyourctl contracts close-expired [-c <count>]
    bringyourctl contracts close --contract_id=<contract_id> --target_id=<target_id> --used_transfer_byte_count=<used_transfer_byte_count>
    bringyourctl contracts reconcile-net-escrow [--network_id=<network_id>] [--dry-run]
    bringyourctl contracts close-due --network_id=<network_id> [--dry-run] [--before=<before>] [(--commit --expect=<digest>)]
    bringyourctl streams expire-leaked-ttls
    bringyourctl task ls
    bringyourctl task rm <task_id>
    bringyourctl task release <task_id>
    bringyourctl task kick <run_once_key>
    bringyourctl auth login <auth_code>
    bringyourctl oauth client-delete --client_ids_file=<path> [--allow_network_ids=<network_ids>] [(--commit --expect=<digest>)]
    bringyourctl account-points backfill-blocks [--blocks=<blocks>] [--file=<file>] [(--commit --expect=<digest>)]
    bringyourctl client connection fix
    bringyourctl migrate-user-auth
    bringyourctl reliability set-multipliers
    bringyourctl product-updates sync
    bringyourctl query location <query>
    bringyourctl upgrade-plan --network_id=<network_id> (--given-back | --free-gift) [--days=<days>] [(--commit --expect=<digest>)]
    bringyourctl proxy parse-id <signed_proxy_id>
    bringyourctl proxy keygen
    bringyourctl proxy openvpn-keygen
    bringyourctl proxy reset-client-ipv4
    bringyourctl proxy inspect <proxy_id>
    bringyourctl provider inspect --client_id=<client_id>
    bringyourctl provider subnet-latency-split [--ratio=<ratio>]
    bringyourctl provider failed-exempt [--connect_groups=<connect_groups> --share=<percent> | --off]
    bringyourctl provider slot-keep [--connect_groups=<connect_groups> --share=<percent> | --off]
    bringyourctl model migrate provide-mode
    bringyourctl model migrate proxy-device-config
    bringyourctl model migrate client-reliability-partition [--dry-run] [--finalize] [--parallel=<n>] [--oneshot]
    bringyourctl model migrate contract-partition [--cutover-day=<date>] [--dry-run] [--finalize] [--rollback] [--abort]
    bringyourctl model migrate provider-egress-health-partition [--copy-days=<n>] [--dry-run] [--swap] [--verify] [--rollback] [--abort] [--drop-old]
    bringyourctl model migrate close-evidence-partition [--cutover-week=<date>] [--dry-run] [--finalize] [--rollback] [--abort]
    bringyourctl model migrate provider-work-session-partition [--cutover-week=<date>] [--dry-run] [--finalize] [--rollback] [--abort] [--drop-legacy]
    bringyourctl model migrate finished-task-partition [--cutover-day=<date>] [--dry-run] [--finalize] [--rollback] [--max-copy-rows=<n>] [--abort]
    bringyourctl model migrate table-swap --table=<table> [--dry-run] [--rollback] [--drop-old] [--abort]
    bringyourctl model migrate audit-device-event-partition [--cutover-day=<date>] [--dry-run] [--finalize] [--rollback] [--max-copy-rows=<n>] [--abort]
    bringyourctl model migrate debit-journal-partition [--cutover-day=<date>] [--dry-run] [--finalize] [--rollback] [--abort]
    bringyourctl model upgrade-client-reliability-index [--parallel=<n>]
    bringyourctl refresh-transfer-balances
    bringyourctl st status [--epoch=<epoch>]
    bringyourctl st deposit [--alpha_rao=<alpha_rao>] [--convert]
    bringyourctl st demand-status
    bringyourctl st demand-fund --alpha_rao=<alpha_rao> [--dry-run]
    bringyourctl st demand-transfer-stake --alpha_rao=<alpha_rao> [--dry-run]
    bringyourctl st commit --epoch=<epoch>
    bringyourctl st finalize --epoch=<epoch>
    bringyourctl st payout-dry-run --epoch=<epoch> [--out=<path>]
    bringyourctl st v2-unrecoverable --epoch=<epoch> --by=<operator>
    bringyourctl st v2-rebuild --epoch=<epoch> --by=<operator>
    bringyourctl st v2-rebuild-withdraw --epoch=<epoch> --by=<operator>
    bringyourctl st v2-activation
    bringyourctl st v1-sweep-status
    bringyourctl st v2-activation-clear --no_id=<no_id> --first_epoch=<first_epoch> --vault_v2_address=<vault_v2_address> --settlement_v2_address=<settlement_v2_address> --by=<operator>
    bringyourctl st ctf-outage --start=<start_time> --end=<end_time> --reason=<reason> --by=<operator>
    bringyourctl st v2-extender-replay --epoch=<epoch> [--out=<path>]
    bringyourctl st v2-extender-shadow --epoch=<epoch> [--out=<path>]
    bringyourctl st v2-shadow-close [--epoch=<epoch>] [--block=<block>] [--funding_rao=<rao>] [--budget=<duration>] [--max_time=<duration>] [--statement_timeout=<duration>] [--out=<path>]
    bringyourctl st v2-week-proof --answers=<answers> --progress=<path> [--epoch=<epoch>] [--from=<time>] [--to=<time>] [--plans] [--judge] [--metrics=<url>] [--brake=<promql>] [--span=<duration>] [--read_share=<share>] [--max_time=<duration>] [--statement_timeout=<duration>] [--out=<path>]
    bringyourctl st v2-epoch-step --epoch=<epoch> --by=<operator> [--max_time=<duration>]
    bringyourctl st v2-platform-endpoints
    bringyourctl st v2-platform-endpoint-register --client_id=<client_id> --kind=<kind> --by=<operator>
    bringyourctl st v2-platform-endpoint-revoke --client_id=<client_id> --by=<operator>
    bringyourctl grafana load-defaults [--grafana_url=<grafana_url>] [--dashboards_only]
    bringyourctl grafana reconcile-alerting [--grafana_url=<grafana_url>]
    bringyourctl grafana test-alert [--grafana_url=<grafana_url>]
    bringyourctl crash-reports list [--since=<since>] [--limit=<n>]
    bringyourctl crash-reports get <report_id>
    bringyourctl feedback-logs list [--since=<since>] [--limit=<n>]
    bringyourctl feedback-logs get <feedback_id> [--out=<path>]
    bringyourctl log id-hash [--at=<at>] <identifier>...
    bringyourctl log unchecked-audit --revoked=<path> [--samples=<path>]

Options:
    -h --help     Show this screen.
    --ratio=<ratio>  provider subnet-latency-split: list the providers at or
                   over this multiple of their subnet's lowest latency
                   [default: 2].
    --connect_groups=<connect_groups>  provider failed-exempt: the connect
                   groups whose failed providers may be exempt from the client
                   limit in their address group, comma separated, or all.
                   provider slot-keep: those whose failed providers' slots are
                   kept after their connections end.
    --share=<percent>  provider failed-exempt, provider slot-keep: the share
                   of the address groups, a whole percent from 1 to 100.
    --version     Show version.
    -r --realm=<realm>  Search realm.
    -t --type=<type>    Search type.
    -d, --distance=<distance>  Search distance.
    -a            All locations.
    --user_auth=<user_auth>
    --network_name=<network_name>
    --network_id=<network_id>
    --user_id=<user_id>
    --secret=<secret>
    --set=<limit>  Set the network's Embed plan client allowance: the top-level
                   client limit and the concurrent connection limit (the defaults
                   are 100 and the tier's concurrent_clients).
    --clear        Return the network to the default limits. With network
                   drift-test, remove the network's drift test origins.
    --cutover-week=<date>  The Monday (YYYY-MM-DD, UTC) from which new close
                   reports (or provider work session events) go to weekly
                   partitions; prepare only.
    --rollback     Undo the contract partition swap while no daily
                   partition holds a row (the close evidence swap while few
                   rows are outside its legacy partition; the finished_task
                   swap, copying back the rows of its daily partitions); or
                   the egress health history's swap while its old table
                   exists, keeping the rows written since.
    --abort        Drop a prepared, unfinalized contract, close evidence or
                   finished_task partition cutover, or the egress health
                   history's staged table and mirror.
                   With model migrate table-swap, remove the change capture
                   (triggers, log, function) and the twin that an
                   interrupted run left.
    --cutover-day=<date>  The day (YYYY-MM-DD, UTC) from which finished tasks
                   (or device audit events) go to daily partitions, at least 12
                   hours ahead; prepare only.
                   With contract-partition, the day from which new contracts
                   go to daily partitions, at least 24 hours ahead; prepare
                   only.
                   With debit-journal-partition, the day from whose contracts
                   the transfer debit journal's rows go to daily partitions,
                   at least 12 hours ahead; prepare only.
    --max-copy-rows=<n>  With a finished_task --rollback, the most rows of the
                   daily partitions it copies back under its exclusive lock;
                   omitted uses 200000 (1000000 for audit_device_event).
    --copy-days=<n>  Days of egress health history the partitioned table
                   takes: today and the days before it, at least 2
                   [default: 2].
    --swap         Swap the prepared, partitioned egress health history in.
    --verify       Check the partitioned egress health history against the
                   old table.
    --drop-old     Drop the old egress health history once --verify passes.
                   With model migrate table-swap, drop the table's kept old
                   table once its rollback window (a day) has passed.
    --max-rows=<n>  With db contract-legacy-compact, the most live rows a
                   legacy leaf may hold to be rewritten (default 100000, at
                   most 250000). With the reaper's 60k unsettled contracts,
                   contract_close holds about twice as many rows.
    --count-timeout=<duration>  With db contract-legacy-compact, the bound
                   of each leaf's live row count, a read only walk of its
                   primary key (Go duration, default 5s, at most 1m).
    --compact-timeout=<duration>  With db contract-legacy-compact, the bound
                   of each leaf's CLUSTER once it holds the leaf's lock, which
                   it waits for at most 1s (Go duration, default 3s, at most
                   10s). Statements on that leaf wait behind it.
    --table=<table>  With db contract-legacy-compact, the one contract table
                   whose legacy leaf to compact; every one when omitted. With
                   db contract-legacy-export drop, the detached table to drop,
                   by its schema qualified name. With
                   model migrate table-swap, the table whose live rows
                   are copied into a fresh twin and swapped in under its name
                   (PARTITION-CANDIDATES.md §4.4): pending_task, with every
                   taskworker stopped. The copy and the index builds run
                   before the lock, with a change capture on; the lock is
                   held only to apply the changes since and swap the names.
                   The old table is kept for --rollback until --drop-old.
    --drop-legacy  Detach, then drop, provider_work_session_event_legacy once
                   the journal's drop guard admits it, an hour after the
                   cutover week starts (owner, 2026-11-15). A connection
                   admitted before the cutover that retires later is
                   journaled without its network id.
    --mode=<mode>  With db close-evidence-retention, set the close evidence
                   retention's brake: on, or off to stop the row deletes
                   from their next batch, and the weekly drops of
                   partitioned evidence below 91 days from their next run.
                   While it is on the evidence keeps its 7-day window. With
                   db usage-archive-export, set
                   the export control's mode: on drops exported, verified
                   weeks early, dry_run verifies them and keeps them, final
                   drops weeks no SN epoch can still read, exported or not
                   (it can't be undone), off drops nothing early from the
                   next retention pass. With
                   db contract-origin-unlink, set the unlink's mode: off,
                   dry_run (reads and counts, changes nothing) or on, from
                   its next batch. With db contract-horizon, the same for the
                   contract horizon reaper.
    --max-rows-per-second=<n>  With db close-evidence-retention, set the
                   brake's rate: rows deleted a second, at most 5000; 0 stops
                   the deletes. With db contract-origin-unlink and db
                   contract-horizon, the contracts read a second, at most
                   5000; 0 is off.
                   With db contract-legacy-export capture, the rows staged a
                   second (default 30000).
    --remove       With db close-evidence-retention, delete the brake, so the
                   code's default rate (1000 a second) applies. With db
                   usage-archive-export, delete the export control, so no
                   week of the usage archive drops before its 52 weeks. With
                   db contract-origin-unlink, delete the control, so the
                   code's settings apply (mode off). With db
                   contract-horizon, delete the control, so the code's
                   settings apply (mode on, 16 days).
    --horizon-days=<n>  With db contract-horizon, how long past its close a
                   contract is kept, in whole days (14 to 18). The published
                   texts give 16, and 18 while a weekly settlement is late.
    --past-published  With db contract-horizon --horizon-days, admit more than
                   18 days, up to 91. Only after the published texts (privacy
                   policy, threat model, law enforcement page) say so.
    --final-usage=<mode>  With db contract-horizon, whether a deleted contract
                   leaves a copy of its usage once every SN epoch that could
                   read it is recorded: drop leaves none, keep copies it to
                   the usage archive.
    --side-records=<switch>  With db contract-user-cut, whether the rows that
                   outlive a contract's settlement leave out its user: on,
                   off, or default for the code's own (on).
    --unlink-at-close=<switch>  With db contract-user-cut, whether a contract
                   loses its user in the write that closes it. Needs the side
                   records.
    --age-days=<n> With db contract-origin-unlink, the window in whole days
                   (14 to 91): a contract keeps its origin until this long
                   past its creation and its close.
    --close-time-floor=<date>  With db usage-archive-export, the close time
                   floor (YYYY-MM-DD, UTC), or rolling for none: a week leaves
                   early only when it ends by the floor and every row closed
                   before it. Whatever is set, the floor in force is never
                   later than 25 days ago, nor than a week before the window
                   of an SN epoch not yet recorded; with rolling it is the
                   earlier of the two.
    --max-weeks-per-pass=<n>  With db usage-archive-export, the early drops
                   (or dry-run verifications) of one retention pass, 1 to 4.
    --lock-timeout=<duration>  With db reindex-index, how long the rebuild
                   waits for its table's lock to clear before it starts, and
                   then for each lock and snapshot wait (Go duration, default
                   1h).
    --timeout=<duration>  With db reindex-index, the longest the rebuild may
                   run (Go duration, default 8h).
    --parallel=<n> With db reindex-index, the build's parallel maintenance
                   workers, 0 to 8 (default 0: one cpu).
    --checkpoint=<path>  With evidence move-flat, the durable cursor of the
                   move of the legacy flat evidence content objects to their
                   sharded keys: a run resumes from it and advances it after
                   each batch; refusals append to <path>.refused.jsonl. With
                   evidence move-flat-verify, also read rows past its cursor
                   and check that their flat objects still read through the
                   readers' fallback.
    --journal=<path>  With evidence move-flat, append each object moved,
                   deduplicated, removed or refused (one JSON line each); with
                   evidence move-flat-verify, the journal whose moved objects
                   to check; with evidence remove-verify, the journal whose
                   removed items to check.
    --objects-per-second=<n>  With evidence move-flat, objects begun a second
                   (default 200).
    --workers=<n>  With evidence move-flat, objects in flight at once
                   (default 96).
    --batch-rows=<n>  With evidence move-flat, st_client_key_history rows a
                   batch; the checkpoint advances per batch (default 1000).
    --until-created=<time>  With evidence move-flat, end the run before the
                   first row of a client created at or after this RFC 3339
                   time (its id's leading 48 bits): clients created after the
                   sharded-write cutover (2026-11-16) have sharded evidence.
    --snapshot=<path>  With evidence move-flat, read the content hashes from
                   this evidence snapshot-hashes file instead of the live
                   st_client_key_history, in the same key order, so the same
                   checkpoint continues on either.
    --pages-per-second=<n>  With evidence snapshot-hashes, st_client_key_history
                   heap pages read a second (default 2000, about 20000 rows),
                   while Main's health gates are open.
    --batch-pages=<n>  With evidence snapshot-hashes, heap pages a statement
                   (default 1000).
    --max-moves=<n>  With evidence move-flat, stop once this many flat objects
                   are removed (in a removal, items removed; in a dry run,
                   would be); objects in flight then finish (a canary).
                   Omitted, run to the end.
    --remove-created-before=<time>  With evidence move-flat, remove instead
                   of moving (owner 2026-12-08): every object stored for each
                   row's hash, flat or sharded, once each reads back as a
                   verified client-key registration created before this RFC
                   3339 time, which must be at least 22 days ago. An item with
                   any other object keeps them all. MinIO's error, latency and
                   host load gates also hold the run. A reader that needs a
                   removed registration publishes it again from PostgreSQL
                   (evidencemove/remove.go).
    --journal-removed-every=<n>  With evidence move-flat, the journal keeps
                   one in this many removed items, and every other result
                   (default 1).
    --sample=<n>   With evidence move-flat --snapshot and --dry-run, classify
                   this many snapshot records drawn uniformly, instead of
                   reading from the checkpoint, and estimate the whole
                   snapshot; with --remove-created-before, remove only from
                   such a sample (a canary). With evidence remove-verify, the
                   removed items to check (default 200).
    --sample-in-history  With evidence move-flat --sample, keep only the
                   sampled rows st_client_key_history still holds: a canary
                   whose removed registrations remove-verify can publish
                   again from their rows, as an observation would.
    --fallback-sample=<n>  With evidence move-flat-verify, the rows past the
                   checkpoint to check (default 200).
    --sample-rows=<n>  With evidence flat-census, about how many
                   st_client_key_history rows to sample, by page (default 3000).
    --enable       Enable Embed for the network, once its sales contract is
                   signed: its data-cap and ACL-group APIs open.
    --client-limit=<limit>  With --enable, also set the network's client
                   allowance: the top-level client limit and the concurrent
                   connection limit. With network embed-starter, set it.
                   With network embed-approve, the offer's client allowance
                   (default 100000).
    --monthly-bytes=<bytes>  With network embed-starter, the data the network
                   gets at the start of each UTC month of the term, such as
                   1tib; unused data is not carried over. With network
                   embed-approve, the offer's monthly data in decimal units,
                   a byte count or such as 10tb (default 10000000000000).
    --months=<months>  With network embed-starter, the term in months, the
                   current month first (default 12). With network
                   embed-approve, the offer's term: at least that many full
                   months from the acceptance (default 3).
    --campaign=<campaign>  With acquisition report, only the sign-ups whose
                   utm_campaign is this value, as the server keeps it
                   (lowercase).
    --status=<status>  With network embed-requests, only the requests in
                   this state: pending, approved, declined or accepted.
    --grant        With network founder, put the network on the Pro (Founder)
                   plan, the owner's grant: an active row, basis owner_grant,
                   1000 active hosted proxies. Only for a live network that
                   holds Pro, has a paid Pro period (a store or crypto purchase,
                   or a redeemed paid code whose balance is Pro) and has no
                   Founder row. A dry run unless --commit.
    --stop         With network embed-starter, end the monthly allowance's
                   term now; this month's grant runs to its end.
    --disable      Disable Embed for the network and return it to the default
                   limits. Caps and ACL groups already set stay enforced, and
                   the network's client tokens stay refused on admin routes.
                   With network drift-test, switch the network's drift tests
                   off: it allocates none and its tokens start no more runs,
                   until an --enable switches them on again.
    --origins=<origins>  With network drift-test, the parent origins the
                   network's drift tests may be framed from, comma separated:
                   https origins, or http://localhost and http://127.0.0.1 on
                   any port.
    --drift_test_id=<drift_test_id>  A drift test, for lag drift-test.
    --revoke       With lag drift-test, revoke the drift test: it keeps its
                   runs and verdict and starts no more runs.
    --level=<level>  The public health level: degraded (the default), partial,
                   major or full, mildest first.

    --private-stdin  Read the bounded private expiry request from stdin.
    --apply          Apply the scoped expiry request; omission is a read-only preview. With reengagement suppress, write the suppression of the dry run whose digest is --expect. With db scrub-network-create-secrets, rewrite the audit rows of the dry run whose digest is --expect. With db contract-legacy-settle, settle the plan of the dry run whose token is --expect.
    --contract_id=<contract_id> The contract to close
    --target_id=<target_id>     The contract_close.party (either "destination" or "source")
    --used_transfer_byte_count=<used_transfer_byte_count>   Bytes used
    --store=<store>  Limit payment reconciliation to one store: stripe, apple, google, solana, x402, monero, zcash, bittensor, bitcoin or ethereum.
    --asset=<asset>  A crypto payment asset: usdc_solana, zec or xmr.
    --state=<state>  A crypto invoice status: pending, seen, confirming, paid, expired or review.
    --intent=<intent_id>  A crypto invoice id.
    --week=<week>    With payins release, the sweep's week: its Monday, as YYYY-MM-DD.
    --coin=<coin>    With payins release, a sweep coin: btc, eth, sol, tao, usdc, zec or xmr.
    --transfer=<transfer>  A wallet send by the id payins status names.
    --btc-tx=<txid>  With payins settle-swap, the verified venue withdrawal transaction for this XMR send.
    --btc-amount=<amount>  Exact BTC delivered to the pinned exchange address after fees.
    --sent=<txid>    With payins settle, the transaction id the wallet shows for that send.
    --not-sent       With payins settle, the wallet shows no such send: its amount goes with the next week's transfer.
    --sanctions-cleared  With crypto credit, credit an invoice whose payment the sanctions screen held as a match (sanctions_hold): only once the owner and counsel cleared it. With crypto return, record the return of such a payment: only once the owner and counsel cleared it.
    --signing-key-file=<path>  With crypto alchemy-webhook, the file the webhook's signing key is written to (mode 0600) when Alchemy returns it; it is never printed.
    --tx=<signature>  With crypto credit-usdc, the Solana transaction signature of the payment recorded unfulfilled (no_intent) that pays the invoice: owner's go only, for a memo-less payment whose amount is not the quote's.
    --address=<payout_address>  The address the account holder gave for a refund or a return, in the payment's coin.
    --reference=<reference>  With crypto refund, the Solana Pay reference of a payment of the old endpoints (POST /solana/payment-intent, POST /pay/data/solana-intent), which no crypto invoice names, that has no refund code (its client did not show one, or it was made before them).
    --refund-code=<refund_code>  With crypto refund, the refund code the buyer received with the invoice (REFUND-XXXX-...), which they present to claim a refund: the only way to what a payment unlinked with its refund code bought.
    --return-tx=<return_tx>  With crypto refund or crypto return, the outgoing transaction the owner sent the coins back in.
    --receipt=<receipt>  With crypto return, a held receipt of the crypto rail as crypto show prints it: <tx>/<output>, with --asset.
    --usdc-tx=<signature>  With crypto return, the Solana transaction signature of a USDC payment recorded unfulfilled (no_intent or underpaid). With crypto not-a-payment, of one recorded no_intent that is not a customer's payment.
    --key=<key>  With wallets remove-refused-key, an ed25519 key the wallet checks refuse (a small-order or non-canonical key): 64 hex digits, a Solana address or a Bittensor ss58 address.
    --expect=<digest>  The digest the account-points backfill-blocks, network founder --grant, network unban, network appsumo-pro, network sign-out-all, network trim-proxies, network keep-proxy-locations, balance move-redeemed, balance grant, pro cycle-grant, network embed-starter, network embed-approve, network embed-decline, crypto credit-usdc, crypto refund, crypto return, crypto not-a-payment, payouts close-attempted, contracts close-due, reengagement suppress, db scrub-network-create-secrets, db contract-legacy-settle, network reindex-names, payments goodwill, wallets remove-refused-key, wallets disconnect, network remove or oauth client-delete dry run printed; --commit and --apply refuse any other census.
    --network_ids_file=<path>  With reengagement suppress, the networks to suppress: one network id a line; blank lines and lines starting with # are skipped. With pro cycle-grant, the networks to grant: one network id a line; blank lines are skipped.
    --client_ids_file=<path>  With oauth client-delete, the OAuth clients to delete: one client id a line (a cimd client id is its url); blank lines and lines starting with # are skipped.
    --allow_network_ids=<network_ids>  With oauth client-delete, the networks, comma separated, whose consents, codes and refresh tokens may be deleted or revoked with the clients; a client with a row of any other network is refused. Omitted, a client with any such row is refused.
    --transaction_id=<transaction_id>  With payments goodwill, the App Store transaction id that paid the window the marker keeps.
    --purchase_token=<purchase_token>  With payments goodwill, the Google Play purchase token of the window the marker keeps.
    --order_id=<order_id>  With payments goodwill, the Google Play order id (the GPA. id on the receipt) that paid the window the marker keeps.
    --until=<until>  With payments goodwill, the time (RFC 3339) before which the window is never ended; for a Google Play purchase, at most the end of its open window.
    --after=<event_id>  With db scrub-network-create-secrets, scrub only the audit rows after this event id: a stopped --apply prints the last one it committed. With network reindex-names, index only the networks after this network id: a stopped or --max_networks --commit prints the last one it committed.
    --through=<event_id>  With db scrub-network-create-secrets, the newest audit event id in scope; the dry run defaults to the newest row and prints it, and --apply needs the one the dry run printed. With network reindex-names, the newest network id in scope; the dry run defaults to the newest network created 10 minutes or longer ago and prints it, and --commit needs the one the dry run printed.
    --batch=<n>  With db scrub-network-create-secrets, the audit rows each statement reads and each transaction rewrites, at most 5000 (the default). With network reindex-names --commit, the networks each transaction indexes, at most 200 (default 10).
    --batch-pause=<duration>  With db scrub-network-create-secrets, the wait after each batch (Go duration; default 2s). With network reindex-names --commit, the wait after each batch (default 2s).
    --min-close-age=<duration>  With db contract-legacy-settle, settle only contracts that closed at least this long ago (Go duration; default 48h). With db contract-legacy-export, never drop a contract that closed less than this long ago (default 192h, at least 168h).
    --from-week=<date>  With db contract-legacy-export, the first archive week whose contracts are captured (a Monday, YYYY-MM-DD). Every contract of the legacy minted before it is kept. A run in progress carries its own.
    --inputs=<path>  With db contract-legacy-export plan, a file of what inputs-sql read (its one SELECT through psql -At) instead of the database.
    --horizon=<duration>  With db contract-legacy-export, the contract horizon reaper's horizon (default 432h): a contract minted or closed within it is kept, unless --drop-within-horizon.
    --drop-within-horizon  With db contract-legacy-export, contracts inside the horizon go too (owner decision F4), down to --min-close-age.
    --sn-amended-from-epoch=<n>  With db contract-legacy-export, the first SN epoch the extender amendment covers, signed off by the SN25 owner (F3). Without it every epoch not recorded counts as amended, and a contract that closed in one stays live.
    --sn-margin=<duration>  With db contract-legacy-export, how long before an amended epoch's placed window a contract's live row stays (default 168h, at least 24h).
    --max-keep=<n>  With db contract-legacy-export, the most contracts kept (default 20000, at most 200000).
    --export-batch-rows=<n>  With db contract-legacy-export, the rows of a capture batch (default 250000).
    --max-duration=<duration>  With db contract-legacy-export capture, stop between batches after this long; run again to go on.
    --cancel-routine-vacuums  With db contract-legacy-export swap and undo, cancel a routine autovacuum of a legacy leaf right before the lock request: never an anti-wraparound one, nor one of a leaf 400M transaction ids old.
    --swap-lock-timeout=<duration>  With db contract-legacy-export swap and undo, the longest wait for their ACCESS EXCLUSIVE locks (default 1.2s).
    --swap-work-timeout=<duration>  With db contract-legacy-export swap and undo, the longest they hold the locks (default 700ms, at most 5s). With the wait it reaches the application's 2s lock bound at 800ms: past it, a statement queued behind them may fail.
    --max-locked-check=<duration>  With db contract-legacy-export check and swap, the longest the checks under the locks may take when rehearsed without them (default 350ms).
    --free-bytes=<n>  With db contract-legacy-export, the free bytes on the database host's data filesystem, read at --gates-at.
    --gates-at=<time>  With db contract-legacy-export, when the host's gates were read (RFC 3339); at most 10 minutes ago.
    --deploy-lock=<owner>  With db contract-legacy-export, the owner line of the deploy lock this run holds.
    --validator-idle=<duration>  With db contract-legacy-export, how long the SN25 validator stays idle; swap, undo and drop need 15m.
    --owner-go=<go>  With db contract-legacy-export drop, the owner's words, when, and who relayed them.
    --confirm-table=<table>  With db contract-legacy-export drop, the table's schema qualified name, typed again.
    --confirm-rows=<n>  With db contract-legacy-export drop, the row count verify printed for the table, typed.
    --max-contract-id=<contract_id>  With db contract-legacy-settle, the contract id bound of the scope; omitted reads the upper bound of the legacy partition (no bound while the contract tables are not partitioned).
    --max-contracts-per-second=<n>  With db contract-legacy-settle --apply, the most contracts settled a second, one transaction each (default 50).
    --max-contracts=<n>  With db contract-legacy-settle --apply, the most planned contracts settled in this run; omitted settles every one.
    --charge-live-grants  With db contract-legacy-settle, settle a contract whose charge falls on a grant that is still live (owner's go); held otherwise.
    --before=<before>  With contracts close-due, the deadline bound (RFC 3339) of the contracts to retire; the dry run defaults to a minute ago and prints it, and --commit needs the one the dry run printed.
    --file=<file>  For account-points backfill-blocks, the awards the dry run saves and --commit commits (omitted, operator-block-points-<digest>.json).
    --blocks=<blocks>  With account-points backfill-blocks, the operator blocks to award, comma separated; omitted, every completed block past the earning boundary that has not expired. A block that has its points is skipped; an expired block, past client_reliability retention or recorded expired by the daily award, is refused.
    --commit  With account-points backfill-blocks, commit the awards of the dry run whose digest is --expect; with network founder --grant, write the Founder row its dry run with that digest printed; with network unban, remove the ban its dry run with that digest printed and record its audit event; with network appsumo-pro, mark the balance its dry run with that digest printed as Pro and record its audit event; with network sign-out-all, sign the network out as its dry run with that digest printed; with balance move-redeemed, move the balance its dry run with that digest printed; with balance grant, write the grant its dry run with that digest printed; with pro cycle-grant, grant each network the cycle its dry run with that digest printed, through the hourly sweep's grant; with network embed-starter, write the Embed plan its dry run with that digest printed; with network embed-approve or embed-decline, write the decision its dry run with that digest printed; with contracts close-due, retire the contracts of the dry run whose digest is --expect; with network trim-proxies, remove the hosted proxies of the dry run whose digest is --expect; with network keep-proxy-locations, mark the hosted proxies of the dry run whose digest is --expect; with crypto credit-usdc, credit the invoice from the payment as its dry run with that digest printed; with crypto refund, record the refund and end what the payment bought as its dry run with that digest printed; with crypto return, record the return as its dry run with that digest printed; with crypto not-a-payment, close the record its dry run with that digest printed; with payouts close-attempted, write the decisions of the dry run whose digest is --expect; with payments goodwill, write the goodwill marker its dry run with that digest printed; with network reindex-names, index the networks of the dry run whose digest is --expect; with oauth client-delete, delete the clients of the dry run whose digest is --expect; with wallets remove-refused-key, remove the rows of the dry run whose digest is --expect; with wallets disconnect, disconnect the wallets of the dry run whose digest is --expect. Without it the run is a read-only dry run.
    --remove-clients  With network sign-out-all, also deactivate every active client of the network as /network/remove-clients does.
    --forfeit=<payment_ids>  With payouts close-attempted, close these payments, comma separated, as the owner forfeited them, without reading Circle: each must be a canceled payment an attempt of which reached Circle, not completed and not closed, or the run refuses them all and writes nothing.
    --network_ids=<network_ids>  With network trim-proxies, the networks to trim, comma separated; omitted, every network that holds a hosted proxy (a paged scan of proxy_client).
    --include_pro  With network trim-proxies, also trim the Pro networks named in --network_ids, at, over or under the Pro cap; refused without --network_ids. A Pro network not named, and a network with a client allowance (an Embed row), is never trimmed.
    --keep=<keep>  With network trim-proxies, the active hosted proxies each trimmed network keeps, its newest by client id; omitted, the free cap (1).
    --keep_described  With network trim-proxies, also keep every hosted proxy with a description (a name its owner gave it).
    --keep_used_since=<since>  With network trim-proxies, also keep every hosted proxy used at or after this RFC 3339 time: its last contract (a transfer one of its clients created) or its last auth (its creation, or a connect of one of its clients) is that recent. Both are recorded at most once an hour.
    --list  With network trim-proxies, also print each kept and removed hosted proxy of each trimmed network, with why it is kept.
    --rate=<rate>  With network trim-proxies --commit, hosted proxies removed a second, in batches of 500; omitted, 200.
    --balance_id=<balance_id>  With balance move-redeemed, the unused balance a redeemed balance code granted, left on a deleted network; with network appsumo-pro, the unused data balance on the network that an AppSumo code granted.
    --to_network_id=<network_id>  With balance move-redeemed, the network the balance and its code move to.
    --balance=<balance>  With balance-code create, the data each code grants; with balance grant, the data the grant gives, such as 500GiB.
    --end=<end>  With balance grant, when the grant ends (RFC 3339, such as 2026-11-26T01:00:00Z); it starts at the commit. With stats rollup-transfer and stats backfill, the last day (YYYY-MM-DD); with st ctf-outage, the outage's end.
    --since=<since>  With crash-reports list, the first day listed (YYYY-MM-DD or RFC 3339); omitted, the last 30 days. With feedback-logs list, the earliest upload listed (RFC 3339, or a duration back from now such as 2h); omitted, every stored zip.
    --out=<path>  With feedback-logs get, the file the zip is written to with mode 0600, never over an existing file, or a directory to write feedback_<feedback_id>.zip in; omitted, a new private directory under /mnt/data/temp. feedback-logs is read only: it never writes, copies or removes a stored zip, and reads no database.
    --at=<at>  With log id-hash, a time (RFC 3339) in the period whose tokens are printed, with the period before it; omitted, now.
    --revoked=<path>  With log unchecked-audit, the revoked ids, one a line, each optionally followed by when it was revoked (RFC 3339); # starts a comment.
    --samples=<path>  With log unchecked-audit, the log lines holding the services' samples of credentials accepted without their revocation check (warpctl logs output); omitted, standard input.
    -c --count=<count>	Number to process [default: 1000].`

func main() {
	usage := bringyourctlUsage

	opts, err := docopt.ParseArgs(usage, os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}

	if preflight, _ := opts.Bool("release-preflight"); preflight {
		releasePreflightCommand(opts)
	} else if transitionStatus, _ := opts.Bool("sn-transition-status"); transitionStatus {
		status, err := controller.GetProviderPayoutTransitionStatus(context.Background())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := json.NewEncoder(os.Stdout).Encode(status); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else if db, _ := opts.Bool("db"); db {
		if version, _ := opts.Bool("version"); version {
			dbVersion(opts)
		} else if migrate, _ := opts.Bool("migrate"); migrate {
			dbMigrate(opts)
		} else if vacuum, _ := opts.Bool("vacuum"); vacuum {
			dbVacuum(opts)
		} else if maintenance, _ := opts.Bool("maintenance"); maintenance {
			dbMaintenance(opts)
		} else if audit, _ := opts.Bool("audit"); audit {
			dbAudit(opts)
		} else if backfill, _ := opts.Bool("backfill-sweep-destination-id"); backfill {
			dbBackfillSweepDestinationId(opts)
		} else if backfillReap, _ := opts.Bool("backfill-contract-reap-time"); backfillReap {
			dbBackfillContractReapTime(opts)
		} else if sweepOrphans, _ := opts.Bool("sweep-orphans"); sweepOrphans {
			dbSweepOrphans(opts)
		} else if scrubClientAddresses, _ := opts.Bool("scrub-client-addresses"); scrubClientAddresses {
			dbScrubClientAddresses(opts)
		} else if replaceKeptPlaces, _ := opts.Bool("replace-kept-places"); replaceKeptPlaces {
			dbReplaceKeptPlaces(opts)
		} else if scrubNetworkCreateSecrets, _ := opts.Bool("scrub-network-create-secrets"); scrubNetworkCreateSecrets {
			os.Exit(dbScrubNetworkCreateSecretsCommand(opts))
		} else if keyHistoryFloor, _ := opts.Bool("key-history-floor"); keyHistoryFloor {
			dbKeyHistoryFloor(opts)
		} else if closeEvidenceRetention, _ := opts.Bool("close-evidence-retention"); closeEvidenceRetention {
			dbCloseEvidenceRetention(opts)
		} else if contractOriginUnlink, _ := opts.Bool("contract-origin-unlink"); contractOriginUnlink {
			dbContractOriginUnlink(opts)
		} else if contractHorizon, _ := opts.Bool("contract-horizon"); contractHorizon {
			dbContractHorizon(opts)
		} else if contractUserCut, _ := opts.Bool("contract-user-cut"); contractUserCut {
			dbContractUserCut(opts)
		} else if usageArchiveExport, _ := opts.Bool("usage-archive-export"); usageArchiveExport {
			dbUsageArchiveExport(opts)
		} else if reindexIndex, _ := opts.Bool("reindex-index"); reindexIndex {
			dbReindexIndex(opts)
		} else if dropEscrowBalanceIndex, _ := opts.Bool("drop-escrow-balance-index"); dropEscrowBalanceIndex {
			dbDropEscrowBalanceIndex(opts)
		} else if prepareSweepPaymentIndex, _ := opts.Bool("prepare-sweep-payment-index"); prepareSweepPaymentIndex {
			dbPrepareSweepPaymentIndex(opts)
		} else if dropSweepPaymentIndex, _ := opts.Bool("drop-sweep-payment-index"); dropSweepPaymentIndex {
			dbDropSweepPaymentIndex(opts)
		} else if contractLegacyCompact, _ := opts.Bool("contract-legacy-compact"); contractLegacyCompact {
			dbContractLegacyCompact(opts)
		} else if contractLegacyExport, _ := opts.Bool("contract-legacy-export"); contractLegacyExport {
			os.Exit(dbContractLegacyExportCommand(opts))
		} else if contractLegacySettle, _ := opts.Bool("contract-legacy-settle"); contractLegacySettle {
			os.Exit(dbContractLegacySettleCommand(opts))
		}
	} else if evidence, _ := opts.Bool("evidence"); evidence {
		if moveFlatVerify, _ := opts.Bool("move-flat-verify"); moveFlatVerify {
			evidenceMoveFlatVerifyCommand(opts)
		} else if removeVerify, _ := opts.Bool("remove-verify"); removeVerify {
			evidenceRemoveVerifyCommand(opts)
		} else if moveFlat, _ := opts.Bool("move-flat"); moveFlat {
			evidenceMoveFlatCommand(opts)
		} else if snapshotHashes, _ := opts.Bool("snapshot-hashes"); snapshotHashes {
			evidenceSnapshotHashesCommand(opts)
		} else if flatCensus, _ := opts.Bool("flat-census"); flatCensus {
			evidenceFlatCensusCommand(opts)
		}
	} else if search, _ := opts.Bool("search"); search {
		if add, _ := opts.Bool("add"); add {
			searchAdd(opts)
		} else if around, _ := opts.Bool("around"); around {
			searchAround(opts)
		} else if remove, _ := opts.Bool("remove"); remove {
			searchRemove(opts)
		} else if clear, _ := opts.Bool("clear"); clear {
			searchClear(opts)
		}
	} else if stats, _ := opts.Bool("stats"); stats {
		if compute, _ := opts.Bool("compute"); compute {
			statsCompute(opts)
		} else if exportSamplesFlat, _ := opts.Bool("export-samples-flat"); exportSamplesFlat {
			statsExportSamplesFlat(opts)
		} else if diffSamples, _ := opts.Bool("diff-samples"); diffSamples {
			statsDiffSamples(opts)
		} else if exportSamples, _ := opts.Bool("export-samples"); exportSamples {
			statsExportSamples(opts)
		} else if export, _ := opts.Bool("export"); export {
			statsExport(opts)
		} else if providersMap, _ := opts.Bool("providers-map"); providersMap {
			statsProvidersMap(opts)
		} else if import_, _ := opts.Bool("import"); import_ {
			statsImport(opts)
		} else if migrate202608, _ := opts.Bool("migrate-202608"); migrate202608 {
			statsMigrate202608(opts)
		} else if sweepProviders, _ := opts.Bool("sweep-providers"); sweepProviders {
			statsSweepProviders(opts)
		} else if rollupTransfer, _ := opts.Bool("rollup-transfer"); rollupTransfer {
			statsRollupTransfer(opts)
		} else if backfill, _ := opts.Bool("backfill"); backfill {
			statsBackfill(opts)
		} else if purgeSamples, _ := opts.Bool("purge-samples"); purgeSamples {
			statsPurgeSamples(opts)
		} else if addSample, _ := opts.Bool("add-sample"); addSample {
			statsAddSample(opts)
		}
	} else if locations, _ := opts.Bool("locations"); locations {
		if addDefault, _ := opts.Bool("add-default"); addDefault {
			locationsAddDefault(opts)
		}
	} else if network, _ := opts.Bool("network"); network {
		if find, _ := opts.Bool("find"); find {
			networkFind(opts)
		} else if remove, _ := opts.Bool("remove"); remove {
			networkRemove(opts)
		} else if cleanupDeleted, _ := opts.Bool("cleanup-deleted"); cleanupDeleted {
			os.Exit(networkCleanupDeletedCommand(opts))
		} else if clientLimit, _ := opts.Bool("client-limit"); clientLimit {
			networkClientLimit(opts)
		} else if unban, _ := opts.Bool("unban"); unban {
			os.Exit(networkUnbanCommand(opts, os.Stdout, os.Stderr))
		} else if appSumoPro, _ := opts.Bool("appsumo-pro"); appSumoPro {
			os.Exit(networkAppSumoProCommand(opts, os.Stdout, os.Stderr))
		} else if founder, _ := opts.Bool("founder"); founder {
			if grant, _ := opts.Bool("--grant"); grant {
				os.Exit(networkFounderGrantCommand(opts, os.Stdout, os.Stderr))
			}
			networkFounder(opts)
		} else if embed, _ := opts.Bool("embed"); embed {
			networkEmbed(opts)
		} else if embedStarter, _ := opts.Bool("embed-starter"); embedStarter {
			os.Exit(networkEmbedStarterCommand(opts, os.Stdout, os.Stderr))
		} else if embedRequests, _ := opts.Bool("embed-requests"); embedRequests {
			os.Exit(networkEmbedRequestsCommand(opts, os.Stdout, os.Stderr))
		} else if embedApprove, _ := opts.Bool("embed-approve"); embedApprove {
			os.Exit(networkEmbedDecisionCommand(opts, model.NetworkEmbedDecisionApprove, os.Stdout, os.Stderr))
		} else if embedDecline, _ := opts.Bool("embed-decline"); embedDecline {
			os.Exit(networkEmbedDecisionCommand(opts, model.NetworkEmbedDecisionDecline, os.Stdout, os.Stderr))
		} else if driftTest, _ := opts.Bool("drift-test"); driftTest {
			networkDriftTest(opts)
		} else if signOutAll, _ := opts.Bool("sign-out-all"); signOutAll {
			os.Exit(networkSignOutAllCommand(opts))
		} else if trimProxies, _ := opts.Bool("trim-proxies"); trimProxies {
			os.Exit(networkTrimProxiesCommand(opts))
		} else if keepProxyLocations, _ := opts.Bool("keep-proxy-locations"); keepProxyLocations {
			os.Exit(networkKeepProxyLocationsCommand(opts, os.Stdout, os.Stderr))
		} else if reindexNames, _ := opts.Bool("reindex-names"); reindexNames {
			os.Exit(networkReindexNamesCommand(opts))
		}
	} else if lag, _ := opts.Bool("lag"); lag {
		if driftTest, _ := opts.Bool("drift-test"); driftTest {
			lagDriftTestCommand(opts)
		}
	} else if health, _ := opts.Bool("health"); health {
		os.Exit(healthCommand(opts, os.Stdout))
	} else if acquisition, _ := opts.Bool("acquisition"); acquisition {
		os.Exit(acquisitionReportCommand(opts, os.Stdout))
	} else if network, _ := opts.Bool("balance-code"); network {
		if create, _ := opts.Bool("create"); create {
			balanceCodeCreate(opts)
		} else if check, _ := opts.Bool("check"); check {
			balanceCodeCheck(opts)
		}
	} else if crashReports, _ := opts.Bool("crash-reports"); crashReports {
		os.Exit(crashReportsCommand(opts, os.Stdout, os.Stderr))
	} else if feedbackLogs, _ := opts.Bool("feedback-logs"); feedbackLogs {
		os.Exit(feedbackLogsCommand(opts, defaultFeedbackLogsSettings(), os.Stdout, os.Stderr))
	} else if logIdHash, _ := opts.Bool("id-hash"); logIdHash {
		os.Exit(logIdHashCommand(opts, os.Stdout, os.Stderr))
	} else if logUncheckedAudit, _ := opts.Bool("unchecked-audit"); logUncheckedAudit {
		os.Exit(logUncheckedAuditCommand(opts, os.Stdin, os.Stdout, os.Stderr))
	} else if balance, _ := opts.Bool("balance"); balance {
		if moveRedeemed, _ := opts.Bool("move-redeemed"); moveRedeemed {
			os.Exit(balanceMoveRedeemedCommand(opts, os.Stdout, os.Stderr))
		} else if grant, _ := opts.Bool("grant"); grant {
			os.Exit(balanceGrantCommand(opts, os.Stdout, os.Stderr))
		}
	} else if pro, _ := opts.Bool("pro"); pro {
		if cycleGrant, _ := opts.Bool("cycle-grant"); cycleGrant {
			os.Exit(proCycleGrantCommand(opts, os.Stdout, os.Stderr))
		}
	} else if send, _ := opts.Bool("send"); send {
		if networkWelcome, _ := opts.Bool("network-welcome"); networkWelcome {
			sendNetworkWelcome(opts)
		} else if authVerify, _ := opts.Bool("auth-verify"); authVerify {
			sendAuthVerify(opts)
		} else if authPasswordReset, _ := opts.Bool("auth-password-reset"); authPasswordReset {
			sendAuthPasswordReset(opts)
		} else if authPasswordSet, _ := opts.Bool("auth-password-set"); authPasswordSet {
			sendAuthPasswordSet(opts)
		} else if subscriptionTransferBalanceCode, _ := opts.Bool("subscription-transfer-balance-code"); subscriptionTransferBalanceCode {
			sendSubscriptionTransferBalanceCode(opts)
		} else if payoutEmail, _ := opts.Bool("payout-email"); payoutEmail {
			sendPayoutEmail(opts)
		}
	} else if payments, _ := opts.Bool("payments"); payments {
		if reconcile, _ := opts.Bool("reconcile"); reconcile {
			paymentsReconcile(opts)
		} else if stripeDunning, _ := opts.Bool("stripe-dunning"); stripeDunning {
			os.Exit(paymentsStripeDunning(opts, os.Stdout))
		} else if goodwill, _ := opts.Bool("goodwill"); goodwill {
			os.Exit(paymentsGoodwillCommand(opts, os.Stdout, os.Stderr))
		}
	} else if crypto, _ := opts.Bool("crypto"); crypto {
		if creditUsdc, _ := opts.Bool("credit-usdc"); creditUsdc {
			os.Exit(cryptoCreditUsdcCommand(opts, os.Stdout, os.Stderr))
		}
		if refund, _ := opts.Bool("refund"); refund {
			os.Exit(cryptoRefundCommand(opts, os.Stdout, os.Stderr))
		}
		if return_, _ := opts.Bool("return"); return_ {
			os.Exit(cryptoReturnCommand(opts, os.Stdout, os.Stderr))
		}
		if notAPayment, _ := opts.Bool("not-a-payment"); notAPayment {
			os.Exit(cryptoNotAPaymentCommand(opts, os.Stdout, os.Stderr))
		}
		os.Exit(cryptoCommand(opts, os.Stdout))
	} else if payins, _ := opts.Bool("payins"); payins {
		os.Exit(payinsCommand(opts, os.Stdout))
	} else if reengagement_, _ := opts.Bool("reengagement"); reengagement_ {
		if status, _ := opts.Bool("status"); status {
			reengagementStatus(opts)
		} else if preview, _ := opts.Bool("preview"); preview {
			reengagementPreview(opts)
		} else if scan, _ := opts.Bool("scan"); scan {
			reengagementScan(opts)
		} else if rollup, _ := opts.Bool("rollup"); rollup {
			reengagementRollup(opts)
		} else if sendTest, _ := opts.Bool("send-test"); sendTest {
			reengagementSendTest(opts)
		} else if mirrorSuppressions, _ := opts.Bool("mirror-suppressions"); mirrorSuppressions {
			reengagementMirrorSuppressions(opts)
		} else if suppress, _ := opts.Bool("suppress"); suppress {
			os.Exit(reengagementSuppressCommand(opts))
		} else if winbackBackfill, _ := opts.Bool("winback-backfill"); winbackBackfill {
			os.Exit(reengagementWinbackBackfillCommand(opts, os.Stdout))
		}
	} else if onboarding_, _ := opts.Bool("onboarding"); onboarding_ {
		if status, _ := opts.Bool("status"); status {
			onboardingStatus(opts)
		} else if preview, _ := opts.Bool("preview"); preview {
			onboardingPreview(opts)
		} else if sendTest, _ := opts.Bool("send-test"); sendTest {
			onboardingSendTest(opts)
		} else if webhookEnsure, _ := opts.Bool("webhook-ensure"); webhookEnsure {
			onboardingWebhookEnsure(opts)
		} else if rollup, _ := opts.Bool("rollup"); rollup {
			onboardingRollup(opts)
		} else if experiments, _ := opts.Bool("experiments"); experiments {
			onboardingExperiments(opts)
		}
	} else if payouts, _ := opts.Bool("payouts"); payouts {
		if closeAttempted, _ := opts.Bool("close-attempted"); closeAttempted {
			os.Exit(payoutsCloseAttemptedCommand(opts, os.Stdout, os.Stderr))
		}
	} else if contracts, _ := opts.Bool("contracts"); contracts {
		if scheduleOpen, _ := opts.Bool("schedule-open-closures"); scheduleOpen {
			limit, err := synchronousContractClosureLimit(opts)
			server.Raise(err)
			os.Exit(runSynchronousContractClosures(context.Background(), os.Stdout, limit, model.CloseOpenContractsSynchronously))
		}
		if queueExpiry, _ := opts.Bool("queue-expiry"); queueExpiry {
			os.Exit(runContractExpiryRecovery(context.Background(), os.Stdout, invokeContractExpiryRecovery))
		}
		if routeCheck, _ := opts.Bool("repair-expiry-route-check"); routeCheck {
			os.Exit(runContractExpiryRouteCheck(context.Background(), os.Stdout, inspectContractExpiryRoute))
		}
		if repairExpiry, _ := opts.Bool("repair-expiry"); repairExpiry {
			apply, _ := opts.Bool("--apply")
			os.Exit(runPrivateContractExpiryRepair(context.Background(), os.Stdin, os.Stdout, apply, invokeContractExpiryRepair))
		}
		if repairRedisExpiry, _ := opts.Bool("repair-redis-expiry"); repairRedisExpiry {
			apply, _ := opts.Bool("--apply")
			os.Exit(runPrivateRedisContractExpiryRepair(context.Background(), os.Stdin, os.Stdout, apply, invokeRedisContractExpiryRepair))
		}
		if closeExpired, _ := opts.Bool("close-expired"); closeExpired {
			closeExpiredContracts(opts)
		}
		if close, _ := opts.Bool("close"); close {
			closeContract(opts)
		}
		if reconcile, _ := opts.Bool("reconcile-net-escrow"); reconcile {
			reconcileNetEscrow(opts)
		}
		if closeDue, _ := opts.Bool("close-due"); closeDue {
			networkIdStr, err := opts.String("--network_id")
			server.Raise(err)
			networkId, err := server.ParseId(networkIdStr)
			server.Raise(err)
			os.Exit(contractsCloseDueCommand(opts, networkId))
		}
	} else if streams, _ := opts.Bool("streams"); streams {
		if expireLeakedTtls, _ := opts.Bool("expire-leaked-ttls"); expireLeakedTtls {
			streamsExpireLeakedTtls(opts)
		}
	} else if wallets, _ := opts.Bool("wallets"); wallets {
		if syncCircle, _ := opts.Bool("sync-circle"); syncCircle {
			populateMissingCircleAccountWallets()
		} else if removeRefusedKey, _ := opts.Bool("remove-refused-key"); removeRefusedKey {
			os.Exit(walletsRemoveRefusedKeyCommand(opts, os.Stdout, os.Stderr))
		} else if disconnect, _ := opts.Bool("disconnect"); disconnect {
			os.Exit(walletsDisconnectCommand(opts, os.Stdout, os.Stderr))
		}
	} else if task, _ := opts.Bool("task"); task {
		if ls, _ := opts.Bool("ls"); ls {
			taskLs(opts)
		} else if rm, _ := opts.Bool("rm"); rm {
			taskRm(opts)
		} else if release, _ := opts.Bool("release"); release {
			taskRelease(opts)
		} else if kick, _ := opts.Bool("kick"); kick {
			taskKick(opts)
		}
	} else if auth, _ := opts.Bool("auth"); auth {
		if login, _ := opts.Bool("login"); login {
			authLogin(opts)
		}
	} else if oauthCommand, _ := opts.Bool("oauth"); oauthCommand {
		if clientDelete, _ := opts.Bool("client-delete"); clientDelete {
			os.Exit(oauthClientDeleteCommand(opts, os.Stdout, os.Stderr))
		}
	} else if accountPoints, _ := opts.Bool("account-points"); accountPoints {
		// populate --plan_id is retired (owner, 2026-11-13: "yes retire it"): its
		// points followed a USDC payout plan's payout, and a rerun double-awards.
		if backfillBlocks, _ := opts.Bool("backfill-blocks"); backfillBlocks {
			os.Exit(accountPointsBackfillBlocksCommand(opts))
		}
		// } else if accountPoints, _ := opts.Bool("client"); accountPoints {
		// 	if populate, _ := opts.Bool("connection"); populate {
		// 		if fix, _ := opts.Bool("fix"); fix {
		// 			fixClientConnections(opts)
		// 		}
		// 	}
		// }
	} else if auth, _ := opts.Bool("migrate-user-auth"); auth {
		migrateUserAuth(opts)
	} else if reliability, _ := opts.Bool("reliability"); reliability {
		if setMultipliers, _ := opts.Bool("set-multipliers"); setMultipliers {
			reliabilitySetMultipliers(opts)
		}
	} else if productUdpates, _ := opts.Bool("product-updates"); productUdpates {
		if sync_, _ := opts.Bool("sync"); sync_ {
			productUpdatesSync(opts)
		}
	} else if search_, _ := opts.Bool("query"); search_ {
		searchQuery(opts)
	} else if upgradePlan_, _ := opts.Bool("upgrade-plan"); upgradePlan_ {
		os.Exit(upgradePlanCommand(opts, os.Stdout, os.Stderr))
	} else if proxy, _ := opts.Bool("proxy"); proxy {
		if parseId, _ := opts.Bool("parse-id"); parseId {
			proxyParseId(opts)
		} else if keygen, _ := opts.Bool("keygen"); keygen {
			proxyKeygen(opts)
		} else if openVpnKeygen, _ := opts.Bool("openvpn-keygen"); openVpnKeygen {
			proxyOpenVpnKeygen(opts)
		} else if r, _ := opts.Bool("reset-client-ipv4"); r {
			proxyResetClientIpv4(opts)
		} else if inspect, _ := opts.Bool("inspect"); inspect {
			proxyInspect(opts)
		}
	} else if provider, _ := opts.Bool("provider"); provider {
		if inspect, _ := opts.Bool("inspect"); inspect {
			providerInspect(opts)
		} else if subnetLatencySplit, _ := opts.Bool("subnet-latency-split"); subnetLatencySplit {
			providerSubnetLatencySplit(opts)
		} else if failedExempt, _ := opts.Bool("failed-exempt"); failedExempt {
			providerFailedExempt(opts)
		} else if slotKeep, _ := opts.Bool("slot-keep"); slotKeep {
			providerSlotKeep(opts)
		}
	} else if model_, _ := opts.Bool("model"); model_ {
		if migrate, _ := opts.Bool("migrate"); migrate {
			if provideMode, _ := opts.Bool("provide-mode"); provideMode {
				modelMigrateProvideMode(opts)
			} else if proxyDeviceConfig, _ := opts.Bool("proxy-device-config"); proxyDeviceConfig {
				modelMigrateProxyDeviceConfig(opts)
			} else if clientReliabilityPartition, _ := opts.Bool("client-reliability-partition"); clientReliabilityPartition {
				modelMigrateClientReliabilityPartition(opts)
			} else if contractPartition, _ := opts.Bool("contract-partition"); contractPartition {
				modelMigrateContractPartition(opts)
			} else if egressHealthPartition, _ := opts.Bool("provider-egress-health-partition"); egressHealthPartition {
				modelMigrateProviderEgressHealthPartition(opts)
			} else if closeEvidencePartition, _ := opts.Bool("close-evidence-partition"); closeEvidencePartition {
				modelMigrateCloseEvidencePartition(opts)
			} else if sessionPartition, _ := opts.Bool("provider-work-session-partition"); sessionPartition {
				modelMigrateProviderWorkSessionPartition(opts)
			} else if finishedTaskPartition, _ := opts.Bool("finished-task-partition"); finishedTaskPartition {
				modelMigrateFinishedTaskPartition(opts)
			} else if tableSwap, _ := opts.Bool("table-swap"); tableSwap {
				modelMigrateTableSwap(opts)
			} else if auditDeviceEventPartition, _ := opts.Bool("audit-device-event-partition"); auditDeviceEventPartition {
				modelMigrateAuditDeviceEventPartition(opts)
			} else if debitJournalPartition, _ := opts.Bool("debit-journal-partition"); debitJournalPartition {
				modelMigrateDebitJournalPartition(opts)
			}
		} else if upgradeClientReliabilityIndex, _ := opts.Bool("upgrade-client-reliability-index"); upgradeClientReliabilityIndex {
			modelUpgradeClientReliabilityIndex(opts)
		}
	} else if refreshTransferBalances_, _ := opts.Bool("refresh-transfer-balances"); refreshTransferBalances_ {
		refreshTransferBalances(opts)
	} else if st_, _ := opts.Bool("st"); st_ {
		// manual ops fallback for the st epoch pipeline (D-3/D-11)
		if status, _ := opts.Bool("status"); status {
			stStatus(opts)
		} else if demandStatus, _ := opts.Bool("demand-status"); demandStatus {
			stDemandStatus()
		} else if demandFund, _ := opts.Bool("demand-fund"); demandFund {
			stDemandFund(opts)
		} else if demandTransferStake, _ := opts.Bool("demand-transfer-stake"); demandTransferStake {
			stDemandTransferStake(opts)
		} else if deposit, _ := opts.Bool("deposit"); deposit {
			stDeposit(opts)
		} else if commit, _ := opts.Bool("commit"); commit {
			stCommit(opts)
		} else if finalize, _ := opts.Bool("finalize"); finalize {
			stFinalize(opts)
		} else if payoutDryRun, _ := opts.Bool("payout-dry-run"); payoutDryRun {
			stPayoutDryRun(opts)
		} else if unrecoverable, _ := opts.Bool("v2-unrecoverable"); unrecoverable {
			stV2Unrecoverable(opts)
		} else if rebuild, _ := opts.Bool("v2-rebuild"); rebuild {
			stV2Rebuild(opts)
		} else if rebuildWithdraw, _ := opts.Bool("v2-rebuild-withdraw"); rebuildWithdraw {
			stV2RebuildWithdraw(opts)
		} else if sweepStatus, _ := opts.Bool("v1-sweep-status"); sweepStatus {
			stV1SweepStatus(opts)
		} else if activation, _ := opts.Bool("v2-activation"); activation {
			stV2Activation(opts)
		} else if activationClear, _ := opts.Bool("v2-activation-clear"); activationClear {
			stV2ActivationClear(opts)
		} else if ctfOutage, _ := opts.Bool("ctf-outage"); ctfOutage {
			stCtfOutage(opts)
		} else if extenderReplay, _ := opts.Bool("v2-extender-replay"); extenderReplay {
			stV2ExtenderReplay(opts)
		} else if extenderShadow, _ := opts.Bool("v2-extender-shadow"); extenderShadow {
			stV2ExtenderShadow(opts)
		} else if shadowClose, _ := opts.Bool("v2-shadow-close"); shadowClose {
			stV2ShadowClose(opts)
		} else if weekProof, _ := opts.Bool("v2-week-proof"); weekProof {
			stWeekProof(opts)
		} else if epochStep, _ := opts.Bool("v2-epoch-step"); epochStep {
			stV2EpochStep(opts)
		} else if platformEndpoints, _ := opts.Bool("v2-platform-endpoints"); platformEndpoints {
			stV2PlatformEndpoints(opts)
		} else if register, _ := opts.Bool("v2-platform-endpoint-register"); register {
			stV2PlatformEndpointRegister(opts)
		} else if revoke, _ := opts.Bool("v2-platform-endpoint-revoke"); revoke {
			stV2PlatformEndpointRevoke(opts)
		}
	} else if grafana_, _ := opts.Bool("grafana"); grafana_ {
		if loadDefaults, _ := opts.Bool("load-defaults"); loadDefaults {
			grafanaLoadDefaults(opts)
		} else if reconcileAlerting, _ := opts.Bool("reconcile-alerting"); reconcileAlerting {
			grafanaReconcileAlertingCommand(opts)
		} else if testAlert, _ := opts.Bool("test-alert"); testAlert {
			grafanaTestAlertCommand(opts)
		}
	} else {
		fmt.Println(usage)
	}
}

func dbVersion(opts docopt.Opts) {
	version := server.DbVersion(context.Background())
	fmt.Printf("Current DB version: %d\n", version)
}

// Applies every pending migration, then retains or prepares the provider
// earning boundary (see migrateWithPayoutBoundary).
func dbMigrate(opts docopt.Opts) {
	fmt.Printf("Applying DB migrations ...\n")
	server.DbMigrationVerbose = true
	server.Raise(migrateWithPayoutBoundary(context.Background(), os.Stdout, server.ApplyDbMigrations, server.EnsureProviderPayoutBoundary))
}

// dbScrubClientAddresses re-runs the 20260807 raw-client-address scrub
// (migration index 544) over pending_task, finished_task, and the
// network-create audit blobs. The migration ran while binaries that still
// write raw addresses were deployed, so rows written between the migration
// and the address-hashing deploy carry raw addresses again; audit blobs are
// permanent, so run this once after that deploy. Idempotent and safe to
// re-run any time.
func dbScrubClientAddresses(opts docopt.Opts) {
	fmt.Printf("Scrubbing raw client addresses from task and audit rows ...\n")
	scrubbedTaskCount, scrubbedAuditCount := server.ScrubTaskAndAuditClientAddresses(context.Background())
	fmt.Printf("Scrubbed %d task row(s) and %d audit blob(s).\n", scrubbedTaskCount, scrubbedAuditCount)
}

// dbReplaceKeptPlaces replaces the places the release before kept for a
// client that does not provide (owner 2026-12-10: "Rule outcomes only") with
// what they resolve to, including what the migrations kept for that release
// while it ran: the countries and time zones the mail programs kept, with the
// mail policy's outcomes and the price tier (server.ReplaceKeptMailCountries),
// the countries the purchases kept, with their outcomes
// (model.ReplaceKeptPurchaseCountries), the countries the purchases' price
// tier evidence kept, with its tiers alone
// (model.ReplaceKeptPriceTierEvidenceCountries), and the country a device's
// unique exit kept as what it is drawn from, with best available unless its
// live exit is in that country (model.ReplaceKeptExitCountries), and the
// countries the gated tier's ledger kept beside a client, with the split's
// per-country counts (model.ReplaceKeptExtenderCountries), and the address
// hashes and the places finer than the country the extender activation
// history kept, left empty (model.ClearKeptNetworkExtenderActivationPlaces),
// and the zero bytes the Top 200 members keep in place of a prefix hash, set
// to null (model.ClearKeptSnFleetAutoPrefixHashes), and the languages
// the mail programs kept, each as the template locale it resolves to
// (controller.ReplaceKeptMailLanguages), and the city, region and country the
// session uses kept in Redis, left empty (session.ReplaceKeptSessionUsePlaces,
// a paced scan of every master). Then, once, it sends each onboarding
// contact's Brevo LOCALE as its row's template locale
// (controller.ResyncBrevoOnboardingLocales): paced at two contacts a second,
// so it takes about an hour for every 7,200 contacts, and resumed by a rerun
// after the last contact it finished. Run once after the deploy that brings
// the outcomes, when no service of the release before runs; the nightly
// onboarding results job does the same for the mail, the purchases, the price
// tier evidence and the languages, and the hourly extender sweep for the
// ledger, the activation history and, once, the session uses, and the Top 200
// claim's step for the prefixes, from two days after the migrations (the
// languages at once), and only this command rewrites the exits and sends the
// LOCALE. Idempotent, and safe to re-run any time once the release before is
// gone.
func dbReplaceKeptPlaces(opts docopt.Opts) {
	ctx := context.Background()
	fmt.Printf("Replacing the kept mail countries and time zones ...\n")
	replacedCount := server.ReplaceKeptMailCountries(ctx, false)
	fmt.Printf("Replaced %d row(s) and event(s).\n", replacedCount)
	fmt.Printf("Replacing the kept purchase countries ...\n")
	replacedCount = model.ReplaceKeptPurchaseCountries(ctx, false)
	fmt.Printf("Replaced %d purchase(s).\n", replacedCount)
	fmt.Printf("Removing the countries the purchases' price tier evidence kept ...\n")
	replacedCount = model.ReplaceKeptPriceTierEvidenceCountries(ctx)
	fmt.Printf("Replaced the evidence of %d purchase(s).\n", replacedCount)
	fmt.Printf("Replacing the countries devices' unique exits kept ...\n")
	replacedCount = model.ReplaceKeptExitCountries(ctx)
	fmt.Printf("Replaced %d unique exit(s).\n", replacedCount)
	fmt.Printf("Replacing the countries the extender ledger kept beside a client ...\n")
	releaseCount, reportCount := model.ReplaceKeptExtenderCountries(ctx)
	fmt.Printf("Replaced %d release(s) and %d block report(s).\n", releaseCount, reportCount)
	fmt.Printf("Removing the address hashes and places the extender activation history kept ...\n")
	replacedCount = model.ClearKeptNetworkExtenderActivationPlaces(ctx)
	fmt.Printf("Cleared %d activation(s).\n", replacedCount)
	fmt.Printf("Removing what the Top 200 members keep in place of a prefix hash ...\n")
	replacedCount = model.ClearKeptSnFleetAutoPrefixHashes(ctx)
	fmt.Printf("Cleared %d member(s).\n", replacedCount)
	fmt.Printf("Keeping only the template locales of the kept mail languages ...\n")
	replacedCount = controller.ReplaceKeptMailLanguages(ctx)
	fmt.Printf("Replaced %d language list(s) and locale(s).\n", replacedCount)
	fmt.Printf("Removing the places the session uses kept in Redis ...\n")
	replacedCount, err := session.ReplaceKeptSessionUsePlaces(ctx, session.DefaultSessionUsePlacesSettings())
	fmt.Printf("Replaced the places of %d session use(s).\n", replacedCount)
	server.Raise(err)
	fmt.Printf("Sending each onboarding contact's Brevo LOCALE as its template locale, once ...\n")
	settings := controller.DefaultBrevoLocaleResyncSettings()
	settings.Progress = func(result *controller.BrevoLocaleResyncResult) {
		fmt.Printf("  %d contact(s) updated, %d skipped so far.\n", result.Updated, result.Skipped)
	}
	resync, err := controller.ResyncBrevoOnboardingLocales(ctx, settings)
	switch {
	case resync.Waiting:
		fmt.Printf("Not yet: the release before may still run. Run this again two days after the migrations.\n")
	case resync.AlreadyDone:
		fmt.Printf("Sent already by an earlier run.\n")
	default:
		fmt.Printf("Updated %d contact(s) and skipped %d; done: %t.\n", resync.Updated, resync.Skipped, resync.Done)
	}
	server.Raise(err)
}

// dbKeyHistoryFloor prints the floor the key history guard and the retention's
// batch apply (migration 904's function, published at 7 days since 2026-11-16,
// server.ClientKeyHistoryRetentionFloor), and with --rollback moves it back to
// 91 days or with --restore puts the published 7-day floor back, then prints
// it again.
func dbKeyHistoryFloor(opts docopt.Opts) {
	ctx := context.Background()
	floor, published := server.GetClientKeyHistoryRetentionFloor(ctx)
	fmt.Printf("Key history retention floor: %s (published body: %t)\n", floor, published)
	rollback, _ := opts.Bool("--rollback")
	restore, _ := opts.Bool("--restore")
	if !rollback && !restore {
		return
	}
	server.SetClientKeyHistoryRetentionFloor(ctx, rollback)
	floor, published = server.GetClientKeyHistoryRetentionFloor(ctx)
	fmt.Printf("Key history retention floor now: %s (published body: %t)\n", floor, published)
}

// dbCloseEvidenceRetention prints the close evidence retention's brake
// ({close_evidence_retention}control, server.RemoveExpiredCloseEvidence) and
// the floor the installed evidence guard admits, after setting the brake's
// fields with --mode and --max-rows-per-second, or deleting it with --remove.
// The brake stops or paces the row deletes of remove_expired_close_evidence
// from their next batch, without touching the contract horizon reaper. It is
// the way to stop them. While it is on, the evidence keeps its 7-day window
// (server.CloseEvidenceRetentionWindow); off, 91 days, which also stops the
// weekly drops of partitioned evidence below 91 days from their next run.
// Putting an older guard body back keeps that guard's age, but pages
// migration-schema-drift.
func dbCloseEvidenceRetention(opts docopt.Opts) {
	ctx := context.Background()
	settings := server.DefaultCloseEvidenceRetentionSettings()
	fields, remove, err := closeEvidenceRetentionBrakeChange(opts)
	if err != nil {
		panic(err)
	}
	if remove || 0 < len(fields) {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if remove {
			err := server.RemoveCloseEvidenceRetentionControl(writeCtx)
			server.Raise(err)
		}
		err := server.SetCloseEvidenceRetentionControl(writeCtx, fields)
		server.Raise(err)
	}
	stored, err := server.GetCloseEvidenceRetentionControlFields(ctx, settings)
	server.Raise(err)
	control := server.NarrowCloseEvidenceRetentionControl(stored, settings)
	fmt.Printf("Close evidence retention brake: %v, deletes on %t at up to %g rows a second\n", stored, control.On, control.MaxRowsPerSecond)
	floor, windowGuard := server.GetCloseEvidenceRetentionGuardFloor(ctx)
	fmt.Printf("Close evidence guard floor: %s (window guard installed: %t)\n", floor, windowGuard)
}

// The brake fields and removal the options ask for. A mode other than on or
// off, or a rate that is not a number of zero or more, is refused.
func closeEvidenceRetentionBrakeChange(opts docopt.Opts) (fields map[string]string, remove bool, err error) {
	fields = map[string]string{}
	remove, _ = opts.Bool("--remove")
	if mode, _ := opts.String("--mode"); mode != "" {
		if mode != "on" && mode != "off" {
			return nil, false, fmt.Errorf("--mode must be on or off, not %q", mode)
		}
		fields[server.CloseEvidenceRetentionControlFieldMode] = mode
	}
	if rate, _ := opts.String("--max-rows-per-second"); rate != "" {
		value, parseErr := strconv.ParseFloat(rate, 64)
		if parseErr != nil || math.IsNaN(value) || value < 0 {
			return nil, false, fmt.Errorf("--max-rows-per-second must be a rate of zero or more, not %q", rate)
		}
		fields[server.CloseEvidenceRetentionControlFieldMaxRowsPerSecond] = rate
	}
	if remove && 0 < len(fields) {
		return nil, false, errors.New("--remove deletes the brake; set fields without it")
	}
	return
}

// dbContractOriginUnlink prints the contract origin unlink's control
// ({contract_origin_unlink}control, model.UnlinkContractOrigins) and the
// effective control it narrows the code settings to, after setting its fields
// with --mode, --max-rows-per-second and --age-days, or deleting it with
// --remove. The taskworker reads the control before every batch, so a change
// applies from the next batch; each run logs one [contract_origin_unlink] line
// with its counts (dry_run included).
func dbContractOriginUnlink(opts docopt.Opts) {
	ctx := context.Background()
	settings := model.DefaultContractOriginUnlinkSettings()
	fields, remove, err := contractOriginUnlinkControlChange(opts, settings)
	if err != nil {
		panic(err)
	}
	if remove || 0 < len(fields) {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if remove {
			server.Raise(model.RemoveContractOriginUnlinkControl(writeCtx))
		}
		server.Raise(model.SetContractOriginUnlinkControl(writeCtx, fields))
	}
	stored, err := model.GetContractOriginUnlinkControlFields(ctx, settings)
	server.Raise(err)
	control := model.NarrowContractOriginUnlinkControl(stored, settings)
	fmt.Printf(
		"Contract origin unlink control: %v, mode %s at up to %g contracts a second, window %d days\n",
		stored, control.Mode, control.MaxRowsPerSecond, int64(control.Age/(24*time.Hour)),
	)
}

// The control fields and removal the options ask for. A mode other than off,
// dry_run or on, a rate that is not a number of zero or more, an age outside
// the floor and the code's longest age in whole days, and --remove with
// fields are refused.
func contractOriginUnlinkControlChange(opts docopt.Opts, settings *model.ContractOriginUnlinkSettings) (fields map[string]string, remove bool, err error) {
	fields = map[string]string{}
	remove, _ = opts.Bool("--remove")
	if mode, _ := opts.String("--mode"); mode != "" {
		if _, ok := model.ParseContractHorizonMode(mode); !ok || mode != strings.TrimSpace(mode) {
			return nil, false, fmt.Errorf("--mode must be off, dry_run or on, not %q", mode)
		}
		fields[model.ContractOriginUnlinkControlFieldMode] = mode
	}
	if rate, _ := opts.String("--max-rows-per-second"); rate != "" {
		value, parseErr := strconv.ParseFloat(rate, 64)
		if parseErr != nil || math.IsNaN(value) || value < 0 || settings.MaxRowsPerSecond < value {
			return nil, false, fmt.Errorf("--max-rows-per-second must be a rate from 0 to %g, not %q", settings.MaxRowsPerSecond, rate)
		}
		fields[model.ContractOriginUnlinkControlFieldMaxRowsPerSecond] = rate
	}
	if ageDays, _ := opts.String("--age-days"); ageDays != "" {
		const day = 24 * time.Hour
		minDays, maxDays := int64(model.ContractOriginUnlinkFloor/day), int64(settings.MaxAge/day)
		value, parseErr := strconv.ParseInt(ageDays, 10, 64)
		if parseErr != nil || value < minDays || maxDays < value {
			return nil, false, fmt.Errorf("--age-days must be whole days from %d to %d, not %q", minDays, maxDays, ageDays)
		}
		fields[model.ContractOriginUnlinkControlFieldAgeDays] = ageDays
	}
	if remove && 0 < len(fields) {
		return nil, false, errors.New("--remove deletes the control; set fields without it")
	}
	return
}

// dbContractHorizon prints the contract horizon reaper's control
// ({contract_horizon}control, model.RemoveContractsPastHorizon) and the
// effective control it narrows the code settings to, after setting its fields
// with --mode, --max-rows-per-second and --horizon-days, or deleting it with
// --remove. The taskworker reads the control before every batch, so a change
// applies from the next batch.
func dbContractHorizon(opts docopt.Opts) {
	ctx := context.Background()
	settings := model.DefaultContractHorizonSettings()
	fields, remove, err := contractHorizonControlChange(opts, settings)
	if err != nil {
		panic(err)
	}
	if remove || 0 < len(fields) {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if remove {
			server.Raise(model.RemoveContractHorizonControl(writeCtx))
		}
		server.Raise(model.SetContractHorizonControl(writeCtx, fields))
	}
	stored, err := model.GetContractHorizonControlFields(ctx, settings)
	server.Raise(err)
	control := model.NarrowContractHorizonControl(stored, settings)
	finalUsage := model.ContractHorizonFinalUsageDrop
	if control.KeepFinalUsage {
		finalUsage = model.ContractHorizonFinalUsageKeep
	}
	fmt.Printf(
		"Contract horizon control: %v, mode %s at up to %g contracts a second, horizon %d days (up to %d while an SN epoch is not yet recorded), final usage %s\n",
		stored, control.Mode, control.MaxRowsPerSecond, int64(control.Horizon/(24*time.Hour)),
		int64(max(control.Horizon, model.ContractHorizonSnHold)/(24*time.Hour)),
		finalUsage,
	)
}

// The control fields and removal the options ask for. A mode other than off,
// dry_run or on, a rate that is not a number from zero to the code's ceiling,
// a horizon outside the floor and the published horizon in whole days, and
// --remove with fields are refused. --past-published moves the horizon's upper
// end to the code's longest and is refused without a horizon past the
// published one. Every horizon writes whether it was asked for, so a later one
// takes the permission back.
func contractHorizonControlChange(opts docopt.Opts, settings *model.ContractHorizonSettings) (fields map[string]string, remove bool, err error) {
	const day = 24 * time.Hour
	fields = map[string]string{}
	remove, _ = opts.Bool("--remove")
	pastPublished, _ := opts.Bool("--past-published")
	if mode, _ := opts.String("--mode"); mode != "" {
		if _, ok := model.ParseContractHorizonMode(mode); !ok || mode != strings.TrimSpace(mode) {
			return nil, false, fmt.Errorf("--mode must be off, dry_run or on, not %q", mode)
		}
		fields[model.ContractHorizonControlFieldMode] = mode
	}
	if rate, _ := opts.String("--max-rows-per-second"); rate != "" {
		value, parseErr := strconv.ParseFloat(rate, 64)
		if parseErr != nil || math.IsNaN(value) || value < 0 || settings.MaxRowsPerSecond < value {
			return nil, false, fmt.Errorf("--max-rows-per-second must be a rate from 0 to %g, not %q", settings.MaxRowsPerSecond, rate)
		}
		fields[model.ContractHorizonControlFieldMaxRowsPerSecond] = rate
	}
	horizonDays, _ := opts.String("--horizon-days")
	if horizonDays != "" {
		publishedDays := int64(model.ContractHorizonPublished / day)
		minDays, maxDays := int64(model.ContractHorizonFloor/day), publishedDays
		if pastPublished {
			maxDays = int64(settings.MaxHorizon / day)
		}
		value, parseErr := strconv.ParseInt(horizonDays, 10, 64)
		if parseErr != nil || value < minDays || maxDays < value {
			if parseErr == nil && !pastPublished && publishedDays < value {
				return nil, false, fmt.Errorf("--horizon-days %d is longer than the %d days the published texts give a contract; change them first, then add --past-published", value, publishedDays)
			}
			return nil, false, fmt.Errorf("--horizon-days must be whole days from %d to %d, not %q", minDays, maxDays, horizonDays)
		}
		if pastPublished && value <= publishedDays {
			return nil, false, fmt.Errorf("--past-published is for a horizon past %d days, not %d", publishedDays, value)
		}
		fields[model.ContractHorizonControlFieldHorizonDays] = horizonDays
		fields[model.ContractHorizonControlFieldPastPublished] = "no"
		if pastPublished {
			fields[model.ContractHorizonControlFieldPastPublished] = model.ContractHorizonControlPastPublishedYes
		}
	} else if pastPublished {
		return nil, false, errors.New("--past-published needs --horizon-days")
	}
	if finalUsage, _ := opts.String("--final-usage"); finalUsage != "" {
		if finalUsage != model.ContractHorizonFinalUsageDrop && finalUsage != model.ContractHorizonFinalUsageKeep {
			return nil, false, fmt.Errorf("--final-usage must be %s or %s, not %q", model.ContractHorizonFinalUsageDrop, model.ContractHorizonFinalUsageKeep, finalUsage)
		}
		fields[model.ContractHorizonControlFieldFinalUsage] = finalUsage
	}
	if remove && 0 < len(fields) {
		return nil, false, errors.New("--remove deletes the control; set fields without it")
	}
	return
}

// dbContractUserCut prints the switches that keep a contract's user out of its
// record (contract_user_cut, model/contract_user_cut.go), after changing the
// ones the options name. Every process follows within half a minute.
func dbContractUserCut(opts docopt.Opts) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cut := model.GetContractUserCut(ctx)
	if change := contractUserCutChange(opts); *change != (model.ContractUserCutChange{}) {
		var err error
		if cut, err = model.SetContractUserCut(ctx, change); err != nil {
			panic(err)
		}
	}
	fmt.Printf("Contract user cut: side records %t, unlink at close %t\n", cut.SideRecords, cut.UnlinkAtClose)
}

func contractUserCutChange(opts docopt.Opts) *model.ContractUserCutChange {
	change := &model.ContractUserCutChange{}
	for option, field := range map[string]*model.ContractUserCutSwitch{
		"--side-records":    &change.SideRecords,
		"--unlink-at-close": &change.UnlinkAtClose,
	} {
		if value, _ := opts.String(option); value != "" {
			*field = model.ContractUserCutSwitch(value)
		}
	}
	return change
}

// dbUsageArchiveExport prints the usage archive export control
// ({usage_archive_export}control, server/db_provider_usage_archive_export.go)
// as stored and as the next retention pass narrows it, after setting its
// fields with --mode, --close-time-floor and --max-weeks-per-pass, or deleting
// it with --remove. The control only lets the retention pass drop a week
// early that a verified export in the ledger holds exactly, or, with
// --mode=final, one that no SN epoch can still read; its kill switch is
// --mode=off (or --remove): the next pass drops nothing early. The 52-week
// drops never read it.
func dbUsageArchiveExport(opts docopt.Opts) {
	ctx := context.Background()
	settings := server.DefaultProviderUsageArchiveExportSettings()
	fields, remove, err := usageArchiveExportControlChange(opts, settings)
	if err != nil {
		panic(err)
	}
	if remove || 0 < len(fields) {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if remove {
			server.Raise(server.RemoveProviderUsageArchiveExportControl(writeCtx))
		}
		server.Raise(server.SetProviderUsageArchiveExportControl(writeCtx, fields))
	}
	stored, err := server.GetProviderUsageArchiveExportControlFields(ctx, settings)
	server.Raise(err)
	control := server.NarrowProviderUsageArchiveExportControl(stored, settings)
	fmt.Printf("Usage archive export control: %v\n", stored)
	fmt.Printf("Next retention pass: mode %s, close time floor %s (in force now: %s, or earlier while an SN epoch is not yet recorded), up to %d weeks a pass",
		control.Mode, control.CloseTimeFloorText(), control.EffectiveFloor(server.NowUtc()).Format(time.RFC3339), control.MaxWeeksPerPass)
	if control.Invalid != "" {
		fmt.Printf("; off because %s", control.Invalid)
	}
	fmt.Println()
}

// The export control fields and removal the options ask for. Every value is
// checked as the retention pass narrows it (server.NarrowProviderUsageArchiveExportControl),
// so the command refuses what the pass would read as off: a mode other than on,
// final, dry_run or off, a floor that is neither YYYY-MM-DD nor rolling, and a weekly
// brake outside 1 to the settings' most. --remove with fields is refused.
func usageArchiveExportControlChange(opts docopt.Opts, settings *server.ProviderUsageArchiveExportSettings) (fields map[string]string, remove bool, err error) {
	fields = map[string]string{}
	remove, _ = opts.Bool("--remove")
	if mode, _ := opts.String("--mode"); mode != "" {
		if mode != "on" && mode != "final" && mode != "dry_run" && mode != "off" {
			return nil, false, fmt.Errorf("--mode must be on, final, dry_run or off, not %q", mode)
		}
		fields[server.ProviderUsageArchiveExportControlFieldMode] = mode
	}
	if floor, _ := opts.String("--close-time-floor"); floor != "" {
		if _, parseErr := time.Parse(time.DateOnly, floor); parseErr != nil && floor != server.ProviderUsageArchiveExportRollingFloor {
			return nil, false, fmt.Errorf("--close-time-floor must be YYYY-MM-DD or %s, not %q", server.ProviderUsageArchiveExportRollingFloor, floor)
		}
		fields[server.ProviderUsageArchiveExportControlFieldCloseTimeFloor] = floor
	}
	if weeks, _ := opts.String("--max-weeks-per-pass"); weeks != "" {
		value, parseErr := strconv.Atoi(weeks)
		if parseErr != nil || value < 1 || settings.MaxWeeksPerPass < value {
			return nil, false, fmt.Errorf("--max-weeks-per-pass must be 1 to %d, not %q", settings.MaxWeeksPerPass, weeks)
		}
		fields[server.ProviderUsageArchiveExportControlFieldMaxWeeksPerPass] = weeks
	}
	if remove && 0 < len(fields) {
		return nil, false, errors.New("--remove deletes the export control; set fields without it")
	}
	return
}

// dbReindexIndex rebuilds one index with REINDEX INDEX CONCURRENTLY
// (server.RebuildIndexConcurrently): reads and writes continue, the rebuild
// waits for its table's lock to clear rather than queuing behind it, and a
// failed rebuild's incomplete copy is dropped. --dry-run reads the index and
// prints the plan. It exits non-zero on any failure, so a caller stops before
// the next index.
func dbReindexIndex(opts docopt.Opts) {
	indexName, options, err := reindexIndexOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	result, err := server.RebuildIndexConcurrently(context.Background(), indexName, options)
	if result != nil {
		fmt.Printf("index %s table %s bytes_before %d bytes_after %d compact_estimate %d heap %d rebuilt %t elapsed %s\n",
			result.IndexName, result.TableName, result.BytesBefore, result.BytesAfter, result.CompactBytes, result.HeapBytes, result.Rebuilt, result.Elapsed.Round(time.Second))
	}
	if err != nil {
		panic(err)
	}
}

// The drop's settings and dry run from the command line, over
// server.DefaultContractParentIndexDropSettings.
func dropEscrowBalanceIndexOptions(opts docopt.Opts) (settings *server.ContractParentIndexDropSettings, dryRun bool, err error) {
	settings = server.DefaultContractParentIndexDropSettings()
	if value, _ := opts.String("--lock-wait"); value != "" {
		if settings.LockWait, err = time.ParseDuration(value); err != nil {
			return
		}
	}
	if value, _ := opts.String("--attempts"); value != "" {
		if settings.Attempts, err = strconv.Atoi(value); err != nil {
			return
		}
	}
	if value, _ := opts.String("--retry-interval"); value != "" {
		if settings.RetryInterval, err = time.ParseDuration(value); err != nil {
			return
		}
	}
	dryRun, _ = opts.Bool("--dry-run")
	return
}

// dbDropEscrowBalanceIndex drops transfer_escrow_balance_contract, the full
// (balance_id, contract_id) index of transfer_escrow that no reader uses
// (server.DropTransferEscrowBalanceContractIndex). A partitioned index drops
// only as a whole, under ACCESS EXCLUSIVE on transfer_escrow and every
// partition: each try is admitted first (no autovacuum or long transaction
// holds the table), waits at most --lock-wait for the locks, and prints the
// time the table's traffic queued behind it. Run it in a quiet minute, outside
// an epoch close and the nightly, with the owner's go. --dry-run prints the
// leaves, their bytes and whether a try would be admitted now.
func dbDropEscrowBalanceIndex(opts docopt.Opts) {
	settings, dryRun, err := dropEscrowBalanceIndexOptions(opts)
	if err != nil {
		panic(err)
	}
	report, err := server.DropTransferEscrowBalanceContractIndex(context.Background(), dryRun, settings, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
	if report != nil {
		for _, leaf := range report.Leaves {
			fmt.Printf("leaf %s of %s bytes %d\n", leaf.Index, leaf.Partition, leaf.Bytes)
		}
		fmt.Printf("index %s existed %t partitioned %t leaves %d bytes %d dropped %t attempts %d hold %s\n",
			report.Index, report.Existed, report.Partitioned, len(report.Leaves), report.Bytes, report.Dropped, report.Attempts, report.Hold)
	}
	if err != nil {
		panic(err)
	}
}

// The prepare's settings and dry run from the command line, over
// server.DefaultSweepPaymentIndexPrepareSettings.
func prepareSweepPaymentIndexOptions(opts docopt.Opts) (settings *server.SweepPaymentIndexPrepareSettings, dryRun bool, err error) {
	settings = server.DefaultSweepPaymentIndexPrepareSettings()
	if value, _ := opts.String("--max-leaves"); value != "" {
		if settings.MaxLeaves, err = strconv.Atoi(value); err != nil {
			return
		}
	}
	if value, _ := opts.String("--partition"); value != "" {
		settings.Partitions = strings.Split(value, ",")
	}
	if value, _ := opts.String("--lock-wait"); value != "" {
		if settings.LockWait, err = time.ParseDuration(value); err != nil {
			return
		}
	}
	if value, _ := opts.String("--attempts"); value != "" {
		if settings.Attempts, err = strconv.Atoi(value); err != nil {
			return
		}
	}
	if value, _ := opts.String("--retry-interval"); value != "" {
		if settings.RetryInterval, err = time.ParseDuration(value); err != nil {
			return
		}
	}
	dryRun, _ = opts.Bool("--dry-run")
	return
}

// dbPrepareSweepPaymentIndex builds transfer_escrow_sweep_payment_paid, the
// partial (payment_id, contract_id) index of the paid sweeps
// (server.PrepareSweepPaymentPaidIndex): the shell ON ONLY the parent, then a
// leaf per partition, built concurrently and attached, newest partition first,
// at most --max-leaves a run, only on the --partition ones (comma separated)
// when named. The shell's creation and each attach are
// admitted first and wait at most --lock-wait for their brief lock; a build
// blocks no read or write. A run resumes where the last stopped. --dry-run
// prints whether the shell exists and the partitions still pending, with their
// bytes. --restore-full builds the full index the same way instead: the
// rollback of drop-sweep-payment-index.
func dbPrepareSweepPaymentIndex(opts docopt.Opts) {
	settings, dryRun, err := prepareSweepPaymentIndexOptions(opts)
	if err != nil {
		panic(err)
	}
	prepare := server.PrepareSweepPaymentPaidIndex
	index := server.TransferEscrowSweepPaymentPaidIndex
	if restoreFull, _ := opts.Bool("--restore-full"); restoreFull {
		prepare = server.RestoreTransferEscrowSweepPaymentContractIndex
		index = server.TransferEscrowSweepPaymentContractIndex
	}
	report, err := prepare(context.Background(), dryRun, settings, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
	if report != nil {
		for _, partition := range report.Built {
			fmt.Printf("built %s bytes %d\n", partition.Partition, partition.Bytes)
		}
		for _, partition := range report.Pending {
			fmt.Printf("pending %s bytes %d\n", partition.Partition, partition.Bytes)
		}
		fmt.Printf("index %s partitioned %t shell existed %t created %t built %d pending %d valid %t\n",
			index, report.Partitioned, report.ShellExisted, report.ShellCreated, len(report.Built), len(report.Pending), report.Valid)
	}
	if err != nil {
		panic(err)
	}
}

// dbDropSweepPaymentIndex drops transfer_escrow_sweep_payment_contract, the
// full (payment_id, contract_id) index of transfer_escrow_sweep
// (server.DropTransferEscrowSweepPaymentContractIndex), once the partial index
// is valid on every partition; it refuses before. As drop-escrow-balance-index,
// the partitioned index drops only as a whole, under ACCESS EXCLUSIVE on
// transfer_escrow_sweep and every partition: each try is admitted first, waits
// at most --lock-wait for the locks, and prints the time the table's traffic
// queued behind it. An operator step with the owner's go, in a quiet minute.
// --dry-run prints the leaves, their bytes and whether a try would be admitted
// now.
func dbDropSweepPaymentIndex(opts docopt.Opts) {
	settings, dryRun, err := dropEscrowBalanceIndexOptions(opts)
	if err != nil {
		panic(err)
	}
	report, err := server.DropTransferEscrowSweepPaymentContractIndex(context.Background(), dryRun, settings, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
	if report != nil {
		for _, leaf := range report.Leaves {
			fmt.Printf("leaf %s of %s bytes %d\n", leaf.Index, leaf.Partition, leaf.Bytes)
		}
		fmt.Printf("index %s existed %t partitioned %t leaves %d bytes %d dropped %t attempts %d hold %s\n",
			report.Index, report.Existed, report.Partitioned, len(report.Leaves), report.Bytes, report.Dropped, report.Attempts, report.Hold)
	}
	if err != nil {
		panic(err)
	}
}

// dbContractLegacyCompact rewrites each legacy leaf of the partitioned
// contract tables down to the row versions it still holds
// (server.CompactContractLegacyPartition; CONTRACT-PARTITION-CUTOVER-NOW.md
// 4.6), smallest first: S1's admission, count and CLUSTER, under a bound of
// 100,000 live rows a leaf and a statement bound of a few seconds. It deletes
// no row, and never detaches or drops the legacy partition. Run it once the
// contract horizon reaper has passed the cutover day and the legacy's primary
// keys are rebuilt, in a quiet minute: statements that read a leaf wait behind
// its rewrite, up to their 2 s lock bound. --dry-run counts and admits only.
// A leaf that waits is printed with the reason, untouched; rerun later.
func dbContractLegacyCompact(opts docopt.Opts) {
	settings, err := contractLegacyCompactOptions(opts)
	if err != nil {
		panic(err)
	}
	report, err := server.CompactContractLegacyPartition(context.Background(), settings, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
	if report != nil {
		fmt.Printf("legacy partition of the cutover day %s\n", report.CutoverDay.Format(time.DateOnly))
		for _, leaf := range report.Leaves {
			fmt.Printf("leaf %s bytes_before %d bytes_after %d statistics_live_rows %d live_rows %d compacted %t reason %q\n",
				leaf.Leaf, leaf.BytesBefore, leaf.BytesAfter, leaf.StatisticsLiveRows, leaf.LiveRows, leaf.Compacted, leaf.Reason)
		}
	}
	if err != nil {
		panic(err)
	}
}

// The legacy compaction's bounds the options ask for. Durations are Go
// durations; the compaction refuses bounds past a few seconds of lock.
func contractLegacyCompactOptions(opts docopt.Opts) (settings *server.ContractLegacyCompactionSettings, err error) {
	settings = server.DefaultContractLegacyCompactionSettings()
	settings.DryRun, _ = opts.Bool("--dry-run")
	if table, _ := opts.String("--table"); table != "" {
		settings.Tables = []string{table}
	}
	if value, _ := opts.String("--max-rows"); value != "" {
		if settings.MaxCompactRows, err = strconv.ParseInt(value, 10, 64); err != nil {
			return nil, fmt.Errorf("--max-rows: %w", err)
		}
	}
	if value, _ := opts.String("--count-timeout"); value != "" {
		if settings.CountTimeout, err = time.ParseDuration(value); err != nil {
			return nil, fmt.Errorf("--count-timeout: %w", err)
		}
	}
	if value, _ := opts.String("--compact-timeout"); value != "" {
		if settings.CompactTimeout, err = time.ParseDuration(value); err != nil {
			return nil, fmt.Errorf("--compact-timeout: %w", err)
		}
	}
	if err = settings.Validate(); err != nil {
		return nil, err
	}
	return settings, nil
}

// The index and the rebuild's bounds the options ask for. Durations are Go
// durations; the rebuild refuses bounds it cannot honour.
func reindexIndexOptions(opts docopt.Opts) (indexName string, options *server.IndexRebuildOptions, err error) {
	indexName, _ = opts.String("<index>")
	options = server.DefaultIndexRebuildOptions()
	options.DryRun, _ = opts.Bool("--dry-run")
	if value, _ := opts.String("--lock-timeout"); value != "" {
		if options.LockTimeout, err = time.ParseDuration(value); err != nil {
			return "", nil, fmt.Errorf("--lock-timeout: %w", err)
		}
	}
	if value, _ := opts.String("--timeout"); value != "" {
		if options.Timeout, err = time.ParseDuration(value); err != nil {
			return "", nil, fmt.Errorf("--timeout: %w", err)
		}
	}
	if value, _ := opts.String("--parallel"); value != "" {
		if options.ParallelWorkers, err = strconv.Atoi(value); err != nil {
			return "", nil, fmt.Errorf("--parallel: %w", err)
		}
	}
	if err = options.Validate(); err != nil {
		return "", nil, err
	}
	return indexName, options, nil
}

// dbAudit compares the live DB schema against the schema its recorded migration
// version should produce. Pending migrations are reported separately and are
// only applied by db migrate.
//
//	db audit                      report the drift, then print the reconciling
//	                              SQL as a dry run (summary at top, SQL at bottom)
//	db audit --fix                APPLY the additive changes (CREATE TABLE / ADD
//	                              COLUMN / CREATE INDEX), then print the drops that
//	                              were not applied for manual review
//	db audit --fix --force-drop-indexes
//	                              also drop/recreate indexes (safe to recreate);
//	                              table/column drops are still never applied
func dbAudit(opts docopt.Opts) {
	fix, _ := opts.Bool("--fix")
	forceDropIndexes, _ := opts.Bool("--force-drop-indexes")
	ctx := context.Background()

	// docopt does not enforce the [--fix [--force-drop-indexes]] nesting, so guard
	// it here before touching the DB
	if forceDropIndexes && !fix {
		fmt.Println("--force-drop-indexes requires --fix")
		return
	}

	result := server.AuditSchema(ctx)
	fmt.Printf("DB recorded version: %d   local db_migrations head: %d\n", result.DbVersion, result.LocalVersion)
	pendingMigrationCount := result.LocalVersion - result.DbVersion

	if !fix {
		// plain audit is the dry run: summary first, then the SQL --fix would run
		fmt.Print(result.Diff.Report())
		if result.Diff.HasDifferences() {
			fmt.Print("\n")
			fmt.Print(result.Diff.FixSql())
		}
		fmt.Printf("\n%d migration(s) need to be applied.\n", pendingMigrationCount)
		return
	}

	// --fix: apply the additive changes (plus index drops with
	// --force-drop-indexes), then print whatever was not applied for review
	statementCount := len(result.Diff.FixStatements())
	if forceDropIndexes {
		statementCount += len(result.Diff.IndexDropStatements())
	}

	if statementCount == 0 {
		fmt.Println("\nNothing to apply.")
	} else {
		note := ""
		if forceDropIndexes && 0 < result.Diff.IndexDropCount() {
			note = fmt.Sprintf(" (with %d index drop/recreate)", result.Diff.IndexDropCount())
		}
		fmt.Printf(
			"\nApplying %d statement(s)%s. Indexes build non-concurrently (write lock during the build).\n",
			statementCount, note,
		)
		server.ApplySchemaFix(ctx, result.Diff, forceDropIndexes, func(index, total int, statement string) {
			fmt.Printf("\n[%d/%d]\n%s\n", index+1, total, statement)
		})
		fmt.Printf("\nApplied %d statement(s).\n", statementCount)
	}

	if notApplied := result.Diff.NotAppliedSql(forceDropIndexes); notApplied != "" {
		fmt.Print("\n")
		fmt.Print(notApplied)
	}
	fmt.Printf("\n%d migration(s) need to be applied with `bringyourctl db migrate`.\n", pendingMigrationCount)
}

// dbBackfillSweepDestinationId backfills transfer_escrow_sweep.destination_id
// on existing rows without provider_payouts, the only rows whose provider
// attribution reads it (BILLING-SPLIT.md). A db migration adds the column; this
// command changes no schema. The provider payout stats that needed it now read
// provider_payouts, and migration 816 dropped the column's covering index, so
// each batch scans the sweep table. It is idempotent and safe to re-run.
func dbBackfillSweepDestinationId(opts docopt.Opts) {
	ctx := context.Background()

	batch := 50000
	if n, err := opts.Int("--batch"); err == nil && 0 < n {
		batch = n
	}

	fmt.Printf("Backfilling destination_id in batches of %d ...\n", batch)
	backfilled := model.BackfillSweepDestinationIds(ctx, batch)
	fmt.Printf("Backfilled %d sweep(s).\n", backfilled)
}

// dbBackfillContractReapTime seeds transfer_contract.reap_time for the indexed
// retention reaper. reap_time replaced the anti-join full-scan reaper that
// caused a prod incident. Two passes, in order: first every aged closed contract
// (older than StragglerContractExpiration) that is not held by an active or
// ambiguous payment is assigned reap_time = now() via the partial index; then
// contracts of recently completed payments are stamped with
// complete_time + the completed-payout window. Older payments' contracts are
// already covered by the first pass -- a contract is strictly older than its
// payment's completion -- which is what keeps the second pass's work bounded to
// ~one straggler-expiration of payouts. The column and its partial indexes are
// created by db migration; run this once after migrating. Idempotent and safe to
// re-run; prints progress as it goes.
func dbBackfillContractReapTime(opts docopt.Opts) {
	ctx := context.Background()

	batch := 50000
	if n, err := opts.Int("--batch"); err == nil && 0 < n {
		batch = n
	}

	fmt.Printf("Assigning straggler reap_time in batches of %d ...\n", batch)
	straggler := model.BackfillStragglerContractReapTime(ctx, batch, func(assignedCount int64) {
		fmt.Printf("  assigned %d straggler contract(s) so far ...\n", assignedCount)
	})
	fmt.Printf("Assigned %d straggler contract(s).\n", straggler)

	fmt.Println("Stamping contracts of recently completed payments ...")
	completed := model.BackfillCompletedContractReapTime(ctx, batch, func(stampedCount int64, processedPaymentCount int, totalPaymentCount int) {
		if processedPaymentCount%200 == 0 || processedPaymentCount == totalPaymentCount {
			fmt.Printf("  %d/%d payment(s), %d contract(s) stamped ...\n", processedPaymentCount, totalPaymentCount, stampedCount)
		}
	})
	fmt.Printf("Backfilled %d completed contract(s).\n", completed)
}

// dbSweepOrphans runs the bounded orphan sweeps on demand. It pages each child
// table fully by its primary key in bounded slices (see model.sweepOrphanCursor),
// so it never full-scans a child table the way the old "NOT EXISTS ... LIMIT"
// sweep did (a prod incident: with orphans rare, the LIMIT could only stop after
// scanning the whole table). The SweepOrphan* taskworkers stay disabled: a full
// call still pages the entire table, which is fine on demand but too heavy for a
// frequent task. This command is the manual cleanup path in the meantime.
func dbSweepOrphans(opts docopt.Opts) {
	ctx := context.Background()

	sliceSize := 50000
	if n, err := opts.Int("--slice"); err == nil && 0 < n {
		sliceSize = n
	}

	fmt.Printf("Sweeping orphan network-client data in slices of %d ...\n", sliceSize)
	networkClient := model.SweepOrphanNetworkClientData(ctx, sliceSize)
	fmt.Printf("Removed %d orphan network-client row(s).\n", networkClient)

	// maxRowCount 0 pages every table to completion in this one call. The
	// recurring task instead pages a bounded number of rows per run and resumes
	// from the returned cursor, since a full pass takes hours; on demand we want
	// the whole pass.
	fmt.Printf("Sweeping orphan contract data in slices of %d ...\n", sliceSize)
	contract, _, _ := model.SweepOrphanContractData(ctx, model.SweepOrphanCursor{}, 0, sliceSize)
	fmt.Printf("Removed %d orphan contract row(s).\n", contract)
}

func dbMaintenance(opts docopt.Opts) {
	reindex, _ := opts.Bool("--reindex")
	cleanup, _ := opts.Bool("--cleanup")
	analyze, _ := opts.Bool("--analyze")
	// the explicit opt-in that lets this run rebuild tables above the
	// automatic rotation's size bound
	includeLarge, _ := opts.Bool("--include-large")
	// bloated priority indexes are rebuilt only when db_maintenance.yml
	// enables it, as for the scheduled task
	priorityReindex := server.DbMaintenancePriorityReindexEnabled()

	// a stopped run prints why; the load guard applies to operator runs too
	report := func(outcome *server.DbMaintenanceOutcome) bool {
		if outcome.Stopped == "" {
			return true
		}
		fmt.Printf(
			"Maintenance %s: %s (%d table(s) and %d priority index(es) done).\n",
			outcome.Stopped,
			outcome.Reason,
			len(outcome.DoneTables),
			len(outcome.DoneIndexes),
		)
		return false
	}

	// `all` runs a full reindex cycle. Reindexing is spread across
	// DbReindexEpochs epochs (each table is hash-assigned to exactly one epoch
	// within a cycle), so running epochs 0..DbReindexEpochs-1 maintains every
	// table once. ANALYZE is a whole-db operation, so run it once at the end of
	// the cycle rather than on every epoch.
	if all, _ := opts.Bool("all"); all {
		fmt.Printf("Running DB maintenance for a full cycle (%d epochs) ...\n", server.DbReindexEpochs)
		for epoch := uint64(0); epoch < server.DbReindexEpochs; epoch += 1 {
			fmt.Printf(">>> maintenance epoch %d/%d\n", epoch, server.DbReindexEpochs-1)
			outcome := server.DbMaintenance(context.Background(), epoch, &server.DbMaintenanceOptions{
				Reindex:            reindex,
				Cleanup:            cleanup,
				Analyze:            analyze && epoch == server.DbReindexEpochs-1,
				IncludeLargeTables: includeLarge,
				PriorityReindex:    priorityReindex,
			})
			if !report(outcome) {
				return
			}
		}
		return
	}

	epoch, _ := opts.Int("<epoch>")
	dbMaintenanceOpts := &server.DbMaintenanceOptions{
		Reindex:            reindex,
		Cleanup:            cleanup,
		Analyze:            analyze,
		IncludeLargeTables: includeLarge,
		PriorityReindex:    priorityReindex,
	}

	fmt.Printf("Running DB maintenance ...\n")
	// server.DbMigrationVerbose = true
	report(server.DbMaintenance(context.Background(), uint64(epoch), dbMaintenanceOpts))
}

// VACUUM (FULL, ANALYZE) every public table except the excluded ones (and their
// underscore-namespaced children). VACUUM FULL rewrites each table+indexes
// compactly, reclaiming bloat to the OS — run only with the system offline, and
// with transient free disk ~= the largest table being vacuumed. Uses the
// maintenance connection; skips tables it cannot lock (e.g. one held by the
// client_reliability copy) and continues past per-table errors.
func dbVacuum(opts docopt.Opts) {
	excludes, _ := opts["--exclude"].([]string)
	fmt.Printf("VACUUM (FULL, ANALYZE) all public tables, excluding %v (and their _ children)\n", excludes)
	server.VacuumFullAllTables(context.Background(), excludes, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
}

func searchAdd(opts docopt.Opts) {
	realm, _ := opts.String("--realm")
	searchType, _ := opts.String("--type")

	searchService := search.NewSearchDb(
		realm,
		search.SearchType(searchType),
	)

	value, _ := opts.String("<value>")
	valueId := server.NewId()
	searchService.Add(context.Background(), value, valueId, 0)
}

func searchAround(opts docopt.Opts) {
	realm, _ := opts.String("--realm")
	searchType, _ := opts.String("--type")
	distance, _ := opts.Int("--distance")

	searchService := search.NewSearchDb(
		realm,
		search.SearchType(searchType),
	)

	value, _ := opts.String("<value>")
	searchResults := searchService.Around(context.Background(), value, distance)
	for _, searchResult := range searchResults {
		fmt.Printf("%d %s %s\n", searchResult.ValueDistance, searchResult.Value, searchResult.ValueId)
	}
}

func searchRemove(opts docopt.Opts) {
	// fixme
}

func searchClear(opts docopt.Opts) {
	// fixme
}

func statsCompute(opts docopt.Opts) {
	stats := model.ComputeStats90(context.Background())
	statsJson, err := json.MarshalIndent(stats, "", "  ")
	server.Raise(err)
	fmt.Printf("%s\n", statsJson)
}

func statsExport(opts docopt.Opts) {
	ctx := context.Background()
	stats := model.ComputeStats(ctx, 90)
	model.ExportStats(ctx, stats)
}

// statsExportSamples packs the last N days of anonymized FindProviders2 sample
// segments from minio into a self-describing tarball.
func statsExportSamples(opts docopt.Opts) {
	ctx := context.Background()

	days := 7
	if s, err := opts.String("--days"); err == nil && s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			days = v
		}
	}
	out := "stats.tgz"
	if s, err := opts.String("--out"); err == nil && s != "" {
		out = s
	}

	store, ok := server.LoadBlobStore()
	if !ok {
		panic("no blob store configured (vault/<env>/minio.yml)")
	}
	env := server.RequireEnv()

	if err := stats.ExportSamples(ctx, store, env, days, server.NowUtc().UnixMilli(), out); err != nil {
		panic(err)
	}
	fmt.Printf("exported %d days of stats samples to %s\n", days, out)
}

// statsExportSamplesFlat exports FindProviders2 samples into a single
// xz-compressed varint-delimited protobuf file — from local segments
// (--from=<dir>) or the last N days in minio. This is the flat dump handed to
// competitors and consumed by diff-samples.
func statsExportSamplesFlat(opts docopt.Opts) {
	out := "samples.pb.xz"
	if s, err := opts.String("--out"); err == nil && s != "" {
		out = s
	}

	if from, err := opts.String("--from"); err == nil && from != "" {
		paths, err := stats.SegmentPaths(from)
		if err != nil {
			panic(err)
		}
		count, err := stats.WriteFlatFromSegmentFiles(paths, out)
		if err != nil {
			panic(err)
		}
		fmt.Printf("flattened %d samples from %d local segments to %s\n", count, len(paths), out)
		return
	}

	days := 7
	if s, err := opts.String("--days"); err == nil && s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			days = v
		}
	}
	store, ok := server.LoadBlobStore()
	if !ok {
		panic("no blob store configured (vault/<env>/minio.yml); use --from=<dir> for local segments")
	}
	env := server.RequireEnv()
	count, err := stats.ExportSamplesFlat(context.Background(), store, env, days, server.NowUtc().UnixMilli(), out)
	if err != nil {
		panic(err)
	}
	fmt.Printf("exported %d samples (%d days) to %s\n", count, days, out)
}

// statsDiffSamples summarizes and compares two flat sample dumps (the official
// one from main and the evaluation one). Prints a side-by-side of matchmaking
// health and selection quality, or JSON with --json.
func statsDiffSamples(opts docopt.Opts) {
	pathA, _ := opts.String("--a")
	pathB, _ := opts.String("--b")
	labelA := "A"
	if s, err := opts.String("--label-a"); err == nil && s != "" {
		labelA = s
	}
	labelB := "B"
	if s, err := opts.String("--label-b"); err == nil && s != "" {
		labelB = s
	}

	load := func(path string) stats.Report {
		metrics := stats.NewMetrics()
		if err := stats.ReadFlat(path, func(s *sample.FindProviders2Sample) error {
			metrics.Add(s)
			return nil
		}); err != nil {
			panic(fmt.Errorf("%s: %w", path, err))
		}
		return metrics.Report()
	}
	reportA := load(pathA)
	reportB := load(pathB)

	if isJson, _ := opts.Bool("--json"); isJson {
		out, err := stats.DiffJSON(reportA, reportB)
		server.Raise(err)
		fmt.Printf("%s\n", out)
		return
	}
	fmt.Print(stats.FormatDiff(labelA, reportA, labelB, reportB))
}

// statsProvidersMap seeds the /stats/providers-map blob once (the taskworker
// refreshes it on a schedule). Useful so the endpoint has data before the first
// task run.
func statsProvidersMap(opts docopt.Opts) {
	ctx := context.Background()
	if err := model.ExportProvidersMap(ctx); err != nil {
		panic(err)
	}
	if providersMapJson := model.GetExportedProvidersMapJson(ctx); providersMapJson != nil {
		fmt.Printf("%s\n", *providersMapJson)
	}
	fmt.Println("exported stats.providers-map")
}

func statsImport(opts docopt.Opts) {
	stats := model.GetExportedStats(context.Background(), 90)
	if stats != nil {
		statsJson, err := json.MarshalIndent(stats, "", "  ")
		server.Raise(err)
		fmt.Printf("%s\n", statsJson)
	}
}

// statsMigrate202608 executes the STATS3.md deploy runbook in order:
//
//  1. db migrate    — applies ALL pending db migrations (bringyourctl's
//     migrate has no per-feature subset; the stats migration rides along)
//  2. purge-samples — delete the fake sample-generator audit rows
//  3. sweep-providers — seed today's real provider snapshot
//  4. backfill      — reconstruct provider history from client_reliability
//     (default full reach) + roll up settled-transfer days
//  5. stats export  — refresh the public /stats/last-90 redis blob now
//
// Every step is idempotent, so the SEQUENCE is safe to re-run from the top
// after a failure: migrations are versioned no-ops once applied, purge
// deletes only whatever sample rows remain, the sweep emits only unrecorded
// transitions, backfill replaces its own provenance-marked rows, and export
// overwrites the blob. A step failure stops the sequence and reports which
// steps completed.
func statsMigrate202608(opts docopt.Opts) {
	ctx := context.Background()

	type step struct {
		name string
		run  func() string
	}
	steps := []step{
		{
			name: "db migrate",
			run: func() string {
				server.ApplyDbMigrations(ctx)
				return "applied all pending migrations (bringyourctl migrate has no per-feature subset)"
			},
		},
		{
			name: "purge-samples",
			run: func() string {
				providerCount, contractCount := model.PurgeSampleAuditEvents(ctx)
				return fmt.Sprintf("purged %d sample provider events, %d sample contract events", providerCount, contractCount)
			},
		},
		{
			name: "sweep-providers",
			run: func() string {
				onlineCount, offlineCount := model.SweepProviderAuditEvents(ctx)
				addedCount, removedCount := model.SweepDeviceAuditEvents(ctx)
				return fmt.Sprintf(
					"%d providers online, %d offline; %d devices added, %d removed",
					onlineCount, offlineCount, addedCount, removedCount,
				)
			},
		},
		{
			name: "backfill",
			run: func() string {
				start := server.NowUtc().Add(-model.ClientReliabilityRetention)
				end := server.NowUtc()
				eventCount := model.BackfillProviderAuditEvents(ctx, start, end)
				deviceEventCount := model.BackfillDeviceAuditEvents(ctx, start, end)
				dayCount := model.RollupTransferAuditEvents(ctx, start, end)
				return fmt.Sprintf(
					"%d provider events, %d device events, %d transfer rollup days",
					eventCount, deviceEventCount, dayCount,
				)
			},
		},
		{
			name: "stats export",
			run: func() string {
				stats := model.ComputeStats(ctx, 90)
				model.ExportStats(ctx, stats)
				return "refreshed redis stats.last-90"
			},
		},
	}

	fmt.Printf("stats migrate-202608: %d steps; every step is idempotent, so this command is safe to re-run from the top\n", len(steps))
	for i, s := range steps {
		startTime := time.Now()
		outcome, err := func() (outcome string, err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("%v", r)
				}
			}()
			return s.run(), nil
		}()
		elapsed := time.Since(startTime).Round(time.Millisecond)
		if err != nil {
			fmt.Printf("[%d/%d] %s FAILED after %s: %v\n", i+1, len(steps), s.name, elapsed, err)
			fmt.Printf("completed steps: %d of %d; the sequence stopped at %q.\n", i, len(steps), s.name)
			fmt.Printf("every step is idempotent — fix the failure and re-run `bringyourctl stats migrate-202608` from the top.\n")
			os.Exit(1)
		}
		fmt.Printf("[%d/%d] %s ok in %s — %s\n", i+1, len(steps), s.name, elapsed, outcome)
	}
	fmt.Printf("stats migrate-202608 complete\n")
}

// statsSweepProviders runs one provider + device audit sweep immediately (the
// taskworker runs both on a schedule). On a fresh deploy this seeds the feed
// with the current real provider AND connected-device snapshots so
// /stats/last-90 is not empty on day one.
func statsSweepProviders(opts docopt.Opts) {
	ctx := context.Background()
	onlineCount, offlineCount := model.SweepProviderAuditEvents(ctx)
	fmt.Printf("provider audit sweep: %d online, %d offline\n", onlineCount, offlineCount)
	addedCount, removedCount := model.SweepDeviceAuditEvents(ctx)
	fmt.Printf("device audit sweep: %d added, %d removed\n", addedCount, removedCount)
}

// statsDayRange parses --start/--end (YYYY-MM-DD, UTC) with defaults.
func statsDayRange(opts docopt.Opts, defaultLookback time.Duration) (time.Time, time.Time) {
	now := server.NowUtc()
	start := now.Add(-defaultLookback)
	end := now
	if s, err := opts.String("--start"); err == nil && s != "" {
		t, err := time.ParseInLocation("2006-01-02", s, time.UTC)
		server.Raise(err)
		start = t
	}
	if s, err := opts.String("--end"); err == nil && s != "" {
		t, err := time.ParseInLocation("2006-01-02", s, time.UTC)
		server.Raise(err)
		end = t
	}
	return start, end
}

// statsRollupTransfer (re-)rolls the daily settled-transfer audit rows for a
// day range. Idempotent per day. A day the contract horizon reaper can reach
// keeps its row (model.TransferAuditRollupFirstDay).
func statsRollupTransfer(opts docopt.Opts) {
	start, end := statsDayRange(opts, model.CompletedContractExpiration)
	dayCount := model.RollupTransferAuditEvents(context.Background(), start, end)
	fmt.Printf("transfer audit rollup: %d days\n", dayCount)
}

// statsBackfill reconstructs recent REAL provider history from the
// client_reliability blocks (reach bounded by that table's retention,
// model.ClientReliabilityRetention)
// and rolls up the settled-transfer days still present in the contract
// tables; a day the contract horizon reaper can reach keeps its row
// (model.TransferAuditRollupFirstDay). Explicitly labeled reconstruction
// (event_details provenance
// markers), idempotent by replacement — see model.BackfillProviderAuditEvents
// for the stated approximations. It does NOT fabricate history beyond what
// the real tables retain.
func statsBackfill(opts docopt.Opts) {
	ctx := context.Background()
	start, end := statsDayRange(opts, model.ClientReliabilityRetention)
	eventCount := model.BackfillProviderAuditEvents(ctx, start, end)
	fmt.Printf("provider audit backfill: %d events\n", eventCount)
	deviceEventCount := model.BackfillDeviceAuditEvents(ctx, start, end)
	fmt.Printf("device audit backfill: %d events (provider-population coverage only pre-deploy)\n", deviceEventCount)
	dayCount := model.RollupTransferAuditEvents(ctx, start, end)
	fmt.Printf("transfer audit rollup: %d days\n", dayCount)
}

// statsPurgeSamples deletes the fake sample-generator rows (NULL
// event_details) from the provider and contract audit feeds. Until 2026-08
// the sample generator was the only writer of those feeds, so in production
// this removes exactly the fake "Palo Alto" data.
func statsPurgeSamples(opts docopt.Opts) {
	providerCount, contractCount := model.PurgeSampleAuditEvents(context.Background())
	fmt.Printf("purged %d sample provider events, %d sample contract events\n", providerCount, contractCount)
}

func statsAddSample(opts docopt.Opts) {
	err := controller.AddSampleEventsForTesting(context.Background(), 4*60)
	server.Raise(err)
}

func locationsAddDefault(opts docopt.Opts) {
	ctx := context.Background()
	cityLimit := 0
	if all, _ := opts.Bool("-a"); all {
		cityLimit = -1
	}
	model.AddDefaultLocations(ctx, cityLimit)
}

func networkFind(opts docopt.Opts) {
	ctx := context.Background()

	userAuth, _ := opts.String("--user_auth")
	networkName, _ := opts.String("--network_name")

	list := func(results []*model.FindNetworkResult) {
		for _, result := range results {
			fmt.Printf("%s %s\n", result.NetworkId, result.NetworkName)
			for i, a := range result.UserAuths {
				fmt.Printf("    user[%2d] %s\n", i, a)
			}
		}
	}

	if userAuth != "" {
		results, err := model.FindNetworksByUserAuth(ctx, userAuth)
		if err != nil {
			panic(err)
		}
		list(results)
	}
	if networkName != "" {
		results, err := model.FindNetworksByName(ctx, networkName)
		if err != nil {
			panic(err)
		}
		list(results)
	}
}

// networkClientLimit shows, sets or clears the Embed plan client allowance of a
// network (model/network_client_limit_model.go): an Embed plan sets the
// network's client allowance — the top-level client limit and the concurrent
// connection limit. It then prints the effective allowance.
func networkClientLimit(opts docopt.Opts) {
	ctx := context.Background()

	networkIdStr, _ := opts.String("--network_id")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}

	if setStr, _ := opts.String("--set"); setStr != "" {
		limit, err := strconv.Atoi(setStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid --set: %s\n", err)
			os.Exit(1)
		}
		if err := model.SetNetworkTopLevelClientLimit(ctx, networkId, limit); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else if clear, _ := opts.Bool("--clear"); clear {
		model.ClearNetworkTopLevelClientLimit(ctx, networkId)
	}

	limit := model.GetNetworkTopLevelClientLimit(ctx, networkId)
	if limit.Override {
		fmt.Printf("network %s client allowance %d (Embed plan: top-level client limit and concurrent connection limit)\n", networkId, limit.Limit)
	} else {
		fmt.Printf("network %s top-level client limit %d (default; concurrent connections follow the tier)\n", networkId, limit.Limit)
	}
}

// networkFounder shows a network's Pro (Founder) plan
// (model/network_founder_model.go): the plan it holds now, and its row from
// the cutoff with its trial, lapse and loss. Read only.
func networkFounder(opts docopt.Opts) {
	ctx := context.Background()

	networkIdStr, _ := opts.String("--network_id")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}

	isPro := model.IsProNetworkFresh(ctx, networkId)
	status := model.GetNetworkFounderStatus(ctx, networkId, isPro)
	row := model.GetNetworkFounder(ctx, networkId)
	fmt.Printf("network %s\n%s\n", networkId, model.FormatNetworkFounder(row, status, isPro, model.DefaultNetworkFounderSettings()))
}

// networkEmbed enables, disables or shows Embed for a network
// (model/network_embed_model.go). The team enables Embed once a network's sales
// contract is signed: its data-cap and ACL-group APIs open and, with
// --client-limit, its client allowance is set. Disabling closes the APIs and
// returns the network to the default limits; caps and ACL groups already set
// stay enforced, and the network stays known as one that was Embed-enabled, so
// its client tokens stay refused on the admin routes. It then prints the
// network's Embed state.
func networkEmbed(opts docopt.Opts) {
	ctx := context.Background()

	networkIdStr, _ := opts.String("--network_id")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}

	if enable, _ := opts.Bool("--enable"); enable {
		var clientLimit *int
		if limitStr, _ := opts.String("--client-limit"); limitStr != "" {
			limit, err := strconv.Atoi(limitStr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "invalid --client-limit: %s\n", err)
				os.Exit(1)
			}
			clientLimit = &limit
		}
		if err := model.EnableNetworkEmbed(ctx, networkId, clientLimit); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else if disable, _ := opts.Bool("--disable"); disable {
		if err := model.DisableNetworkEmbed(ctx, networkId); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	embed := model.GetNetworkEmbed(ctx, networkId)
	fmt.Println(networkEmbedStatusLine(networkId, embed))
	if embed.Enabled {
		fmt.Print(networkEmbedNoCountryText(model.GetNetworkEmbedRequestCountryCode(ctx, networkId)))
	}
}

// The line `network embed` and `network embed-starter` add for a network
// whose request names no country, or that made none: Embed switched on by
// hand asks for none.
func networkEmbedNoCountryText(countryCode string) string {
	if countryCode != "" {
		return ""
	}
	return "  country: not given\n"
}

// networkEmbedStatusLine is the line `network embed` prints. A network that was
// enabled and then disabled says so: its client tokens are still refused on
// the admin routes.
func networkEmbedStatusLine(networkId server.Id, embed *model.NetworkEmbed) string {
	state := "not enabled"
	if embed.Enabled {
		state = "enabled"
	} else if embed.EverEnabled {
		state = "disabled (was enabled)"
	}
	return fmt.Sprintf("network %s embed %s, client limit %d, %d active clients", networkId, state, embed.ClientLimit, embed.ActiveClientCount)
}

func balanceCodeCreate(opts docopt.Opts) {
	ctx := context.Background()

	count := 1
	if countStr, err := opts.String("--count"); err == nil {
		_, err = fmt.Sscanf(countStr, "%d", &count)
		if err != nil {
			panic(err)
		}
	}

	durationStr, _ := opts.String("--duration")

	duration, err := time.ParseDuration(durationStr)
	if err != nil {
		panic(err)
	}

	balanceStr, _ := opts.String("--balance")

	balanceByteCount, err := model.ParseByteCount(balanceStr)
	if err != nil {
		panic(err)
	}

	usdStr, _ := opts.String("--cost")

	var usd float64
	_, err = fmt.Sscanf(usdStr, "%f", &usd)
	if err != nil {
		panic(err)
	}

	costNanoCents := model.UsdToNanoCents(usd)

	email, _ := opts.String("--email")

	for range count {
		balanceCode, err := model.CreateBalanceCode(
			ctx,
			balanceByteCount,
			duration,
			costNanoCents,
			server.NewId().String(),
			server.NewId().String(),
			email,
		)
		if err != nil {
			panic(err)
		}
		fmt.Printf("%s\n", balanceCode.Secret)
	}
}

func balanceCodeCheck(opts docopt.Opts) {
	secret, _ := opts.String("--secret")

	ctx := context.Background()

	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)

	result, err := model.CheckBalanceCode(
		&model.CheckBalanceCodeArgs{
			Secret: secret,
		},
		clientSession,
	)
	if err != nil {
		panic(err)
	}
	if b, err := json.MarshalIndent(result, "", "  "); err == nil {
		fmt.Printf("%s\n", b)
	} else {
		fmt.Printf("%+v\n", result)
	}
}

func sendNetworkWelcome(opts docopt.Opts) {
	userAuth, _ := opts.String("--user_auth")

	awsMessageSender := controller.GetAWSMessageSender()

	err := awsMessageSender.SendAccountMessageTemplate(
		userAuth,
		&controller.NetworkWelcomeTemplate{},
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent\n")
}

func sendAuthVerify(opts docopt.Opts) {
	userAuth, _ := opts.String("--user_auth")

	awsMessageSender := controller.GetAWSMessageSender()

	code := model.Testing_CreateVerifyCode()

	err := awsMessageSender.SendAccountMessageTemplate(
		userAuth,
		&controller.AuthVerifyTemplate{
			VerifyCode: code,
		},
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent\n")
}

func sendAuthPasswordReset(opts docopt.Opts) {
	userAuth, _ := opts.String("--user_auth")

	awsMessageSender := controller.GetAWSMessageSender()

	err := awsMessageSender.SendAccountMessageTemplate(
		userAuth,
		&controller.AuthPasswordResetTemplate{
			ResetCode: "abcdefghij",
		},
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent\n")
}

func sendAuthPasswordSet(opts docopt.Opts) {
	userAuth, _ := opts.String("--user_auth")

	awsMessageSender := controller.GetAWSMessageSender()

	err := awsMessageSender.SendAccountMessageTemplate(
		userAuth,
		&controller.AuthPasswordSetTemplate{},
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent\n")
}

// func sendSubscriptionTransferBalanceCode(opts docopt.Opts) {
//     userAuth, _ := opts.String("--user_auth")

//     awsMessageSender := controller.GetAWSMessageSender()

//     err := awsMessageSender.SendAccountMessageTemplate(
//         userAuth,
//         &controller.SubscriptionTransferBalanceCodeTemplate{
//             Secret: "hi there bar now",
//         },
//     )
//     if err != nil {
//         panic(err)
//     }
//     fmt.Printf("Sent\n")
// }

func sendSubscriptionTransferBalanceCode(opts docopt.Opts) {

	ctx := context.Background()

	userAuth, _ := opts.String("--user_auth")

	awsMessageSender := controller.GetAWSMessageSender()

	balanceByteCount := model.ByteCount(10 * 1024 * 1024 * 1024 * 1024)
	netRevenue := model.UsdToNanoCents(100.0)

	balanceCode, err := model.CreateBalanceCode(
		ctx,
		balanceByteCount,
		365*24*time.Hour,
		netRevenue,
		server.NewId().String(),
		server.NewId().String(),
		userAuth,
	)

	if err != nil {
		panic(err)
	}

	err = awsMessageSender.SendAccountMessageTemplate(
		userAuth,
		&controller.SubscriptionTransferBalanceCodeTemplate{
			Secret:           balanceCode.Secret,
			BalanceByteCount: balanceByteCount,
		},
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent\n")
}

// The epoch earnings email can be unsubscribed from, so it goes only with the
// one-click link of the network whose admin login it is sent to.
func sendPayoutEmail(opts docopt.Opts) {
	userAuth, _ := opts.String("--user_auth")
	networkIdStr, _ := opts.String("--network_id")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}

	awsMessageSender := controller.GetAWSMessageSender()

	err = awsMessageSender.SendAccountMessageTemplate(
		userAuth,
		&controller.EpochEarningsTemplate{
			Epoch:          42,
			Points:         1234.5,
			ShareBps:       71,
			Rank:           17,
			Total:          5210,
			Top200Eligible: true,
			Top200Rank:     143,
			HasWallet:      true,
			UnclaimedRao:   big.NewInt(3_241_000_000),
			EpochEnd:       time.Now().UTC(),
		},
		controller.AccountEmailNetwork(networkId),
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent\n")
}

// paymentsStripeDunning lists every subscription Stripe is retrying (past_due,
// unpaid) with what the failed-payment follow-up owes its latest invoice now
// (controller/subscription_stripe_dunning.go): the network, whether the notice
// has an email address (the account's, else the one on the invoice), the
// invoice, the amount, the attempt count and the notice. It
// only reads Stripe and the database. --send owes those notices, through the
// same processing as the invoice.payment_failed webhook, so an invoice the
// webhook already noticed gets nothing more; the account message delivery task
// sends them within a minute. The taskworker runs the same send every hour
// (controller.SweepStripeDunning), so --send owes at once what the next sweep
// would. Exits non-zero when a subscription could not be read.
func paymentsStripeDunning(opts docopt.Opts, out io.Writer) int {
	ctx := context.Background()
	send, _ := opts.Bool("--send")
	rows, err := controller.StripeDunningReport(ctx, send)
	if err != nil {
		fmt.Fprintf(out, "stripe dunning failed: %s\n", err)
		return 1
	}
	if send {
		fmt.Fprintf(out, "stripe dunning SEND: the notices below are owed and queued\n")
	} else {
		fmt.Fprintf(out, "stripe dunning DRY RUN: nothing was written or sent; --send owes the notices below\n")
	}
	fmt.Fprintf(out, "%-30s %-9s %-38s %-5s %-29s %10s %8s %-17s %-6s %s\n",
		"subscription", "status", "network", "email", "invoice", "amount", "attempts", "next attempt", "notice", "note")
	failed := 0
	for _, row := range rows {
		networkId := "-"
		if row.NetworkId != nil {
			networkId = row.NetworkId.String()
		}
		email := "no"
		if row.HasEmail {
			email = "yes"
		}
		nextAttempt := "-"
		if row.NextAttemptTime != nil {
			nextAttempt = row.NextAttemptTime.UTC().Format("2006-01-02 15:04")
		}
		notice := row.Notice
		if notice == "" {
			notice = "none"
		}
		if strings.HasPrefix(row.Skip, "error: ") {
			failed += 1
		}
		note := row.Skip
		if row.PaymentActionRequired {
			// the notice asks the customer to confirm the payment
			note = strings.TrimSuffix("awaits 3D Secure confirmation; "+note, "; ")
		}
		fmt.Fprintf(out, "%-30s %-9s %-38s %-5s %-29s %10s %8d %-17s %-6s %s\n",
			row.SubscriptionId, row.SubscriptionStatus, networkId, email, row.InvoiceId, row.Amount(), row.AttemptCount, nextAttempt, notice, note)
	}
	fmt.Fprintf(out, "%d subscriptions, %d could not be read\n", len(rows), failed)
	if 0 < failed {
		return 1
	}
	return 0
}

// paymentsReconcile runs one payment reconciliation pass (UPGRADE.md §8) by
// hand -- the same controller orchestrator the hourly task runs, never a
// separate implementation. --dry-run audits what a real run WOULD repair
// without changing anything: store reads happen for real, every write
// (credit, ended entitlement, Pro-metadata repair, unfulfilled-record
// clearing, watermark advance) is suppressed, and each suppressed repair is a
// would_credit/would_end/would_repair_entitlement audit row tagged dry_run. A
// real run holds the same run-level advisory lock the task path holds, so a CLI
// run and the hourly task can never interleave -- whichever starts second
// reports busy and exits. Exits non-zero if any store errored.
func paymentsReconcile(opts docopt.Opts) {
	ctx := context.Background()

	dryRun, _ := opts.Bool("--dry-run")
	options := &controller.PaymentReconcileRunOptions{
		DryRun: dryRun,
	}

	allStores := []string{
		model.SubscriptionMarketStripe,
		model.SubscriptionMarketApple,
		model.SubscriptionMarketGoogle,
		model.SubscriptionMarketSolana,
		model.SubscriptionMarketX402,
		model.SubscriptionMarketMonero,
		model.SubscriptionMarketZcash,
		model.SubscriptionMarketBittensor,
		model.SubscriptionMarketBitcoin,
		model.SubscriptionMarketEthereum,
	}
	stores := allStores
	if store, _ := opts.String("--store"); store != "" {
		if !slices.Contains(allStores, store) {
			fmt.Printf("unknown store %q (expected stripe, apple, google, solana, x402, monero, zcash, bittensor, bitcoin, or ethereum)\n", store)
			os.Exit(1)
		}
		options.Stores = []string{store}
		stores = options.Stores
	}

	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	result, err := controller.RunPaymentReconciliationWithOptions(clientSession, options)
	if err != nil {
		if errors.Is(err, controller.ErrPaymentReconcileRunInProgress) {
			fmt.Println("another reconciliation run (the hourly task or another CLI run) holds the run lock; try again when it finishes")
		} else {
			fmt.Printf("reconciliation failed: %s\n", err)
		}
		os.Exit(1)
	}

	if result.DryRun {
		fmt.Printf("payment reconciliation DRY RUN %s -- audit only, nothing was changed\n", result.RunId)
	} else {
		fmt.Printf("payment reconciliation run %s\n", result.RunId)
	}

	creditLabel, endLabel, repairLabel := "credited", "ended", "repaired"
	if result.DryRun {
		creditLabel, endLabel, repairLabel = "would-credit", "would-end", "would-repair"
	}
	fmt.Println()
	fmt.Printf("%-8s %9s %13s %10s %14s %7s  %s\n", "store", "examined", creditLabel, endLabel, repairLabel, "errors", "notes")
	fmt.Println(strings.Repeat("-", 93))
	for _, store := range stores {
		summary := result.StoreResults[store]
		if summary == nil {
			summary = &controller.PaymentReconcileStoreResult{}
		}
		notes := []string{}
		if summary.Skipped {
			notes = append(notes, "skipped: missing credentials")
		}
		if summary.BudgetExhausted {
			notes = append(notes, "api budget exhausted (next run continues)")
		}
		fmt.Printf(
			"%-8s %9d %13d %10d %14d %7d  %s\n",
			store, summary.Examined, summary.Credited, summary.Ended, summary.EntitlementsRepaired, summary.Errors,
			strings.Join(notes, "; "),
		)
	}

	// the per-action audit lines, straight from the run's audit rows
	actionLines := 0
	for _, event := range model.GetPaymentReconciliationEvents(ctx, result.RunId) {
		switch event.Action {
		case model.PaymentReconcileActionHeartbeat, model.PaymentReconcileActionSkippedStore:
			continue
		}
		if actionLines == 0 {
			fmt.Println()
		}
		actionLines += 1
		networkStr := "-"
		if event.NetworkId != nil {
			networkStr = event.NetworkId.String()
		}
		detailsStr := ""
		if 0 < len(event.Details) {
			if detailsJson, err := json.Marshal(event.Details); err == nil {
				detailsStr = string(detailsJson)
			}
		}
		fmt.Printf(
			"  [%s] %-12s network=%s evidence=%s %s\n",
			event.Store, event.Action, networkStr, event.Evidence, detailsStr,
		)
	}

	fmt.Println()
	fmt.Printf(
		"%s %d, %s %d, %s %d, errors %d, skipped %v\n",
		creditLabel, result.Credited, endLabel, result.Ended, repairLabel, result.EntitlementsRepaired, result.Errors, result.SkippedStores,
	)
	// the sales channel notices of the payments this run credited post from
	// this process
	if !result.DryRun && !model.WaitSalesPaymentNotices(salesPaymentNoticeWait) {
		fmt.Printf("some sales channel notices were not posted before exit\n")
	}
	if 0 < result.Errors {
		os.Exit(1)
	}
}

func closeExpiredContracts(opts docopt.Opts) {
	ctx := context.Background()

	var err error

	maxCount := 1000
	if _, ok := opts["--count"]; ok {
		maxCount, err = opts.Int("--count")
		if err != nil {
			panic(err)
		}
	}

	_, err = model.ForceCloseOpenContractIds(ctx, time.Now().Add(-1*time.Hour), maxCount, 30, 0, 0)
	if err != nil {
		panic(err)
	}
}

func closeContract(opts docopt.Opts) {

	ctx := context.Background()

	contractIdStr, err := opts.String("--contract_id")
	if err != nil {
		panic(err)
	}
	contractId, err := server.ParseId(contractIdStr)
	if err != nil {
		panic(err)
	}

	// this is either destinationId or sourceId from the transfer_contract table
	targetIdStr, err := opts.String("--target_id")
	if err != nil {
		panic(err)
	}
	targetId, err := server.ParseId(targetIdStr)
	if err != nil {
		panic(err)
	}

	usedTransferByteCount, err := opts.Int("--used_transfer_byte_count")
	if err != nil {
		panic(err)
	}

	err = model.CloseContract(
		ctx,
		contractId,
		targetId,
		int64(usedTransferByteCount),
		false,
	)
	if err != nil {
		panic(err)
	}

	fmt.Printf("Contract closed %s \n", contractIdStr)

}

// reconcileNetEscrow resets the redis net escrow counters to the postgres
// source of truth, clearing accumulated drift that causes spurious
// "Insufficient balance" errors, and prints the drift per network so the
// accumulated error can be tracked. With --network_id it targets a single
// network; without it, it sweeps every current balance and every other balance
// that still owns open escrow, which the scheduled task leaves out. With
// --dry-run it only measures and prints the drift without writing anything.
//
// Drift is the signed difference (current counter minus the true reserved
// value). Positive drift is over-reservation: it starves the available balance
// and is what produces "Insufficient balance". Negative drift is
// under-reservation (over-available).
func reconcileNetEscrow(opts docopt.Opts) {
	ctx := context.Background()

	dryRun, _ := opts.Bool("--dry-run")
	apply := !dryRun

	verb := "reconciled"
	if dryRun {
		verb = "measured drift (dry run, not applied)"
	}

	if networkIdStr, _ := opts.String("--network_id"); networkIdStr != "" {
		networkId, err := server.ParseId(networkIdStr)
		if err != nil {
			panic(err)
		}
		drift, balanceCount := model.ReconcileNetEscrowForNetwork(ctx, networkId, apply)
		fmt.Printf("%s: network %s, %d active balance(s), drift %s\n", verb, networkId, balanceCount, signedByteCount(drift))
		return
	}

	driftByNetworkId, balanceCount := model.ReconcileNetEscrow(ctx, apply)

	// largest absolute drift first
	networkIds := slices.Collect(maps.Keys(driftByNetworkId))
	absDrift := func(networkId server.Id) int64 {
		d := driftByNetworkId[networkId]
		if d < 0 {
			return -d
		}
		return d
	}
	slices.SortFunc(networkIds, func(a server.Id, b server.Id) int {
		if absDrift(a) == absDrift(b) {
			return a.Cmp(b)
		} else if absDrift(b) < absDrift(a) {
			return -1
		}
		return 1
	})

	overReserved := int64(0)
	underReserved := int64(0)
	for _, networkId := range networkIds {
		drift := driftByNetworkId[networkId]
		if 0 < drift {
			overReserved += drift
		} else {
			underReserved += -drift
		}
		fmt.Printf("  %s  %s\n", networkId, signedByteCount(drift))
	}
	fmt.Printf(
		"%s: %d active balance(s), %d network(s) drifted\n  over-reserved (starves balance): %s\n  under-reserved (over-available): %s\n",
		verb,
		balanceCount,
		len(driftByNetworkId),
		model.ByteCountHumanReadable(overReserved),
		model.ByteCountHumanReadable(underReserved),
	)
}

// signedByteCount formats a signed drift with an explicit + or - sign.
func signedByteCount(byteCount int64) string {
	if byteCount < 0 {
		return "-" + model.ByteCountHumanReadable(-byteCount)
	}
	return "+" + model.ByteCountHumanReadable(byteCount)
}

func populateMissingCircleAccountWallets() {

	ctx := context.Background()

	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)

	controller.PopulateAccountWallets(&controller.PopulateAccountWalletsArgs{}, clientSession)
}

func taskLs(opts docopt.Opts) {

	ctx := context.Background()
	taskIds := task.ListPendingTasks(ctx)
	tasks := task.GetTasks(ctx, taskIds...)

	orderedTaskIds := slices.Collect(maps.Keys(tasks))
	slices.SortFunc(orderedTaskIds, func(a server.Id, b server.Id) int {
		taskA := tasks[a]
		taskB := tasks[b]
		if taskA.RunAt == taskB.RunAt {
			return a.Cmp(b)
		} else if taskA.RunAt.Before(taskB.RunAt) {
			return -1
		} else {
			return 1
		}
	})

	fmt.Printf("%d pending tasks:\n", len(tasks))
	now := server.NowUtc()
	for _, taskId := range orderedTaskIds {
		pending := tasks[taskId]
		remaining := (pending.RunAt.Sub(now) / time.Second) * time.Second
		runAtStr := fmt.Sprintf("%s", remaining)
		if pending.RescheduleError != "" {
			fmt.Printf("[%8s]  %s %s: rescheduled err = %s (%s)\n", runAtStr, taskId, pending.FunctionName, pending.RescheduleError, task.ArgumentsForLog(pending.ArgsJson))
		} else {
			fmt.Printf("[%8s]  %s %s\n", runAtStr, taskId, pending.FunctionName)
		}
	}

}

func taskRm(opts docopt.Opts) {
	ctx := context.Background()
	taskIdStr, _ := opts.String("<task_id>")
	taskId := server.RequireParseId(taskIdStr)

	task.RemovePendingTask(ctx, taskId)
}

// taskRelease clears the claim lease on a pending task so it is claimable
// again per its run_at — the recovery for a task stranded by a killed
// worker, whose claim otherwise blocks it (and its RunOnce chain) until
// claim + max time passes. Releasing a task that is actually STILL RUNNING
// re-opens the duplicate-execution window the lease exists to prevent, so
// verify the claiming worker is really gone first.
func taskRelease(opts docopt.Opts) {
	ctx := context.Background()
	taskIdStr, _ := opts.String("<task_id>")
	taskId := server.RequireParseId(taskIdStr)

	if task.ReleaseTask(ctx, taskId) {
		fmt.Printf("released %s\n", taskId)
	} else {
		fmt.Printf("no pending task %s\n", taskId)
	}
}

// taskKick pulls the next run of the pending tasks matching a run-once key
// to now. Accepts the key as scheduled (e.g. "update_client_scores"); the
// exact stored json-encoded form also matches. A claimed task still waits
// out its release_time (use `task release`).
func taskKick(opts docopt.Opts) {
	ctx := context.Background()
	runOnceKey, _ := opts.String("<run_once_key>")

	kickedCount := task.KickTasks(ctx, runOnceKey)
	fmt.Printf("kicked %d task(s) for key %s\n", kickedCount, runOnceKey)
}

func authLogin(opts docopt.Opts) {

	authCode, _ := opts.String("<auth_code>")

	ctx := context.Background()

	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)

	authCodeLogin := &model.AuthCodeLoginArgs{
		AuthCode: authCode,
	}

	authCodeLoginResult, err := model.AuthCodeLogin(authCodeLogin, clientSession)
	if err != nil {
		panic(err)
	}

	fmt.Printf("RESULT: %+v\n", authCodeLoginResult)

}

// func fixClientConnections(opts docopt.Opts) {
// 	ctx := context.Background()

// 	minTime := time.Now().Add(-30 * time.Second)

// 	controller.SetMissingConnectionLocations(ctx, minTime)
// }

/**
 * delete me after migration
 */
func migrateUserAuth(opts docopt.Opts) {
	ctx := context.Background()
	model.MigrateNetworkUserChildAuths(ctx)

	fmt.Println("User auth migration completed successfully.")
}

// Refreshes the country reliability multipliers now, as their weekly task does
// (model.RefreshCountryReliabilityMultipliers), and prints each change.
func reliabilitySetMultipliers(opts docopt.Opts) {
	ctx := context.Background()

	countryReliabilityMultipliers1 := model.GetAllClientLocationReliabilityMultipliers(ctx)

	refreshed, err := model.RefreshCountryReliabilityMultipliers(ctx, server.NowUtc(), model.DefaultCountryReliabilityMultiplierSettings())
	if err != nil {
		panic(err)
	}
	if !refreshed {
		fmt.Println("No usable reliability block in the window; the multipliers are unchanged.")
		return
	}

	countryReliabilityMultipliers2 := model.GetAllClientLocationReliabilityMultipliers(ctx)

	countryCodes := map[string]server.Id{}
	for _, m := range countryReliabilityMultipliers1 {
		countryCodes[m.CountryCode] = m.CountryLocationId
	}
	for _, m := range countryReliabilityMultipliers2 {
		countryCodes[m.CountryCode] = m.CountryLocationId
	}

	orderedCountryCodes := slices.Collect(maps.Keys(countryCodes))
	slices.Sort(orderedCountryCodes)
	for _, countryCode := range orderedCountryCodes {
		countryLocationId := countryCodes[countryCode]
		m1 := countryReliabilityMultipliers1[countryLocationId]
		m2 := countryReliabilityMultipliers2[countryLocationId]
		if m1 == nil {
			fmt.Printf("%s unset -> %.1f\n", countryCode, m2.ReliabilityMultiplier)
		} else if m2 == nil {
			fmt.Printf("%s %.1f -> unset\n", countryCode, m1.ReliabilityMultiplier)
		} else {
			fmt.Printf("%s %.1f -> %.1f\n", countryCode, m1.ReliabilityMultiplier, m2.ReliabilityMultiplier)
		}
	}
}

func productUpdatesSync(opts docopt.Opts) {
	ctx := context.Background()

	controller.SyncInitialProductUpdates(ctx)
}

func searchQuery(opts docopt.Opts) {

	query, _ := opts.String("<query>")

	ctx := context.Background()

	startTime := time.Now()
	rs := model.SearchLocations(ctx, query, 2)
	endTime := time.Now()

	fmt.Printf("Search took %.2fms (%d)\n", float64(endTime.Sub(startTime)/time.Microsecond)/1000.0, len(rs))

	for i, r := range rs {
		fmt.Printf("[%d] %s\n", i, r.Value)
	}
}

func proxyParseId(opts docopt.Opts) {
	signedProxyId, _ := opts.String("<signed_proxy_id>")

	proxyId, err := model.ParseSignedProxyId(signedProxyId)

	if err != nil {
		panic(err)
	}

	fmt.Printf("%s\n", proxyId)
}

func proxyKeygen(opts docopt.Opts) {
	privateKey, publicKey, err := proxy.WgGenKeyPair()
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s %s\n", privateKey, publicKey)
}

// Prints a new OpenVPN trust as the vault's two files: openvpn.yml, which the
// proxy hosts and the api read, and openvpn_issuer.yml, the CA key, which only
// the api needs (server proxy/OPENVPN.md).
func proxyOpenVpnKeygen(opts docopt.Opts) {
	now := time.Now()
	caCert, caKey, err := proxy.GenerateOpenVpnCa("URnetwork OpenVPN CA", now.Add(-time.Hour), now.Add(model.OpenVpnCaValidity))
	if err != nil {
		panic(err)
	}
	serverCert, serverKey, err := proxy.IssueOpenVpnServerCertificate(caCert, caKey, now.Add(-time.Hour), now.Add(model.OpenVpnServerCertificateValidity))
	if err != nil {
		panic(err)
	}
	tlsCryptV2Key, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		panic(err)
	}
	openVpnYml, issuerYml, err := model.OpenVpnVaultFiles(caCert, caKey, serverCert, serverKey, tlsCryptV2Key.Pem())
	if err != nil {
		panic(err)
	}
	fmt.Printf("# openvpn.yml\n%s---\n# openvpn_issuer.yml\n%s", openVpnYml, issuerYml)
}

func proxyResetClientIpv4(opts docopt.Opts) {
	ctx := context.Background()
	model.ResetProxyClientIpv4(ctx)
}

func proxyInspect(opts docopt.Opts) {
	ctx := context.Background()

	proxyIdStr, _ := opts.String("<proxy_id>")
	proxyId := server.RequireParseId(proxyIdStr)

	proxyDeviceConfig := model.GetProxyDeviceConfig(ctx, proxyId)
	if proxyDeviceConfig == nil {
		fmt.Printf("Proxy does not exist.")
		return
	}

	fmt.Printf("%v\n", proxyDeviceConfig.InitialDeviceState.Location)
	fmt.Printf("%v\n", proxyDeviceConfig.InitialDeviceState.PerformanceProfile)
	fmt.Printf("%v\n", proxyDeviceConfig.InitialDeviceState.DnsResolverSettings)
}

// The inspection's index lines: the index the accepted URL runs give now,
// what counts as evidence (any accepted run within the evidence age; the
// legacy min_scored_loads setting decides nothing), and the native URL-run
// minimums Quality and Speed read the ratio from (egress_native_min_runs.go),
// with whether the provider meets them.
func providerInspectIndexLines(inspection *model.ProviderEgressInspection) string {
	evidence := "no evidence"
	if inspection.CurrentIndex.Evidence {
		evidence = fmt.Sprintf("quality %t", inspection.CurrentIndex.Quality)
	}
	return fmt.Sprintf(
		"  index from the latest run now %d (%s; evidence is any accepted URL run within %s)\n"+
			"  native url-run minimums: quality %d or more runs spanning %s or more, met %t; speed %d or more runs, met %t\n",
		inspection.CurrentIndex.Index,
		evidence,
		min(inspection.Settings.EvidenceMaxAge, model.ProviderEgressHealthMaxAge),
		model.ProviderQualityMinMeasuredUrlRuns,
		model.ProviderQualityMinMeasuredUrlSpan,
		inspection.QualityUrlRunsMet,
		model.ProviderSpeedMinMeasuredUrlRuns,
		inspection.SpeedUrlRunsMet,
	)
}

// Prints one provider as the egress rules of connect/GEOMAP.md §10.3 decide
// it: the index, quality verdict and evidence time the rollup stored, the
// index its latest health run gives now (what the next rollup will store), the
// evidence behind the exclusions, and the reason, if any, it is out of a
// bucket.
func providerInspect(opts docopt.Opts) {
	ctx := context.Background()

	clientIdStr, _ := opts.String("--client_id")
	clientId := server.RequireParseId(clientIdStr)

	inspection := model.InspectProviderEgress(ctx, clientId)
	if inspection == nil {
		fmt.Printf("Provider %s has no location reliability row.\n", clientId)
		return
	}
	now := server.NowUtc()

	optionalInt := func(value *int) string {
		if value == nil {
			return "none (the rollup has not written it; ranked on the net-type score)"
		}
		return strconv.Itoa(*value)
	}
	optionalBool := func(value *bool) string {
		if value == nil {
			return "none (no evidence)"
		}
		return strconv.FormatBool(*value)
	}
	optionalTime := func(value *time.Time) string {
		if value == nil {
			return "none"
		}
		return fmt.Sprintf("%s (%s ago)", value.UTC().Format(time.RFC3339), now.Sub(*value).Round(time.Minute))
	}
	optionalString := func(value string) string {
		if value == "" {
			return "none"
		}
		return value
	}

	fmt.Printf("provider %s\n", inspection.ClientId)
	fmt.Printf("  connected %t, valid %t, published country %s\n", inspection.Connected, inspection.Valid, optionalString(inspection.PublishedCountryCode))
	fmt.Printf("  net-type score %d, speed %d\n", inspection.MaxNetTypeScore, inspection.MaxNetTypeScoreSpeed)
	fmt.Printf("  egress index %s\n", optionalInt(inspection.EgressIndex))
	fmt.Printf("  egress quality %s\n", optionalBool(inspection.EgressQuality))
	fmt.Printf("  egress evidence time %s\n", optionalTime(inspection.EgressEvidenceTime))
	if run := inspection.HealthRun; run != nil {
		classTallies := []string{}
		for class, tally := range run.ClassResults {
			classTallies = append(classTallies, fmt.Sprintf("%s=%d/%d", class, tally.OK, tally.Total))
		}
		slices.Sort(classTallies)
		fmt.Printf("  latest health run %s, ok %d/%d [%s], tls failure %t\n", optionalTime(&run.MeasuredAt), run.OKCount, run.Total, strings.Join(classTallies, " "), run.TLSAuthenticationFailure)
	} else {
		fmt.Printf("  latest health run none\n")
	}
	fmt.Print(providerInspectIndexLines(inspection))
	fmt.Printf("  url successes %d, errors %d in the evidence window (general catalog, which the online rule reads: %d, %d); no general success in %d or more runs %t\n", inspection.UrlSuccessCount, inspection.UrlErrorCount, inspection.OnlineUrlSuccessCount, inspection.OnlineUrlErrorCount, model.ProviderOnlineMinMeasuredUrlRuns, inspection.NoUrlSuccess)
	// the decision follows the rule as the score export published it; this
	// host's provider.yml is shown beside it
	countryGuard := "no trusted published guard, so the rule applies nowhere"
	if inspection.OnlineSuccessBaselineKnown {
		countryGuard = fmt.Sprintf(
			"the score export applied the rule %t with country floor %v and margin %v (guard computed %s, published %s); %d of %d measured online providers in %s have a success",
			inspection.OnlineSuccessBaselineEnabled,
			inspection.OnlineSuccessBaselineFloor,
			inspection.OnlineSuccessBaselineMargin,
			optionalTime(&inspection.OnlineSuccessBaselineTime),
			optionalTime(&inspection.OnlineSuccessBaselinePublishTime),
			inspection.OnlineSuccessCountrySucceeded,
			inspection.OnlineSuccessCountryMeasured,
			optionalString(inspection.PublishedCountryCode),
		)
		// the verdict is decided without the outlier networks
		if 0 < inspection.OnlineSuccessCountryOutlierNetworks {
			countryGuard += fmt.Sprintf(
				", %d of them in %d outlier networks the guard left out, which have %d with a success",
				inspection.OnlineSuccessCountryOutlierMeasured,
				inspection.OnlineSuccessCountryOutlierNetworks,
				inspection.OnlineSuccessCountryOutlierSucceeded,
			)
		}
	}
	fmt.Printf("  online url-success rule: %s; country exempt %t (this host's provider.yml: rule %t, country floor %v, margin %v)\n", countryGuard, inspection.OnlineSuccessCountryExempt, inspection.Settings.OnlineRequiresUrlSuccess, inspection.Settings.OnlineSuccessCountryFloor, inspection.Settings.OnlineSuccessCountryFloorMargin)
	// the online url ratio as the same guard published it, this host's
	// provider.yml beside it
	urlRatio := "no trusted published guard, so the ratio applies nowhere"
	if inspection.OnlineSuccessBaselineKnown {
		urlRatio = "off in the score export's guard"
		if 0 < inspection.OnlineUrlSuccessBaselineRatio {
			urlRatio = fmt.Sprintf("the score export applied %v, country exemption %t", inspection.OnlineUrlSuccessBaselineRatio, inspection.OnlineUrlRatioBaselineCountryExemption)
		}
	}
	fmt.Printf("  online url ratio: %s; with a success but below it %t (this host's provider.yml: ratio %v, country exemption %t)\n", urlRatio, inspection.BelowOnlineUrlRatio, inspection.Settings.OnlineUrlSuccessRatio, inspection.Settings.OnlineUrlRatioCountryExemption)
	// the evidence the probe recorded of the provider's end of its session,
	// and what it says of the provider now
	modernEvidence := "none"
	if evidence := inspection.ModernEvidence; evidence != nil {
		modernEvidence = fmt.Sprintf(
			"post-quantum %t (key exchange %s), resizable windows %t (largest %d bytes), measured %s, first measured %s, %d runs",
			evidence.PostQuantum,
			optionalString(evidence.KeyExchange),
			evidence.WindowResizable,
			evidence.MaxReceiveWindowByteCount,
			optionalTime(&evidence.MeasuredAt),
			optionalTime(&evidence.FirstMeasuredAt),
			evidence.RunCount,
		)
	}
	// lookups answer only modern providers, whatever the buckets below say
	fmt.Printf("  modern provider evidence %s; outcome %s (evidence is stale at %s; every lookup requires modern); this host's provider.yml: egress_index.rank_modern_first: %t\n", modernEvidence, optionalString(inspection.ModernOutcome), model.ProviderModernEvidenceMaxAge, inspection.Settings.RankModernFirst)
	fmt.Printf("  fresh probe country %s\n", optionalString(inspection.ObservedCountryCode))
	fmt.Printf("  blackholed %t, tls authentication failure %t\n", inspection.Blackholed, inspection.TlsAuthenticationFailed)
	fmt.Printf("  country gate %t\n", inspection.Settings.CountryGate)
	// the ARIN canary's published choice (arindbctl/ARINDB.md); risk is
	// always the latest database's
	fmt.Printf("  arin quality follows serving epoch %d (0 is the provider's latest database)\n", inspection.ArinServingEpoch)
	fmt.Printf("  quality %t, speed %t, online %t (the score cache also requires the reliability floors and the speed-mode score maximum, so a provider no client has measured is not online), counted %t, hard excluded %t\n", inspection.Quality, inspection.Speed, inspection.Online, inspection.Counted, inspection.HardExcluded)
	fmt.Printf("  exclusion reason %s\n", optionalString(inspection.Reason))
}

func refreshTransferBalances(opts docopt.Opts) {
	ctx := context.Background()
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)

	// Goes on with, or repairs, what the scheduled runs give; a second run of the
	// command adds nothing. An extra gift is `balance grant`.
	//
	// The day's free grant: go on with a day that stopped, or read a complete
	// day again and grant what is missing.
	if day := controller.RefreshFreeTransferBalancesIfIdle(clientSession); day != nil {
		fmt.Printf(
			"free grant of %s: %d networks scanned, %d granted, %d repaired\n",
			day.StartTime.Format(time.DateOnly),
			day.ScannedCount,
			day.GrantedCount,
			day.RepairedCount,
		)
	} else {
		fmt.Printf("free grant: nothing done. The daily run is due, running or waiting for a retry and goes on by itself, or pro.yml has no amount\n")
	}
	// the Pro cycles that are due, each once
	controller.RefreshProCycleTransferBalances(
		&controller.RefreshProCycleTransferBalancesArgs{},
		clientSession,
	)
	// the referral grant, only when it ran out and no run is scheduled
	if controller.RefreshReferralTransferBalancesIfLapsed(clientSession) {
		fmt.Printf("referral grant: granted a new period\n")
	} else {
		fmt.Printf("referral grant: nothing done. The period is granted, a run is scheduled, or pro.yml has no amount\n")
	}
}

func modelMigrateProvideMode(opts docopt.Opts) {
	ctx := context.Background()
	model.MigrateProvideMode(ctx, 50000)
	fmt.Println("Provide mode migration completed successfully.")
}

func modelMigrateProxyDeviceConfig(opts docopt.Opts) {
	ctx := context.Background()
	model.MigrateProxyDeviceConfig(ctx, 50000)
	fmt.Println("Proxy device config migration completed successfully.")
}

// Converts client_reliability to daily block-range partitions, retaining only
// the retention window (model.ClientReliabilityRetention; see
// xops/db/client_reliability_partition_plan.md). Safe to
// rerun: resumes an interrupted copy, no-ops once converted. After validating,
// rerun with --finalize to drop the old table and reclaim its disk.
//
// --parallel=<n> runs the bulk copy with n concurrent workers on the
// maintenance pool; keep n <= the maintenance pool max_connections
// (db_maintenance.yml). Defaults to 1 (serial).
//
// --oneshot finishes the copy with a single sequential-scan INSERT that needs
// no index on the source — the path to use after dropping client_reliability's
// primary key to reclaim disk. Run with the drain offline.
func modelMigrateClientReliabilityPartition(opts docopt.Opts) {
	ctx := context.Background()
	logf := func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if finalize, _ := opts.Bool("--finalize"); finalize {
		if err := model.FinalizeClientReliabilityPartitionMigration(ctx, logf); err != nil {
			panic(err)
		}
		return
	}
	dryRun, _ := opts.Bool("--dry-run")
	oneshot, _ := opts.Bool("--oneshot")
	parallelism := 1
	if p, err := opts.Int("--parallel"); err == nil && 0 < p {
		parallelism = p
	}
	if err := model.MigrateClientReliabilityToPartitions(ctx, parallelism, oneshot, dryRun, logf); err != nil {
		panic(err)
	}
}

// Partitions the contract tables by contract id, daily (CONTRACT-PARTITION.md):
// prepare (with --cutover-day), then --finalize before that day; --rollback
// and --abort undo. Each step can be rehearsed with --dry-run.
func modelMigrateContractPartition(opts docopt.Opts) {
	options, err := contractPartitionMigrateOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.MigrateContractsToPartitions(context.Background(), options); err != nil {
		panic(err)
	}
}

// Partitions provider_work_session_event by observed_at week
// (PARTITION-MAINTENANCE-PLAN.md C4; server.MigrateProviderWorkSessionEventsToPartitions):
// prepare (with --cutover-week), then --finalize before that week; --rollback
// and --abort undo; --drop-legacy drops the legacy partition early once the
// drop guard admits it. Each step can be rehearsed with --dry-run.
func modelMigrateProviderWorkSessionPartition(opts docopt.Opts) {
	options, err := providerWorkSessionPartitionMigrateOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.MigrateProviderWorkSessionEventsToPartitions(context.Background(), options); err != nil {
		panic(err)
	}
}

func providerWorkSessionPartitionMigrateOptions(opts docopt.Opts) (options server.ProviderWorkSessionPartitionMigrateOptions, err error) {
	if cutoverWeek, _ := opts.String("--cutover-week"); cutoverWeek != "" {
		options.CutoverWeek, err = time.Parse(time.DateOnly, cutoverWeek)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Finalize, _ = opts.Bool("--finalize")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	options.DropLegacy, _ = opts.Bool("--drop-legacy")
	return
}

// Partitions finished_task daily by run end time (PARTITION-MAINTENANCE-PLAN.md
// C3): prepare (with --cutover-day), then --finalize at least 2 hours before
// that day; --rollback and --abort undo. Each step can be rehearsed with
// --dry-run, and an interrupted step can be run again.
func modelMigrateFinishedTaskPartition(opts docopt.Opts) {
	options, err := finishedTaskPartitionMigrateOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.MigrateFinishedTasksToPartitions(context.Background(), options); err != nil {
		panic(err)
	}
}

func finishedTaskPartitionMigrateOptions(opts docopt.Opts) (options server.FinishedTaskPartitionMigrateOptions, err error) {
	if cutoverDay, _ := opts.String("--cutover-day"); cutoverDay != "" {
		options.CutoverDay, err = time.Parse(time.DateOnly, cutoverDay)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Finalize, _ = opts.Bool("--finalize")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	options.Settings = server.DefaultFinishedTaskPartitionSettings()
	if maxCopyRows, _ := opts.String("--max-copy-rows"); maxCopyRows != "" {
		options.Settings.RollbackMaxCopyRows, err = strconv.ParseInt(maxCopyRows, 10, 64)
		if err != nil {
			return
		}
		if options.Settings.RollbackMaxCopyRows < 0 {
			err = fmt.Errorf("--max-copy-rows must not be negative: %d", options.Settings.RollbackMaxCopyRows)
			return
		}
	}
	return
}

// Partitions audit_device_event daily by event time, kept 7 days
// (PARTITION-CANDIDATES.md §7; server.MigrateAuditDeviceEventsToPartitions):
// prepare (with --cutover-day), then --finalize at least 2 hours before that
// day; --rollback and --abort undo. Each step can be rehearsed with --dry-run,
// and an interrupted step can be run again.
func modelMigrateAuditDeviceEventPartition(opts docopt.Opts) {
	options, err := auditDeviceEventPartitionMigrateOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.MigrateAuditDeviceEventsToPartitions(context.Background(), options); err != nil {
		panic(err)
	}
}

func auditDeviceEventPartitionMigrateOptions(opts docopt.Opts) (options server.AuditDeviceEventPartitionMigrateOptions, err error) {
	if cutoverDay, _ := opts.String("--cutover-day"); cutoverDay != "" {
		options.CutoverDay, err = time.Parse(time.DateOnly, cutoverDay)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Finalize, _ = opts.Bool("--finalize")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	options.Settings = server.DefaultAuditDeviceEventPartitionSettings()
	if maxCopyRows, _ := opts.String("--max-copy-rows"); maxCopyRows != "" {
		options.Settings.RollbackMaxCopyRows, err = strconv.ParseInt(maxCopyRows, 10, 64)
		if err != nil {
			return
		}
		if options.Settings.RollbackMaxCopyRows < 0 {
			err = fmt.Errorf("--max-copy-rows must not be negative: %d", options.Settings.RollbackMaxCopyRows)
			return
		}
	}
	return
}

// Partitions transfer_debit_journal daily by contract day
// (PARTITION-CANDIDATES.md §6.3; server.MigrateTransferDebitJournalToPartitions):
// prepare (with --cutover-day), then --finalize at least 2 hours before that
// day; --rollback and --abort undo. Each step can be rehearsed with --dry-run,
// and an interrupted step can be run again.
func modelMigrateDebitJournalPartition(opts docopt.Opts) {
	options, err := debitJournalPartitionMigrateOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.MigrateTransferDebitJournalToPartitions(context.Background(), options); err != nil {
		panic(err)
	}
}

func debitJournalPartitionMigrateOptions(opts docopt.Opts) (options server.TransferDebitJournalPartitionMigrateOptions, err error) {
	if cutoverDay, _ := opts.String("--cutover-day"); cutoverDay != "" {
		options.CutoverDay, err = time.Parse(time.DateOnly, cutoverDay)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Finalize, _ = opts.Bool("--finalize")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	return
}

// Copies a queue table's live rows into a fresh twin and swaps the names
// (PARTITION-CANDIDATES.md §4.4; server.SwapTable): the swap, --rollback into
// the kept old table, --abort of what an interrupted run left, and
// --drop-old once the rollback window has passed. Each step can be rehearsed
// with --dry-run.
func modelMigrateTableSwap(opts docopt.Opts) {
	options, err := tableSwapOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.SwapTable(context.Background(), options); err != nil {
		panic(err)
	}
}

func tableSwapOptions(opts docopt.Opts) (options server.TableSwapOptions, err error) {
	options.Table, _ = opts.String("--table")
	if options.Table == "" {
		err = fmt.Errorf("--table is required")
		return
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Rollback, _ = opts.Bool("--rollback")
	options.DropOld, _ = opts.Bool("--drop-old")
	options.Abort, _ = opts.Bool("--abort")
	steps := 0
	for _, step := range []bool{options.Rollback, options.DropOld, options.Abort} {
		if step {
			steps += 1
		}
	}
	if 1 < steps {
		err = fmt.Errorf("choose one of --rollback, --drop-old and --abort")
	}
	return
}

// Partitions the close evidence by report_id (PARTITION-MAINTENANCE-PLAN.md
// C5; server.MigrateCloseEvidenceToPartitions): prepare (with
// --cutover-week), then --finalize before that week; --rollback and --abort
// undo. Each step can be rehearsed with --dry-run, and each resumes when run
// again.
func modelMigrateCloseEvidencePartition(opts docopt.Opts) {
	options, err := closeEvidencePartitionMigrateOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := server.MigrateCloseEvidenceToPartitions(context.Background(), options); err != nil {
		panic(err)
	}
}

func closeEvidencePartitionMigrateOptions(opts docopt.Opts) (options server.CloseEvidencePartitionMigrateOptions, err error) {
	if cutoverWeek, _ := opts.String("--cutover-week"); cutoverWeek != "" {
		options.CutoverWeek, err = time.Parse(time.DateOnly, cutoverWeek)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Finalize, _ = opts.Bool("--finalize")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	return
}

// Partitions provider_egress_health_history by day
// (PARTITION-MAINTENANCE-PLAN.md C2): prepare, then --swap, --verify and
// --drop-old; --rollback and --abort undo. Each step can be rehearsed with
// --dry-run, and each is resumable.
func modelMigrateProviderEgressHealthPartition(opts docopt.Opts) {
	options, err := providerEgressHealthPartitionOptions(opts)
	if err != nil {
		panic(err)
	}
	options.Logf = func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	if err := model.MigrateProviderEgressHealthHistoryToPartitions(context.Background(), server.NowUtc(), options); err != nil {
		panic(err)
	}
}

func providerEgressHealthPartitionOptions(opts docopt.Opts) (options model.ProviderEgressHealthHistoryCutoverOptions, err error) {
	if copyDays, _ := opts.String("--copy-days"); copyDays != "" {
		options.CopyDays, err = strconv.Atoi(copyDays)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Swap, _ = opts.Bool("--swap")
	options.Verify, _ = opts.Bool("--verify")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	options.DropOld, _ = opts.Bool("--drop-old")
	return
}

func contractPartitionMigrateOptions(opts docopt.Opts) (options server.ContractPartitionMigrateOptions, err error) {
	if cutoverDay, _ := opts.String("--cutover-day"); cutoverDay != "" {
		options.CutoverDay, err = time.Parse(time.DateOnly, cutoverDay)
		if err != nil {
			return
		}
	}
	options.DryRun, _ = opts.Bool("--dry-run")
	options.Finalize, _ = opts.Bool("--finalize")
	options.Rollback, _ = opts.Bool("--rollback")
	options.Abort, _ = opts.Bool("--abort")
	return
}

// Upgrades the partitioned client_reliability secondary index to the desired
// shape (INCLUDE payload so the reliability score scans are index-only)
// without a blocking whole-table build: parent shell via CREATE INDEX ... ON
// ONLY, per-partition CREATE INDEX CONCURRENTLY + ATTACH PARTITION, then drop
// of the old-shape index. Prints create/attach/skip per partition.
func modelUpgradeClientReliabilityIndex(opts docopt.Opts) {
	ctx := context.Background()
	logf := func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}
	parallel := 6
	if n, err := opts.Int("--parallel"); err == nil && 0 < n {
		parallel = n
	}
	logf("safe to interrupt and re-run at any point: completed steps are skipped and the upgrade resumes")
	logf("building partition indexes %d at a time", parallel)
	upgraded, err := model.UpgradeClientReliabilitySecondaryIndex(ctx, parallel, logf)
	if err != nil {
		panic(err)
	}
	if upgraded {
		logf("upgrade complete")
	} else {
		logf("no work needed")
	}
	if drift, detail := model.ClientReliabilitySecondaryIndexDrift(ctx); drift {
		logf("WARNING: drift still detected: %s", detail)
	} else {
		logf("final state: %s", detail)
	}
}

// st — manual ops fallback for the subtensor epoch pipeline (sn/PLAN.md §6,
// D-3/D-11). These call the exact controller flows the st_work tasks run,
// so a manual action is recorded/idempotent the same way.

func stStatus(opts docopt.Opts) {
	ctx := context.Background()
	deploymentKey, ok := controller.StDeploymentKey()
	if !ok {
		panic("st deployment is not configured")
	}

	state, err := controller.StGetEpochState(ctx)
	if err != nil {
		panic(err)
	}
	closeBlock := state.EpochStartBlock + state.TEpochBlocks
	fmt.Printf("epoch (rolled):    %d\n", state.Epoch)
	fmt.Printf("epoch (pending):   %d\n", state.PendingEpoch)
	fmt.Printf("head block:        %d (%s)\n", state.HeadBlock, state.HeadBlockTime.Format(time.RFC3339))
	fmt.Printf("epoch start:       block %d\n", state.EpochStartBlock)
	fmt.Printf("intended close:    block %d\n", closeBlock)
	fmt.Printf("windows:           commit +%d, trails +%d, finalize +%d blocks\n",
		state.CommitWindowBlocks, state.TrailsWindowBlocks, state.FinalizeOffsetBlocks)

	// default detail epoch: the last closed epoch (the one in its
	// commit/finalize pipeline), else the current epoch
	epoch := state.Epoch
	if epochStr, err := opts.String("--epoch"); err == nil && epochStr != "" {
		parsed, err := strconv.ParseUint(epochStr, 10, 64)
		if err != nil {
			panic(fmt.Errorf("bad --epoch %q: %s", epochStr, err))
		}
		epoch = parsed
	} else if 0 < state.Epoch {
		epoch = state.Epoch - 1
	}

	pool, err := controller.StGetPoolState(ctx, epoch)
	if err != nil {
		panic(err)
	}
	fmt.Printf("epoch %d on chain:\n", epoch)
	if pool.CommittedRoot == ([32]byte{}) {
		fmt.Printf("  payout root:     (not committed)\n")
	} else {
		fmt.Printf("  payout root:     0x%x\n", pool.CommittedRoot)
	}
	fmt.Printf("  finalized:       %t\n", pool.Finalized)
	// v0.4 (D25): no on-chain DT ledger — deposits are summed from the mirrored
	// Deposited event log
	depositNoId, err := controller.StNoId()
	if err != nil {
		panic(err)
	}
	fmt.Printf("  deposits:        %s rao (Deposited events)\n", model.SumStDepositedRao(ctx, deploymentKey, epoch, depositNoId))
	fmt.Printf("  pool total:      %s rao\n", pool.PoolTotalRao)
	fmt.Printf("  claimed:         %s rao\n", pool.ClaimedRao)

	// what StDeposit sizes for the open epoch: the previous epoch's signed
	// artifact totals at the conviction-snapshot tier, or the zero-price mode
	if sizing, err := controller.StGetDepositSizing(ctx, state.PendingEpoch); err != nil {
		fmt.Printf("epoch %d deposit sizing: unavailable (%s)\n", state.PendingEpoch, err)
	} else {
		fmt.Printf("epoch %d deposit sizing:\n", state.PendingEpoch)
		if sizing.ZeroPrice {
			fmt.Printf("  price:           zero (no demand deposit is required; nothing is sent)\n")
		} else if sizing.Epoch == 0 {
			fmt.Printf("  price:           epoch 0 has no prior usage artifact; nothing is sent\n")
		} else {
			fmt.Printf("  tier:            conviction >= %d rao: %d rao/GiB, %d rao/user, over %d\n", sizing.Tier.MinConvictionRao, sizing.Tier.RateNumeratorRaoPerGiB, sizing.Tier.RateNumeratorRaoPerUser, sizing.Tier.RateDenominator)
		}
		fmt.Printf("  source usage:    epoch %d artifact: %d bytes, %d users\n", sizing.SourceEpoch, sizing.UsageBytes, sizing.Users)
		if sizing.Note != "" {
			fmt.Printf("  note:            %s\n", sizing.Note)
		}
		fmt.Printf("  conviction:      %s rao (before epoch %d)\n", sizing.ConvictionRao, sizing.Epoch)
		fmt.Printf("  required:        %s rao\n", sizing.RequiredRao)
	}

	if stEpoch := model.GetStEpoch(ctx, deploymentKey, epoch); stEpoch != nil {
		fmt.Printf("epoch %d mirror:\n", epoch)
		fmt.Printf("  status:          %s\n", stEpoch.Status)
		fmt.Printf("  start block:     %d\n", stEpoch.StartBlock)
		fmt.Printf("  commit deadline: block %d\n", stEpoch.CommitDeadlineBlock)
		fmt.Printf("  finalize block:  %d\n", stEpoch.FinalizeBlock)
		leaves := model.GetStPayoutLeaves(ctx, deploymentKey, epoch, func() uint64 {
			noId, err := controller.StNoId()
			if err != nil {
				panic(err)
			}
			return noId
		}())
		fmt.Printf("  payout leaves:   %d\n", len(leaves))
	} else {
		fmt.Printf("epoch %d mirror:   (no st_epoch row)\n", epoch)
	}

	publishes := model.GetStPublishes(ctx, deploymentKey, epoch)
	fmt.Printf("epoch %d publishes: %d\n", epoch, len(publishes))
	for _, publish := range publishes {
		txHash := ""
		if publish.TxHash != nil {
			txHash = *publish.TxHash
		}
		errorMessage := ""
		if publish.Error != nil {
			errorMessage = *publish.Error
		}
		fmt.Printf("  %s %-12s %-9s %s %s\n",
			publish.CreateTime.Format(time.RFC3339), publish.Kind, publish.Status, txHash, errorMessage)
	}
}

func stDeposit(opts docopt.Opts) {
	ctx := context.Background()

	var overrideRao *big.Int
	if alphaRaoStr, err := opts.String("--alpha_rao"); err == nil && alphaRaoStr != "" {
		parsed, ok := new(big.Int).SetString(alphaRaoStr, 10)
		if !ok || parsed.Sign() <= 0 {
			panic(fmt.Errorf("bad --alpha_rao %q (expected a positive rao amount)", alphaRaoStr))
		}
		overrideRao = parsed
	}

	// deposit() credits the contract's current epoch
	state, err := controller.StGetEpochState(ctx)
	if err != nil {
		panic(err)
	}
	epoch := state.PendingEpoch

	// A size named by hand spends no USDC unless --convert says it may.
	deposit := controller.StDepositForEpoch
	if convert, _ := opts.Bool("--convert"); convert {
		deposit = controller.StDepositForEpochConverting
	}
	outcome, err := deposit(ctx, epoch, overrideRao)
	if err != nil {
		panic(err)
	}
	fmt.Printf("deposit epoch %d: %s\n", epoch, outcome)
}

// stDemandStatus prints the demand deposit wallets and what is under way, the price
// in force for this epoch, its signer, the next scheduled entry and the last usage
// statement. It signs and fetches nothing.
func stDemandStatus() {
	status, err := controller.StDemandStatus(context.Background())
	if err != nil {
		panic(err)
	}
	encoded, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(encoded))
}

func stCommit(opts docopt.Opts) {
	ctx := context.Background()
	deploymentKey, ok := controller.StDeploymentKey()
	if !ok {
		panic("st deployment is not configured")
	}

	epochStr, _ := opts.String("--epoch")
	epoch, err := strconv.ParseUint(epochStr, 10, 64)
	if err != nil {
		panic(fmt.Errorf("bad --epoch %q: %s", epochStr, err))
	}

	// recompute the leaves if the epoch was never closed by the pipeline
	noId, err := controller.StNoId()
	if err != nil {
		panic(err)
	}
	if leaves := model.GetStPayoutLeaves(ctx, deploymentKey, epoch, noId); len(leaves) == 0 {
		fmt.Printf("no stored leaves for epoch %d; computing\n", epoch)
		root, leafCount, err := controller.StComputeEpochPayout(ctx, epoch)
		if err != nil {
			panic(err)
		}
		model.SetStEpochStatus(ctx, deploymentKey, epoch, model.StEpochStatusClosed)
		fmt.Printf("computed %d leaves, root 0x%x\n", leafCount, root)
	}

	outcome, err := controller.StCommitEpochRoot(ctx, epoch)
	if err != nil {
		panic(err)
	}
	fmt.Printf("commit epoch %d: %s\n", epoch, outcome)
}

func stFinalize(opts docopt.Opts) {
	ctx := context.Background()

	epochStr, _ := opts.String("--epoch")
	epoch, err := strconv.ParseUint(epochStr, 10, 64)
	if err != nil {
		panic(fmt.Errorf("bad --epoch %q: %s", epochStr, err))
	}

	outcome, err := controller.StFinalizeEpochPoke(ctx, epoch)
	if err != nil {
		panic(err)
	}
	fmt.Printf("finalize epoch %d: %s\n", epoch, outcome)
}

// ----- re-engagement (mmm/reengagement/PLAN.md) -----

func printJson(v any) {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s\n", out)
}

// reengagementStatus prints a network's re-engagement row, mail state, sends
// and the facts a step decision would see now.
func reengagementStatus(opts docopt.Opts) {
	networkIdStr, _ := opts.String("--network_id")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}
	printJson(controller.ReengagementNetworkStatus(context.Background(), networkId))
}

// reengagementPreview renders the decision a step would make now; nothing is sent.
func reengagementPreview(opts docopt.Opts) {
	networkIdStr, _ := opts.String("--network_id")
	step, _ := opts.String("--step")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}
	preview, err := controller.ReengagementNetworkPreview(context.Background(), networkId, step)
	if err != nil {
		panic(err)
	}
	printJson(preview)
}

// reengagementScan runs the day's scan now. --dry-run counts the candidates
// per stream and opens nothing (a scan also opens nothing while the program is
// disabled).
func reengagementScan(opts docopt.Opts) {
	dryRun, _ := opts.Bool("--dry-run")
	ctx := context.Background()
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	result, err := controller.ReengagementScan(&controller.ReengagementScanArgs{DryRun: dryRun}, clientSession)
	if err != nil {
		panic(err)
	}
	printJson(result)
}

// reengagementRollup recomputes reengagement_results_daily for the cohort
// days [--from, --to] (default: the configured window ending yesterday),
// exactly as the nightly task does. The first backfill after deploy:
//
//	bringyourctl reengagement rollup --from=<the first send's day> --to=<yesterday>
func reengagementRollup(opts docopt.Opts) {
	parse := func(flag string) time.Time {
		value, _ := opts.String(flag)
		if value == "" {
			return time.Time{}
		}
		t, err := time.Parse("2006-01-02", value)
		if err != nil {
			panic(fmt.Errorf("%s must be YYYY-MM-DD: %w", flag, err))
		}
		return t.UTC()
	}
	result, err := controller.RunReengagementResultsRollup(context.Background(), parse("--from"), parse("--to"))
	if err != nil {
		panic(err)
	}
	printJson(result)
}

// reengagementSendTest sends ONE template to an explicit address with sample
// data (behind reengagement.enabled).
func reengagementSendTest(opts docopt.Opts) {
	email, _ := opts.String("--email")
	template, _ := opts.String("--template")
	variant, _ := opts.String("--variant")
	locale, _ := opts.String("--locale")
	messageId, err := controller.ReengagementSendTest(context.Background(), email, template, variant, locale)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reengagement send-test: %s\n", err)
		os.Exit(1)
	}
	fmt.Printf("sent %s/%s/%s: message %s\n", template, variant, locale, messageId)
}

// reengagementMirrorSuppressions queues the Brevo mirror of every marketing
// suppression and of every network whose sign-up country gets no marketing
// (the product-updates sync of each one's admin): run after a release that
// changes the mirror, and after a country joins the mail policy's
// no_marketing_countries. Safe to repeat.
func reengagementMirrorSuppressions(opts docopt.Opts) {
	suppressed, noMarketingCountry := controller.MirrorNetworkMarketingSuppressions(context.Background())
	fmt.Printf("queued the product-updates sync for %d suppressed networks and %d networks of no-marketing countries\n", suppressed, noMarketingCountry)
}

// ----- onboarding campaign (mmm/onboarding/PLAN.md) -----

// onboardingStatus prints a network's campaign row, offer, sends, events and
// the facts a step decision would see now.
func onboardingStatus(opts docopt.Opts) {
	ctx := context.Background()
	networkIdStr, _ := opts.String("--network_id")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}
	status := controller.OnboardingCampaignStatus(ctx, networkId)
	if status.Row == nil {
		fmt.Printf("network %s is not in the onboarding campaign\n", networkId)
	}
	out, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s\n", out)
}

// onboardingPreview renders the decision a step would make now and, when it
// would send, the template id and params. Nothing is sent.
func onboardingPreview(opts docopt.Opts) {
	ctx := context.Background()
	networkIdStr, _ := opts.String("--network_id")
	step, _ := opts.String("--step")
	networkId, err := server.ParseId(networkIdStr)
	if err != nil {
		panic(err)
	}
	preview, err := controller.OnboardingCampaignPreview(ctx, networkId, step)
	if err != nil {
		panic(err)
	}
	out, err := json.MarshalIndent(preview, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s\n", out)
}

// onboardingSendTest sends one template to an explicit address with sample
// data (the only send path outside the scheduler; behind onboarding.enabled).
// onboardingRollup recomputes onboarding_results_daily for the cohort days
// [--from, --to] (default: the configured window ending yesterday), exactly as
// the nightly task does. The first backfill after deploy:
//
//	bringyourctl onboarding rollup --from=2026-09-01 --to=2026-09-30
func onboardingRollup(opts docopt.Opts) {
	ctx := context.Background()
	parse := func(flag string) time.Time {
		value, _ := opts.String(flag)
		if value == "" {
			return time.Time{}
		}
		t, err := time.Parse("2006-01-02", value)
		if err != nil {
			panic(fmt.Errorf("%s must be YYYY-MM-DD: %w", flag, err))
		}
		return t.UTC()
	}
	result, err := controller.RunOnboardingResultsRollup(ctx, parse("--from"), parse("--to"))
	if err != nil {
		panic(err)
	}
	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s\n", out)
}

// onboardingExperiments prints the registry with the live variant states, or
// with --resume / --pause changes one variant's state first.
func onboardingExperiments(opts docopt.Opts) {
	ctx := context.Background()
	experiment, _ := opts.String("--experiment")
	variant, _ := opts.String("--variant")
	if resume, _ := opts.Bool("--resume"); resume {
		if err := controller.ResumeExperimentVariant(ctx, experiment, variant); err != nil {
			panic(err)
		}
		fmt.Printf("Resumed %s/%s\n", experiment, variant)
	} else if pause, _ := opts.Bool("--pause"); pause {
		reason, _ := opts.String("--reason")
		if err := controller.PauseExperimentVariant(ctx, experiment, variant, reason); err != nil {
			panic(err)
		}
		fmt.Printf("Paused %s/%s\n", experiment, variant)
	}
	out, err := json.MarshalIndent(controller.OnboardingExperimentsState(ctx), "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s\n", out)
}

func onboardingSendTest(opts docopt.Opts) {
	ctx := context.Background()
	email, _ := opts.String("--email")
	template, _ := opts.String("--template")
	variant, _ := opts.String("--variant")
	locale, _ := opts.String("--locale")
	messageId, err := controller.OnboardingCampaignSendTest(ctx, email, template, variant, locale)
	if err != nil {
		panic(err)
	}
	fmt.Printf("Sent %s/%s/%s to %s (message id %s)\n", template, variant, locale, email, messageId)
}

// onboardingWebhookEnsure registers the Brevo transactional webhook with the
// credential POST /updates/brevo accepts, or fixes the registered one in place.
// --credential=url (the default) puts the first brevo.webhook_bearers user,
// with an empty password, in the webhook url (Brevo's username and password
// authentication); --credential=header sends the same Basic value as a custom
// Authorization header instead. An `auth` bearer the webhook already has is
// left in place: when its token is a brevo.webhook_bearers user the api
// accepts it too. It prints what it did, the credential masked.
// A disabled campaign is a refusal, not a fault: the gate exists so nothing
// touches the live Brevo account until onboarding.enabled is set, so say what
// to flip and exit non-zero without a stack trace.
func onboardingWebhookEnsure(opts docopt.Opts) {
	if !model.Onboarding().Enabled {
		fmt.Fprintln(os.Stderr, "onboarding campaign is disabled: set onboarding.enabled: true in config/main/onboarding.yml (and deploy the config) before registering the Brevo webhook")
		os.Exit(1)
	}
	credential, _ := opts.String("--credential")
	ctx := context.Background()
	outcome, err := controller.EnsureOnboardingBrevoWebhook(ctx, credential)
	if err != nil {
		fmt.Fprintf(os.Stderr, "onboarding webhook-ensure: %s\n", err)
		os.Exit(1)
	}
	fmt.Printf("%s\n", outcome)
}
