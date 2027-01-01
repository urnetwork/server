// A zero-carry provider is offered to clients and carries nothing for them.
//
// Old provider builds (2026.4 and before, on Main in November 2026) stay
// connected and pass every gate the pool applies, so clients are handed them
// and open contracts with them, and no byte gets through any of those
// contracts. Such a provider never reports on them at all. Each contract
// settles on its client's final report alone: the client reports zero
// acknowledged bytes, and with no report from the provider the server settles
// the contract and writes the provider's side as a zero final
// (contractSenderZeroFinalUnreported, owner 2026-10-28, subscription_model.go).
// Of the 14,132 contracts counted for the 52 verdicts a dry run made on Main
// on 2026-11-08, 14,121 settled that way; the other 11 were two finals that
// carried 6 to 31 bytes in all. Where the client's close evidence exists it
// mostly shows unacknowledged bytes: the client sent, and nothing was
// acknowledged.
//
// In a country where the URL probe fails for most providers, the URL-success
// rule's country guard keeps such providers in every bucket and in the counts
// (egress_online_success.go), so a country can list a dozen providers that
// carry nothing, and hosted proxies and clients there never get traffic
// through. The verdict here is measured: what the provider's contracts
// carried, not its build.
//
// An honest provider's empty contracts settle the same way, on the client's
// zero final: a client that opens a contract and sends nothing, a prefetched
// successor contract, a queued one that expires before use. So the settlement
// is no evidence by itself. What tells a zombie apart is that none of its
// contracts carried anything, across enough contracts and client networks,
// while it also fails every URL probe.
//
// A provider is zero-carry when, in one evaluation by the taskworker's judge
// (JudgeProviderZeroCarry):
//
//   - its contracts created and closed in the last day
//     (ProviderZeroCarryWindow), and since its device last reported a new app
//     version, newest first and at most ProviderZeroCarryContractReadLimit of
//     them, hold at least ProviderZeroCarryMinContracts counted contracts
//     from at least ProviderZeroCarryMinNetworks distinct client networks,
//     each network at least ProviderZeroCarryMinNetworkAge old;
//   - the counted contracts, from networks of any age, carried at most
//     ProviderZeroCarryMaxCarriedByteCount bytes in all;
//   - when the read stopped at its limit, no counted contract closed earlier
//     in the window carried ProviderZeroCarryMaxCarriedByteCount or more, nor
//     any byte for a network under two weeks old
//     (providerZeroCarryOlderCarriedSql), and the search for one reached the
//     window's start: within ProviderZeroCarryOlderSearchLimit contracts in
//     the confirming read, or for a provider busier than that within
//     WholeDaySearchLimit in a whole-day check of its own
//     (readProviderZeroCarryWholeDay). A busy provider is judged on its whole
//     day, not on its newest contracts alone, and one too busy for even the
//     whole-day check makes no verdict; and
//   - the URL probe measured it at least ProviderOnlineMinMeasuredUrlRuns
//     times in the URL-success rule's own evidence, the general catalog's
//     scored outcomes (providerOnlineUrlEvidenceSql, ProviderEgressHealthMaxAge),
//     without one success.
//
// A counted contract is resolved with an ordinary settlement: an outcome, a
// usage snapshot with a byte count, and not an expiry's unconfirmed snapshot
// (usage_unverified, excluded_reason) or a retained legacy exclusion, which
// are no evidence. It has the provider as its destination (a companion
// contract carries the provider's own return traffic), comes from another
// network than the provider's, and from no egress prober network: the prober
// opens a fresh network for every pass (prober_shard_run), and its outcome is
// the URL evidence already. And its client did not report an idle session:
// a contract that carried nothing and whose client's final close report
// shows nothing sent, neither acknowledged nor unacknowledged bytes
// (contract_close_report_evidence), is not counted, so clients that open
// contracts and send nothing never make a provider a zombie. A contract that
// carried bytes counts whatever its client reported. A client that closes
// with a legacy, unidentified report leaves no such evidence, and its idle
// contracts still count.
//
// Only networks two weeks old are evidence that a provider carries nothing
// (ProviderZeroCarryMinNetworkAge, the owner's floor for network evidence,
// which the TLS judge's place rule and the country sites' graduation share):
// a counted contract from a younger network, or from a network with no row,
// counts toward neither minimum. A farm can create networks whenever it
// likes, but not ones that have existed for two weeks, so throwaway networks
// cannot open the empty contracts that would frame a provider. Evidence that
// a provider carries is taken from any network: a counted contract that
// carried bytes counts in the byte sum whatever its network's age, and in the
// search past the read limit one of a network under two weeks old clears with
// any byte, where an older network's clears at the byte floor, so the age
// floor only ever withholds a verdict.
//
// The whole-day check (owner 2026-12-10) changes no part of what makes a
// verdict. Busy old builds on Main closed 12,700 to 16,000 contracts a day,
// past the 3,000 the confirming read reaches, so every check of them ended
// too busy to confirm and none was ever excluded. A provider whose
// confirming read met the rule but whose search reached its bound is read
// again alone, in one statement under the statement timeout: the same
// confirming read, with its search reaching the window's start. The verdict
// stands on that statement's own evidence, under the same contract and
// network minimums and the same network age floor, so a busy provider is
// excluded only on empty contracts from as many distinct client networks two
// weeks old as any other provider; a day of contracts from fewer networks
// excludes no one, however many contracts it holds. A counted contract
// anywhere in the day that carried 1 KiB or more keeps the provider, and so
// does any byte for a network under two weeks old, so a flood of empty
// contracts cannot frame a provider that carried that day, and a day past
// the bound, or a statement past its timeout, makes no verdict.
//
// Why these numbers (Main, 2026-11-08, read only):
//
//   - Of 1,000 providers with a URL success in the window, none met the
//     contract rule at 20 contracts from 3 networks; the least any of the 90
//     with that many contracts carried was 46 KB. Four did at 10 contracts,
//     so 20 keeps a margin over an honest provider that clients used lightly.
//   - Three networks is the quorum the client verdicts and the TLS judge's
//     place rule use: one or two networks cannot tell a broken client from a
//     broken provider. The zombies of small countries (np, ge, bw) have only
//     three to eight client networks, so a larger quorum would keep them.
//   - The floor is noise: a few zombies' contracts settle at 3 or 30 bytes.
//     It is 45 times below the least an honest provider carried. Since
//     2026-12-10 the rest of the day past the read limit is held to the same
//     floor, contract by contract (owner: "Same 1 KiB floor"), where any byte
//     used to clear: an older network's contract under 1 KiB is noise there
//     as in the sum, so a few noise contracts no longer keep a zombie whose
//     day outgrows the read limit.
//   - The URL condition is what a client cannot forge outside the countries
//     the guard exempts: empty contracts from sybil networks never make a
//     provider that passes the server's own probe zero-carry. In an exempt
//     country honest providers fail the probe too, and the verdict rests on
//     contract evidence alone, which the network age floor keeps to networks
//     a farm cannot make on demand.
//
// The verdict is a hard exclusion (egress_index.go): out of every bucket,
// FindProviders2 answer and count, force_minimum and an explicit client id
// included, so a hosted proxy, an app and a rediscovery round alike stop
// being handed the provider, and the location counts and provider-locations
// stop listing it. It leaves the URL-success rule's country guard alone:
// the guard still counts the provider as measured without a success, so no
// country's exemption, and with it no other provider's place, changes
// because of a verdict.
//
// An excluded provider gets no contracts, so contracts cannot show it carries
// again. The verdict clears instead (clearProviderZeroCarryVerdicts) when:
//
//   - a URL probe succeeds that the verdict's own evidence did not see: one
//     measured after the verdict, or measured within the eight hours before
//     it but submitted after its page was read. The probe keeps measuring
//     the provider, as the URL rule's own exclusions are measured;
//   - its device reports another app version: an upgraded provider returns on
//     the judge's next run, and only contracts created and closed since the
//     new version count toward a new verdict;
//   - it reaches its expiry (ProviderZeroCarryVerdictLifetime): the provider
//     returns, and a new verdict needs fresh contracts.
//
// The judge reads the connected providers a page at a time in client id
// order, carrying its place in its task's arguments, and reads contracts only
// for the providers the URL condition leaves, a few percent of the fleet, by
// an index range on (destination_id, close_time) bounded by the window and
// the read limit. Only the few that meet the rule on that read are read
// again, with each counted contract's close evidence and, past the limit,
// the rest of their day up to a bound, before a verdict; the few busier than
// that bound, a handful on Main, are read once more alone, the whole day, at
// most WholeDayCheckLimit a run. transfer_contract is large, so nothing here
// scans it.
package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// The evidence window: the contracts a provider closed in the last day.
const ProviderZeroCarryWindow = 24 * time.Hour

// The most contracts one evaluation reads of a provider, newest first. The
// busiest zombie on Main closed about 1,400 a day; most providers the URL
// condition leaves closed none but the prober's, about 120. The bound keeps
// one provider's read short whatever it holds.
const ProviderZeroCarryContractReadLimit = 1000

// The most contracts the confirming read examines past its read limit, the
// contracts closed earlier in the day than the oldest one read, when it
// searches them for one that carried. A search that reaches the bound without
// finding one makes no verdict on that read: a contract that carried may lie
// past it, and a provider is not judged on part of its day
// (ProviderZeroCarryEvidence.OlderCapped). Its whole day is read instead in a
// check of its own (readProviderZeroCarryWholeDay).
//
// On Main on 2026-11-08, 14 of the 55 providers the evidence read found
// zero-carry held more than the read limit in their windows. Their searches
// examined 148 to 484 contracts, and their batch read 19,276 in 0.51 s. The
// bound is over four times the largest search, so it confirms a zombie with
// up to 3,000 contracts in its day. A confirming statement at the bound
// examines 15,000 contracts (ProviderZeroCarryConfirmationBatchSize), and
// two thirds of them lie past the newest ones the evidence read just read,
// so they may be cold. Without the bound a search reads the rest of any day:
// of the 6,237 candidates the busiest closed 15,520 contracts.
const ProviderZeroCarryOlderSearchLimit = 2000

// The candidates one confirming statement reads. Each may examine its read
// limit and the search's bound, 3,000 contracts, so five keep a statement at
// the bound to 15,000, a quarter of what the evidence read's twenty would.
// On Main on 2026-11-08 (16:27Z) the confirming read ran at about 0.23 ms a
// contract, idle checks included: about 3.4 s for five at the bound, and
// about 14 s, past the statement timeout, for twenty.
const ProviderZeroCarryConfirmationBatchSize = 5

// The fewest counted contracts that can show a provider carries nothing.
const ProviderZeroCarryMinContracts = 20

// The fewest distinct client networks the counted contracts come from.
const ProviderZeroCarryMinNetworks = 3

// The youngest a client network may be, at the judgement, for its contracts
// to count toward ProviderZeroCarryMinContracts and
// ProviderZeroCarryMinNetworks: the owner's two weeks, the floor the TLS
// judge's place rule and the country sites' graduation give network evidence
// (providerEgressTlsPlaceMinNetworkAge), so the three cannot drift apart. A
// network with no row has no age and counts for nothing.
const ProviderZeroCarryMinNetworkAge = providerEgressTlsPlaceMinNetworkAge

// The most bytes the counted contracts may carry in all; past the read limit,
// the least one counted contract of a network two weeks old must carry to
// keep its provider (providerZeroCarryOlderCarriedSql).
const ProviderZeroCarryMaxCarriedByteCount ByteCount = 1024

// How long a verdict holds unless it clears sooner.
const ProviderZeroCarryVerdictLifetime = 72 * time.Hour

// The judge's bounds, replaceable in tests.
type ProviderZeroCarrySettings struct {
	// connected providers one run reads, in client id order
	PageSize int
	// candidates one evidence statement reads
	EvidenceBatchSize int
	// candidates one confirming statement reads
	ConfirmationBatchSize int
	// the most contracts read per candidate
	ContractReadLimit int
	// the most contracts the confirming read examines past its read limit
	OlderSearchLimit int
	// the most verdicts one run reads to clear
	VerdictReadLimit int
	// The bound on each of the judge's page and contract statements, past
	// which the database cancels the statement. On Main a page of 5,000
	// providers takes about 0.15 s and twenty candidates' contracts 0.03 to
	// 0.2 s, and on 2026-12-10 one read-only statement read the whole days of
	// the five candidates the confirming read capped, 12,000 to 15,000
	// contracts each, with its other reads in about 9 s; a plan that stopped
	// using its index is cancelled here rather than scan transfer_contract. A
	// whole-day check past it makes no verdict; any other statement past it
	// ends the run. Non-positive sets none, leaving the role's default.
	StatementTimeout time.Duration
	// The most contracts a whole-day check examines past its read limit
	// (readProviderZeroCarryWholeDay): a check that reaches it without a
	// carrying contract makes no verdict, as the confirming read's search
	// does at OlderSearchLimit. Busy old builds on Main closed 12,700 to
	// 16,000 contracts a day in December 2026, and the busiest of 6,237
	// candidates on 2026-11-08 15,520, so the default is about twice the
	// busiest day seen; at the confirming read's 0.23 ms a contract a check at
	// the bound stays inside StatementTimeout. Non-positive makes no
	// whole-day check: every capped candidate is deferred.
	WholeDaySearchLimit int
	// The most whole-day checks one run makes, in client id order; the rest
	// are deferred to the provider's next turn in the pass. On Main the
	// confirming read capped 48 checks in the day before 2026-12-10, a few
	// per pass, and ten checks at StatementTimeout take at most 100 s of a
	// run's five minutes. Non-positive defers every one.
	WholeDayCheckLimit int
	// The rows the evidence reads see as transfer_contract, "" for the table
	// itself: the week proof takes the users out of them (st_week_proof_judge.go).
	contractsSql string
}

func DefaultProviderZeroCarrySettings() *ProviderZeroCarrySettings {
	return &ProviderZeroCarrySettings{
		PageSize:              5000,
		EvidenceBatchSize:     20,
		ConfirmationBatchSize: ProviderZeroCarryConfirmationBatchSize,
		ContractReadLimit:     ProviderZeroCarryContractReadLimit,
		OlderSearchLimit:      ProviderZeroCarryOlderSearchLimit,
		VerdictReadLimit:      10000,
		StatementTimeout:      10 * time.Second,
		WholeDaySearchLimit:   30000,
		WholeDayCheckLimit:    10,
	}
}

// What one evaluation read of a provider's contracts.
type ProviderZeroCarryEvidence struct {
	// contracts read, counted or not
	RowCount int
	// counted contracts from networks at least ProviderZeroCarryMinNetworkAge
	// old and the distinct networks they come from, and what every counted
	// contract carried in all, from a network of any age
	ContractCount    int
	NetworkCount     int
	CarriedByteCount ByteCount
	// the close time of the oldest contract read, nil when none was
	OldestCloseTime *time.Time
	// the confirming read only (providerZeroCarryConfirmationSql): the
	// contracts that carried nothing and whose clients' close evidence shows
	// them idle, which the counts above leave out; whether a counted contract
	// closed before the oldest one read, in the window, keeps the provider
	// (providerZeroCarryOlderCarriedSql: 1 KiB or more, or any byte for a
	// young network); whether that search reached its bound without finding
	// one, which makes no verdict either; and the contracts that search
	// examined
	IdleCount          int
	OlderCarried       bool
	OlderCapped        bool
	OlderExaminedCount int
}

// Whether the evidence shows the provider carries nothing. The URL condition
// is the candidate read's (providerZeroCarryPageSql).
func (self ProviderZeroCarryEvidence) ZeroCarry() bool {
	return self.countedZeroCarry() && !self.OlderCarried && !self.OlderCapped
}

// How a whole-day check (readProviderZeroCarryWholeDay) ended, for the
// metrics and the log: a verdict, or why none.
const (
	ProviderZeroCarryWholeDayVerdict = "verdict"
	// a counted contract closed earlier in the day carried 1 KiB or more, or
	// any byte for a network under two weeks old
	ProviderZeroCarryWholeDayOlderCarried = "older_carried"
	// with the sessions their clients reported idle left out, or contracts
	// that closed since the confirming read, the counted contracts fell below
	// the rule
	ProviderZeroCarryWholeDayIdle = "idle"
	// the search examined WholeDaySearchLimit contracts without finding one
	// that carried: the day is too large to read whole
	ProviderZeroCarryWholeDayCapped = "capped"
	// the statement ran past StatementTimeout
	ProviderZeroCarryWholeDayTimeout = "timeout"
	// the run had made WholeDayCheckLimit checks; the provider waits for its
	// next turn in the pass
	ProviderZeroCarryWholeDayDeferred = "deferred"
)

// Every outcome, in label order.
var ProviderZeroCarryWholeDayOutcomes = []string{
	ProviderZeroCarryWholeDayVerdict,
	ProviderZeroCarryWholeDayOlderCarried,
	ProviderZeroCarryWholeDayIdle,
	ProviderZeroCarryWholeDayCapped,
	ProviderZeroCarryWholeDayTimeout,
	ProviderZeroCarryWholeDayDeferred,
}

// The outcome of a whole-day check that read evidence, or whose statement
// ran past its timeout (timedOut), in the confirming read's order: a carrying
// contract first, then the rule, then the bound. A verdict exactly when the
// evidence is zero-carry, under the same rule as any other verdict.
func providerZeroCarryWholeDayOutcome(evidence ProviderZeroCarryEvidence, timedOut bool) string {
	switch {
	case timedOut:
		return ProviderZeroCarryWholeDayTimeout
	case evidence.OlderCarried:
		return ProviderZeroCarryWholeDayOlderCarried
	case !evidence.countedZeroCarry():
		return ProviderZeroCarryWholeDayIdle
	case evidence.OlderCapped:
		return ProviderZeroCarryWholeDayCapped
	default:
		return ProviderZeroCarryWholeDayVerdict
	}
}

// Whether the counted contracts read show the provider carries nothing,
// whatever the search past the read limit found.
func (self ProviderZeroCarryEvidence) countedZeroCarry() bool {
	return ProviderZeroCarryMinContracts <= self.ContractCount &&
		ProviderZeroCarryMinNetworks <= self.NetworkCount &&
		0 <= self.CarriedByteCount &&
		self.CarriedByteCount <= ProviderZeroCarryMaxCarriedByteCount
}

// The first creation and close time an evaluation counts: the window's start,
// or the time the device last reported a new app version when that is later,
// so a new build is judged only on contracts it accepted and closed itself.
func providerZeroCarryEvidenceFrom(now time.Time, clientVersionTime *time.Time) time.Time {
	from := now.Add(-ProviderZeroCarryWindow).UTC()
	if clientVersionTime != nil && from.Before(clientVersionTime.UTC()) {
		from = clientVersionTime.UTC()
	}
	return from
}

// One stored verdict.
type ProviderZeroCarryVerdict struct {
	ClientId   server.Id
	CreateTime time.Time
	ExpireTime time.Time
	// the app version the device reported when the verdict was made, nil for
	// none
	ClientVersion *string
	// the evidence: the counted contracts of networks old enough to be
	// evidence, the networks they come from, and what every counted contract
	// carried
	ContractCount    int
	NetworkCount     int
	CarriedByteCount ByteCount
}

// Why a verdict cleared, for the metrics and the log.
const (
	ProviderZeroCarryClearExpired    = "expired"
	ProviderZeroCarryClearUrlSuccess = "url_success"
	ProviderZeroCarryClearUpgrade    = "upgrade"
	// the client is gone or no longer active; nothing offers it either way
	ProviderZeroCarryClearGone = "gone"
)

// Every reason, in label order.
var ProviderZeroCarryClearReasons = []string{
	ProviderZeroCarryClearExpired,
	ProviderZeroCarryClearUrlSuccess,
	ProviderZeroCarryClearUpgrade,
	ProviderZeroCarryClearGone,
}

// A stored verdict with what the clearing rules read about its provider now.
type providerZeroCarryVerdictState struct {
	verdict ProviderZeroCarryVerdict
	// the client exists and is active
	active bool
	// the app version its device reports now, nil for none
	clientVersion *string
	// a URL probe succeeded that the verdict's evidence did not see
	// (providerZeroCarryUrlSuccessClearedSql)
	urlSuccess bool
}

func providerZeroCarryVersionText(version *string) string {
	if version == nil {
		return ""
	}
	return strings.TrimSpace(*version)
}

// Why the verdict clears now, "" while it holds. Expiry first, so a verdict
// past its time clears as expired whatever else changed; then a client that
// is gone or inactive, whose device's version reads as none, so its clear is
// not taken for an upgrade.
func (self providerZeroCarryVerdictState) clearReason(now time.Time) string {
	switch {
	case !now.Before(self.verdict.ExpireTime):
		return ProviderZeroCarryClearExpired
	case !self.active:
		return ProviderZeroCarryClearGone
	case self.urlSuccess:
		return ProviderZeroCarryClearUrlSuccess
	case providerZeroCarryVersionText(self.verdict.ClientVersion) != providerZeroCarryVersionText(self.clientVersion):
		return ProviderZeroCarryClearUpgrade
	default:
		return ""
	}
}

// The measured URL run predicate over the history rows aliased alias: a row
// of the URL-success rule's own evidence (providerOnlineUrlEvidenceSql), the
// one predicate the rule reads, so the judge's URL condition follows the rule
// whatever narrows it. A security recheck has no measured outcome and never
// counts. Read per provider through provider_egress_health_history_client_time.
func providerZeroCarryUrlRunSql(alias string) string {
	return providerOnlineUrlEvidenceSql(alias)
}

// The same for a successful run.
func providerZeroCarryUrlSuccessSql(alias string) string {
	return providerZeroCarryUrlRunSql(alias) + fmt.Sprintf(` AND %s.ok_count = 1`, alias)
}

// A successful run, over the history rows aliased alias, that the verdict
// aliased verdictAlias did not see: measured within the URL window before
// the verdict or after it. The page read that led to the verdict found no
// success in the window before the verdict, so one there now was submitted
// since (a probe submits a run after measuring it) and is new evidence, as is
// any later one.
func providerZeroCarryUrlSuccessClearedSql(alias string, verdictAlias string) string {
	return providerZeroCarryUrlSuccessSql(alias) + fmt.Sprintf(`
					AND %s.measured_at > %s.create_time - interval '%d seconds'`,
		alias, verdictAlias, int(ProviderEgressHealthMaxAge/time.Second))
}

// One page of connected providers after $1 in client id order, at most $2,
// each with its device's version and whether it is a candidate: an active,
// top-level client with a Public provide key ($4) that the URL probe measured
// at least ProviderOnlineMinMeasuredUrlRuns times in ($5, $3] without one
// success, and whether it holds a verdict not yet expired at $3. The page
// is a range of the (valid, connected, client_id) index; every other read is
// a key lookup per row, and the URL reads, ranges of one provider's eight
// hours of history, stop at the first success and the second run.
func providerZeroCarryPageSql() string {
	return fmt.Sprintf(`
		WITH page AS MATERIALIZED (
			SELECT provider_location.client_id
			FROM network_client_location_reliability AS provider_location
			WHERE provider_location.valid AND provider_location.connected AND provider_location.client_id > $1
			ORDER BY provider_location.client_id
			LIMIT $2
		)
		SELECT
			page.client_id,
			provider.client_version,
			provider.client_version_time,
			COALESCE(provider.candidate, false),
			EXISTS (
				SELECT 1 FROM provider_zero_carry AS verdict
				WHERE verdict.client_id = page.client_id AND verdict.expire_time > $3
			)
		FROM page
		LEFT JOIN LATERAL (
			SELECT
				device.client_version,
				device.client_version_time,
				(
					client.active AND client.source_client_id IS NULL
					AND EXISTS (
						SELECT 1 FROM provide_key
						WHERE provide_key.client_id = page.client_id AND provide_key.provide_mode = $4
					)
					AND NOT EXISTS (
						SELECT 1 FROM provider_egress_health_history AS success
						WHERE success.client_id = page.client_id AND %[1]s
						AND success.measured_at > $5 AND success.measured_at <= $3
					)
					AND %[3]d <= (
						SELECT count(*) FROM (
							SELECT 1 FROM provider_egress_health_history AS run
							WHERE run.client_id = page.client_id AND %[2]s
							AND run.measured_at > $5 AND run.measured_at <= $3
							LIMIT %[3]d
						) AS runs
					)
				) AS candidate
			FROM network_client AS client
			LEFT JOIN device ON device.device_id = client.device_id
			WHERE client.client_id = page.client_id
			OFFSET 0
		) AS provider ON true
		ORDER BY page.client_id
	`, providerZeroCarryUrlSuccessSql("success"), providerZeroCarryUrlRunSql("run"), ProviderOnlineMinMeasuredUrlRuns)
}

// One connected provider of a page.
type providerZeroCarryPageRow struct {
	clientId          server.Id
	clientVersion     *string
	clientVersionTime *time.Time
	candidate         bool
	verdict           bool
}

// The counted contract predicate over a transfer_contract row aliased alias.
func providerZeroCarryCountedSql(alias string) string {
	return fmt.Sprintf(`(
		%[1]s.outcome IS NOT NULL
		AND %[1]s.companion_contract_id IS NULL
		AND %[1]s.source_network_id <> %[1]s.destination_network_id
		AND %[1]s.provider_usage IS NOT NULL
		AND %[1]s.provider_usage->'excluded_reason' IS NULL
		AND %[1]s.provider_usage->'legacy_exclusion' IS NULL
		AND NOT %[1]s.usage_unverified
		AND jsonb_typeof(%[1]s.provider_usage->'byte_count') = 'number'
		AND NOT EXISTS (
			SELECT 1 FROM prober_shard_run AS prober
			WHERE prober.network_id = %[1]s.source_network_id
		)
		AND NOT (%[2]s AND %[3]s = %[4]d)
	)`, alias, contractUserNamelessSql(alias), contractUserJudgementStateSql(alias), contractUserProber)
}

// The window's contracts of the candidate row aliased candidate, over the
// transfer_contract rows aliased alias: closed in [candidate.evidence_from,
// $3] and created at or after candidate.evidence_from, with ids at least $4,
// the smallest id a contract closed in the window can have. The destination
// and close time are the range of transfer_contract_destination_id_close_time;
// the creation time and id are filters on the rows it yields.
func providerZeroCarryWindowSql(alias string) string {
	return fmt.Sprintf(`%[1]s.destination_id = candidate.client_id
					AND %[1]s.close_time >= candidate.evidence_from
					AND %[1]s.close_time <= $3
					AND %[1]s.create_time >= candidate.evidence_from
					AND %[1]s.contract_id >= $4`, alias)
}

// The bytes a transfer_contract row aliased alias carried, from its usage
// snapshot, NULL without a numeric byte count.
func providerZeroCarryByteCountSql(alias string) string {
	return fmt.Sprintf(`CASE WHEN jsonb_typeof(%[1]s.provider_usage->'byte_count') = 'number'
						THEN (%[1]s.provider_usage->>'byte_count')::numeric END`, alias)
}

// The contract of the row aliased alias was an idle session by its client's
// own account: a final close report of its source with nothing acknowledged
// and nothing unacknowledged. A client that opened the contract and sent
// nothing, a prefetched successor and a queued contract that expired before
// use all close that way. A legacy close leaves no report, so it never reads
// idle. The confirming read asks only of contracts that carried nothing: a
// client that ever checkpointed would file a final of only what followed
// its last checkpoint. One range of contract_close_original_census
// (contract_id, ...) per contract.
func providerZeroCarryIdleSql(alias string) string {
	return fmt.Sprintf(`EXISTS (
						SELECT 1 FROM contract_close_report_evidence AS close_evidence
						WHERE close_evidence.contract_id = %[1]s.contract_id
						AND close_evidence.party = '%[2]s'
						AND NOT close_evidence.checkpoint
						AND close_evidence.acked_byte_count = 0
						AND close_evidence.unacked_byte_count = 0
					)`, alias, ContractPartySource)
}

// A counted contract of the row aliased alias, past the read limit, that
// keeps its provider: one that carried ProviderZeroCarryMaxCarriedByteCount
// or more, the floor the counted contracts' sum is held to (owner 2026-12-10:
// "Same 1 KiB floor"), or any byte for a network under two weeks old or with
// no row (providerZeroCarryAgedSql), as a carrying contract of any network
// counts in that sum. A contract of an older network that carried less is
// noise, as it is in the sum. The byte count is asked first, so the empty
// contracts of a zombie's day never reach the prober or network lookups.
func providerZeroCarryOlderCarriedSql(alias string) string {
	return providerZeroCarryByteCountSql(alias) + ` > 0
						AND ` + providerZeroCarryCountedSql(alias) + `
						AND (` + providerZeroCarryByteCountSql(alias) + fmt.Sprintf(` >= %d`, ProviderZeroCarryMaxCarriedByteCount) + `
							OR NOT (` + providerZeroCarryAgedSql(alias) + `))`
}

// The contract of the row aliased alias comes from a client network created
// ProviderZeroCarryMinNetworkAge or more before the judgement, $3. A network
// with no row is not. One network_pkey lookup per counted contract. A contract
// that no longer names its network was judged at its close
// (contract_user_judge.go); one that was not is not of an old network.
func providerZeroCarryAgedSql(alias string) string {
	return fmt.Sprintf(`CASE WHEN %[3]s THEN %[4]s = %[5]d ELSE EXISTS (
						SELECT 1 FROM network AS source_network
						WHERE source_network.network_id = %[1]s.source_network_id
						AND source_network.create_time <= $3::timestamp - interval '%[2]d seconds'
					) END`, alias, int(ProviderZeroCarryMinNetworkAge/time.Second), contractUserNamelessSql(alias), contractUserJudgementStateSql(alias), contractUserAged)
}

// The evidence of each candidate in $1 with its first counted time in $2: its
// window's contracts (providerZeroCarryWindowSql), newest first, at most $5,
// and the close time of the oldest one read. The minimums count only the
// counted contracts of aged networks (providerZeroCarryAgedSql); the byte sum
// counts every counted contract. Each candidate is one backward range of
// transfer_contract_destination_id_close_time that stops at the limit; the
// prober check is a unique-index lookup per row, the network age one per
// counted row.
func providerZeroCarryEvidenceSql() string {
	return `
		SELECT
			candidate.client_id,
			evidence.row_count,
			evidence.contract_count,
			evidence.network_count,
			evidence.carried_byte_count,
			evidence.oldest_close_time
		FROM unnest($1::uuid[], $2::timestamp[]) AS candidate(client_id, evidence_from)
		CROSS JOIN LATERAL (
			SELECT
				count(*) AS row_count,
				count(*) FILTER (WHERE recent.counted AND recent.aged) AS contract_count,
				` + contractUserNetworkCountSql("recent", "recent.counted AND recent.aged") + ` AS network_count,
				COALESCE(sum(recent.byte_count) FILTER (WHERE recent.counted), 0)::bigint AS carried_byte_count,
				min(recent.close_time) AS oldest_close_time
			FROM (
				SELECT
					read_contract.*,
					CASE WHEN read_contract.counted THEN ` + providerZeroCarryAgedSql("read_contract") + ` ELSE false END AS aged
				FROM (
					SELECT
						contract.source_network_id,
						contract.usage_answer,
						contract.close_time,
						` + providerZeroCarryByteCountSql("contract") + ` AS byte_count,
						` + providerZeroCarryCountedSql("contract") + ` AS counted
					FROM transfer_contract AS contract
					WHERE ` + providerZeroCarryWindowSql("contract") + `
					ORDER BY contract.close_time DESC
					LIMIT $5
				) AS read_contract
			) AS recent
		) AS evidence
	`
}

// The confirming read of the candidates the evidence read found zero-carry,
// in $1 with their first counted time in $2, over the same window, read and
// limit as providerZeroCarryEvidenceSql. Each counted contract that carried
// nothing is checked against its client's close evidence
// (providerZeroCarryIdleSql), and an idle one is left out of the counts; a
// contract that carried bytes is never idle, whatever its client reported,
// so leaving idle sessions out never removes a byte. The minimums count only
// aged networks' contracts, as in the evidence read. When the read stops at
// the limit, the rest of the window, the contracts closed before the oldest
// one read, newest first and at most $6 of them, is searched for a counted
// contract that keeps the provider (providerZeroCarryOlderCarriedSql): the
// same index range, below the oldest row. A zombie carried nothing past noise
// anywhere, so the search reads the rest of its day, a few hundred rows for
// most; one that reaches $6 without a carrying contract leaves the provider
// unconfirmed on this read, and the whole-day check runs this statement again
// for it alone with $6 its whole-day bound (readProviderZeroCarryWholeDay). A
// tie on the oldest close time is left out of the search, as close times hold
// microseconds.
func providerZeroCarryConfirmationSql() string {
	return `
		SELECT
			candidate.client_id,
			confirmed.row_count,
			confirmed.contract_count,
			confirmed.network_count,
			confirmed.carried_byte_count,
			confirmed.oldest_close_time,
			confirmed.idle_count,
			older.carried,
			older.examined
		FROM unnest($1::uuid[], $2::timestamp[]) AS candidate(client_id, evidence_from)
		CROSS JOIN LATERAL (
			SELECT
				count(*) AS row_count,
				count(*) FILTER (WHERE recent.counted AND recent.aged AND NOT recent.idle) AS contract_count,
				` + contractUserNetworkCountSql("recent", "recent.counted AND recent.aged AND NOT recent.idle") + ` AS network_count,
				COALESCE(sum(recent.byte_count) FILTER (WHERE recent.counted AND NOT recent.idle), 0)::bigint AS carried_byte_count,
				min(recent.close_time) AS oldest_close_time,
				count(*) FILTER (WHERE recent.counted AND recent.idle) AS idle_count
			FROM (
				SELECT
					read_contract.*,
					CASE WHEN read_contract.counted AND read_contract.byte_count = 0
						THEN ` + providerZeroCarryIdleSql("read_contract") + ` ELSE false END AS idle,
					CASE WHEN read_contract.counted THEN ` + providerZeroCarryAgedSql("read_contract") + ` ELSE false END AS aged
				FROM (
					SELECT
						contract.contract_id,
						contract.source_network_id,
						contract.usage_answer,
						contract.close_time,
						` + providerZeroCarryByteCountSql("contract") + ` AS byte_count,
						` + providerZeroCarryCountedSql("contract") + ` AS counted
					FROM transfer_contract AS contract
					WHERE ` + providerZeroCarryWindowSql("contract") + `
					ORDER BY contract.close_time DESC
					LIMIT $5
				) AS read_contract
			) AS recent
		) AS confirmed
		CROSS JOIN LATERAL (
			SELECT
				COALESCE(bool_or(older_contract.carried), false) AS carried,
				count(*) AS examined
			FROM (
				SELECT ` + providerZeroCarryOlderCarriedSql("older") + ` AS carried
				FROM transfer_contract AS older
				WHERE $5 <= confirmed.row_count
				AND ` + providerZeroCarryWindowSql("older") + `
				AND older.close_time < confirmed.oldest_close_time
				ORDER BY older.close_time DESC
				LIMIT $6
			) AS older_contract
		) AS older
	`
}

// The smallest contract id a contract that closed at or after from can have:
// one created at most a contract lifetime before it, less the id's clock
// margin (contract_id_bound.go).
func providerZeroCarryContractIdFloor(from time.Time) server.Id {
	lower, _ := ContractIdCreateTimeRange(from.Add(-DefaultContractExpiration), from)
	return lower
}

// The verdicts in force at now of clientIds, or of every provider when
// clientIds is nil. The filter reads it with its other evidence
// (providerCountFilter.zeroCarry).
func getProviderZeroCarryClientIds(ctx context.Context, clientIds []server.Id, now time.Time) map[server.Id]bool {
	return getProviderZeroCarryClientIdsIn(ctx, providerEvidenceOwnDb, clientIds, now)
}

// The same read on db.
func getProviderZeroCarryClientIdsIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id, now time.Time) map[server.Id]bool {
	zeroCarry := map[server.Id]bool{}
	if clientIds != nil && len(clientIds) == 0 {
		return zeroCarry
	}
	db(ctx, func(conn server.PgCanQuery) {
		read := func(query string, args ...any) {
			rows, err := conn.Query(ctx, query, args...)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId server.Id
					server.Raise(rows.Scan(&clientId))
					zeroCarry[clientId] = true
				}
			})
		}
		if clientIds == nil {
			read(`SELECT client_id FROM provider_zero_carry WHERE expire_time > $1`, now.UTC())
			return
		}
		// one statement however large the cohort, as the TLS findings read
		// does: the table holds a row per verdict, a few hundred on Main
		read(`SELECT client_id FROM provider_zero_carry WHERE client_id = ANY($1) AND expire_time > $2`, clientIds, now.UTC())
	})
	return zeroCarry
}

// The read-through of the hard exclusions (providerHardExclusionsSql): the
// verdicts in force of the candidates in $1, by the database clock.
func providerZeroCarryHardExclusionSql() string {
	return `SELECT client_id FROM provider_zero_carry
			WHERE client_id = ANY($1) AND expire_time > (now() AT TIME ZONE 'UTC')`
}

// What one judge run did.
type ProviderZeroCarryJudgement struct {
	// where the next run starts, the zero id once a pass completed
	Cursor       server.Id
	PassComplete bool
	// connected providers read, the candidates among them, those whose
	// contracts were read, and those read again to confirm a verdict
	PageCount      int
	CandidateCount int
	EvaluatedCount int
	ConfirmedCount int
	// contracts read and examined, by every read, the searches past the read
	// limit and the whole-day checks included
	ContractRowCount int
	// the confirming read: counted contracts that carried nothing and its
	// clients' close evidence showed idle; the candidates it kept from a
	// verdict because a contract closed before the read limit carried past
	// the noise floor (providerZeroCarryOlderCarriedSql);
	// those it kept because with the idle sessions left out they fell below
	// the rule (or contracts that closed between the two reads moved them);
	// and those whose counted contracts met the rule but whose search past
	// the read limit reached OlderSearchLimit without finding a carrying
	// contract, each then checked on its whole day
	IdleContractCount     int
	KeptOlderCarriedCount int
	KeptIdleCount         int
	KeptCappedCount       int
	// how the whole-day checks of those capped candidates ended, by outcome
	// (ProviderZeroCarryWholeDayOutcomes), one each
	WholeDayCounts map[string]int
	// verdicts made, the whole-day checks' included, and cleared by reason
	Created int
	Cleared map[string]int
	// verdicts in force after the run, and those of connected providers by
	// published country ("" for none)
	ActiveCount   int
	CountryCounts map[string]int
}

// One run of the judge at now from cursor: clear the verdicts that no longer
// hold, judge one page of connected providers, and count what is in force.
func JudgeProviderZeroCarry(ctx context.Context, now time.Time, cursor server.Id, settings *ProviderZeroCarrySettings) *ProviderZeroCarryJudgement {
	if settings == nil {
		settings = DefaultProviderZeroCarrySettings()
	}
	now = now.UTC()
	judgement := &ProviderZeroCarryJudgement{
		WholeDayCounts: map[string]int{},
		Cleared:        map[string]int{},
		CountryCounts:  map[string]int{},
	}
	for _, outcome := range ProviderZeroCarryWholeDayOutcomes {
		judgement.WholeDayCounts[outcome] = 0
	}
	for _, reason := range ProviderZeroCarryClearReasons {
		judgement.Cleared[reason] = 0
	}

	for reason, count := range clearProviderZeroCarryVerdicts(ctx, now, settings.VerdictReadLimit) {
		judgement.Cleared[reason] += count
	}

	page := readProviderZeroCarryPage(ctx, now, cursor, settings)
	judgement.PageCount = len(page)
	if len(page) < settings.PageSize {
		judgement.PassComplete = true
	} else {
		judgement.Cursor = page[len(page)-1].clientId
	}
	candidates := []providerZeroCarryPageRow{}
	for _, row := range page {
		if row.candidate {
			judgement.CandidateCount += 1
			if !row.verdict {
				candidates = append(candidates, row)
			}
		}
	}
	judgement.EvaluatedCount = len(candidates)

	// The evidence read decides who can be zero-carry. Its counts include
	// idle sessions and only the newest contracts, both of which can only
	// raise a provider toward the rule, so a provider it does not find
	// zero-carry is not one; one it does is read again to confirm.
	evidence := readProviderZeroCarryEvidence(ctx, now, candidates, settings, false)
	positives := []providerZeroCarryPageRow{}
	for _, candidate := range candidates {
		candidateEvidence, ok := evidence[candidate.clientId]
		if !ok {
			continue
		}
		judgement.ContractRowCount += candidateEvidence.RowCount
		if candidateEvidence.ZeroCarry() {
			positives = append(positives, candidate)
		}
	}
	judgement.ConfirmedCount = len(positives)

	// The confirming read leaves out the idle sessions, and past the read
	// limit searches the rest of the window, up to its bound, for a contract
	// that carried.
	confirmed := readProviderZeroCarryEvidence(ctx, now, positives, settings, true)
	verdicts := []*ProviderZeroCarryVerdict{}
	verdictOf := func(candidate providerZeroCarryPageRow, evidence ProviderZeroCarryEvidence) *ProviderZeroCarryVerdict {
		return &ProviderZeroCarryVerdict{
			ClientId:         candidate.clientId,
			CreateTime:       now,
			ExpireTime:       now.Add(ProviderZeroCarryVerdictLifetime),
			ClientVersion:    candidate.clientVersion,
			ContractCount:    evidence.ContractCount,
			NetworkCount:     evidence.NetworkCount,
			CarriedByteCount: evidence.CarriedByteCount,
		}
	}
	capped := []providerZeroCarryPageRow{}
	for _, candidate := range positives {
		confirmedEvidence, ok := confirmed[candidate.clientId]
		if !ok {
			continue
		}
		judgement.ContractRowCount += confirmedEvidence.RowCount + confirmedEvidence.OlderExaminedCount
		judgement.IdleContractCount += confirmedEvidence.IdleCount
		// a search that reached its bound counts as the reason only when the
		// counted contracts alone would have made a verdict
		switch {
		case confirmedEvidence.OlderCarried:
			judgement.KeptOlderCarriedCount += 1
		case !confirmedEvidence.countedZeroCarry():
			judgement.KeptIdleCount += 1
		case confirmedEvidence.OlderCapped:
			judgement.KeptCappedCount += 1
			capped = append(capped, candidate)
		}
		if confirmedEvidence.ZeroCarry() {
			verdicts = append(verdicts, verdictOf(candidate, confirmedEvidence))
		}
	}

	// A candidate whose search reached its bound is read again alone, its
	// whole day, and judged by the same rule on that statement's evidence:
	// at most WholeDayCheckLimit a run, the rest deferred to their next turn.
	checked := 0
	for _, candidate := range capped {
		if settings.WholeDaySearchLimit <= 0 || settings.WholeDayCheckLimit <= checked {
			judgement.WholeDayCounts[ProviderZeroCarryWholeDayDeferred] += 1
			continue
		}
		checked += 1
		wholeDayEvidence, complete := readProviderZeroCarryWholeDay(ctx, now, candidate, settings)
		judgement.ContractRowCount += wholeDayEvidence.RowCount + wholeDayEvidence.OlderExaminedCount
		outcome := providerZeroCarryWholeDayOutcome(wholeDayEvidence, !complete)
		judgement.WholeDayCounts[outcome] += 1
		if outcome == ProviderZeroCarryWholeDayVerdict {
			verdicts = append(verdicts, verdictOf(candidate, wholeDayEvidence))
		}
	}
	judgement.Created = setProviderZeroCarryVerdicts(ctx, verdicts)

	judgement.ActiveCount, judgement.CountryCounts = getProviderZeroCarryCountryCounts(ctx, now)
	return judgement
}

// Runs read in a read-only transaction whose statements the database cancels
// past statementTimeout (none when non-positive). The reads tolerate
// replication delay: a verdict made on evidence a moment old is the same
// verdict.
func providerZeroCarryRead(ctx context.Context, statementTimeout time.Duration, read func(server.PgCanQuery)) {
	server.ReplicaDb(ctx, func(conn server.PgConn) {
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		server.Raise(err)
		defer func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cleanupCancel()
			_ = tx.Rollback(cleanupCtx)
		}()
		if 0 < statementTimeout {
			// a local setting ends with the transaction, never leaking to the pool
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout = '%dms'`, max(statementTimeout.Milliseconds(), 1))))
		}
		read(tx)
	})
}

// Reads one page of connected providers after cursor.
func readProviderZeroCarryPage(ctx context.Context, now time.Time, cursor server.Id, settings *ProviderZeroCarrySettings) []providerZeroCarryPageRow {
	page := []providerZeroCarryPageRow{}
	pageSize := settings.PageSize
	if pageSize <= 0 {
		return page
	}
	providerZeroCarryRead(ctx, settings.StatementTimeout, func(conn server.PgCanQuery) {
		rows, err := conn.Query(
			ctx,
			providerZeroCarryPageSql(),
			cursor,
			pageSize,
			now,
			ProvideModePublic,
			now.Add(-ProviderEgressHealthMaxAge),
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var row providerZeroCarryPageRow
				server.Raise(rows.Scan(&row.clientId, &row.clientVersion, &row.clientVersionTime, &row.candidate, &row.verdict))
				page = append(page, row)
			}
		})
	})
	return page
}

// The evidence read's statement, or the confirming read's, over the settings'
// rows.
func (self *ProviderZeroCarrySettings) evidenceSql(confirming bool) string {
	query := providerZeroCarryEvidenceSql()
	if confirming {
		query = providerZeroCarryConfirmationSql()
	}
	if self.contractsSql != "" {
		query = `WITH transfer_contract AS NOT MATERIALIZED (` + self.contractsSql + `)` + query
	}
	return query
}

// Reads the evidence of every candidate: the evidence read
// (providerZeroCarryEvidenceSql), EvidenceBatchSize at a time, or when
// confirming the confirming read (providerZeroCarryConfirmationSql),
// ConfirmationBatchSize at a time, which returns three columns more. Every
// statement is one of a read-only transaction (providerZeroCarryRead). A
// candidate with no contract in its window has evidence of zero rows.
func readProviderZeroCarryEvidence(
	ctx context.Context,
	now time.Time,
	candidates []providerZeroCarryPageRow,
	settings *ProviderZeroCarrySettings,
	confirming bool,
) map[server.Id]ProviderZeroCarryEvidence {
	evidence := map[server.Id]ProviderZeroCarryEvidence{}
	batchSize := settings.EvidenceBatchSize
	if confirming {
		batchSize = settings.ConfirmationBatchSize
	}
	readLimit := settings.ContractReadLimit
	olderSearchLimit := settings.OlderSearchLimit
	if len(candidates) == 0 || batchSize <= 0 || readLimit <= 0 || (confirming && olderSearchLimit <= 0) {
		return evidence
	}
	query := settings.evidenceSql(confirming)
	contractIdFloor := providerZeroCarryContractIdFloor(now.Add(-ProviderZeroCarryWindow))
	providerZeroCarryRead(ctx, settings.StatementTimeout, func(conn server.PgCanQuery) {
		for start := 0; start < len(candidates); start += batchSize {
			batch := candidates[start:min(start+batchSize, len(candidates))]
			clientIds := make([]server.Id, 0, len(batch))
			evidenceFroms := make([]time.Time, 0, len(batch))
			for _, candidate := range batch {
				clientIds = append(clientIds, candidate.clientId)
				evidenceFroms = append(evidenceFroms, providerZeroCarryEvidenceFrom(now, candidate.clientVersionTime))
			}
			args := []any{clientIds, evidenceFroms, now, contractIdFloor, readLimit}
			if confirming {
				args = append(args, olderSearchLimit)
			}
			rows, err := conn.Query(ctx, query, args...)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId server.Id
					var candidateEvidence ProviderZeroCarryEvidence
					var carried int64
					var olderExamined int
					dest := []any{
						&clientId,
						&candidateEvidence.RowCount,
						&candidateEvidence.ContractCount,
						&candidateEvidence.NetworkCount,
						&carried,
						&candidateEvidence.OldestCloseTime,
					}
					if confirming {
						dest = append(dest, &candidateEvidence.IdleCount, &candidateEvidence.OlderCarried, &olderExamined)
					}
					server.Raise(rows.Scan(dest...))
					candidateEvidence.CarriedByteCount = ByteCount(carried)
					candidateEvidence.OlderExaminedCount = olderExamined
					// a search that examined its bound without a carrying
					// contract may have stopped short of one
					candidateEvidence.OlderCapped = confirming &&
						!candidateEvidence.OlderCarried &&
						olderSearchLimit <= olderExamined
					evidence[clientId] = candidateEvidence
				}
			})
		}
	})
	return evidence
}

// The whole-day check of one candidate whose confirming read met the rule
// but whose search past the read limit reached OlderSearchLimit: the
// confirming read of that candidate alone, the same statement
// (providerZeroCarryConfirmationSql) with its search bounded by
// WholeDaySearchLimit instead, so it reaches the window's start for any day
// under the bound. It examines at most the read limit and that bound, newest
// first, through the candidate's range of
// transfer_contract_destination_id_close_time, and runs as the one statement
// of a read-only transaction of its own, so its snapshot lasts that
// statement alone, under StatementTimeout. The evidence is that statement's
// own: the counts and networks of the newest contracts, idle sessions left
// out and only networks two weeks old counted, and the search of the rest of
// the day. complete is false when the statement ran past its timeout, which
// makes no verdict; any other failure raises, as the judge's other reads do.
func readProviderZeroCarryWholeDay(
	ctx context.Context,
	now time.Time,
	candidate providerZeroCarryPageRow,
	settings *ProviderZeroCarrySettings,
) (evidence ProviderZeroCarryEvidence, complete bool) {
	wholeDaySettings := *settings
	wholeDaySettings.ConfirmationBatchSize = 1
	wholeDaySettings.OlderSearchLimit = settings.WholeDaySearchLimit
	func() {
		defer func() {
			if r := recover(); r != nil {
				// a cancel of the run itself is no timeout: it ends the run
				if err, ok := r.(error); ok && isPgStatementTimeout(err) && ctx.Err() == nil {
					return
				}
				panic(r)
			}
		}()
		evidence = readProviderZeroCarryEvidence(ctx, now, []providerZeroCarryPageRow{candidate}, &wholeDaySettings, true)[candidate.clientId]
		complete = true
	}()
	return
}

// Stores the new verdicts. A provider's verdict replaces only one that has
// expired; one in force is kept. Returns how many were stored.
func setProviderZeroCarryVerdicts(ctx context.Context, verdicts []*ProviderZeroCarryVerdict) int {
	if len(verdicts) == 0 {
		return 0
	}
	stored := 0
	server.Tx(ctx, func(tx server.PgTx) {
		stored = 0
		const chunk = 1000
		for start := 0; start < len(verdicts); start += chunk {
			batch := verdicts[start:min(start+chunk, len(verdicts))]
			clientIds := make([]server.Id, 0, len(batch))
			createTimes := make([]time.Time, 0, len(batch))
			expireTimes := make([]time.Time, 0, len(batch))
			clientVersions := make([]*string, 0, len(batch))
			contractCounts := make([]int32, 0, len(batch))
			networkCounts := make([]int32, 0, len(batch))
			carriedByteCounts := make([]int64, 0, len(batch))
			for _, verdict := range batch {
				clientIds = append(clientIds, verdict.ClientId)
				createTimes = append(createTimes, verdict.CreateTime.UTC())
				expireTimes = append(expireTimes, verdict.ExpireTime.UTC())
				clientVersions = append(clientVersions, verdict.ClientVersion)
				contractCounts = append(contractCounts, int32(verdict.ContractCount))
				networkCounts = append(networkCounts, int32(verdict.NetworkCount))
				carriedByteCounts = append(carriedByteCounts, int64(verdict.CarriedByteCount))
			}
			tag := server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO provider_zero_carry (
					client_id, create_time, expire_time, client_version,
					contract_count, network_count, carried_byte_count
				)
				SELECT * FROM unnest($1::uuid[], $2::timestamp[], $3::timestamp[], $4::varchar[],
					$5::integer[], $6::integer[], $7::bigint[])
				ON CONFLICT (client_id) DO UPDATE SET
					create_time = EXCLUDED.create_time,
					expire_time = EXCLUDED.expire_time,
					client_version = EXCLUDED.client_version,
					contract_count = EXCLUDED.contract_count,
					network_count = EXCLUDED.network_count,
					carried_byte_count = EXCLUDED.carried_byte_count
				WHERE provider_zero_carry.expire_time <= EXCLUDED.create_time`,
				clientIds, createTimes, expireTimes, clientVersions, contractCounts, networkCounts, carriedByteCounts,
			))
			stored += int(tag.RowsAffected())
		}
	})
	return stored
}

// Clears every verdict that no longer holds at now (providerZeroCarryVerdictState.clearReason),
// reading at most limit, and returns how many cleared by reason. The table
// holds one row per verdict, a few hundred on Main; the URL read is one range
// of the provider's history since its verdict, which stops at a success.
func clearProviderZeroCarryVerdicts(ctx context.Context, now time.Time, limit int) map[string]int {
	cleared := map[string]int{}
	if limit <= 0 {
		return cleared
	}
	states := []providerZeroCarryVerdictState{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT
				verdict.client_id,
				verdict.create_time,
				verdict.expire_time,
				verdict.client_version,
				verdict.contract_count,
				verdict.network_count,
				verdict.carried_byte_count,
				COALESCE(client.active, false),
				device.client_version,
				EXISTS (
					SELECT 1 FROM provider_egress_health_history AS success
					WHERE success.client_id = verdict.client_id AND `+providerZeroCarryUrlSuccessClearedSql("success", "verdict")+`
				)
			FROM provider_zero_carry AS verdict
			LEFT JOIN network_client AS client ON client.client_id = verdict.client_id
			LEFT JOIN device ON device.device_id = client.device_id
			ORDER BY verdict.client_id
			LIMIT $1`, limit)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var state providerZeroCarryVerdictState
				var carried int64
				server.Raise(rows.Scan(
					&state.verdict.ClientId,
					&state.verdict.CreateTime,
					&state.verdict.ExpireTime,
					&state.verdict.ClientVersion,
					&state.verdict.ContractCount,
					&state.verdict.NetworkCount,
					&carried,
					&state.active,
					&state.clientVersion,
					&state.urlSuccess,
				))
				state.verdict.CarriedByteCount = ByteCount(carried)
				states = append(states, state)
			}
		})
	})
	clearClientIds := []server.Id{}
	clearCreateTimes := []time.Time{}
	for _, state := range states {
		if reason := state.clearReason(now); reason != "" {
			cleared[reason] += 1
			clearClientIds = append(clearClientIds, state.verdict.ClientId)
			clearCreateTimes = append(clearCreateTimes, state.verdict.CreateTime.UTC())
		}
	}
	if len(clearClientIds) != 0 {
		server.Tx(ctx, func(tx server.PgTx) {
			// only the verdict this run read: a newer one is the next run's
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM provider_zero_carry AS verdict
				USING unnest($1::uuid[], $2::timestamp[]) AS cleared(client_id, create_time)
				WHERE verdict.client_id = cleared.client_id AND verdict.create_time = cleared.create_time`,
				clearClientIds, clearCreateTimes,
			))
		})
	}
	return cleared
}

// The verdicts in force at now, and those of connected providers by their
// published country, "" for none.
func getProviderZeroCarryCountryCounts(ctx context.Context, now time.Time) (int, map[string]int) {
	active := 0
	countryCounts := map[string]int{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT
				provider_location.connected AND provider_location.valid,
				COALESCE(country.country_code, ''),
				count(*)
			FROM provider_zero_carry AS verdict
			LEFT JOIN network_client_location_reliability AS provider_location
				ON provider_location.client_id = verdict.client_id
			LEFT JOIN location AS country ON country.location_id = provider_location.country_location_id
			WHERE verdict.expire_time > $1
			GROUP BY 1, 2`, now)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var connected *bool
				var countryCode string
				var count int
				server.Raise(rows.Scan(&connected, &countryCode, &count))
				active += count
				if connected != nil && *connected {
					countryCounts[normalizeCountryCode(&countryCode)] += count
				}
			}
		})
	})
	return active, countryCounts
}

// A provider's verdict in force at now, nil for none, for `bringyourctl
// provider inspect` and the tests.
func GetProviderZeroCarryVerdict(ctx context.Context, clientId server.Id, now time.Time) *ProviderZeroCarryVerdict {
	var verdict *ProviderZeroCarryVerdict
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT client_id, create_time, expire_time, client_version, contract_count, network_count, carried_byte_count
			FROM provider_zero_carry
			WHERE client_id = $1 AND expire_time > $2`, clientId, now.UTC())
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				verdict = &ProviderZeroCarryVerdict{}
				var carried int64
				server.Raise(rows.Scan(
					&verdict.ClientId,
					&verdict.CreateTime,
					&verdict.ExpireTime,
					&verdict.ClientVersion,
					&verdict.ContractCount,
					&verdict.NetworkCount,
					&carried,
				))
				verdict.CarriedByteCount = ByteCount(carried)
			}
		})
	})
	return verdict
}

// The country codes of a judgement's counts in order, for logs.
func (self *ProviderZeroCarryJudgement) CountrySummary() string {
	countryCodes := make([]string, 0, len(self.CountryCounts))
	for countryCode := range self.CountryCounts {
		countryCodes = append(countryCodes, countryCode)
	}
	slices.Sort(countryCodes)
	parts := make([]string, 0, len(countryCodes))
	for _, countryCode := range countryCodes {
		label := countryCode
		if label == "" {
			label = "none"
		}
		parts = append(parts, fmt.Sprintf("%s=%d", label, self.CountryCounts[countryCode]))
	}
	return strings.Join(parts, " ")
}
