// Modern providers (FP2-MODERN.md): a provider is modern when a probe has
// measured, on a real client to provider session, both end-to-end
// post-quantum encryption (the TLS 1.3 hybrid X25519MLKEM768, which providers
// answer since v2026.7.21-999024260) and resizable transfer windows (acks
// that carry receive_window_byte_count, since v2026.9.14-1046484290).
// Versions are not read: most providers run a custom lineage whose version
// says nothing of either.
//
// URL turns that measure post-quantum (qualityprobe/fleetprobe url_e2e.go,
// FP2-PROTOCOL.md §12.2) open an opportunistic session with their provider,
// and the URL ingest records each conclusive observation in
// provider_modern_evidence, one row per provider holding the latest
// observation (RecordProviderModernEvidence), as the retired capability
// probe (capprobe/README.md) did from tunnels of its own.
// Every pass that decides the buckets classifies each provider's row into one
// outcome (classifyProviderModernEvidence). The outcome moves no provider in
// or out of a bucket: it is what a lookup reads, and every lookup answers
// only modern providers (network_client_location_modern_rule.go). The passes
// count the members of each bucket by outcome, which says how much of the
// bucket a lookup can answer from: the dashboard counts publish them as
// urnetwork_stats_provider_modern_members and every score export logs them.
package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// What the evidence says of one provider, in the order
// classifyProviderModernEvidence tests them after the evidence's age: a row
// that fails both capabilities is not_post_quantum.
const (
	ProviderModernOutcomeModern             = "modern"
	ProviderModernOutcomeNotPostQuantum     = "not_post_quantum"
	ProviderModernOutcomeNoResizableWindows = "no_resizable_windows"
	ProviderModernOutcomeNoEvidence         = "no_evidence"
	ProviderModernOutcomeStaleEvidence      = "stale_evidence"
)

// Every outcome, in the order the gauge and the export log list them.
var ProviderModernOutcomes = []string{
	ProviderModernOutcomeModern,
	ProviderModernOutcomeNotPostQuantum,
	ProviderModernOutcomeNoResizableWindows,
	ProviderModernOutcomeNoEvidence,
	ProviderModernOutcomeStaleEvidence,
}

// How long the latest observation decides a provider. The URL probe measures
// a provider again far more often. The window only has to outlast
// measurements that observe nothing, a probe outage or a provider that could
// not be reached, while a capability changes only when the provider's app
// changes; a downgrade shows at the provider's next measurement. Evidence
// exactly this old is stale, as a URL outcome exactly eight hours old is.
const ProviderModernEvidenceMaxAge = 7 * 24 * time.Hour

// The furthest ahead of the server an observation may claim to be, as for URL
// evidence; anything later is refused rather than allowed to outrank the
// observations that follow it.
const providerModernEvidenceMaxFutureSkew = time.Minute

// The longest key exchange name the evidence table holds, in bytes. The
// names crypto/tls gives a curve are a few ASCII characters.
const providerModernEvidenceKeyExchangeMaxLength = 64

// What one probe measurement observed of the provider's end of its session:
// the end-to-end encryption the two negotiated and the transfer window the
// provider's acks advertised. The zero value observed nothing and records
// nothing. The probe reports a negative only from a session that asked for
// end-to-end encryption and concluded: negotiated, or unanswered for a whole
// establishment window while the provider acknowledged the probe's traffic,
// and only once an acknowledgement has read the window. A probe with
// encryption off, or one whose handshake had not concluded, observed nothing
// about the provider's encryption and reports the zero value.
type ProviderModernEvidence struct {
	// an end-to-end encrypted session with the provider was established
	E2eNegotiated bool
	// the negotiated TLS key exchange group as crypto/tls names it, for
	// example X25519MLKEM768; "" for none
	KeyExchange string
	// the probe saw a post-quantum session with the provider work: for the
	// URL ingest, the turn's positive outcome, never a post-quantum group
	// that did not seal (providerModernEvidenceOfE2e)
	PostQuantum bool
	// the provider's acks carried receive_window_byte_count
	WindowAdvertised bool
	// the largest receive window the provider advertised
	MaxReceiveWindowByteCount ByteCount
	// when the session was observed, zero for no observation
	ObservedAt time.Time
}

// Whether the run observed the session at all.
func (self ProviderModernEvidence) Observed() bool {
	return !self.ObservedAt.IsZero()
}

// An error for an observation the table must not hold: one claiming to be
// from the future, a negative window, or a key exchange name the column
// cannot store.
func (self ProviderModernEvidence) validate(now time.Time) error {
	if self.ObservedAt.After(now.Add(providerModernEvidenceMaxFutureSkew)) {
		return fmt.Errorf("modern provider evidence observed at %s is in the future", self.ObservedAt.UTC().Format(time.RFC3339Nano))
	}
	if self.MaxReceiveWindowByteCount < 0 {
		return fmt.Errorf("modern provider evidence has a negative receive window %d", self.MaxReceiveWindowByteCount)
	}
	if providerModernEvidenceKeyExchangeMaxLength < len(self.KeyExchange) || !utf8.ValidString(self.KeyExchange) {
		return fmt.Errorf("modern provider evidence key exchange name is not %d bytes or fewer of utf-8", providerModernEvidenceKeyExchangeMaxLength)
	}
	return nil
}

// One provider's row of provider_modern_evidence: the latest observation,
// when it and the first observation were measured, and how many runs
// advanced it.
type ProviderModernEvidenceRecord struct {
	// the latest observation is post-quantum (ProviderModernEvidence)
	PostQuantum bool
	// the negotiated group, "" when no end-to-end session was negotiated
	KeyExchange string
	// the provider's acks advertised a receive window
	WindowResizable bool
	// the largest window advertised, 0 without one
	MaxReceiveWindowByteCount ByteCount
	MeasuredAt                time.Time
	FirstMeasuredAt           time.Time
	RunCount                  int
}

// One row per provider, keeping the latest observation, in one statement so
// concurrent runs need no lock. A newer observation replaces the stored one
// and counts a run. One at the same time is a retried call when it is the
// same observation, and changes nothing; when it conflicts, each capability
// keeps the less modern of the two, as equal-time URL security evidence keeps
// the failure, so the result does not depend on which arrived first. An older
// observation, delayed behind a newer one, only moves first_measured_at
// earlier. Every time is the observation's, never the database clock's: the
// columns are naive timestamps holding utc.
const recordProviderModernEvidenceSql = `
	INSERT INTO provider_modern_evidence AS evidence (
		client_id,
		post_quantum,
		key_exchange,
		window_resizable,
		max_receive_window_byte_count,
		measured_at,
		first_measured_at,
		run_count
	) VALUES ($1, $2, $3, $4, $5, $6, $6, 1)
	ON CONFLICT (client_id) DO UPDATE SET
		post_quantum = CASE
			WHEN evidence.measured_at < excluded.measured_at THEN excluded.post_quantum
			WHEN evidence.measured_at = excluded.measured_at THEN evidence.post_quantum AND excluded.post_quantum
			ELSE evidence.post_quantum
		END,
		key_exchange = CASE
			WHEN evidence.measured_at < excluded.measured_at THEN excluded.key_exchange
			WHEN evidence.measured_at = excluded.measured_at AND evidence.post_quantum AND NOT excluded.post_quantum THEN excluded.key_exchange
			ELSE evidence.key_exchange
		END,
		window_resizable = CASE
			WHEN evidence.measured_at < excluded.measured_at THEN excluded.window_resizable
			WHEN evidence.measured_at = excluded.measured_at THEN evidence.window_resizable AND excluded.window_resizable
			ELSE evidence.window_resizable
		END,
		max_receive_window_byte_count = CASE
			WHEN evidence.measured_at < excluded.measured_at THEN excluded.max_receive_window_byte_count
			WHEN evidence.measured_at = excluded.measured_at THEN LEAST(evidence.max_receive_window_byte_count, excluded.max_receive_window_byte_count)
			ELSE evidence.max_receive_window_byte_count
		END,
		measured_at = GREATEST(evidence.measured_at, excluded.measured_at),
		first_measured_at = LEAST(evidence.first_measured_at, excluded.first_measured_at),
		run_count = evidence.run_count + CASE WHEN evidence.measured_at < excluded.measured_at THEN 1 ELSE 0 END
`

// recordProviderModernEvidenceSql, except that it leaves a row that is
// modern and fresh, measured after $7, as it is when the newer observation
// is not modern. It returns a row when it wrote one, and none when it held
// the observation back. An observation at the row's instant or older is not
// a downgrade, and changes the row as recordProviderModernEvidenceSql does.
const recordProviderModernEvidenceHoldingDowngradeSql = recordProviderModernEvidenceSql + `
	WHERE NOT (
		evidence.post_quantum AND evidence.window_resizable AND $7 < evidence.measured_at AND
		evidence.measured_at < excluded.measured_at AND
		NOT (excluded.post_quantum AND excluded.window_resizable)
	)
	RETURNING true
`

// Records what one probe measurement observed of the provider's session.
// Evidence that observed nothing records nothing and is no error; evidence
// the table must not hold is refused with an error and records nothing. A
// database failure raises, as every model write does. Post-quantum needs an
// established end-to-end session, and a window needs the provider to have
// advertised one, so an inconsistent observation is stored as the less
// modern reading.
func RecordProviderModernEvidence(ctx context.Context, clientId server.Id, evidence ProviderModernEvidence) error {
	_, err := recordProviderModernEvidence(ctx, clientId, evidence, true)
	return err
}

// Records evidence as RecordProviderModernEvidence does, except that a newer
// observation that is not modern does not replace a row that is modern and
// fresh at the write unless downgradeConfirmed: nothing is written, and held
// is true. The capability probe confirms a downgrade with a second negative
// reading in a later sweep, so one transient negative, a provider restarting
// or a passing fault on the probe's side, never takes a modern provider out
// of Quality and Speed. A stale modern row, and any other row, is replaced
// at once.
func RecordProviderModernEvidenceHoldingDowngrade(ctx context.Context, clientId server.Id, evidence ProviderModernEvidence, downgradeConfirmed bool) (held bool, returnErr error) {
	return recordProviderModernEvidence(ctx, clientId, evidence, downgradeConfirmed)
}

// The write of both: downgradeAllowed false holds a newer observation that is
// not modern back from a modern, fresh row.
func recordProviderModernEvidence(ctx context.Context, clientId server.Id, evidence ProviderModernEvidence, downgradeAllowed bool) (held bool, returnErr error) {
	if !evidence.Observed() {
		return false, nil
	}
	if clientId == (server.Id{}) {
		return false, fmt.Errorf("modern provider evidence has no client id")
	}
	now := server.NowUtc()
	if err := evidence.validate(now); err != nil {
		return false, err
	}
	postQuantum := evidence.E2eNegotiated && evidence.PostQuantum
	keyExchange := ""
	if evidence.E2eNegotiated {
		keyExchange = evidence.KeyExchange
	}
	maxReceiveWindowByteCount := ByteCount(0)
	if evidence.WindowAdvertised {
		maxReceiveWindowByteCount = evidence.MaxReceiveWindowByteCount
	}
	server.Db(ctx, func(conn server.PgConn) {
		if downgradeAllowed {
			server.RaisePgResult(conn.Exec(
				ctx,
				recordProviderModernEvidenceSql,
				clientId,
				postQuantum,
				keyExchange,
				evidence.WindowAdvertised,
				maxReceiveWindowByteCount,
				evidence.ObservedAt.UTC(),
			))
			return
		}
		var written bool
		err := conn.QueryRow(
			ctx,
			recordProviderModernEvidenceHoldingDowngradeSql,
			clientId,
			postQuantum,
			keyExchange,
			evidence.WindowAdvertised,
			maxReceiveWindowByteCount,
			evidence.ObservedAt.UTC(),
			now.Add(-ProviderModernEvidenceMaxAge),
		).Scan(&written)
		if errors.Is(err, pgx.ErrNoRows) {
			held = true
			return
		}
		server.Raise(err)
	})
	return held, nil
}

// The rows of clientIds, read in batches like the scoped common gates so a
// large export cohort keeps every query bounded; nil clientIds reads every
// row. A provider without a row is absent.
func getProviderModernEvidenceRecords(ctx context.Context, clientIds []server.Id) map[server.Id]*ProviderModernEvidenceRecord {
	return getProviderModernEvidenceRecordsIn(ctx, providerEvidenceOwnDb, clientIds)
}

// The same read on db.
func getProviderModernEvidenceRecordsIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id) map[server.Id]*ProviderModernEvidenceRecord {
	records := map[server.Id]*ProviderModernEvidenceRecord{}
	const selectSql = `
		SELECT
			client_id,
			post_quantum,
			key_exchange,
			window_resizable,
			max_receive_window_byte_count,
			measured_at,
			first_measured_at,
			run_count
		FROM provider_modern_evidence
	`
	db(ctx, func(conn server.PgCanQuery) {
		read := func(query string, args ...any) {
			result, err := conn.Query(ctx, query, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					record := &ProviderModernEvidenceRecord{}
					server.Raise(result.Scan(
						&clientId,
						&record.PostQuantum,
						&record.KeyExchange,
						&record.WindowResizable,
						&record.MaxReceiveWindowByteCount,
						&record.MeasuredAt,
						&record.FirstMeasuredAt,
						&record.RunCount,
					))
					records[clientId] = record
				}
			})
		}
		if clientIds == nil {
			read(selectSql)
			return
		}
		const batchSize = 1024
		for start := 0; start < len(clientIds); start += batchSize {
			read(selectSql+` WHERE client_id = ANY($1)`, clientIds[start:min(start+batchSize, len(clientIds))])
		}
	})
	return records
}

// What a provider's row says of it at now, nil for no row.
// Evidence is fresh while it is newer than ProviderModernEvidenceMaxAge.
func classifyProviderModernEvidence(record *ProviderModernEvidenceRecord, now time.Time) string {
	switch {
	case record == nil:
		return ProviderModernOutcomeNoEvidence
	case !record.MeasuredAt.After(now.Add(-ProviderModernEvidenceMaxAge)):
		return ProviderModernOutcomeStaleEvidence
	case !record.PostQuantum:
		return ProviderModernOutcomeNotPostQuantum
	case !record.WindowResizable:
		return ProviderModernOutcomeNoResizableWindows
	default:
		return ProviderModernOutcomeModern
	}
}

// Every bucket with every modern outcome at zero.
func newProviderModernCounts() map[string]map[string]int64 {
	bucketOutcomeCounts := map[string]map[string]int64{}
	for _, bucket := range ProviderEgressBuckets {
		outcomeCounts := map[string]int64{}
		for _, outcome := range ProviderModernOutcomes {
			outcomeCounts[outcome] = 0
		}
		bucketOutcomeCounts[bucket] = outcomeCounts
	}
	return bucketOutcomeCounts
}

// Counts a provider in each bucket it belongs to, under the outcome its
// evidence gives.
func countProviderModern(bucketOutcomeCounts map[string]map[string]int64, facts *providerEgressFacts, decision providerEgressDecision) {
	outcome := facts.modernOutcome
	if outcome == "" {
		outcome = ProviderModernOutcomeNoEvidence
	}
	if decision.quality {
		bucketOutcomeCounts[RankModeQuality][outcome] += 1
	}
	if decision.speed {
		bucketOutcomeCounts[RankModeSpeed][outcome] += 1
	}
	if decision.online {
		bucketOutcomeCounts[ProviderEgressBucketOnline][outcome] += 1
	}
}

// One line for an export's log: per bucket its members, how many are modern,
// and every outcome that is not.
func providerModernSummary(bucketOutcomeCounts map[string]map[string]int64) string {
	bucketTexts := make([]string, 0, len(ProviderEgressBuckets))
	for _, bucket := range ProviderEgressBuckets {
		outcomeCounts := bucketOutcomeCounts[bucket]
		members := int64(0)
		outcomeTexts := make([]string, 0, len(ProviderModernOutcomes)-1)
		for _, outcome := range ProviderModernOutcomes {
			members += outcomeCounts[outcome]
			if outcome != ProviderModernOutcomeModern {
				outcomeTexts = append(outcomeTexts, fmt.Sprintf("%s %d", outcome, outcomeCounts[outcome]))
			}
		}
		modern := outcomeCounts[ProviderModernOutcomeModern]
		bucketTexts = append(bucketTexts, fmt.Sprintf("%s %d members, %d modern, %d not (%s)", bucket, members, modern, members-modern, strings.Join(outcomeTexts, ", ")))
	}
	return strings.Join(bucketTexts, "; ")
}

// Whether the provider's row shows, at now, the post-quantum half of modern:
// a fresh observation that is post-quantum, whatever its window. No row,
// stale evidence and a newest observation that is not post-quantum are not.
func providerModernEvidencePostQuantum(record *ProviderModernEvidenceRecord, now time.Time) bool {
	switch classifyProviderModernEvidence(record, now) {
	case ProviderModernOutcomeModern, ProviderModernOutcomeNoResizableWindows:
		return true
	default:
		return false
	}
}

// The ids among clientIds that are modern at now (FP2-MODERN.md,
// "Definition"), for providers a request names, which the score index does
// not hold, while the post-quantum marker is not set (FP2-PROTOCOL.md
// §12.4). The evidence row decides for every provider with a Public or a
// Network key: a network-only provider, which no probe can reach, is modern
// only with the same evidence as a public one. An id with neither key is
// never modern, and no provider is modern by its own declaration (owner,
// 2026-11-13: "They must have a positive quality probe handshake to count").
// An error is the caller's: a request that requires modern providers cannot
// be answered without it.
func readProviderModernClientIds(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	return readProviderEvidenceClientIds(ctx, clientIds, func(record *ProviderModernEvidenceRecord) bool {
		return classifyProviderModernEvidence(record, now) == ProviderModernOutcomeModern
	})
}

// The ids among clientIds whose evidence row shows post-quantum at now
// (providerModernEvidencePostQuantum), by the rule of
// readProviderModernClientIds without the window: the candidates and named
// providers a post_quantum_encryption request may answer while the
// post-quantum marker is not set (FP2-PROTOCOL.md §12.4). No provider
// qualifies by its own declaration. An error is the caller's: a request that
// requires post-quantum encryption cannot be answered without it, and an
// unread provider never qualifies.
func readProviderPostQuantumEvidenceClientIds(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
	return readProviderEvidenceClientIds(ctx, clientIds, func(record *ProviderModernEvidenceRecord) bool {
		return providerModernEvidencePostQuantum(record, now)
	})
}

// The ids among clientIds that hold a Public or a Network provide key and
// whose evidence row qualifies; an id without a row never does. One
// statement per chunk of 256 reads, in one snapshot, each id's current
// provide keys and its evidence row. Each query observes the caller's
// context, and every error is returned, never raised.
func readProviderEvidenceClientIds(ctx context.Context, clientIds []server.Id, qualifies func(*ProviderModernEvidenceRecord) bool) (map[server.Id]bool, error) {
	const chunkSize = 256
	uniqueClientIds := make([]server.Id, 0, len(clientIds))
	seenClientIds := make(map[server.Id]bool, len(clientIds))
	for _, clientId := range clientIds {
		if !seenClientIds[clientId] {
			seenClientIds[clientId] = true
			uniqueClientIds = append(uniqueClientIds, clientId)
		}
	}
	qualifiedClientIds := map[server.Id]bool{}
	if len(uniqueClientIds) == 0 {
		return qualifiedClientIds, nil
	}
	var returnErr error
	// a connection that cannot be acquired raises; it is the caller's error
	// all the same
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			for start := 0; start < len(uniqueClientIds); start += chunkSize {
				chunkClientIds := uniqueClientIds[start:min(start+chunkSize, len(uniqueClientIds))]
				if err := ctx.Err(); err != nil {
					returnErr = err
					return
				}
				rows, err := conn.Query(
					ctx,
					`
					SELECT
						provider_modern_evidence.client_id,
						provider_modern_evidence.post_quantum,
						provider_modern_evidence.window_resizable,
						provider_modern_evidence.measured_at
					FROM provider_modern_evidence
					WHERE
						provider_modern_evidence.client_id = ANY($1::uuid[]) AND
						EXISTS (
							SELECT 1 FROM provide_key
							WHERE
								provide_key.client_id = provider_modern_evidence.client_id AND
								provide_key.provide_mode IN ($2, $3)
						)
					`,
					chunkClientIds,
					ProvideModePublic,
					ProvideModeNetwork,
				)
				if err != nil {
					returnErr = err
					return
				}
				func() {
					defer rows.Close()
					for rows.Next() {
						var clientId server.Id
						record := &ProviderModernEvidenceRecord{}
						if err := rows.Scan(&clientId, &record.PostQuantum, &record.WindowResizable, &record.MeasuredAt); err != nil {
							returnErr = err
							return
						}
						if qualifies(record) {
							qualifiedClientIds[clientId] = true
						}
					}
					returnErr = rows.Err()
				}()
				if returnErr != nil {
					return
				}
			}
		}, server.OptReadOnly(), server.OptNoRetry())
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return qualifiedClientIds, nil
}
