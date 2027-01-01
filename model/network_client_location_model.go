package model

import (
	"cmp"
	"context"
	// "encoding/hex"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"net"
	"slices"
	"unicode/utf8"

	"github.com/urnetwork/glog"

	"maps"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/geo"
	"github.com/urnetwork/server/search"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/stats"
)

const (
	// A caller-target alias is intentionally tiny. "1" selects the shared
	// zero-caller baseline and "0" selects the caller-specific override. A
	// missing alias means the cache was written by a legacy process and must
	// continue to select the caller-specific payload.
	clientScoreAliasBaselineValue = "1"
	clientScoreAliasCallerValue   = "0"
	clientScoreAliasReadyKey      = "client_score_alias_v1_ready"
	// The score writer only visits targets present in its current SQL result.
	// Persist the last complete target set so a location that loses its final
	// eligible provider receives an explicit empty payload instead of leaving
	// its prior providers selectable for the cache TTL
	// (network_client_score_target_manifest.go).
	clientScoreTargetManifestKey = "client_score_target_manifest_v1"
	// Published only after a complete score export whose SQL excludes derived
	// window clients and inactive top-level clients. Monitoring uses this
	// durable boundary to distinguish harmless raw candidate rows from caches
	// written by the legacy unfiltered query.
	clientScoreProviderEligibilityReadyKey   = "client_score_provider_eligibility_v1_ready"
	clientScoreProviderEligibilityReadyValue = "1"
	// Published only after a complete score export that wrote the per-family
	// facets (connect/IPV6.md A8). Until then every export also writes
	// today's un-faceted counts and samples, so an api process that predates
	// the facets keeps reading a live cache. Deploy the api before the
	// taskworker: once this is set the un-faceted payloads expire with the
	// cache ttl and only a faceted reader finds providers.
	clientScoreIpFamilyReadyKey   = "client_score_ip_family_v1_ready"
	clientScoreIpFamilyReadyValue = "1"
)

// Each stream bounds its live payloads and retries only the failed batch.
type clientScoreExportSettings struct {
	// Positive command count per union or native batch.
	batchSize int
	// Positive retained-byte budget; a larger single value is sent alone.
	batchBytes int
	// Positive byte budget for native scripts, which hold their Redis node.
	nativeBatchBytes int
	// Positive attempt count for a transiently failed union batch.
	maxAttempts int
	// Positive duration multiplied by the failed attempt number.
	retryDelay time.Duration
	// Positive byte size of a block of a worker's encoded score pieces
	// (clientScorePagePieces); a larger piece gets a block of its own. Small
	// enough to waste little at the end of a target, large enough that a
	// target's pieces are few blocks.
	pieceBlockBytes int
	// Piece bytes a worker keeps allocated for its next target visit; the rest
	// are dropped, so a large target's pieces do not stay for the export.
	// Non-positive keeps none.
	pieceRetainedBytes int
	// Scores whose map room a worker keeps for its next target visit; a
	// larger map is dropped. Non-positive keeps none.
	pieceRetainedScores int
}

// Preserve the existing stream limits without shared mutable policy.
func defaultClientScoreExportSettings() clientScoreExportSettings {
	return clientScoreExportSettings{
		batchSize: 512, batchBytes: 8 * 1024 * 1024, nativeBatchBytes: 1024 * 1024,
		maxAttempts: 3, retryDelay: 250 * time.Millisecond,
		pieceBlockBytes: 64 * 1024, pieceRetainedBytes: 256 * 1024, pieceRetainedScores: 4 * 1024,
	}
}

type clientScoreRedisSet struct {
	key   string
	value []byte
	flush bool
	// A union payload's dirty owner; nil retains the legacy SET operation.
	modernPublication *clientScoreModernPublication
	modernBegin       bool
}

// clientScoreTargetKeys builds the payload and alias key families for one
// target location or location group. The caller location stays in each hash
// tag to preserve cluster distribution; aliases let equivalent callers share
// the zero-caller payload instead of duplicating it.
type clientScoreTargetKeys struct {
	counts func(server.Id) string
	filter func(server.Id) string
	sample func(server.Id, int) string
	alias  func(server.Id) string
	// the per-family facets of counts and sample (connect/IPV6.md A8)
	facetCounts func(server.Id, ipFamilyFacet) string
	facetSample func(server.Id, ipFamilyFacet, int) string
	// the facets' modern partition (network_client_score_modern.go); nil
	// writes none
	modern func(server.Id) string
}

// clientScoreFacetPayload is one family facet's encoded counts and on-demand
// sample encoder.
type clientScoreFacetPayload struct {
	countsBytes  []byte
	counts       []int
	encodeSample func(int) []byte
	// the leading pages that hold modern providers only; the rest hold none
	// (network_client_score_modern.go)
	modernPageCount int
}

// clientScoreExportPayload is one target's encoded cache payload: today's
// un-faceted counts and samples over every provider, the public
// ClientFilter, and one facet per family category that find-providers2 reads
// by preference. Every facet is present, an empty category included, so a
// reader can tell "written without facets" from "no providers in this
// family". Samples are encoded on demand so exporters retain one at a time.
type clientScoreExportPayload struct {
	countsBytes  []byte
	filterBytes  []byte
	counts       []int
	encodeSample func(int) []byte
	facets       map[ipFamilyFacet]clientScoreFacetPayload
	nativeFacets map[ipFamilyFacet]clientScoreFacetPayload
	// the capability facets of a non-forced mode, union and native
	// (FP2-PROTOCOL.md §4.4), every one present, an empty one included; nil
	// for a forced mode, which writes none
	capabilityFacets       map[ipFamilyFacet]clientScoreFacetPayload
	nativeCapabilityFacets map[ipFamilyFacet]clientScoreFacetPayload
}

// Native publication has its own commit boundary; legacy aliases and online
// union keys remain compatible with readers deployed before this schema.
// The native capability snapshot (:native_cap_v1, FP2-PROTOCOL.md §4.4)
// commits apart from today's; nil publishCapability publishes none.
type clientScoreNativeFanout struct {
	publish           func(server.Id, map[ipFamilyFacet]clientScoreFacetPayload) error
	alias             func(server.Id) error
	publishCapability func(server.Id, map[ipFamilyFacet]clientScoreFacetPayload) error
	aliasCapability   func(server.Id) error
}

type clientScoreTargetEncode func(map[server.Id]*ClientScore) clientScoreExportPayload

type clientScoreExportBatchExec func([]clientScoreRedisSet) error
type clientScoreExportRetryWait func(context.Context, int) error
type clientScoreExportProduce func(func(clientScoreRedisSet) error) error

func clientScoreNetworkIds(clientScores map[server.Id]*ClientScore) map[server.Id]bool {
	networkIds := make(map[server.Id]bool)
	for _, clientScore := range clientScores {
		networkIds[clientScore.NetworkId] = true
	}
	return networkIds
}

func networkSetsIntersect(a, b map[server.Id]bool) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	for networkId := range a {
		if b[networkId] {
			return true
		}
	}
	return false
}

func filterClientScoresByNetwork(
	clientScores map[server.Id]*ClientScore,
	excludedNetworkIds map[server.Id]bool,
) map[server.Id]*ClientScore {
	activeClientScores := make(map[server.Id]*ClientScore, len(clientScores))
	for clientId, clientScore := range clientScores {
		if !excludedNetworkIds[clientScore.NetworkId] {
			activeClientScores[clientId] = clientScore
		}
	}
	return activeClientScores
}

func filterClientScoresByNetworkWithMetrics(
	clientScores map[server.Id]*ClientScore,
	excludedNetworkIds map[server.Id]bool,
	metrics *updateClientScoresPhaseMetricSet,
) map[server.Id]*ClientScore {
	span := metrics.start(updateClientScoresPhaseTargetMap)
	defer span.finish()
	activeClientScores := filterClientScoresByNetwork(clientScores, excludedNetworkIds)
	metrics.addWork(updateClientScoresPhaseTargetMap, len(clientScores), 0)
	return activeClientScores
}

// emitClientScoreTargetFanout stores one complete zero-caller baseline for a
// target. Callers whose blocked-network set leaves the target unchanged get a
// one-byte baseline alias; callers that really remove a provider get a complete
// override and a caller alias. A missing alias remains the legacy-reader
// sentinel, so a rolling deployment can read cache entries from either writer.
//
// The first alias-aware export can additionally refresh the legacy duplicate
// payloads for unchanged callers. Once that complete export publishes the
// schema-ready marker, later exports omit those duplicates and let their normal
// TTL reclaim the memory without a production delete.
//
// This changes storage sharing, not score contents. loadClientScores already
// randomizes the sample-key order and FindProviders2 performs a final weighted
// selection, so equivalent callers do not require independently shuffled gob
// payloads.
func emitClientScoreTargetFanout(
	clientLocationIds []server.Id,
	clientScores map[server.Id]*ClientScore,
	excludeLocationNetworkIds map[server.Id]map[server.Id]bool,
	keys clientScoreTargetKeys,
	encode clientScoreTargetEncode,
	writeLegacyUnchanged bool,
	writeUnfacetedPayload bool,
	emit func(clientScoreRedisSet) error,
	nativeFanouts ...*clientScoreNativeFanout,
) error {
	return emitClientScoreTargetFanoutWithMetrics(
		clientLocationIds,
		clientScores,
		excludeLocationNetworkIds,
		keys,
		encode,
		writeLegacyUnchanged,
		writeUnfacetedPayload,
		emit,
		updateClientScoresPhaseMetrics,
		nativeFanouts...,
	)
}

func emitClientScoreTargetFanoutWithMetrics(
	clientLocationIds []server.Id,
	clientScores map[server.Id]*ClientScore,
	excludeLocationNetworkIds map[server.Id]map[server.Id]bool,
	keys clientScoreTargetKeys,
	encode clientScoreTargetEncode,
	writeLegacyUnchanged bool,
	writeUnfacetedPayload bool,
	emit func(clientScoreRedisSet) error,
	metrics *updateClientScoresPhaseMetricSet,
	nativeFanouts ...*clientScoreNativeFanout,
) error {
	var nativeFanout *clientScoreNativeFanout
	if 0 < len(nativeFanouts) {
		nativeFanout = nativeFanouts[0]
	}
	targetSpan := metrics.start(updateClientScoresPhaseTargetExport)
	defer targetSpan.finish()
	metrics.addWork(updateClientScoresPhaseTargetExport, 1, 0)

	mapSpan := metrics.start(updateClientScoresPhaseTargetMap)
	defer mapSpan.finish()
	targetNetworkIds := clientScoreNetworkIds(clientScores)
	unchangedClientLocationIds := make([]server.Id, 0, len(clientLocationIds))
	changedClientLocationIds := make([]server.Id, 0)
	for _, clientLocationId := range clientLocationIds {
		if clientLocationId == (server.Id{}) {
			continue
		}
		if networkSetsIntersect(targetNetworkIds, excludeLocationNetworkIds[clientLocationId]) {
			changedClientLocationIds = append(changedClientLocationIds, clientLocationId)
		} else {
			unchangedClientLocationIds = append(unchangedClientLocationIds, clientLocationId)
		}
	}
	metrics.addWork(updateClientScoresPhaseTargetMap, len(clientScores)+len(clientLocationIds), 0)
	mapSpan.finish()

	emitPayload := func(
		callerIds []server.Id,
		payload clientScoreExportPayload,
	) error {
		publicationKVs := map[server.Id]*clientScoreModernPublication{}
		if keys.modern != nil {
			for _, callerId := range callerIds {
				publication := newClientScoreModernPublication(keys.modern(callerId))
				publicationKVs[callerId] = publication
				if err := emit(clientScoreRedisSet{key: publication.key, value: publication.dirty, modernPublication: publication, modernBegin: true}); err != nil {
					return err
				}
			}
			// No payload can overtake an unacknowledged dirty owner.
			if err := emit(clientScoreRedisSet{flush: true}); err != nil {
				return err
			}
		}
		emitOwned := func(callerId server.Id, set clientScoreRedisSet) error {
			set.modernPublication = publicationKVs[callerId]
			return emit(set)
		}
		for _, callerId := range callerIds {
			sets := []clientScoreRedisSet{
				{key: keys.filter(callerId), value: payload.filterBytes},
			}
			if writeUnfacetedPayload {
				sets = append(sets, clientScoreRedisSet{key: keys.counts(callerId), value: payload.countsBytes})
			}
			for _, facet := range ipFamilyFacets {
				sets = append(sets, clientScoreRedisSet{
					key:   keys.facetCounts(callerId, facet),
					value: payload.facets[facet].countsBytes,
				})
			}
			// every capability facet of a non-forced mode, an empty one
			// included (FP2-PROTOCOL.md §4.4)
			if payload.capabilityFacets != nil {
				for _, facet := range clientScoreCapabilityFacets {
					sets = append(sets, clientScoreRedisSet{
						key:   keys.facetCounts(callerId, facet),
						value: payload.capabilityFacets[facet].countsBytes,
					})
				}
			}
			for _, set := range sets {
				if err := emitOwned(callerId, set); err != nil {
					return err
				}
			}
		}
		if writeUnfacetedPayload {
			for sampleIndex := range payload.counts {
				// Encode before the caller loop: every equivalent caller gets
				// the same immutable payload under its own key.
				value := payload.encodeSample(sampleIndex)
				for _, callerId := range callerIds {
					if err := emitOwned(callerId, clientScoreRedisSet{
						key:   keys.sample(callerId, sampleIndex),
						value: value,
					}); err != nil {
						return err
					}
				}
			}
		}
		// Dirty metadata remains visible until every payload write is acknowledged.
		modernPageChecksums := map[ipFamilyFacet][][sha256.Size]byte{}
		// today's facets, then the capability facets of a non-forced mode,
		// in one partition document
		partitionFacets := payload.facets
		writeFacets := ipFamilyFacets
		if payload.capabilityFacets != nil {
			partitionFacets = maps.Clone(payload.facets)
			maps.Copy(partitionFacets, payload.capabilityFacets)
			writeFacets = append(slices.Clone(ipFamilyFacets), clientScoreCapabilityFacets...)
		}
		for _, facet := range writeFacets {
			facetPayload := partitionFacets[facet]
			for sampleIndex := range facetPayload.counts {
				value := facetPayload.encodeSample(sampleIndex)
				if sampleIndex < facetPayload.modernPageCount {
					modernPageChecksums[facet] = append(modernPageChecksums[facet], sha256.Sum256(value))
				}
				for _, callerId := range callerIds {
					if err := emitOwned(callerId, clientScoreRedisSet{
						key:   keys.facetSample(callerId, facet, sampleIndex),
						value: value,
					}); err != nil {
						return err
					}
				}
			}
		}
		if keys.modern != nil {
			if err := emit(clientScoreRedisSet{flush: true}); err != nil {
				return err
			}
			partition := newClientScoreModernPartition(partitionFacets, modernPageChecksums)
			for _, callerId := range callerIds {
				partition.Generation = publicationKVs[callerId].generation
				partitionBytes := encodeClientScoreGobValue(metrics, partition)
				if err := emitOwned(callerId, clientScoreRedisSet{
					key:   keys.modern(callerId),
					value: partitionBytes,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// The zero caller is the canonical baseline even when the caller list does
	// not explicitly contain it. During the one-time compatibility pass, the
	// same immutable bytes also refresh every legacy unchanged-caller key.
	payload := encode(clientScores)
	baselineAndLegacyCallers := []server.Id{{}}
	if writeLegacyUnchanged {
		baselineAndLegacyCallers = append(baselineAndLegacyCallers, unchangedClientLocationIds...)
	}
	if err := emitPayload(baselineAndLegacyCallers, payload); err != nil {
		return err
	}
	if nativeFanout != nil {
		if err := emit(clientScoreRedisSet{flush: true}); err != nil {
			return err
		}
		if err := nativeFanout.publish(server.Id{}, payload.nativeFacets); err != nil {
			return err
		}
		if nativeFanout.publishCapability != nil && payload.nativeCapabilityFacets != nil {
			if err := nativeFanout.publishCapability(server.Id{}, payload.nativeCapabilityFacets); err != nil {
				return err
			}
		}
	}
	for _, clientLocationId := range unchangedClientLocationIds {
		if err := emit(clientScoreRedisSet{
			key:   keys.alias(clientLocationId),
			value: []byte(clientScoreAliasBaselineValue),
		}); err != nil {
			return err
		}
		if nativeFanout != nil {
			if err := nativeFanout.alias(clientLocationId); err != nil {
				return err
			}
			if nativeFanout.aliasCapability != nil && payload.nativeCapabilityFacets != nil {
				if err := nativeFanout.aliasCapability(clientLocationId); err != nil {
					return err
				}
			}
		}
	}
	for _, clientLocationId := range changedClientLocationIds {
		activeClientScores := filterClientScoresByNetworkWithMetrics(
			clientScores,
			excludeLocationNetworkIds[clientLocationId],
			metrics,
		)
		payload := encode(activeClientScores)
		if err := emitPayload([]server.Id{clientLocationId}, payload); err != nil {
			return err
		}
		if nativeFanout != nil {
			if err := emit(clientScoreRedisSet{flush: true}); err != nil {
				return err
			}
			if err := nativeFanout.publish(clientLocationId, payload.nativeFacets); err != nil {
				return err
			}
			if nativeFanout.publishCapability != nil && payload.nativeCapabilityFacets != nil {
				if err := nativeFanout.publishCapability(clientLocationId, payload.nativeCapabilityFacets); err != nil {
					return err
				}
			}
		}
		if err := emit(clientScoreRedisSet{
			key:   keys.alias(clientLocationId),
			value: []byte(clientScoreAliasCallerValue),
		}); err != nil {
			return err
		}
	}
	return nil
}

// selectClientScorePayload resolves one alias-aware read. Missing/unknown
// aliases deliberately preserve the legacy caller-key behavior. If a baseline
// alias races a missing/evicted baseline value, the caller payload is the safe
// fallback because it preserves exclusions.
func selectClientScorePayload(
	clientLocationId server.Id,
	aliasBytes []byte,
	callerBytes []byte,
	baselineBytes []byte,
) (effectiveClientLocationId server.Id, payload []byte) {
	if clientLocationId != (server.Id{}) &&
		string(aliasBytes) == clientScoreAliasBaselineValue &&
		0 < len(baselineBytes) {
		return server.Id{}, baselineBytes
	}
	return clientLocationId, callerBytes
}

func clientScoreCommandBytes(cmd *redis.StringCmd) []byte {
	if cmd == nil {
		return nil
	}
	value, _ := cmd.Bytes()
	return value
}

func transientClientScoreExportError(err error) bool {
	if err == nil {
		return false
	}
	// Pool exhaustion is local backpressure. Retrying it in-place adds more
	// demand to the same saturated pool, matching server.Redis's fail-fast
	// rule for this class.
	if strings.Contains(err.Error(), "redis: connection pool timeout") {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	message := err.Error()
	for _, marker := range []string{
		"i/o timeout",
		"connection reset by peer",
		"cannot assign requested address",
		"redis: client is closed",
		"CLUSTERDOWN",
		"LOADING",
		"READONLY",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// runClientScoreExportStream is the deterministic bounded-working-set and
// retry core. Produce cannot get past either the command-count or payload-byte
// budget ahead of execBatch: a full batch is synchronously written and cleared
// before emit returns. SET is idempotent and every value carries the same ttl, so retrying
// exactly the failed chunk is safe; successful earlier chunks are deliberately
// not replayed. retryWait is injected so tests never depend on wall-clock
// sleeps.
func runClientScoreExportStream(
	ctx context.Context,
	batchSize int,
	maxBatchBytes int,
	maxAttempts int,
	produce clientScoreExportProduce,
	execBatch clientScoreExportBatchExec,
	retryWait clientScoreExportRetryWait,
) error {
	if batchSize <= 0 || maxBatchBytes <= 0 || maxAttempts <= 0 || produce == nil || execBatch == nil || retryWait == nil {
		return fmt.Errorf("client score export requires positive batch size, byte budget, and attempts")
	}
	batch := make([]clientScoreRedisSet, 0, batchSize)
	batchBytes := 0
	batchIndex := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		batchIndex++
		var err error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			err = execBatch(batch)
			if err == nil {
				break
			}
			if !transientClientScoreExportError(err) || attempt == maxAttempts {
				return fmt.Errorf("client score export batch %d attempt %d/%d: %w", batchIndex, attempt, maxAttempts, err)
			}
			if waitErr := retryWait(ctx, attempt); waitErr != nil {
				return waitErr
			}
		}
		// Release every encoded payload before produce resumes. Re-slicing alone
		// leaves the old []byte references in the backing array and lets a short
		// tail retain almost a full prior batch until the worker exits.
		clear(batch)
		batch = batch[:0]
		batchBytes = 0
		return nil
	}
	emit := func(set clientScoreRedisSet) error {
		// Native snapshot publication has its own bounded stream. Release the
		// legacy tail before entering it, never retain two payload budgets.
		if set.flush {
			if set.key != "" || len(set.value) != 0 {
				return fmt.Errorf("client score export barrier contains a payload")
			}
			return flush()
		}
		setBytes := set.retainedBytes()
		// Count and bytes are independent guards. Encoded samples vary with
		// provider population, so a 512-command batch alone is not a bounded
		// working set. Flush before adding a value that would cross the byte
		// budget. One individually oversized value is unavoidable, but is sent
		// alone immediately instead of being combined with other payloads.
		if 0 < len(batch) && (maxBatchBytes-batchBytes < setBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, set)
		batchBytes += setBytes
		if len(batch) == batchSize || maxBatchBytes <= batchBytes {
			return flush()
		}
		return nil
	}
	if err := produce(emit); err != nil {
		return err
	}
	return flush()
}

// runClientScoreExportBatches retains the slice-based seam for focused retry
// tests and small callers. Production uses the streaming producer below, so a
// whole caller-location export is never materialized at once.
func runClientScoreExportBatches(
	ctx context.Context,
	sets []clientScoreRedisSet,
	batchSize int,
	maxBatchBytes int,
	maxAttempts int,
	execBatch clientScoreExportBatchExec,
	retryWait clientScoreExportRetryWait,
) error {
	return runClientScoreExportStream(
		ctx,
		batchSize,
		maxBatchBytes,
		maxAttempts,
		func(emit func(clientScoreRedisSet) error) error {
			for _, set := range sets {
				if err := emit(set); err != nil {
					return err
				}
			}
			return nil
		},
		execBatch,
		retryWait,
	)
}

// Refuse a command that expired while queued before touching a newer value.
// Redis SET PXAT alone deletes that value when its deadline is already past.
const clientScoreExportSetScript = `
local expiresAt = tonumber(ARGV[2])
local now = redis.call('TIME')
if not expiresAt or expiresAt <= tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000) then
  return redis.error_reply('client score export expired')
end
return redis.call('SET', KEYS[1], ARGV[1], 'PXAT', expiresAt)
`

// Sent by digest; a node that lost the script gets the text once.
var clientScoreExportSetRedisScript = server.NewRedisScript("client_score_export_set", clientScoreExportSetScript)

// Publishes each value and its deadline atomically, rejecting expired exports.
func writeClientScoreRedisStream(ctx context.Context, r server.RedisClient, ttl time.Duration, produce clientScoreExportProduce) error {
	settings := defaultClientScoreExportSettings()
	expiresAt := clientScoreExportExpiresAt(ctx)
	modernExpiresAt := expiresAt
	if modernExpiresAt.IsZero() {
		modernExpiresAt = server.NowUtc().Add(ttl)
	}
	return runClientScoreExportStream(
		ctx,
		settings.batchSize,
		settings.batchBytes,
		settings.maxAttempts,
		produce,
		func(batch []clientScoreRedisSet) error {
			if !expiresAt.IsZero() && !server.NowUtc().Before(expiresAt) {
				return fmt.Errorf("client score export expired")
			}
			span := updateClientScoresPhaseMetrics.start(updateClientScoresPhaseCacheWrite)
			defer span.finish()
			for _, set := range batch {
				if set.modernBegin {
					if err := set.modernPublication.prepare(ctx, r); err != nil {
						return err
					}
				}
			}
			// The scripts go by digest. A call that meets a node without its
			// script is sent again as text after the rest of the batch; that
			// reorders nothing that depends on it, because the dirty owners, the
			// payloads and the commits are flushed as separate batches.
			modernCommands := []*redis.Cmd{}
			commands, err := server.RedisPipelinedWithScripts(ctx, r, func(pipe *server.RedisScriptPipeline) error {
				batchBytes := 0
				for _, set := range batch {
					batchBytes += set.retainedBytes()
					if set.modernPublication != nil {
						modernCommands = append(modernCommands, set.modernPublication.queue(ctx, pipe, set, modernExpiresAt))
					} else if expiresAt.IsZero() {
						pipe.Set(ctx, set.key, set.value, ttl)
					} else {
						pipe.RunScript(ctx, clientScoreExportSetRedisScript, []string{set.key}, set.value, expiresAt.UnixMilli())
					}
				}
				updateClientScoresPhaseMetrics.addWork(updateClientScoresPhaseCacheWrite, len(batch), batchBytes)
				return nil
			})
			for _, command := range commands {
				if command.Err() != nil {
					return command.Err()
				}
			}
			if err != nil {
				return err
			}
			for _, command := range modernCommands {
				if err := checkClientScoreModernWrite(command); err != nil {
					return err
				}
			}
			return nil
		},
		func(ctx context.Context, failedAttempt int) error {
			timer := time.NewTimer(time.Duration(failedAttempt) * settings.retryDelay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
	)
}

func clientScoreAliasReady(ctx context.Context) (ready bool, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, clientScoreAliasReadyKey).Result()
		if err == redis.Nil {
			return
		}
		if err != nil {
			returnErr = err
			return
		}
		ready = value == clientScoreAliasBaselineValue
	})
	return
}

func markClientScoreAliasReady(ctx context.Context) (returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		returnErr = r.Set(ctx, clientScoreAliasReadyKey, clientScoreAliasBaselineValue, 0).Err()
	})
	return
}

func clientScoreProviderEligibilityReady(ctx context.Context) (ready bool, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, clientScoreProviderEligibilityReadyKey).Result()
		if err == redis.Nil {
			return
		}
		if err != nil {
			returnErr = err
			return
		}
		ready = value == clientScoreProviderEligibilityReadyValue
	})
	return
}

func markClientScoreProviderEligibilityReady(ctx context.Context) (returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		returnErr = r.Set(ctx, clientScoreProviderEligibilityReadyKey, clientScoreProviderEligibilityReadyValue, 0).Err()
	})
	return
}

func clientScoreIpFamilyReady(ctx context.Context) (ready bool, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, clientScoreIpFamilyReadyKey).Result()
		if err == redis.Nil {
			return
		}
		if err != nil {
			returnErr = err
			return
		}
		ready = value == clientScoreIpFamilyReadyValue
	})
	return
}

func markClientScoreIpFamilyReady(ctx context.Context) (returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		returnErr = r.Set(ctx, clientScoreIpFamilyReadyKey, clientScoreIpFamilyReadyValue, 0).Err()
	})
	return
}

func init() {
	resetCountryCodeLocationIds()
	server.OnReset(func() {
		resetCountryCodeLocationIds()
	})
	server.OnWarmup(server.WarmupTargetCountryLocations, func() {
		countryCodeLocationIds()
	})

	server.OnReset(func() {
		resetLocationDirectory()
	})
	server.OnWarmup(server.WarmupTargetLocationDirectory, func() {
		loadLocationDirectory()
	})
}

func resetCountryCodeLocationIds() {
	countryCodeLocationIds = sync.OnceValue(func() map[string]server.Id {
		ctx := context.Background()

		countryCodeLocationIds := map[string]server.Id{}

		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					country_code,
					location_id
				FROM location
				WHERE
					location_type = 'country'
				`,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var countryCode string
					var locationId server.Id
					server.Raise(result.Scan(
						&countryCode,
						&locationId,
					))
					countryCode = strings.ToLower(countryCode)
					countryCodeLocationIds[countryCode] = locationId
				}
			})
		})

		return countryCodeLocationIds
	})
}

// country code is lowercase
var countryCodeLocationIds func() map[string]server.Id

type locationDirectoryEntry struct {
	Name         string
	CountryCode  string
	LocationType LocationType
	Latitude     *float64
	Longitude    *float64
	// the region and country the location's row names, which the location
	// fallback climbs to (network_client_location_fallback.go). nil past the
	// row's granularity: a country row has no region.
	RegionLocationId  *server.Id
	CountryLocationId *server.Id
	// the ids of the rows merged into this one (location_merge_model.go)
	MergedLocationIds []server.Id
}

type locationDirectorySnapshot struct {
	entries map[server.Id]*locationDirectoryEntry
	// the entry each merged id leads to, from the entries' MergedLocationIds
	keptLocationIds map[server.Id]server.Id
	loadTime        time.Time
}

// Each reset installs a unique non-zero-sized token. A loader may publish only
// while its captured token is still current, and may clear only its own loading
// claim. This matters when Reset replaces the database/redis resources while a
// non-blocking directory refresh from the previous environment is still in
// flight: the previous bool allowed that old refresh to overwrite the new
// snapshot and to clear a newer refresh's claim after reset.
type locationDirectoryGeneration struct {
	marker byte
	ctx    context.Context
	cancel context.CancelFunc
}

type locationDirectoryState struct {
	generation  atomic.Pointer[locationDirectoryGeneration]
	loading     atomic.Pointer[locationDirectoryGeneration]
	snapshot    atomic.Pointer[locationDirectorySnapshot]
	publishLock sync.Mutex
}

func newLocationDirectoryState() *locationDirectoryState {
	state := &locationDirectoryState{}
	state.reset()
	return state
}

func (self *locationDirectoryState) reset() {
	generationCtx, generationCancel := context.WithCancel(context.Background())
	generation := &locationDirectoryGeneration{
		ctx:    generationCtx,
		cancel: generationCancel,
	}

	// Cancel the old generation before replacing it. Every external operation
	// carries that context, so an old loader cannot move from a cache miss into
	// the replacement environment's Redis or PostgreSQL resources after reset.
	// Cancellation is process-local and non-blocking; no external operation is
	// performed while this lock is held.
	self.publishLock.Lock()
	defer self.publishLock.Unlock()

	if previous := self.generation.Load(); previous != nil {
		previous.cancel()
	}
	self.generation.Store(generation)
	self.snapshot.Store(nil)
	self.loading.Store(nil)
}

func (self *locationDirectoryState) startLoad() (*locationDirectoryGeneration, bool) {
	// Pair the claim with reset's generation/loading swap. This path runs only
	// on a missing or 30-minute-stale snapshot, so the short lock is not on the
	// steady-state request path.
	self.publishLock.Lock()
	defer self.publishLock.Unlock()

	generation := self.generation.Load()
	if generation == nil || generation.ctx.Err() != nil || !self.loading.CompareAndSwap(nil, generation) {
		return nil, false
	}
	return generation, true
}

func (self *locationDirectoryState) finishLoad(generation *locationDirectoryGeneration) {
	// An old generation must not clear a newer generation's in-flight claim.
	self.loading.CompareAndSwap(generation, nil)
}

func (self *locationDirectoryState) current(generation *locationDirectoryGeneration) bool {
	return generation != nil && generation.ctx.Err() == nil && self.generation.Load() == generation
}

func (self *locationDirectoryState) publish(
	generation *locationDirectoryGeneration,
	entries map[server.Id]*locationDirectoryEntry,
) bool {
	keptLocationIds := map[server.Id]server.Id{}
	for locationId, entry := range entries {
		for _, mergedLocationId := range entry.MergedLocationIds {
			keptLocationIds[mergedLocationId] = locationId
		}
	}

	self.publishLock.Lock()
	defer self.publishLock.Unlock()

	if !self.current(generation) {
		return false
	}
	self.snapshot.Store(&locationDirectorySnapshot{
		entries:         entries,
		keptLocationIds: keptLocationIds,
		loadTime:        server.NowUtc(),
	})
	return true
}

// refresh matches the `clientLocationKey` ttl
const locationDirectoryStaleAfter = 30 * time.Minute

var currentLocationDirectory = newLocationDirectoryState()

func resetLocationDirectory() {
	currentLocationDirectory.reset()
}

// the current location directory without blocking the caller.
// nil until the first load completes (callers omit locations), and a stale
// snapshot is served while a single background reload runs.
func locationDirectory() map[server.Id]*locationDirectoryEntry {
	snapshot := currentLocationDirectory.snapshot.Load()
	if snapshot == nil || locationDirectoryStaleAfter <= time.Since(snapshot.loadTime) {
		if generation, started := currentLocationDirectory.startLoad(); started {
			go connect.HandleError(func() {
				defer currentLocationDirectory.finishLoad(generation)
				loadLocationDirectoryForGeneration(generation)
			})
		}
	}
	if snapshot == nil {
		return nil
	}
	return snapshot.entries
}

// locationDirectoryRedisKey shares one computed directory across the fleet.
// The query behind it scans the whole ~53M-row reliability table, and every
// process used to run it independently on its own staleness timer: ~1,550
// executions per 48h, ~2% of all db time, to produce the same ~9k rows each
// time (2026-08-11 audit). The ttl is the same staleness bound the per-process
// snapshot already had, so nothing is served staler than before — the scan is
// just paid once per window for the fleet instead of once per process.
//
// v2 rows carry each location's region and country, which the location
// fallback climbs to, and v3 rows the ids that were merged into each location.
// The key changed with them, so a process from before them, which shares the
// old key, cannot publish a window of rows without them that the processes
// after read. The old key lapses with its ttl.
const locationDirectoryRedisKey = "location_directory_v3"

// locationDirectoryRow is the wire form of one directory entry. The directory is
// keyed by location id in memory, but server.Id implements MarshalJSON and not
// MarshalText, so it cannot be a json map key — the cache carries a list and the
// map is rebuilt on read.
type locationDirectoryRow struct {
	LocationId        server.Id    `json:"location_id"`
	Name              string       `json:"name"`
	CountryCode       string       `json:"country_code"`
	LocationType      LocationType `json:"location_type,omitempty"`
	Latitude          *float64     `json:"latitude,omitempty"`
	Longitude         *float64     `json:"longitude,omitempty"`
	RegionLocationId  *server.Id   `json:"region_location_id,omitempty"`
	CountryLocationId *server.Id   `json:"country_location_id,omitempty"`
	MergedLocationIds []server.Id  `json:"merged_location_ids,omitempty"`
}

// getLocationDirectoryCache reads the fleet-shared directory, or nil on miss.
// A redis failure is a miss, not an error: the caller falls back to querying pg,
// which is exactly the pre-cache behavior.
func getLocationDirectoryCache(ctx context.Context) map[server.Id]*locationDirectoryEntry {
	var entries map[server.Id]*locationDirectoryEntry
	server.Redis(ctx, func(r server.RedisClient) {
		rowsJson, err := r.Get(ctx, locationDirectoryRedisKey).Result()
		if err != nil {
			// miss, or redis is unavailable; fall back to pg
			return
		}
		rows := []*locationDirectoryRow{}
		if err := json.Unmarshal([]byte(rowsJson), &rows); err != nil {
			glog.V(1).Infof("[nclm]location directory cache decode err = %v\n", err)
			return
		}
		entries = map[server.Id]*locationDirectoryEntry{}
		for _, row := range rows {
			entries[row.LocationId] = &locationDirectoryEntry{
				Name:              row.Name,
				CountryCode:       row.CountryCode,
				LocationType:      row.LocationType,
				Latitude:          row.Latitude,
				Longitude:         row.Longitude,
				RegionLocationId:  row.RegionLocationId,
				CountryLocationId: row.CountryLocationId,
				MergedLocationIds: row.MergedLocationIds,
			}
		}
	})
	return entries
}

func setLocationDirectoryCache(
	ctx context.Context,
	entries map[server.Id]*locationDirectoryEntry,
	ttl time.Duration,
) {
	rows := make([]*locationDirectoryRow, 0, len(entries))
	for locationId, entry := range entries {
		rows = append(rows, &locationDirectoryRow{
			LocationId:        locationId,
			Name:              entry.Name,
			CountryCode:       entry.CountryCode,
			LocationType:      entry.LocationType,
			Latitude:          entry.Latitude,
			Longitude:         entry.Longitude,
			RegionLocationId:  entry.RegionLocationId,
			CountryLocationId: entry.CountryLocationId,
			MergedLocationIds: entry.MergedLocationIds,
		})
	}
	rowsJson, err := json.Marshal(rows)
	if err != nil {
		glog.V(1).Infof("[nclm]location directory cache encode err = %v\n", err)
		return
	}
	server.Redis(ctx, func(r server.RedisClient) {
		if err := r.Set(ctx, locationDirectoryRedisKey, string(rowsJson), ttl).Err(); err != nil {
			// the directory is still usable in-process; the next loader just
			// pays the query again
			glog.V(1).Infof("[nclm]location directory cache write err = %v\n", err)
		}
	})
}

func loadLocationDirectory() {
	loadLocationDirectoryForGeneration(currentLocationDirectory.generation.Load())
}

func loadLocationDirectoryForGeneration(generation *locationDirectoryGeneration) {
	loadLocationDirectoryForGenerationWith(
		currentLocationDirectory,
		generation,
		getLocationDirectoryCache,
		queryLocationDirectory,
		setLocationDirectoryCache,
	)
}

func loadLocationDirectoryForGenerationWith(
	state *locationDirectoryState,
	generation *locationDirectoryGeneration,
	readShared func(context.Context) map[server.Id]*locationDirectoryEntry,
	readDatabase func(context.Context) map[server.Id]*locationDirectoryEntry,
	writeShared func(context.Context, map[server.Id]*locationDirectoryEntry, time.Duration),
) {
	if !state.current(generation) {
		return
	}
	ctx := generation.ctx

	entries := readShared(ctx)
	if !state.current(generation) {
		return
	}
	publishShared := false
	if entries == nil {
		entries = readDatabase(ctx)
		publishShared = true
	}
	if !state.publish(generation, entries) {
		return
	}
	// The local immutable snapshot is available before the optional shared
	// cache write. A slow Redis write therefore cannot block stale/nil readers
	// or reset; reset cancellation stops it before replacement resources exist.
	if publishShared && state.current(generation) {
		writeShared(ctx, entries, locationDirectoryStaleAfter)
	}
}

func queryLocationDirectory(ctx context.Context) map[server.Id]*locationDirectoryEntry {
	entries := map[server.Id]*locationDirectoryEntry{}

	server.Db(ctx, func(conn server.PgConn) {
		// The seeded city list can be ~10^6 rows, so bound the directory to
		// locations referenced by providers that are usable now. Historical
		// disconnected rows dominate this table (~58M on main) but cannot appear
		// in a current provider result; excluding them lets the existing
		// (valid,connected,client_id) index drive a tiny materialized set.
		//
		// The referenced set is collected as DISTINCT (city, region, country)
		// TRIPLES in a single pass, then unnested. Selecting each column's
		// DISTINCT separately and UNIONing them reads the same table three
		// times — the planner runs three independent parallel seq scans, which
		// measured 3x the buffers and ~3.5x the cpu of this shape (2026-08-11).
		// The triple set is tiny (~7.8k rows against ~53M scanned), so the
		// unnest above it is free; unnesting the three columns per ROW instead
		// would push ~159M rows through the function scan and cost far more
		// than the scan it saves.
		result, err := conn.Query(
			ctx,
			`
			SELECT
				location.location_id,
				location.location_name,
				location.country_code,
				location.location_type,
				location.latitude,
				location.longitude,
				location.region_location_id,
				location.country_location_id
			FROM location
			WHERE location.location_id IN (
				SELECT DISTINCT loc.id
					FROM (
						SELECT DISTINCT
							city_location_id AS c,
							region_location_id AS r,
							country_location_id AS n
						FROM network_client_location_reliability
						WHERE
							network_client_location_reliability.valid = true AND
							network_client_location_reliability.connected = true
					) triples
				CROSS JOIN LATERAL unnest(ARRAY[triples.c, triples.r, triples.n]) AS loc(id)
				WHERE loc.id IS NOT NULL
			)
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var locationId server.Id
				entry := &locationDirectoryEntry{}
				// the hierarchy columns are null past a row's granularity, and
				// server.Id.Scan errors on a nil source, so they scan through
				// pointers
				server.Raise(result.Scan(
					&locationId,
					&entry.Name,
					&entry.CountryCode,
					&entry.LocationType,
					&entry.Latitude,
					&entry.Longitude,
					&entry.RegionLocationId,
					&entry.CountryLocationId,
				))
				entry.CountryCode = strings.ToLower(entry.CountryCode)
				entries[locationId] = entry
			}
		})
		addMergedLocationIds(ctx, conn, entries)
	})

	return entries
}

const StrongPrivacyLaws = "Strong Privacy Laws and Internet Freedom"

// The canonical place list the seeder reads
// (connect/GEOMAP.md §4.1). server/cli/geolite2export writes it into the dated
// directory of the GeoLite2 database it is exported from, and the deploy
// flattens that directory as it does for the database.
const placesResource = "mmdb/places.yml"

// called from db_migrations to add default locations and groups
//
// Countries, regions and cities come from the canonical place list and are
// matched, created and refreshed by geoname id (connect/GEOMAP.md §4.2): a row
// seeded from the old city list, or created by a lookup before geoname ids, is
// matched by name and gets its id filled in, and nothing is deleted. Every
// country is seeded. `cityLimit` caps the cities -- 0 for none, negative for
// every city -- taken in the list's order, so a limited run seeds the same
// cities every time; each city's region is created with it.
func AddDefaultLocations(ctx context.Context, cityLimit int) {
	// The process's list, loaded here unless a use before this loaded it: the
	// seeded rows and every stored row are resolved against it
	// (location_match.go), and every later use in this process shares this
	// one copy. A deployment without one cannot seed, and panics rather than
	// seeding nothing.
	names, err := currentLocationPlaceNamesLoad().get()
	if err != nil {
		panic(err)
	}
	places := names.places

	createCountry := func(country *geo.Country) {
		location := &Location{
			LocationType:     LocationTypeCountry,
			Country:          country.Name,
			CountryCode:      country.Code,
			CountryGeonameId: country.GeonameId,
		}
		if location.Country == "" {
			if _, ok := resolveCountryName(country.Code); !ok {
				// nothing names it, and no row is stored without a name
				glog.Infof("[loc]skip unnamed country %s\n", country.Code)
				return
			}
		}
		seedLocation(ctx, location)
	}

	// exact is the first pass: the city is seeded only when its geoname id or
	// its exact name finds a row, and false is returned otherwise
	createCity := func(place *geo.Place, exact bool) bool {
		location := &Location{
			LocationType:    LocationTypeCity,
			City:            place.City,
			Region:          place.Region,
			CountryCode:     place.CountryCode,
			Latitude:        place.Latitude,
			Longitude:       place.Longitude,
			Timezone:        place.TimeZone,
			CityGeonameId:   place.GeonameId,
			RegionGeonameId: place.RegionGeonameId,
		}
		if country := places.Country(place.CountryCode); country != nil {
			location.Country = country.Name
			location.CountryGeonameId = country.GeonameId
		}
		if exact {
			return seedLocationExactly(ctx, location)
		}
		seedLocation(ctx, location)
		return true
	}

	// a location-group member takes the place list's ids where the list has
	// the place, so it resolves to the seeded row by id
	withPlaceGeonameIds := func(location *Location) *Location {
		if country := places.Country(location.CountryCode); country != nil && location.CountryGeonameId == 0 {
			location.CountryGeonameId = country.GeonameId
		}
		if location.Region != "" && location.RegionGeonameId == 0 {
			location.RegionGeonameId = places.RegionGeonameId(location.CountryCode, location.Region)
		}
		return location
	}

	createLocationGroup := func(promoted bool, name string, members ...any) {
		// member can be a country code, Location, or *Location,

		memberLocationIds := []server.Id{}

		var add func(member any)
		add = func(member any) {
			switch v := member.(type) {
			case []any:
				for _, a := range v {
					add(a)
				}
			case string:
				// country code
				//
				// The name MUST be resolved here. This branch used to build a
				// `&Location{LocationType: LocationTypeCountry, CountryCode: v}`
				// with no `Country` at all, and `CreateLocation` writes
				// `location_name` from `Country` -- so every country reachable
				// only through a location group (i.e. every code below that
				// the deployment's country list did not name) was inserted with
				// an empty name. That single omission produced 161 blank-named
				// country rows on the live beta deployment. The place list names
				// every country GeoLite2 knows, and the ISO table the rest.
				countryCode := strings.ToLower(v)
				location := &Location{
					LocationType: LocationTypeCountry,
					CountryCode:  countryCode,
				}
				if country := places.Country(countryCode); country != nil && country.Name != "" {
					location.Country = country.Name
					location.CountryGeonameId = country.GeonameId
				} else if country, ok := resolveCountryName(countryCode); ok {
					location.Country = country
				} else {
					// deliberately fatal: the member lists below are hardcoded
					// country codes, so an unresolvable one is a typo in this
					// file, not a data condition to tolerate.
					panic(fmt.Errorf(
						"location group \"%s\" member \"%s\" is not a known country code",
						name,
						v,
					))
				}
				CreateLocation(ctx, location)
				memberLocationIds = append(memberLocationIds, location.LocationId)
			case Location:
				CreateLocation(ctx, withPlaceGeonameIds(&v))
				memberLocationIds = append(memberLocationIds, v.LocationId)
			case *Location:
				CreateLocation(ctx, withPlaceGeonameIds(v))
				memberLocationIds = append(memberLocationIds, v.LocationId)
			}
		}
		for _, member := range members {
			add(member)
		}

		locationGroup := &LocationGroup{
			Name:              name,
			Promoted:          promoted,
			MemberLocationIds: memberLocationIds,
		}
		CreateLocationGroup(ctx, locationGroup)
	}

	func() {
		// countries
		countries := places.Countries()
		for i, country := range countries {
			glog.Infof("[loc][%d/%d] %s, %s\n", i+1, len(countries), country.Code, country.Name)
			createCountry(country)
		}
	}()

	func() {
		// cities, in two passes: first every city that its geoname id or a
		// stored row anchored to it finds, then the rest, which adopt a row
		// that resolves to them loosely or are created. Resolution already
		// keeps one city from taking another's row; the order keeps every
		// exact match settled before any loose one is considered.
		cityCount := places.CityCount()
		if 0 <= cityLimit {
			cityCount = min(cityCount, cityLimit)
		}
		unmatched := []*geo.Place{}
		cityIndex := 0
		for place := range places.Cities() {
			if cityCount <= cityIndex {
				break
			}
			cityIndex += 1
			glog.Infof("[loc][%d/%d] %s, %s, %s\n", cityIndex, cityCount, place.CountryCode, place.Region, place.City)
			if !createCity(place, true) {
				unmatched = append(unmatched, place)
			}
		}
		for i, place := range unmatched {
			glog.Infof("[loc][%d/%d unmatched] %s, %s, %s\n", i+1, len(unmatched), place.CountryCode, place.Region, place.City)
			createCity(place, false)
		}
	}()

	// values can be country code or *Location
	eu := []any{
		"at",
		"be",
		"bg",
		"hr",
		"cy",
		"cz",
		"dk",
		"ee",
		"fi",
		"fr",
		"de",
		"gr",
		"hu",
		"ie",
		"it",
		"lv",
		"lt",
		"lu",
		"mt",
		"nl",
		"pl",
		"pt",
		"ro",
		"sk",
		"si",
		"es",
		"se",
	}
	nordic := []any{
		"dk",
		"fi",
		"is",
		"no",
		"se",
	}

	customRegions := map[string][]any{
		// https://www.gov.uk/eu-eea
		"European Union (EU)": eu,
		"Nordic":              nordic,
		StrongPrivacyLaws: []any{
			// all EU/EEA countries adhere to the General Data Protection Regulation (GDPR), which establishes a globally recognized high standard for individual privacy and data rights
			// Strong national framework complementing GDPR, good overall human rights ranking.
			"at",
			// Adheres to GDPR, central location for many EU institutions with strong historical focus on privacy.
			"be",
			// High ranking in civil liberties and democratic institutions.
			"cz",
			// Consistently ranked globally for strong democracy, civil liberties, and robust privacy culture (Nordic model/GDPR).
			"dk",
			// Highly digitized state with a strong emphasis on digital freedom, transparency, and data protection via the GDPR.
			"ee",
			// Consistently ranked globally for human rights, democracy, and strong national privacy laws (Data Protection Act) supplementing GDPR.
			"fi",
			// Strong independent supervisory authority (CNIL) and firm commitment to the GDPR framework.
			"fr",
			// The strongest national legal tradition of data protection (Informational Self-Determination) which led to the GDPR; Bundesdatenschutzgesetz (BDSG) reinforces privacy protections.
			"de",
			// As the main establishment for many global tech companies, the Data Protection Commission (DPC) has a central role in GDPR enforcement.
			"ie",
			// Part of the EEA, adhering to GDPR, and consistently ranked top globally for human rights and press freedom.
			"is",
			// Strong privacy law tradition and active national data protection authority (Garante).
			"it",
			// High ranking in political rights and civil liberties, strong adherence to GDPR.
			"lt",
			// Active role in EU policy and GDPR compliance, high economic stability.
			"lu",
			// High ranking in civil liberties and democracy, with an independent and active data protection authority.
			"nl",
			// Part of the EEA, adhering to GDPR, and consistently ranked top globally for human rights and rule of law.
			"no",
			// High ranking in civil liberties and strong adherence to GDPR.
			"pt",
			// Highly active in GDPR enforcement (highest number of fines in EU), strong focus on citizen data protection.
			"es",
			// Consistently ranked globally for human rights, transparency, and robust privacy culture (Nordic model/GDPR).
			"se",

			// these countries also rank high in privacy, human rights, and internet freedom
			"ch",
			"jp",
			"ca",
			"kr",
			"nz",
			"ar",
			"br",
			"sg",

			// Within the US, since there is no national privacy law, strong privacy is at the state level
			// https://www.ncsl.org/technology-and-communication/state-laws-related-to-digital-privacy
			// https://pro.bloomberglaw.com/insights/privacy/state-privacy-legislation-tracker
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "California",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Colorado",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Connecticut",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Delaware",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Maryland",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Minnesota",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Oregon",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Virginia",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Texas",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "New Hampshire",
				Country:      "United States",
				CountryCode:  "us",
			},
			&Location{
				LocationType: LocationTypeRegion,
				Region:       "Montana",
				Country:      "United States",
				CountryCode:  "us",
			},
		},
	}
	for name, members := range customRegions {
		// server.Logger().Printf("Create promoted group %s\n", name)
		createLocationGroup(false, name, members...)
	}

	// subregions
	// https://en.wikipedia.org/wiki/Subregion
	unSubregions := map[string][]any{
		// https://en.wikipedia.org/wiki/United_Nations_geoscheme_for_Africa
		"Northern Africa": []any{
			"dz",
			"eg",
			"ly",
			"ma",
			"sd",
			"tn",
			"eh",
		},
		"Eastern Africa": []any{
			"io",
			"bi",
			"km",
			"dj",
			"er",
			"et",
			"tf",
			"ke",
			"mg",
			"mw",
			"mu",
			"yt",
			"mz",
			"re",
			"rw",
			"sc",
			"so",
			"ss",
			"ug",
			"tz",
			"zw",
		},
		"Central Africa": []any{
			"ao",
			"cm",
			"cf",
			"td",
			"cg",
			"cd",
			"gq",
			"ga",
			"st",
		},
		"Southern Africa": []any{
			"bw",
			"sz",
			"ls",
			"na",
			"za",
		},
		"Western Africa": []any{
			"bj",
			"bf",
			"cv",
			"ci",
			"gm",
			"gh",
			"gn",
			"gw",
			"lr",
			"ml",
			"mr",
			"ne",
			"ng",
			"sh",
			"sn",
			"sl",
			"tg",
		},

		// https://en.wikipedia.org/wiki/United_Nations_geoscheme_for_Asia
		"Central Asia": []any{
			"kz",
			"kg",
			"tj",
			"tm",
			"uz",
		},
		"Eastern Asia": []any{
			"cn",
			"hk",
			"mo",
			"kp",
			"jp",
			"mn",
			"kr",
		},
		"Southeastern Asia": []any{
			"bn",
			"kh",
			"id",
			"la",
			"my",
			"mm",
			"ph",
			"sg",
			"th",
			"tl",
			"vn",
		},
		"Southern Asia": []any{
			"af",
			"bd",
			"bt",
			"in",
			"ir",
			"mv",
			"np",
			"pk",
			"lk",
		},
		"Western Asia": []any{
			"am",
			"az",
			"bh",
			"cy",
			"ge",
			"iq",
			"il",
			"jo",
			"kw",
			"lb",
			"om",
			"qa",
			"sa",
			"ps",
			"sy",
			"tr",
			"ae",
			"ye",
		},

		// https://en.wikipedia.org/wiki/United_Nations_geoscheme_for_Europe
		"Eastern Europe": []any{
			"by",
			"bg",
			"cz",
			"hu",
			"pl",
			"md",
			"ro",
			"ru",
			"sk",
			"ua",
		},
		"Northern Europe": []any{
			"ax",
			"dk",
			"ee",
			"fo",
			"fi",
			"is",
			"ie",
			"im",
			"lv",
			"lt",
			"no",
			"sj",
			"se",
			"gb",
		},
		"Southern Europe": []any{
			"al",
			"ad",
			"ba",
			"hr",
			"gi",
			"gr",
			"va",
			"it",
			"mt",
			"me",
			"mk",
			"pt",
			"sm",
			"rs",
			"si",
			"es",
		},
		"Western Europe": []any{
			"at",
			"be",
			"fr",
			"de",
			"li",
			"lu",
			"mc",
			"nl",
			"ch",
		},

		// https://en.wikipedia.org/wiki/United_Nations_geoscheme_for_the_Americas
		"Caribbean": []any{
			"ai",
			"ag",
			"aw",
			"bs",
			"bb",
			"bq",
			"vg",
			"ky",
			"cu",
			"cw",
			"dm",
			"do",
			"gd",
			"gp",
			"ht",
			"jm",
			"mq",
			"ms",
			"pr",
			"bl",
			"kn",
			"lc",
			"mf",
			"vc",
			"sx",
			"tt",
			"tc",
			"vi",
		},
		"Central America": []any{
			"bz",
			"cr",
			"sv",
			"gt",
			"hn",
			"mx",
			"ni",
			"pa",
		},
		"South America": []any{
			"ar",
			"bo",
			"bv",
			"br",
			"cl",
			"co",
			"ec",
			"fk",
			"gf",
			"gy",
			"py",
			"pe",
			"gs",
			"sr",
			"uy",
			"ve",
		},
		"Northern America": []any{
			"bm",
			"ca",
			"gl",
			"pm",
			"us",
		},

		"Antarctica": []any{
			"aq",
		},
	}
	for name, members := range unSubregions {
		// server.Logger().Printf("Create group %s\n", name)
		createLocationGroup(false, name, members...)
	}

	// merge the rows that resolve to one place, the seeded ones included
	// (connect/GEOMAP.md §4.2); a refusal leaves the table as it is and the
	// seeding done
	if _, err := deduplicateLocations(ctx, names); err != nil {
		glog.Errorf("[loc]location de-duplication refused: %s\n", err)
	}
}

type LocationType = string

const (
	LocationTypeCity    LocationType = "city"
	LocationTypeRegion  LocationType = "region"
	LocationTypeCountry LocationType = "country"
)

type Location struct {
	LocationType      LocationType
	City              string
	Region            string
	Country           string
	CountryCode       string
	Continent         string
	ContinentCode     string
	LocationId        server.Id
	CityLocationId    server.Id
	RegionLocationId  server.Id
	CountryLocationId server.Id
	Latitude          float64
	Longitude         float64
	Timezone          string
	// The GeoNames ids GeoLite2 carries for the city, region and country
	// (connect/GEOMAP.md §4), the canonical key a place is matched on. Zero
	// when the location did not come from the database.
	CityGeonameId    uint32
	RegionGeonameId  uint32
	CountryGeonameId uint32
}

func (self *Location) GuessLocationType() (LocationType, error) {
	if self.City != "" {
		return LocationTypeCity, nil
	}
	if self.Region != "" {
		return LocationTypeRegion, nil
	}
	if self.CountryCode != "" {
		return LocationTypeCountry, nil
	}
	return "", fmt.Errorf("Unknown location type.")
}

func (self *Location) SearchStrings() []string {
	switch self.LocationType {
	case LocationTypeCity:
		return []string{
			fmt.Sprintf("%s, %s", self.City, self.Country),
			fmt.Sprintf("%s (%s)", self.City, self.CountryCode),
			fmt.Sprintf("%s, %s", self.City, self.Region),
		}
	case LocationTypeRegion:
		return []string{
			fmt.Sprintf("%s, %s", self.Region, self.Country),
			fmt.Sprintf("%s (%s)", self.Region, self.CountryCode),
		}
	default:
		return []string{
			fmt.Sprintf("%s (%s)", self.Country, self.CountryCode),
			fmt.Sprintf("%s", self.CountryCode),
		}
	}
}

func (self *Location) CountryLocation() (*Location, error) {
	return &Location{
		LocationType:      LocationTypeCountry,
		Country:           self.Country,
		CountryCode:       self.CountryCode,
		LocationId:        self.CountryLocationId,
		CountryLocationId: self.CountryLocationId,
	}, nil
}

func (self *Location) RegionLocation() (*Location, error) {
	switch self.LocationType {
	case LocationTypeCity, LocationTypeRegion:
		return &Location{
			LocationType:      LocationTypeRegion,
			Region:            self.Region,
			Country:           self.Country,
			CountryCode:       self.CountryCode,
			LocationId:        self.RegionLocationId,
			RegionLocationId:  self.RegionLocationId,
			CountryLocationId: self.CountryLocationId,
		}, nil
	default:
		return nil, fmt.Errorf("Cannot get region from %s.", self.LocationType)
	}
}

func (self *Location) CityLocation() (*Location, error) {
	switch self.LocationType {
	case LocationTypeCity:
		return &Location{
			LocationType:      LocationTypeCity,
			City:              self.City,
			Region:            self.Region,
			Country:           self.Country,
			CountryCode:       self.CountryCode,
			LocationId:        self.CityLocationId,
			CityLocationId:    self.CityLocationId,
			RegionLocationId:  self.RegionLocationId,
			CountryLocationId: self.CountryLocationId,
		}, nil
	default:
		return nil, fmt.Errorf("Cannot get city from %s.", self.LocationType)
	}
}

// resolveCountryName resolves the display name of an ISO-3166-1 alpha-2
// country code from the built-in ISO table.
//
// A deployment's names come from the canonical place list instead
// (connect/GEOMAP.md §4): AddDefaultLocations seeds every country GeoLite2
// names, under GeoLite2's name, and a country row is matched on its code, so a
// code-only location resolves to the seeded row and keeps that name (see
// countryLocationInTx). This table only names a country row that does not
// exist yet -- a location-group member on a database the seeder has not run
// on, or a location created before it.
//
// ok is false when the code is not in the table. Callers must NOT substitute
// the code for the name -- a location row named "cn" is the same bug wearing
// a different hat, just quieter.
func resolveCountryName(countryCode string) (string, bool) {
	code := strings.ToLower(countryCode)
	if len(code) != 2 {
		return "", false
	}
	return ISOCountryName(code)
}

// Finds or creates the rows of a location -- its country, its region and its
// city, as far as its type goes -- and replaces the location in place with the
// resolved one, whose ids, names and geoname ids are the stored rows'.
//
// A place from GeoLite2 carries GeoNames ids (connect/GEOMAP.md §4.2), which
// are matched before any name: a city already stored under its id resolves in
// one indexed read, whatever its row is named. A stored row that predates the
// ids is adopted, and gets the id filled in, when it resolves to the place by
// the rule of location_match.go -- its name anchors to the place in the
// canonical place list, or is within reach of that place alone -- or, when no
// place list is loaded, when its name is exactly the lookup's. A new row stores
// the id. A row that carries a different id is a different place, even under
// the same name; the newcomer's row takes the " (geoname <id>)" suffix the
// place list uses to tell such places apart. Rows are never deleted or moved.
func CreateLocation(ctx context.Context, location *Location) {
	createLocation(ctx, location, createLocationOptions{})
}

// CreateLocation for a place of the canonical place list (AddDefaultLocations).
// A row keyed by the place's geoname id -- matched on it, or given it here --
// also takes the list's name and coordinates. A lookup never overwrites those:
// it carries one network's coordinate, where the list carries the one most of
// the city's networks share.
func seedLocation(ctx context.Context, location *Location) {
	createLocation(ctx, location, createLocationOptions{seed: true})
}

// The seeder's first pass: seedLocation for a city that its geoname id finds,
// or a stored row that anchors to it (location_match.go), and false, with no
// city row adopted loosely and none created, for one that neither finds. The
// seeder takes the rest only after every exact match is settled.
func seedLocationExactly(ctx context.Context, location *Location) bool {
	return createLocation(ctx, location, createLocationOptions{seed: true, exactCity: true})
}

// How createLocation resolves a location. The zero value is a lookup's
// (CreateLocation); the seeder sets seed, and its first pass exactCity too.
type createLocationOptions struct {
	// refresh a row keyed by the place's geoname id from the place list
	seed bool
	// match a city by geoname id or exact name only, and create none
	exactCity bool
}

// Resolves the location in place and reports whether it did; only an exactCity
// city that nothing exactly matches is left unresolved.
func createLocation(ctx context.Context, location *Location, options createLocationOptions) bool {
	var countryCode string
	if location.CountryCode != "" {
		countryCode = strings.ToLower(location.CountryCode)
	} else {
		// use the country name
		countryCode = strings.ToLower(string([]rune(location.Country)))
	}
	if 2 < len(countryCode) {
		countryCode = countryCode[0:2]
	}

	// No location row may be inserted with an empty `location_name`. Each
	// insert below writes the name straight from the field the row is named
	// after -- `Country`, `Region`, `City` -- so an empty field is an empty
	// name, and the `location_full_name` built from it comes out shaped like
	// ", hk". Both were observed on the live beta deployment.
	//
	// A country with no name is resolved from its code. Everything else
	// resolves to its nearest NAMED ancestor rather than erroring, because the
	// unnamed-region case is reached on the connect-announce hot path: mmdb
	// returns no subdivision for the subdivision-less countries (hk, sg, mc,
	// va, ...), `GuessLocationType` still classifies those as a city because
	// the city is set, and refusing the whole location there would turn a
	// cosmetically-bad row into a failed connection for every client in those
	// countries. Degrading loses city precision for them; it does not lose the
	// connection, and it never writes a blank name.
	switch location.LocationType {
	case LocationTypeCountry, LocationTypeRegion, LocationTypeCity:
	default:
		// the inserts below are selected by `LocationType`, and an unrecognized
		// one (including the zero value, from a `Location` built without the
		// field) falls through every early return and lands on the city insert
		// with whatever the caller left empty. That is a blank name by another
		// route, so it is refused here rather than resolved.
		glog.Errorf(
			"[loc]refusing to create a location: \"%s\" is not a known location type.\n",
			location.LocationType,
		)
		server.Raise(fmt.Errorf("Unknown location type \"%s\".", location.LocationType))
	}
	if location.Country == "" {
		if country, ok := resolveCountryName(countryCode); ok {
			location.Country = country
		} else if len(countryCode) != 2 {
			// not a country code at all. There is no ancestor to fall back to,
			// and inventing a name (or reusing the code as one) is what made
			// this class of bug invisible in the first place.
			refuseUnknownCountryCode(countryCode)
		}
		// Otherwise a code the ISO table does not name (GeoLite2's `xk`). The
		// stored country row names it when there is one, and the transaction
		// refuses it when there is not (countryLocationInTx).
	}
	if location.LocationType == LocationTypeCity &&
		location.City != "" &&
		location.Region == "" &&
		location.CityGeonameId != 0 &&
		location.Country != "" {
		// GeoLite2 files some cities under no subdivision (hk, sg, pr, mc,
		// ...). The place list keeps them under a region named for the
		// country, the convention the blank-region backfill set
		// (db_migrations.go), so a lookup of one resolves to the city the
		// seeder stored instead of degrading to the country. That region is not
		// a subdivision and takes no subdivision's id. A city without a geoname
		// id did not come from GeoLite2, and degrades below as before.
		location.Region = location.Country
		location.RegionGeonameId = 0
	}
	if location.LocationType == LocationTypeCity && location.City == "" {
		glog.Infof(
			"[loc]unnamed city in \"%s\"; resolving at region granularity.\n",
			countryCode,
		)
		location.LocationType = LocationTypeRegion
	}
	if location.LocationType != LocationTypeCountry && location.Region == "" {
		// a city row is keyed under a region row, so a city whose region has no
		// name cannot be created either
		glog.Infof(
			"[loc]unnamed region in \"%s\"; resolving at country granularity.\n",
			countryCode,
		)
		location.LocationType = LocationTypeCountry
	}

	// The transaction reads only this copy and publishes into `resolved`, so
	// an attempt that server.Tx re-runs starts from the caller's location
	// rather than from what a failed attempt resolved it to.
	input := *location
	// A located lookup resolves stored rows against the place list, which is
	// read once per process -- before the transaction, so the first read never
	// holds a database connection open -- and only for a lookup whose place is
	// not yet stored under its geoname id, the one case the transaction
	// consults it for (regionLocationInTx, cityLocationInTx). So a process
	// whose lookups all find their place by id never reads the list, whose
	// parse keeps ~300 MB resident (location_place_names.go). A place removed
	// between the check and the transaction is matched as without a list, by
	// geoname id and exact name.
	var names *locationPlaceNames
	if input.CityGeonameId != 0 || input.RegionGeonameId != 0 {
		// the boolean an EXISTS query answers
		exists := func(sql string, args ...any) bool {
			exists := false
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, sql, args...)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&exists))
					}
				})
			})
			return exists
		}
		// Whether the transaction resolves the place by its geoname id alone:
		// a country, a city stored under its id with its region and country
		// rows (cityLocationByGeonameIdInTx, which a seed skips), or a region
		// stored under its id beneath the country row the transaction takes
		// (countryLocationInTx, regionLocationInTx).
		storedByGeonameId := func() bool {
			switch {
			case input.LocationType == LocationTypeCountry:
				return true
			case input.LocationType == LocationTypeCity && input.CityGeonameId != 0 && !options.seed:
				return exists(
					`
						SELECT EXISTS (
							SELECT 1
							FROM location AS city
							INNER JOIN location AS region ON region.location_id = city.region_location_id
							INNER JOIN location AS country ON country.location_id = city.country_location_id
							WHERE
								city.geoname_id = $1 AND
								city.location_type = $2
						)
					`,
					int64(input.CityGeonameId),
					LocationTypeCity,
				)
			case input.LocationType == LocationTypeRegion && input.RegionGeonameId != 0:
				return exists(
					`
						SELECT EXISTS (
							SELECT 1
							FROM location AS region
							WHERE
								region.location_type = $1 AND
								region.geoname_id = $2 AND
								region.country_location_id = (
									SELECT location_id
									FROM location
									WHERE
										location_type = $3 AND
										(
											country_code = $4 OR
											geoname_id = $5
										)
									ORDER BY
										COALESCE(geoname_id = $5, false) DESC,
										location_id
									LIMIT 1
								)
						)
					`,
					LocationTypeRegion,
					int64(input.RegionGeonameId),
					LocationTypeCountry,
					countryCode,
					geonameIdArg(input.CountryGeonameId),
				)
			default:
				return false
			}
		}
		load := currentLocationPlaceNamesLoad()
		if placeNames, loaded := load.peek(); loaded {
			names = placeNames
		} else if !storedByGeonameId() {
			names, _ = load.get()
		}
	}
	var resolved *Location
	// the location search's in-memory index changes, in the transaction's order
	var posts []server.PostFunction
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		resolved = nil
		posts = nil

		if !options.seed && input.LocationType == LocationTypeCity && input.CityGeonameId != 0 {
			if cityLocation := cityLocationByGeonameIdInTx(ctx, tx, &input); cityLocation != nil {
				resolved = cityLocation
				return
			}
		}

		countryLocation, countryPosts := countryLocationInTx(ctx, tx, &input, countryCode, options.seed)
		posts = append(posts, countryPosts...)
		if input.LocationType == LocationTypeCountry {
			resolved = countryLocation
			return
		}

		regionLocation, regionPosts := regionLocationInTx(ctx, tx, &input, countryCode, countryLocation, names, options.seed)
		posts = append(posts, regionPosts...)
		if input.LocationType == LocationTypeRegion {
			resolved = regionLocation
			return
		}

		cityLocation, cityPosts := cityLocationInTx(ctx, tx, &input, countryCode, countryLocation, regionLocation, names, options)
		posts = append(posts, cityPosts...)
		resolved = cityLocation
	})
	// the transaction committed
	server.RunPosts(ctx, server.SequencePosts(posts...))
	if resolved == nil {
		return false
	}
	*location = *resolved
	return true
}

// Logs and raises (panics) for a country code with no known country name,
// rather than create a location row without one.
func refuseUnknownCountryCode(countryCode string) {
	glog.Errorf(
		"[loc]refusing to create a location: \"%s\" is not a known country code.\n",
		countryCode,
	)
	server.Raise(fmt.Errorf("Unknown country code \"%s\".", countryCode))
}

// A geoname id as a query argument: NULL for 0, which means the location did
// not come from GeoLite2.
func geonameIdArg(geonameId uint32) *int64 {
	if geonameId == 0 {
		return nil
	}
	arg := int64(geonameId)
	return &arg
}

// Reads a stored geoname id: 0 for NULL or a value out of range.
func geonameIdValue(geonameId *int64) uint32 {
	if geonameId == nil || *geonameId <= 0 || math.MaxUint32 < *geonameId {
		return 0
	}
	return uint32(*geonameId)
}

// Gives a row that predates geoname ids its id, and reports whether the row
// now holds it. Another row already holding the id (a place GeoNames moved, or
// bad data) leaves this row as it was rather than failing the transaction on
// the unique index -- which server.Tx would retry until its deadline, since a
// constraint violation reads as transient. A holder committed concurrently,
// after this transaction's snapshot, is the one case that does meet the index,
// and its retry sees the holder.
func backfillGeonameIdInTx(ctx context.Context, tx server.PgTx, locationId server.Id, geonameId uint32) bool {
	tag, err := tx.Exec(
		ctx,
		`
			UPDATE location
			SET geoname_id = $2
			WHERE
				location_id = $1 AND
				geoname_id IS NULL AND
				NOT EXISTS (
					SELECT 1
					FROM location AS holder
					WHERE holder.geoname_id = $2
				)
		`,
		locationId,
		int64(geonameId),
	)
	server.Raise(err)
	return tag.RowsAffected() == 1
}

// The geoname id a new row stores: NULL when the place has none, or when a row
// the lookups did not match already holds it -- another kind of place, or a
// region under another country row (bad data, which the new row survives the
// way a legacy row does, found by name). server.Tx runs at repeatable read, so
// the lookups and this check see one snapshot: a row of this very place that a
// concurrent transaction commits after it is invisible here, and meets this
// row on the unique index instead, which server.Tx retries with a fresh
// snapshot that finds it.
func newRowGeonameIdInTx(ctx context.Context, tx server.PgTx, geonameId uint32) *int64 {
	if geonameId == 0 {
		return nil
	}
	held := false
	result, err := tx.Query(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM location WHERE geoname_id = $1)`,
		int64(geonameId),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&held))
		}
	})
	if held {
		return nil
	}
	return geonameIdArg(geonameId)
}

// Whether any location row already holds the full name (`location_full_name`
// is unique).
func locationFullNameTakenInTx(ctx context.Context, tx server.PgTx, fullName string) bool {
	taken := false
	result, err := tx.Query(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM location WHERE location_full_name = $1)`,
		fullName,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&taken))
		}
	})
	return taken
}

// Picks the name and full name of a new region or city row.
// `location_full_name` is unique, and a place with a geoname id whose plain
// full name is already stored is a different place of the same name (a row of
// the same id, or a legacy row of the name, would have matched first), so it
// takes the suffix the place list gives the later of two such places. A place
// without an id keeps the plain name, as before.
func newRowNameInTx(
	ctx context.Context,
	tx server.PgTx,
	name string,
	geonameId uint32,
	fullName func(name string) string,
) (string, string) {
	if geonameId == 0 || !locationFullNameTakenInTx(ctx, tx, fullName(name)) {
		return name, fullName(name)
	}
	suffixedName := geo.GeonameSuffixedName(name, geonameId)
	if locationFullNameTakenInTx(ctx, tx, fullName(suffixedName)) {
		// a row neither of this id nor of this name holds it; refuse plainly
		// rather than retry against the unique index until the deadline
		server.Raise(fmt.Errorf("Location \"%s\" is taken by another place.", fullName(suffixedName)))
	}
	return suffixedName, fullName(suffixedName)
}

// Gives a seeded row keyed by its geoname id the place list's name, and its
// search strings with it, and reports whether it did. It leaves the row as it
// is when another row already holds the full name the new name composes: that
// is a row of the same place from before geoname ids, and both stay
// resolvable. Returns the posts that move the location search's in-memory
// index, for the caller to run, in order, once the transaction commits.
func renameLocationInTx(
	ctx context.Context,
	tx server.PgTx,
	locationId server.Id,
	name string,
	fullName string,
	searchLocation *Location,
) (bool, []server.PostFunction) {
	tag, err := tx.Exec(
		ctx,
		`
			UPDATE location
			SET
				location_name = $2,
				location_full_name = $3
			WHERE
				location_id = $1 AND
				(location_name <> $2 OR location_full_name <> $3) AND
				NOT EXISTS (
					SELECT 1
					FROM location AS holder
					WHERE
						holder.location_full_name = $3 AND
						holder.location_id <> $1
				)
		`,
		locationId,
		name,
		fullName,
	)
	server.Raise(err)
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	posts := []server.PostFunction{
		locationSearch().RemoveInTxPost(ctx, locationId, tx),
	}
	for i, searchStr := range searchLocation.SearchStrings() {
		posts = append(posts, locationSearch().AddInTxPost(ctx, searchStr, locationId, i, tx))
	}
	return true, posts
}

// Finds or creates the country row. A country code names one country, so a
// row is matched on the country's geoname id or its code, the id first; a row
// matched on its code alone gets the id filled in. The stored name is the
// name: the seeder writes GeoLite2's name, and a lookup that names the country
// another way does not rename it.
func countryLocationInTx(
	ctx context.Context,
	tx server.PgTx,
	location *Location,
	countryCode string,
	seed bool,
) (*Location, []server.PostFunction) {
	var posts []server.PostFunction
	var countryLocation *Location
	result, err := tx.Query(
		ctx,
		`
			SELECT
				location_id,
				location_name,
				country_code,
				geoname_id
			FROM location
			WHERE
				location_type = $1 AND
				(
					country_code = $2 OR
					geoname_id = $3
				)
			ORDER BY
				COALESCE(geoname_id = $3, false) DESC,
				location_id
			LIMIT 1
		`,
		LocationTypeCountry,
		countryCode,
		geonameIdArg(location.CountryGeonameId),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var locationId server.Id
			var name string
			var storedCountryCode string
			var geonameId *int64
			server.Raise(result.Scan(
				&locationId,
				&name,
				&storedCountryCode,
				&geonameId,
			))
			countryLocation = &Location{
				LocationType:      LocationTypeCountry,
				Country:           name,
				CountryCode:       strings.ToLower(storedCountryCode),
				LocationId:        locationId,
				CountryLocationId: locationId,
				CountryGeonameId:  geonameIdValue(geonameId),
			}
		}
	})

	if countryLocation != nil {
		keyed := countryLocation.CountryGeonameId != 0 && countryLocation.CountryGeonameId == location.CountryGeonameId
		if countryLocation.CountryGeonameId == 0 && location.CountryGeonameId != 0 {
			if backfillGeonameIdInTx(ctx, tx, countryLocation.LocationId, location.CountryGeonameId) {
				countryLocation.CountryGeonameId = location.CountryGeonameId
				keyed = true
			}
		}
		if seed && keyed && location.Country != "" && location.Country != countryLocation.Country {
			renamed := &Location{
				LocationType: LocationTypeCountry,
				Country:      location.Country,
				CountryCode:  countryLocation.CountryCode,
			}
			// a country row's full name is its code
			nameChanged, renamePosts := renameLocationInTx(ctx, tx, countryLocation.LocationId, location.Country, countryLocation.CountryCode, renamed)
			posts = append(posts, renamePosts...)
			if nameChanged {
				countryLocation.Country = location.Country
			}
		}
		return countryLocation, posts
	}

	if location.Country == "" {
		refuseUnknownCountryCode(countryCode)
	}

	locationId := server.NewId()
	geonameId := newRowGeonameIdInTx(ctx, tx, location.CountryGeonameId)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO location (
				location_id,
				location_type,
				location_name,
				country_location_id,
				country_code,
				location_full_name,
				geoname_id
			)
			VALUES ($1, $2, $3, $1, $4, $5, $6)
		`,
		locationId,
		LocationTypeCountry,
		location.Country,
		countryCode,
		countryCode,
		geonameId,
	))

	countryLocation = &Location{
		LocationType:      LocationTypeCountry,
		Country:           location.Country,
		CountryCode:       countryCode,
		LocationId:        locationId,
		CountryLocationId: locationId,
		CountryGeonameId:  geonameIdValue(geonameId),
	}

	// add to the search
	for i, searchStr := range countryLocation.SearchStrings() {
		posts = append(posts, locationSearch().AddInTxPost(ctx, searchStr, locationId, i, tx))
	}
	return countryLocation, posts
}

// Finds or creates the region row under the country row: by the subdivision's
// geoname id first, then by name. A row of the same name that carries another
// subdivision's id is a different region.
func regionLocationInTx(
	ctx context.Context,
	tx server.PgTx,
	location *Location,
	countryCode string,
	countryLocation *Location,
	names *locationPlaceNames,
	seed bool,
) (*Location, []server.PostFunction) {
	var posts []server.PostFunction
	var regionLocation *Location
	scanRegion := func(result server.PgResult) {
		if result.Next() {
			var locationId server.Id
			var name string
			var geonameId *int64
			server.Raise(result.Scan(
				&locationId,
				&name,
				&geonameId,
			))
			regionLocation = &Location{
				LocationType:      LocationTypeRegion,
				Region:            name,
				Country:           countryLocation.Country,
				CountryCode:       countryCode,
				LocationId:        locationId,
				RegionLocationId:  locationId,
				CountryLocationId: countryLocation.LocationId,
				RegionGeonameId:   geonameIdValue(geonameId),
				CountryGeonameId:  countryLocation.CountryGeonameId,
			}
		}
	}

	if location.RegionGeonameId != 0 {
		result, err := tx.Query(
			ctx,
			`
				SELECT
					location_id,
					location_name,
					geoname_id
				FROM location
				WHERE
					location_type = $1 AND
					geoname_id = $2 AND
					country_location_id = $3
			`,
			LocationTypeRegion,
			int64(location.RegionGeonameId),
			countryLocation.LocationId,
		)
		server.WithPgResult(result, err, func() {
			scanRegion(result)
		})
	}
	matchedByGeonameId := regionLocation != nil

	// The list's region this lookup names, when the place list is loaded and
	// knows it: a stored row without an id is adopted only when it resolves to
	// that region (location_match.go), which an exact name alone does not show.
	var listRegion *geo.RegionNames
	if regionLocation == nil && names != nil {
		listRegion = names.lookupRegion(countryCode, location)
	}
	if regionLocation == nil && listRegion != nil {
		regionLocation = adoptRegionInTx(ctx, tx, names, listRegion, countryCode, countryLocation)
	}

	if regionLocation == nil && listRegion == nil {
		// A blank-name backfill can leave a legacy row alongside the canonical
		// region when both full names would otherwise collide. Prefer the row
		// that owns the normally-composed full name; the id tie-breaker keeps
		// selection deterministic when only legacy rows exist.
		result, err := tx.Query(
			ctx,
			`
				SELECT
					location_id,
					location_name,
					geoname_id
				FROM location
				WHERE
					location_type = $1 AND
					country_code = $2 AND
					location_name = $3 AND
					country_location_id = $4 AND
					(
						geoname_id IS NULL OR
						$6::bigint IS NULL
					)
				ORDER BY
					(location_full_name = $5) DESC,
					location_id
				LIMIT 1
			`,
			LocationTypeRegion,
			countryCode,
			location.Region,
			countryLocation.LocationId,
			fmt.Sprintf("%s, %s", location.Region, countryCode),
			geonameIdArg(location.RegionGeonameId),
		)
		server.WithPgResult(result, err, func() {
			scanRegion(result)
		})
	}

	if regionLocation != nil {
		keyed := matchedByGeonameId
		if !matchedByGeonameId && regionLocation.RegionGeonameId == 0 && location.RegionGeonameId != 0 {
			if backfillGeonameIdInTx(ctx, tx, regionLocation.LocationId, location.RegionGeonameId) {
				regionLocation.RegionGeonameId = location.RegionGeonameId
				keyed = true
			}
		}
		if seed && keyed && location.Region != regionLocation.Region {
			renamed := &Location{
				LocationType: LocationTypeRegion,
				Region:       location.Region,
				Country:      countryLocation.Country,
				CountryCode:  countryCode,
			}
			fullName := fmt.Sprintf("%s, %s", location.Region, countryCode)
			nameChanged, renamePosts := renameLocationInTx(ctx, tx, regionLocation.LocationId, location.Region, fullName, renamed)
			posts = append(posts, renamePosts...)
			if nameChanged {
				regionLocation.Region = location.Region
			}
		}
		return regionLocation, posts
	}

	// create a new location
	geonameId := newRowGeonameIdInTx(ctx, tx, location.RegionGeonameId)
	// named by the place's id even when the row cannot store it, so a region
	// of the same name elsewhere in the country never collides with it
	name, fullName := newRowNameInTx(ctx, tx, location.Region, location.RegionGeonameId, func(name string) string {
		return fmt.Sprintf("%s, %s", name, countryCode)
	})
	locationId := server.NewId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO location (
				location_id,
				location_type,
				location_name,
				region_location_id,
				country_location_id,
				country_code,
				location_full_name,
				geoname_id
			)
			VALUES ($1, $2, $3, $1, $4, $5, $6, $7)
		`,
		locationId,
		LocationTypeRegion,
		name,
		countryLocation.LocationId,
		countryCode,
		fullName,
		geonameId,
	))

	regionLocation = &Location{
		LocationType:      LocationTypeRegion,
		Region:            name,
		Country:           countryLocation.Country,
		CountryCode:       countryCode,
		LocationId:        locationId,
		RegionLocationId:  locationId,
		CountryLocationId: countryLocation.LocationId,
		RegionGeonameId:   geonameIdValue(geonameId),
		CountryGeonameId:  countryLocation.CountryGeonameId,
	}

	// add to the search
	for i, searchStr := range regionLocation.SearchStrings() {
		posts = append(posts, locationSearch().AddInTxPost(ctx, searchStr, locationId, i, tx))
	}
	return regionLocation, posts
}

// The list's region a lookup names, or nil: the region of its subdivision's
// id, or, for a city GeoLite2 files under no subdivision, the region named for
// its country.
func (self *locationPlaceNames) lookupRegion(countryCode string, location *Location) *geo.RegionNames {
	country := self.names.Country(countryCode)
	if country == nil {
		return nil
	}
	if location.RegionGeonameId != 0 {
		return country.RegionByGeonameId(location.RegionGeonameId)
	}
	if region := country.Region(location.Region); region != nil && region.GeonameId == 0 {
		return region
	}
	return nil
}

// A stored row without a geoname id that resolves to the place a lookup names.
type adoptionCandidate struct {
	locationId server.Id
	name       string
	resolution placeResolution
	references int
}

// The stored region row, under the country row and without a geoname id, that
// resolves to the list's region, or nil.
func adoptRegionInTx(
	ctx context.Context,
	tx server.PgTx,
	names *locationPlaceNames,
	listRegion *geo.RegionNames,
	countryCode string,
	countryLocation *Location,
) *Location {
	candidates := []*adoptionCandidate{}
	result, err := tx.Query(
		ctx,
		`
			SELECT
				location_id,
				location_name
			FROM location
			WHERE
				location_type = $1 AND
				country_code = $2 AND
				country_location_id = $3 AND
				geoname_id IS NULL
		`,
		LocationTypeRegion,
		countryCode,
		countryLocation.LocationId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var locationId server.Id
			var name string
			server.Raise(result.Scan(&locationId, &name))
			resolution := names.resolveRegion(countryCode, name)
			if resolution.resolved() && resolution.candidate.region == listRegion {
				candidates = append(candidates, &adoptionCandidate{
					locationId: locationId,
					name:       name,
					resolution: resolution,
				})
			}
		}
	})
	candidate := chooseAdoptionInTx(ctx, tx, LocationTypeRegion, countryCode, candidates)
	if candidate == nil {
		return nil
	}
	glog.Infof("[loc]region \"%s\" in \"%s\" is %s (%s)\n", candidate.name, countryCode, listRegion.Name, candidate.resolution.kind)
	return &Location{
		LocationType:      LocationTypeRegion,
		Region:            candidate.name,
		Country:           countryLocation.Country,
		CountryCode:       countryCode,
		LocationId:        candidate.locationId,
		RegionLocationId:  candidate.locationId,
		CountryLocationId: countryLocation.LocationId,
		CountryGeonameId:  countryLocation.CountryGeonameId,
	}
}

// The stored city row, under the region row and without a geoname id, that
// resolves to the list's place, or nil. The seeder's first pass takes only a
// row that anchors to it.
func adoptCityRowInTx(
	ctx context.Context,
	tx server.PgTx,
	names *locationPlaceNames,
	listPlace *geo.Place,
	countryCode string,
	regionLocation *Location,
	anchoredOnly bool,
) *storedCityRow {
	listRegion := names.cityRegion(listPlace)
	rows := map[server.Id]*storedCityRow{}
	candidates := []*adoptionCandidate{}
	result, err := tx.Query(
		ctx,
		storedCityRowSelect+`
			WHERE
				city.location_type = $1 AND
				city.country_code = $2 AND
				city.region_location_id = $3 AND
				city.geoname_id IS NULL
		`,
		LocationTypeCity,
		countryCode,
		regionLocation.LocationId,
	)
	server.WithPgResult(result, err, func() {
		for {
			row := scanStoredCityRow(result)
			if row == nil {
				return
			}
			resolution := names.resolveCity(countryCode, listRegion, row.name, storedLocationCoordinate(row.latitude, row.longitude))
			if !resolution.resolved() || resolution.candidate.city.Place.GeonameId != listPlace.GeonameId {
				continue
			}
			if anchoredOnly && resolution.kind != placeAnchored {
				continue
			}
			rows[row.locationId] = row
			candidates = append(candidates, &adoptionCandidate{
				locationId: row.locationId,
				name:       row.name,
				resolution: resolution,
			})
		}
	})
	candidate := chooseAdoptionInTx(ctx, tx, LocationTypeCity, countryCode, candidates)
	if candidate == nil {
		return nil
	}
	glog.Infof("[loc]city \"%s\" in \"%s\", \"%s\" is %s (%s)\n", candidate.name, regionLocation.Region, countryCode, listPlace.City, candidate.resolution.kind)
	return rows[candidate.locationId]
}

// Picks, of several stored rows that resolve to one place, the one a lookup
// adopts, or nil for none: an anchor before a loose match, then the nearer,
// then the more referenced, then the older (location ids are time-ordered).
// Counting every reference would read the connection history tables in full,
// which a lookup on the connect path cannot afford, so a lookup counts only
// what an index answers -- a region's cities, location group memberships and
// network exclusions -- and the de-duplication, which counts everything and
// merges the rest into the row adopted here, settles the others.
func chooseAdoptionInTx(
	ctx context.Context,
	tx server.PgTx,
	locationType LocationType,
	countryCode string,
	candidates []*adoptionCandidate,
) *adoptionCandidate {
	if len(candidates) == 0 {
		return nil
	}
	closer := func(a *adoptionCandidate, b *adoptionCandidate) int {
		if aAnchored, bAnchored := a.resolution.kind == placeAnchored, b.resolution.kind == placeAnchored; aAnchored != bAnchored {
			if aAnchored {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.resolution.distance, b.resolution.distance)
	}
	slices.SortFunc(candidates, closer)
	tied := 1
	for tied < len(candidates) && closer(candidates[0], candidates[tied]) == 0 {
		tied += 1
	}
	candidates = candidates[:tied]
	if 1 < len(candidates) {
		locationIds := make([]server.Id, 0, len(candidates))
		for _, candidate := range candidates {
			locationIds = append(locationIds, candidate.locationId)
		}
		references := map[server.Id]int{}
		count := func(sql string, args ...any) {
			result, err := tx.Query(ctx, sql, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var locationId server.Id
					var n int
					server.Raise(result.Scan(&locationId, &n))
					references[locationId] += n
				}
			})
		}
		if locationType == LocationTypeRegion {
			count(
				`
					SELECT region_location_id, COUNT(*)
					FROM location
					WHERE
						location_type = $1 AND
						country_code = $2 AND
						region_location_id = ANY($3::uuid[])
					GROUP BY region_location_id
				`,
				LocationTypeCity,
				countryCode,
				locationIds,
			)
		}
		count(
			`
				SELECT location_id, COUNT(*)
				FROM location_group_member
				WHERE location_id = ANY($1::uuid[])
				GROUP BY location_id
			`,
			locationIds,
		)
		count(
			`
				SELECT client_location_id, COUNT(*)
				FROM exclude_network_client_location
				WHERE client_location_id = ANY($1::uuid[])
				GROUP BY client_location_id
			`,
			locationIds,
		)
		for _, candidate := range candidates {
			candidate.references = references[candidate.locationId]
		}
	}
	slices.SortFunc(candidates, func(a *adoptionCandidate, b *adoptionCandidate) int {
		if c := cmp.Compare(b.references, a.references); c != 0 {
			return c
		}
		return a.locationId.Cmp(b.locationId)
	})
	return candidates[0]
}

// A city row with the region and country rows it is filed under.
type storedCityRow struct {
	locationId        server.Id
	name              string
	fullName          string
	geonameId         uint32
	latitude          *float64
	longitude         *float64
	countryCode       string
	regionLocationId  server.Id
	regionName        string
	regionGeonameId   uint32
	countryLocationId server.Id
	countryName       string
	countryGeonameId  uint32
}

const storedCityRowSelect = `
	SELECT
		city.location_id,
		city.location_name,
		city.location_full_name,
		city.geoname_id,
		city.latitude,
		city.longitude,
		city.country_code,
		region.location_id,
		region.location_name,
		region.geoname_id,
		country.location_id,
		country.location_name,
		country.geoname_id
	FROM location AS city
	LEFT JOIN location AS region ON region.location_id = city.region_location_id
	LEFT JOIN location AS country ON country.location_id = city.country_location_id
`

// Reads the next row of a storedCityRowSelect, or nil when there is none. A
// parent row that is missing leaves its fields zero.
func scanStoredCityRow(result server.PgResult) *storedCityRow {
	if !result.Next() {
		return nil
	}
	row := &storedCityRow{}
	var geonameId *int64
	var regionLocationId *server.Id
	var regionName *string
	var regionGeonameId *int64
	var countryLocationId *server.Id
	var countryName *string
	var countryGeonameId *int64
	server.Raise(result.Scan(
		&row.locationId,
		&row.name,
		&row.fullName,
		&geonameId,
		&row.latitude,
		&row.longitude,
		&row.countryCode,
		&regionLocationId,
		&regionName,
		&regionGeonameId,
		&countryLocationId,
		&countryName,
		&countryGeonameId,
	))
	row.geonameId = geonameIdValue(geonameId)
	row.countryCode = strings.ToLower(row.countryCode)
	if regionLocationId != nil {
		row.regionLocationId = *regionLocationId
		row.regionName = *regionName
		row.regionGeonameId = geonameIdValue(regionGeonameId)
	}
	if countryLocationId != nil {
		row.countryLocationId = *countryLocationId
		row.countryName = *countryName
		row.countryGeonameId = geonameIdValue(countryGeonameId)
	}
	return row
}

// Whether the region and country rows the city is filed under both exist.
func (self *storedCityRow) complete() bool {
	return self.regionLocationId != (server.Id{}) && self.countryLocationId != (server.Id{})
}

// Fills a missing region or country row with the ones the top-down lookup
// resolved, so the returned hierarchy is never partly zero.
func (self *storedCityRow) withParents(countryLocation *Location, regionLocation *Location) *storedCityRow {
	if self.regionLocationId == (server.Id{}) {
		self.regionLocationId = regionLocation.LocationId
		self.regionName = regionLocation.Region
		self.regionGeonameId = regionLocation.RegionGeonameId
	}
	if self.countryLocationId == (server.Id{}) {
		self.countryLocationId = countryLocation.LocationId
		self.countryName = countryLocation.Country
		self.countryGeonameId = countryLocation.CountryGeonameId
	}
	return self
}

// The row as a city Location, with the ids, names and geoname ids of the region
// and country rows it is filed under. Its coordinates are not carried.
func (self *storedCityRow) location() *Location {
	return &Location{
		LocationType:      LocationTypeCity,
		City:              self.name,
		Region:            self.regionName,
		Country:           self.countryName,
		CountryCode:       self.countryCode,
		LocationId:        self.locationId,
		CityLocationId:    self.locationId,
		RegionLocationId:  self.regionLocationId,
		CountryLocationId: self.countryLocationId,
		CityGeonameId:     self.geonameId,
		RegionGeonameId:   self.regionGeonameId,
		CountryGeonameId:  self.countryGeonameId,
	}
}

// The city row stored under the geoname id, whatever it is filed under, or nil.
func cityRowByGeonameIdInTx(ctx context.Context, tx server.PgTx, geonameId uint32) *storedCityRow {
	var row *storedCityRow
	result, err := tx.Query(
		ctx,
		storedCityRowSelect+`
			WHERE
				city.geoname_id = $1 AND
				city.location_type = $2
		`,
		int64(geonameId),
		LocationTypeCity,
	)
	server.WithPgResult(result, err, func() {
		row = scanStoredCityRow(result)
	})
	return row
}

// the mmdb uses 0,0 for unknown coordinates, and a genuine 0,0 city is
// effectively impossible, so 0,0 is stored as NULL (unknown)
func hasLocationCoordinates(location *Location) bool {
	return location.Latitude != 0 || location.Longitude != 0
}

// Fills the lookup's coordinates into a row stored without any, such as one
// created before coordinates were stored. It never overwrites stored ones.
func healCityCoordinatesInTx(ctx context.Context, tx server.PgTx, row *storedCityRow, location *Location) {
	if row.latitude != nil || !hasLocationCoordinates(location) {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE location
			SET
				latitude = $2,
				longitude = $3
			WHERE
				location_id = $1 AND
				latitude IS NULL
		`,
		row.locationId,
		location.Latitude,
		location.Longitude,
	))
}

// Resolves a city already stored under its geoname id with one indexed read,
// whatever region and country rows it is filed under, or nil. This is the
// steady state of the connect-announce path once a city has been seen: no name
// matching and no parent lookups.
func cityLocationByGeonameIdInTx(ctx context.Context, tx server.PgTx, location *Location) *Location {
	row := cityRowByGeonameIdInTx(ctx, tx, location.CityGeonameId)
	if row == nil || !row.complete() {
		// a city whose parents are gone resolves through the lookups below,
		// which supply them
		return nil
	}
	healCityCoordinatesInTx(ctx, tx, row, location)
	return row.location()
}

// Finds or creates the city row: by geoname id first (anywhere, as the fast
// path above), then by name under the region. A row of the same name that
// carries another city's id is a different city. With exactCity it creates
// none, and returns nil when nothing matches exactly.
func cityLocationInTx(
	ctx context.Context,
	tx server.PgTx,
	location *Location,
	countryCode string,
	countryLocation *Location,
	regionLocation *Location,
	names *locationPlaceNames,
	options createLocationOptions,
) (*Location, []server.PostFunction) {
	var posts []server.PostFunction
	seed := options.seed
	var row *storedCityRow
	if location.CityGeonameId != 0 {
		row = cityRowByGeonameIdInTx(ctx, tx, location.CityGeonameId)
	}
	matchedByGeonameId := row != nil

	// When the place list is loaded and knows the place, a stored row without
	// an id is adopted only when it resolves to it (location_match.go): a row
	// spelled exactly like this lookup may still be another place, as a
	// suffixed twin's lookup shows ("Springfield" is the Springfield of the
	// smaller id).
	var listPlace *geo.Place
	if row == nil && location.CityGeonameId != 0 && names != nil {
		if listPlace = names.places.CityByGeonameId(location.CityGeonameId); listPlace != nil {
			row = adoptCityRowInTx(ctx, tx, names, listPlace, countryCode, regionLocation, options.exactCity)
		}
	}

	if row == nil && listPlace == nil {
		// A non-conflicting legacy city may have had its full name normalized
		// while retaining its legacy region id. The globally-unique full name is
		// therefore a safe fallback when the canonical region lookup above does
		// not find the city under that exact region id. The stored region is
		// read back so the returned hierarchy remains internally consistent.
		result, err := tx.Query(
			ctx,
			storedCityRowSelect+`
				WHERE
					city.location_type = $1 AND
					city.country_code = $2 AND
					city.location_name = $3 AND
					city.country_location_id = $5 AND
					(
						city.region_location_id = $4 OR
						city.location_full_name = $6
					) AND
					(
						city.geoname_id IS NULL OR
						$7::bigint IS NULL
					)
				ORDER BY
					(city.region_location_id = $4) DESC,
					city.location_id
				LIMIT 1
			`,
			LocationTypeCity,
			countryCode,
			location.City,
			regionLocation.LocationId,
			countryLocation.LocationId,
			fmt.Sprintf("%s, %s, %s", location.City, regionLocation.Region, countryCode),
			geonameIdArg(location.CityGeonameId),
		)
		server.WithPgResult(result, err, func() {
			row = scanStoredCityRow(result)
		})
	}

	if row == nil && options.exactCity {
		return nil, posts
	}

	if row != nil {
		row.withParents(countryLocation, regionLocation)
		keyed := matchedByGeonameId
		if !matchedByGeonameId && row.geonameId == 0 && location.CityGeonameId != 0 {
			if backfillGeonameIdInTx(ctx, tx, row.locationId, location.CityGeonameId) {
				row.geonameId = location.CityGeonameId
				keyed = true
			}
		}
		if seed && keyed {
			// the place list's coordinate is canonical for its city
			if hasLocationCoordinates(location) &&
				(row.latitude == nil || *row.latitude != location.Latitude ||
					row.longitude == nil || *row.longitude != location.Longitude) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						UPDATE location
						SET
							latitude = $2,
							longitude = $3
						WHERE location_id = $1
					`,
					row.locationId,
					location.Latitude,
					location.Longitude,
				))
			}
			// the full name is composed with the region the row is filed
			// under, which may not be the region the list names
			fullName := fmt.Sprintf("%s, %s, %s", location.City, row.regionName, row.countryCode)
			if location.City != row.name || fullName != row.fullName {
				renamed := &Location{
					LocationType: LocationTypeCity,
					City:         location.City,
					Region:       row.regionName,
					Country:      row.countryName,
					CountryCode:  row.countryCode,
				}
				nameChanged, renamePosts := renameLocationInTx(ctx, tx, row.locationId, location.City, fullName, renamed)
				posts = append(posts, renamePosts...)
				if nameChanged {
					row.name = location.City
				}
			}
		} else {
			healCityCoordinatesInTx(ctx, tx, row, location)
		}
		return row.location(), posts
	}

	// create a new location

	var latitude *float64
	var longitude *float64
	if hasLocationCoordinates(location) {
		latitude = &location.Latitude
		longitude = &location.Longitude
	}

	geonameId := newRowGeonameIdInTx(ctx, tx, location.CityGeonameId)
	name, fullName := newRowNameInTx(ctx, tx, location.City, location.CityGeonameId, func(name string) string {
		return fmt.Sprintf("%s, %s, %s", name, regionLocation.Region, countryCode)
	})
	locationId := server.NewId()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO location (
				location_id,
				location_type,
				location_name,
				city_location_id,
				region_location_id,
				country_location_id,
				country_code,
				location_full_name,
				latitude,
				longitude,
				geoname_id
			)
			VALUES ($1, $2, $3, $1, $4, $5, $6, $7, $8, $9, $10)
		`,
		locationId,
		LocationTypeCity,
		name,
		regionLocation.LocationId,
		countryLocation.LocationId,
		countryCode,
		fullName,
		latitude,
		longitude,
		geonameId,
	))

	cityLocation := &Location{
		LocationType:      LocationTypeCity,
		City:              name,
		Region:            regionLocation.Region,
		Country:           countryLocation.Country,
		CountryCode:       countryLocation.CountryCode,
		LocationId:        locationId,
		CityLocationId:    locationId,
		RegionLocationId:  regionLocation.LocationId,
		CountryLocationId: countryLocation.LocationId,
		CityGeonameId:     geonameIdValue(geonameId),
		RegionGeonameId:   regionLocation.RegionGeonameId,
		CountryGeonameId:  countryLocation.CountryGeonameId,
	}

	// add to the search
	for i, searchStr := range cityLocation.SearchStrings() {
		posts = append(posts, locationSearch().AddInTxPost(ctx, searchStr, locationId, i, tx))
	}
	return cityLocation, posts
}

// Reads a location row with the city, region and
// country rows it is filed under: their ids, names and geoname ids, and the
// row's own coordinates.
const locationHierarchySelect = `
	SELECT
		location.location_id,
		location.location_type,
		location.country_code,
		location.latitude,
		location.longitude,
		city.location_id,
		city.location_name,
		city.geoname_id,
		region.location_id,
		region.location_name,
		region.geoname_id,
		country.location_id,
		country.location_name,
		country.geoname_id
	FROM location
	LEFT JOIN location AS city ON city.location_id = location.city_location_id
	LEFT JOIN location AS region ON region.location_id = location.region_location_id
	LEFT JOIN location AS country ON country.location_id = location.country_location_id
`

// Reads the one location row a condition on `location` selects, as a full
// Location, or nil. The hierarchy ids of a granularity the row does not reach
// (the city of a country row) stay zero.
func getLocationWhere(ctx context.Context, where string, args ...any) *Location {
	var location *Location
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			locationHierarchySelect+" WHERE "+where,
			args...,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				location = scanLocationHierarchy(result)
			}
		})
	})
	return location
}

// Scans the current row of a locationHierarchySelect into a Location.
func scanLocationHierarchy(result server.PgResult) *Location {
	location := &Location{}
	var latitude *float64
	var longitude *float64
	// city_location_id/region_location_id are only set once the row's
	// hierarchy reaches that granularity (a country row has both NULL),
	// and server.Id.Scan errors on a nil source, so every joined column
	// scans through a pointer
	var cityLocationId *server.Id
	var city *string
	var cityGeonameId *int64
	var regionLocationId *server.Id
	var region *string
	var regionGeonameId *int64
	var countryLocationId *server.Id
	var country *string
	var countryGeonameId *int64
	server.Raise(result.Scan(
		&location.LocationId,
		&location.LocationType,
		&location.CountryCode,
		&latitude,
		&longitude,
		&cityLocationId,
		&city,
		&cityGeonameId,
		&regionLocationId,
		&region,
		&regionGeonameId,
		&countryLocationId,
		&country,
		&countryGeonameId,
	))
	location.CountryCode = strings.ToLower(location.CountryCode)
	if latitude != nil && longitude != nil {
		location.Latitude = *latitude
		location.Longitude = *longitude
	}
	if cityLocationId != nil {
		location.CityLocationId = *cityLocationId
		location.City = *city
		location.CityGeonameId = geonameIdValue(cityGeonameId)
	}
	if regionLocationId != nil {
		location.RegionLocationId = *regionLocationId
		location.Region = *region
		location.RegionGeonameId = geonameIdValue(regionGeonameId)
	}
	if countryLocationId != nil {
		location.CountryLocationId = *countryLocationId
		location.Country = *country
		location.CountryGeonameId = geonameIdValue(countryGeonameId)
	}
	return location
}

// Reads many location rows at once, with the hierarchy GetLocation reads for
// one, keyed by location id. An id whose row was merged away answers the row it
// was merged into (location_merge_model.go), and an id with no row is absent.
func GetLocations(ctx context.Context, locationIds []server.Id) map[server.Id]*Location {
	locations := getStoredLocations(ctx, locationIds)
	missingIds := []server.Id{}
	for _, locationId := range locationIds {
		if locations[locationId] == nil {
			missingIds = append(missingIds, locationId)
		}
	}
	if len(missingIds) == 0 {
		return locations
	}
	keptLocationIds := getKeptLocationIds(ctx, missingIds)
	keptLocations := getStoredLocations(ctx, slices.Collect(maps.Values(keptLocationIds)))
	for mergedId, locationId := range keptLocationIds {
		if location := keptLocations[locationId]; location != nil {
			locations[mergedId] = location
		}
	}
	return locations
}

func getStoredLocations(ctx context.Context, locationIds []server.Id) map[server.Id]*Location {
	locations := map[server.Id]*Location{}
	if len(locationIds) == 0 {
		return locations
	}
	server.Db(ctx, func(conn server.PgConn) {
		locations = getLocationsWithQuery(ctx, conn, locationIds)
	})
	return locations
}

// GetLocations on a connection or transaction the caller holds.
func getLocationsWithQuery(ctx context.Context, query server.PgCanQuery, locationIds []server.Id) map[server.Id]*Location {
	locations := map[server.Id]*Location{}
	result, err := query.Query(
		ctx,
		locationHierarchySelect+" WHERE location.location_id = ANY($1)",
		locationIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			location := scanLocationHierarchy(result)
			locations[location.LocationId] = location
		}
	})
	return locations
}

// Returns the location row a GeoNames id is stored on -- a city, region or
// country -- with its hierarchy, or nil.
func GetLocationByGeonameId(ctx context.Context, geonameId uint32) *Location {
	if geonameId == 0 {
		return nil
	}
	return getLocationWhere(ctx, "location.geoname_id = $1", int64(geonameId))
}

type LocationGroup struct {
	LocationGroupId   server.Id
	Name              string
	Promoted          bool
	MemberLocationIds []server.Id
}

func (self *LocationGroup) SearchStrings() []string {
	return []string{
		self.Name,
	}
}

func CreateLocationGroup(ctx context.Context, locationGroup *LocationGroup) {
	uniqueMemberLocationIds := map[server.Id]bool{}
	for _, memberLocationId := range locationGroup.MemberLocationIds {
		if uniqueMemberLocationIds[memberLocationId] {
			glog.Infof("[nclm]duplicate member[%s] found in group \"%s\". Ignoring.\n", memberLocationId, locationGroup.Name)
		}
		uniqueMemberLocationIds[memberLocationId] = true
	}
	// the location group search's in-memory index changes, in order
	var posts []server.PostFunction
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		posts = nil
		ok := false
		var locationGroupId server.Id

		result, err := tx.Query(
			ctx,
			`
            SELECT location_group_id FROM location_group
            WHERE location_group_name = $1
            `,
			locationGroup.Name,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&locationGroupId))
				ok = true
			}
		})

		if ok {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
	                UPDATE location_group
	                SET
	                	location_group_name = $2,
	                	promoted = $3
	                WHERE
	                	location_group_id = $1
	            `,
				locationGroupId,
				locationGroup.Name,
				locationGroup.Promoted,
			))

			server.RaisePgResult(tx.Exec(
				ctx,
				`
	            DELETE FROM location_group_member
	            WHERE 
	                location_group_id = $1
	            `,
				locationGroupId,
			))

		} else {
			locationGroupId = server.NewId()

			server.RaisePgResult(tx.Exec(
				ctx,
				`
	                INSERT INTO location_group (
	                    location_group_id,
	                    location_group_name,
	                    promoted
	                )
	                VALUES ($1, $2, $3)
	            `,
				locationGroupId,
				locationGroup.Name,
				locationGroup.Promoted,
			))
		}

		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for memberLocationId, _ := range uniqueMemberLocationIds {
				batch.Queue(
					`
                        INSERT INTO location_group_member (
                            location_group_id,
                            location_id
                        )
                        VALUES ($1, $2)
                    `,
					locationGroupId,
					memberLocationId,
				)
			}
		})

		locationGroup.LocationGroupId = locationGroupId

		for i, searchStr := range locationGroup.SearchStrings() {
			posts = append(posts, locationGroupSearch().AddInTxPost(ctx, searchStr, locationGroupId, i, tx))
		}
	})
	// the transaction committed
	server.RunPosts(ctx, server.SequencePosts(posts...))
}

func UpdateLocationGroup(ctx context.Context, locationGroup *LocationGroup) bool {
	success := false

	server.Tx(ctx, func(tx server.PgTx) {
		tag, err := tx.Exec(
			ctx,
			`
                UPDATE location_group
                SET
                    location_group_name = $2,
                    promoted = $3
                WHERE
                    location_group_id = $1
            `,
			locationGroup.LocationGroupId,
			locationGroup.Name,
			locationGroup.Promoted,
		)
		server.Raise(err)
		if tag.RowsAffected() != 1 {
			// does not exist
			return
		}

		tag, err = tx.Exec(
			ctx,
			`
                DELETE FROM location_group_member
                WHERE location_group_id = $1
            `,
			locationGroup.LocationGroupId,
		)
		server.Raise(err)

		server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
			for _, locationId := range locationGroup.MemberLocationIds {
				batch.Queue(
					`
                        INSERT INTO location_group_member (
                            location_group_id,
                            location_id
                        )
                        VALUES ($1, $2)
                    `,
					locationGroup.LocationGroupId,
					locationId,
				)
			}
		})

		success = true
	})

	return success
}

type ConnectionLocationScores struct {
	// Explicit exceptions from the ARIN database, independent of ranking scores.
	ArinRisk               bool
	ArinNonQuality         bool
	ArinQualityVerified    bool
	ArinLookupAt           *time.Time
	ArinDatabaseBuildEpoch int64
	// The same facts from the old database beside the latest (arindbctl/ARINDB.md,
	// "Connection and rollup facts"). Epoch 0 when the process loaded no old
	// database or its lookup failed: the score export uses a slot only when its
	// epoch is the published serving epoch, and 0 never is.
	ArinOldRisk               bool
	ArinOldNonQuality         bool
	ArinOldQualityVerified    bool
	ArinOldDatabaseBuildEpoch int64
	NetTypeHosting            int
	NetTypePrivacy            int
	NetTypeVirtual            int
	NetTypeForeign            int
	// the lookup's accuracy radius in km, the genesis confidence of
	// connect/GEOMAP.md §5.1; nil (NULL) for a location with none, such as an
	// egress-probed one. It describes the genesis location below when one is
	// stored, else the stored location.
	AccuracyKm *float32
	// The location the connection's own address lookup resolved to, its
	// genesis (connect/GEOMAP.md §5.1), stored beside the location the
	// connection is published at. The two differ once a derived location is
	// published (§6): the derive phase must then still read the lookup as the
	// node's genesis, and never its own last answer, or each derivation would
	// anchor to the one before and a node could be walked away from where
	// GeoLite2 places it one run at a time. nil for a location the egress
	// probe placed, whose genesis the derive phase reads from the probe.
	GenesisLocationId *server.Id
}

// Persist location and classification together. A fresh token on every write
// lets the database revoke positive facts when an older writer updates the row.
// Each ARIN slot has its own token, so a writer that predates the old slot
// cannot leave an earlier old-slot positive or epoch in place.
//
// Only a connection whose row records its address, a provider's, is located
// (network_client_connection_address.go): for any other the write is
// ErrConnectionAddressNotRecorded and writes nothing. The row is read under a
// share lock, so a write that races ClearConnectionAddress either commits
// before the clear, which then deletes it, or finds the address gone.
func SetConnectionLocation(
	ctx context.Context,
	connectionId server.Id,
	locationId server.Id,
	connectionLocationScores *ConnectionLocationScores,
) (returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried on a transient error
		returnErr = nil
		// note the network_id is allowed to be nil for a connection without an associated client
		result, err := tx.Query(
			ctx,
			`
                SELECT
                    network_client_connection.client_id,
                    network_client.network_id,
                    network_client_connection.client_address_hash IS NOT NULL
                FROM network_client_connection
                LEFT JOIN network_client ON network_client.client_id = network_client_connection.client_id
                WHERE network_client_connection.connection_id = $1
                FOR SHARE OF network_client_connection
            `,
			connectionId,
		)
		var clientId *server.Id
		var networkId *server.Id
		addressRecorded := false
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(
					&clientId,
					&networkId,
					&addressRecorded,
				))
			}
		})

		if clientId == nil {
			returnErr = fmt.Errorf("Missing client connection.")
			return
		}
		if !addressRecorded {
			returnErr = ErrConnectionAddressNotRecorded
			return
		}

		cityLocationId, regionLocationId, countryLocationId := connectionListingLocationIdsInTx(ctx, tx, locationId)
		// If even the country id is missing (location row absent or
		// malformed), return a clean error so the caller's existing graceful
		// retry path handles it -- never panic here.
		if countryLocationId == nil {
			returnErr = fmt.Errorf("Location %s has no country granularity.", locationId)
			return
		}
		// a provider that connects again has its real country from the first
		// moment (provider_real_country.go)
		realCountryLocationId := connectionRealCountryLocationIdInTx(ctx, tx, *clientId, *countryLocationId)

		server.RaisePgResult(tx.Exec(
			ctx,
			`
                INSERT INTO network_client_location (
                    connection_id,
                    client_id,
                    city_location_id,
                    region_location_id,
                    country_location_id,
		            net_type_hosting,
		            net_type_privacy,
		            net_type_virtual,
		            net_type_foreign,
		            network_id,
		            accuracy_km,
		            genesis_location_id,
		            arin_risk,
		            arin_non_quality,
		            arin_lookup_at,
		            arin_database_build_epoch,
		            arin_quality_verified,
		            arin_quality_write_token,
		            arin_old_risk,
		            arin_old_non_quality,
		            arin_old_quality_verified,
		            arin_old_database_build_epoch,
		            arin_old_quality_write_token,
		            real_country_location_id
                )
                VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)
                ON CONFLICT (connection_id) DO UPDATE
                SET
                    client_id = $2,
                    city_location_id = $3,
                    region_location_id = $4,
                    country_location_id = $5,
                    net_type_hosting = $6,
                    net_type_privacy = $7,
                    net_type_virtual = $8,
                    net_type_foreign = $9,
                    network_id = $10,
                    accuracy_km = $11,
                    genesis_location_id = $12,
                    arin_risk = $13,
                    arin_non_quality = $14,
                    arin_lookup_at = $15,
                    arin_database_build_epoch = $16,
                    arin_quality_verified = $17,
                    arin_quality_write_token = $18,
                    arin_old_risk = $19,
                    arin_old_non_quality = $20,
                    arin_old_quality_verified = $21,
                    arin_old_database_build_epoch = $22,
                    arin_old_quality_write_token = $23,
                    real_country_location_id = $24
            `,
			connectionId,
			clientId,
			cityLocationId,
			regionLocationId,
			countryLocationId,
			connectionLocationScores.NetTypeHosting,
			connectionLocationScores.NetTypePrivacy,
			connectionLocationScores.NetTypeVirtual,
			connectionLocationScores.NetTypeForeign,
			networkId,
			connectionLocationScores.AccuracyKm,
			connectionLocationScores.GenesisLocationId,
			connectionLocationScores.ArinRisk,
			connectionLocationScores.ArinNonQuality,
			connectionLocationScores.ArinLookupAt,
			connectionLocationScores.ArinDatabaseBuildEpoch,
			connectionLocationScores.ArinQualityVerified,
			server.NewId(),
			connectionLocationScores.ArinOldRisk,
			connectionLocationScores.ArinOldNonQuality,
			connectionLocationScores.ArinOldQualityVerified,
			connectionLocationScores.ArinOldDatabaseBuildEpoch,
			server.NewId(),
			realCountryLocationId,
		))
	})
	return
}

type LocationGroupResult struct {
	LocationGroupId server.Id `json:"location_group_id"`
	Name            string    `json:"name"`
	ProviderCount   int       `json:"provider_count,omitempty"`
	Promoted        bool      `json:"promoted,omitempty"`
	MatchDistance   int       `json:"match_distance,omitempty"`
}

type LocationResult struct {
	LocationId        server.Id    `json:"location_id"`
	LocationType      LocationType `json:"location_type"`
	Name              string       `json:"name"`
	City              string       `json:"city,omitempty"`
	Region            string       `json:"region,omitempty"`
	Country           string       `json:"country,omitempty"`
	CityLocationId    *server.Id   `json:"city_location_id,omitempty"`
	RegionLocationId  *server.Id   `json:"region_location_id,omitempty"`
	CountryLocationId *server.Id   `json:"country_location_id,omitempty"`
	CountryCode       string       `json:"country_code"`
	ProviderCount     int          `json:"provider_count,omitempty"`
	MatchDistance     int          `json:"match_distance,omitempty"`

	Stable        bool `json:"stable"`
	StrongPrivacy bool `json:"strong_privacy"`
}

// clientLocationName resolves a parent location id (city/region/country) to its
// display name from the location set, or "" if the parent is not present.
func clientLocationName(byId map[server.Id]*ClientLocation, id *server.Id) string {
	if id == nil {
		return ""
	}
	if cl, ok := byId[*id]; ok {
		return cl.Name
	}
	return ""
}

type LocationDeviceResult struct {
	ClientId   server.Id `json:"client_id"`
	DeviceName string    `json:"device_name"`
}

type FindLocationsArgs struct {
	Query    string `json:"query"`
	RankMode string `json:"rank_mode"`
	// Sent by a client whose connections require end-to-end encryption, for
	// the list of modern supply. Every list has been that list since
	// 2026-12-10, set or unset (locationSupply.listed), since every lookup
	// answers only modern providers; the field is accepted and changes
	// nothing.
	RequireModernProvider bool `json:"require_modern_provider"`
}

type FindLocationsResult struct {
	// this includes groups that show up in the location results
	// all `ProviderCount` are from inside the location results
	// groups are suggestions that can be used to broaden the search
	Groups []*LocationGroupResult `json:"groups"`
	// this includes all parent locations that show up in the location results
	// every `CityId`, `RegionId`, `CountryId` will have an entry
	Locations []*LocationResult `json:"locations"`
	// direct devices
	Devices []*LocationDeviceResult `json:"devices"`

	// location stats
	CountryCount       int `json:"country_count"`
	RegionCount        int `json:"region_count"`
	CityCount          int `json:"city_count"`
	StableCount        int `json:"stable_count"`
	StrongPrivacyCount int `json:"strong_privacy_count"`
}

func (self *FindLocationsResult) SetStats() {
	countryCount := 0
	regionCount := 0
	cityCount := 0
	stableCount := 0
	strongPrivacyCount := 0

	for _, location := range self.Locations {
		switch location.LocationType {
		case LocationTypeCountry:
			countryCount += 1
		case LocationTypeRegion:
			regionCount += 1
		case LocationTypeCity:
			cityCount += 1
		}
		if location.Stable {
			stableCount += 1
		}
		if location.StrongPrivacy {
			strongPrivacyCount += 1
		}
	}

	self.CountryCount = countryCount
	self.RegionCount = regionCount
	self.CityCount = cityCount
	self.StableCount = stableCount
	self.StrongPrivacyCount = strongPrivacyCount
}

// used for debugging
func SearchLocations(ctx context.Context, query string, distance int) []*search.SearchResult {
	s := locationSearch()
	s.WaitForInitialSync(ctx)

	startTime := time.Now()
	r := s.Around(
		ctx,
		query,
		distance,
		search.OptMostLikley(10),
	)
	endTime := time.Now()
	glog.Infof("Search took %.2fms\n", float64(endTime.Sub(startTime)/time.Microsecond)/1000.0)

	return r
}

type ClientLocation struct {
	LocationId  server.Id
	ClientCount int

	Name              string
	LocationType      LocationType
	CityLocationId    *server.Id
	RegionLocationId  *server.Id
	CountryLocationId *server.Id
	CountryCode       string

	// location id -> client count
	TopCityLocationIdCounts map[server.Id]int
	// location id -> client count
	TopRegionLocationIdCounts map[server.Id]int

	StrongPrivacy bool
}

type ClientLocationGroup struct {
	LocationGroupId server.Id

	Name     string
	Promoted bool
}

type InitialClientLocations struct {
	Locations      []*ClientLocation
	LocationGroups []*ClientLocationGroup
}

// the hash tag is per location so that the family spreads across cluster slots.
// a single shared tag would concentrate the entire cache on one node.
func clientLocationKey(locationId server.Id) string {
	return fmt.Sprintf("{cl_%s}l", locationId)
}

func initialClientLocationsKey() string {
	return fmt.Sprintf("{cl}i")
}

// returns the given ids with nils dropped and duplicates removed, preserving
// order.
//
// A client's city/region/country location ids are not guaranteed to differ: a
// country-only geo resolution stores the country id in all three columns and a
// region-only one stores it in two, because SetConnectionLocation falls back to
// the coarsest granularity available rather than writing a NULL into the NOT
// NULL city/region columns. Anything that fans a client out across the three
// columns has to treat them as a set, or the client is counted once per column
// instead of once per location it is in.
//
// Scope: that coarsest-granularity fallback is a beta change. upstream/main has
// no country-only fallback -- it passes the NULL through and the insert raises
// -- so on main today no row with city = region = country exists and this
// dedupe changes nothing there. It becomes load-bearing upstream when the
// fallback lands with PR #407, which carries its own copy of this helper.
func distinctIds(ids ...*server.Id) []server.Id {
	distinct := make([]server.Id, 0, len(ids))
	for _, id := range ids {
		if id == nil {
			continue
		}
		if !slices.Contains(distinct, *id) {
			distinct = append(distinct, *id)
		}
	}
	return distinct
}

const providerConfigResourceName = "provider.yml"

// Bulk evidence for the shared provider decision. Publications load their own
// cohort; request paths read through for candidates outside the cached cohort.
type providerCountFilter struct {
	now               time.Time
	arinRisk          map[server.Id]bool
	arinNonQuality    map[server.Id]bool
	reliabilityFailed map[server.Id]bool
	// The connected, valid providers without a completed reliability check
	// (providerReliabilityUncheckedSql), held like a failed floor everywhere
	// but the URL-success rule's country guard, and whether the rule applies:
	// some client has a witness score.
	reliabilityUnchecked       map[server.Id]bool
	reliabilityWitnessRequired bool
	healthCounts               map[server.Id]ProviderEgressHealthCounts
	healthWindowEnd            time.Time
	countryCodes               map[server.Id]string
	// Legacy diagnostic only; it never changes bucket admission.
	blackholed map[server.Id]bool
	// Security exceptions persist until later authenticated TLS from the same URL.
	tlsAuthenticationFailed map[server.Id]bool
	// The zero-carry verdicts in force (provider_zero_carry.go): providers
	// whose contracts from several networks carried nothing.
	zeroCarry map[server.Id]bool
	// The providers the last score export offers from their country's reserve
	// (provider_country_reserve.go), which the reliability gate does not hold.
	countryReserve map[server.Id]bool
	// The providers whose pings rule out their country and name no other, dropped
	// by the last score export (provider_country_verdict.go).
	countryDrops map[server.Id]bool
	// The share of its weight that a provider keeps in the draw by its measured
	// speed (network_client_score_download.go), of the last score export. One
	// without a share here keeps all of it.
	drawScales map[server.Id]float64
	// The URL-success rule's country guard with the kill switch and floor it
	// was decided under, set by each consumer after the filter loads: a fleet
	// pass counts its own population under its own settings, a scoped reader
	// reads the score export's. Nil applies the rule nowhere.
	onlineSuccessBaseline *providerOnlineSuccessBaseline
	// The modern provider evidence rows (egress_modern_provider.go); a
	// provider without one has no evidence.
	modernEvidence map[server.Id]*ProviderModernEvidenceRecord
	// The ARIN serving epoch arinNonQuality follows (arindb_canary_model.go):
	// 0 is each row's latest slot. Risk always follows the latest slot.
	arindbServingEpoch int64
}

// Complete means disconnected history too. The partial covering index supplies
// only ARIN exceptions; one scan of failing scores supplies the independent
// reliability pass. Missing scores are neutral here, and missing rollups retain
// their old scope; the loaders add the connected providers without a completed
// check (getProviderReliabilityUnchecked). Rechecking every observed score
// against the same score table would duplicate that work without changing the
// set of failed clients.
func providerCountFilterCommonSql() string {
	return providerCountFilterSql(false)
}

// The common SQL, or with clientScoped the same predicates over only the
// client ids in $1 (providerCountFilterClientSql). Unscoped, the scope
// fragments are empty and the text is exactly the fleet query.
func providerCountFilterSql(clientScoped bool) string {
	minimums := providerReliabilityMinimums()
	reliabilityScope := ""
	exceptionScope := ""
	exceptionScopeEnd := ""
	if clientScoped {
		reliabilityScope = "provider_reliability.client_id = ANY($1) AND "
		exceptionScope = "client_id = ANY($1) AND ("
		exceptionScopeEnd = ")"
	}
	return fmt.Sprintf(`WITH failed_reliability AS MATERIALIZED (
		SELECT DISTINCT provider_reliability.client_id
		FROM client_connection_reliability_score AS provider_reliability
		WHERE %sprovider_reliability.independent_reliability_weight < CASE provider_reliability.lookback_index
			WHEN 1 THEN %g WHEN 2 THEN %g WHEN 3 THEN %g ELSE 0 END
	)
	SELECT client_id, arin_risk, arin_non_quality, false
	FROM network_client_location_reliability
	WHERE %sarin_risk OR arin_non_quality%s
	UNION ALL
	SELECT failed_reliability.client_id, false, false, true
	FROM failed_reliability
	WHERE EXISTS (
		SELECT 1 FROM network_client_location_reliability AS provider_location
		WHERE provider_location.client_id = failed_reliability.client_id
	)`, reliabilityScope, minimums[1], minimums[2], minimums[3], exceptionScope, exceptionScopeEnd)
}

// Load complete exception maps once for publication and provider diagnostics.
func newProviderCountFilter(ctx context.Context, loadEgressEvidence bool) providerCountFilter {
	now := server.NowUtc()
	f := providerCountFilter{
		now:                     now,
		arinRisk:                map[server.Id]bool{},
		arinNonQuality:          map[server.Id]bool{},
		reliabilityFailed:       map[server.Id]bool{},
		tlsAuthenticationFailed: GetAllProviderEgressTLSAuthenticationFailedClientIds(ctx),
		zeroCarry:               getProviderZeroCarryClientIds(ctx, nil, now),
		countryReserve:          getProviderCountryReserveClientIds(ctx, nil, now),
		countryDrops:            getProviderCountryDropsInForce(ctx, nil, now),
		countryCodes:            GetAllProviderEgressCountryCodes(ctx),
		modernEvidence:          getProviderModernEvidenceRecords(ctx, nil),
	}
	f.healthCounts, f.healthWindowEnd = getAllProviderEgressHealthCountsSnapshot(ctx)
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, providerCountFilterCommonSql())
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var clientId server.Id
				var risk, nonQuality, reliabilityFailed bool
				server.Raise(rows.Scan(&clientId, &risk, &nonQuality, &reliabilityFailed))
				if risk {
					f.arinRisk[clientId] = true
				}
				if nonQuality {
					f.arinNonQuality[clientId] = true
				}
				if reliabilityFailed {
					f.reliabilityFailed[clientId] = true
				}
			}
		})
		f.reliabilityWitnessRequired, f.reliabilityUnchecked = getProviderReliabilityUnchecked(ctx, conn, nil)
	})
	return f
}

func (self providerCountFilter) isBlackholed(clientId server.Id) bool {
	return self.blackholed[clientId]
}

// A hard exclusion: absent from every result and count, force_minimum and
// an explicit client id included. The common gates, a zero-carry verdict, and
// a connected provider without a completed reliability check. For a provider
// on offer from its country's reserve the reliability gate is waived and every
// other one holds.
func (self providerCountFilter) hasHardEgressFailure(clientId server.Id) bool {
	if self.countryReserve[clientId] {
		return self.arinRisk[clientId] || self.tlsAuthenticationFailed[clientId] || self.zeroCarry[clientId]
	}
	return self.hasCommonGateFailure(clientId) || self.zeroCarry[clientId] || self.reliabilityUnchecked[clientId]
}

// Fails the reliability gate: under a floor, or connected without a
// completed check. The decision's reliability reason reads it.
func (self providerCountFilter) failsReliability(clientId server.Id) bool {
	return self.reliabilityFailed[clientId] || self.reliabilityUnchecked[clientId]
}

// The providers the reliability gate holds: under a floor, or connected
// without a completed check, each once.
func (self providerCountFilter) reliabilityGateFailedCount() int {
	count := len(self.reliabilityFailed)
	for clientId := range self.reliabilityUnchecked {
		if !self.reliabilityFailed[clientId] {
			count += 1
		}
	}
	return count
}

// The common gates alone: ARIN risk, the reliability floors and the URL
// security quarantine. The URL-success rule's country guard leaves out only
// these (newProviderOnlineSuccessBaseline): a zero-carry provider still counts
// there as measured without a success, as it did before its verdict, so a
// verdict changes no country's exemption and no other provider's place, and
// a provider waiting for its first completed reliability check counts there
// by its URLs, so a fleet's return moves no country either.
func (self providerCountFilter) hasCommonGateFailure(clientId server.Id) bool {
	return self.arinRisk[clientId] || self.reliabilityFailed[clientId] || self.tlsAuthenticationFailed[clientId]
}

// Reports the indexer's accepted URL ratio after the common safety gates.
func (self providerCountFilter) passesHealth(clientId server.Id) bool {
	// A passing success ratio cannot override a common gate failure.
	if self.hasHardEgressFailure(clientId) {
		return false
	}

	counts, ok := self.healthCounts[clientId]
	if !ok {
		return false
	}
	if counts.Total <= 0 {
		return false
	}
	settings := egressIndexSettings()
	return settings.QualityOkDenominator*counts.OKCount >= settings.QualityOkNumerator*counts.Total
}

// A connected, valid, publicly reachable provider and its rollup diagnostics.
type providerCountRow struct {
	clientId server.Id
	// the provider's network, which the URL-success rule's country guard
	// counts the country's providers by (its outlier networks)
	networkId         server.Id
	cityLocationId    server.Id
	regionLocationId  server.Id
	countryLocationId server.Id
	// the country the provider CLAIMS. nil when the claimed country has no
	// `location` row to resolve it against.
	claimedCountryCode *string
	// the rollup's egress columns; a nil index is a row the new rollup has not
	// written
	egressIndex   *int
	egressQuality *bool
}

// Counts the providers of every location and publishes the lists the locations
// are picked from for ttl, and the hard exclusions of the counted providers for
// at most providerHardExclusionsPublicationTtl.
func UpdateClientLocations(ctx context.Context, ttl time.Duration) (returnErr error) {
	topCitiesPerRegion := 20
	topCitiesPerCountry := 10
	topRegionsPerCountry := 10

	clientLocations := map[server.Id]*ClientLocation{}
	removeClientLocations := map[server.Id]bool{}

	initialClientLocations := &InitialClientLocations{}

	// Counts and score export use the same common gates for their captured clients.
	egressSettings := egressIndexSettings()
	providerCountRows := []providerCountRow{}
	clientIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
	        SELECT
	        	network_client_location_reliability.client_id,
	        	network_client_location_reliability.city_location_id,
	        	network_client_location_reliability.region_location_id,
	        	network_client_location_reliability.country_location_id,
	        	-- the country the provider CLAIMS, to check against the country a
	        	-- probe observed it egressing from
	        	country_location.country_code,
	        	-- the rollup's egress verdict (connect/GEOMAP.md §10.4): a row
	        	-- it has written counts by the new rules, one it has not by the
	        	-- old ones
	        	network_client_location_reliability.egress_index,
	        	network_client_location_reliability.egress_quality,
	        	-- the network the URL-success rule's country guard counts by
	        	network_client.network_id

	        FROM network_client_location_reliability

	        INNER JOIN network_client ON
	            network_client.client_id = network_client_location_reliability.client_id

	        -- fix(beta): this was an INNER JOIN upstream, which requires a
	        -- client to already have a row in client_connection_reliability_score
	        -- (populated by a separate multi-stage rollup: raw events -> redis
	        -- drain -> client_reliability_running -> reliability scores) before
	        -- it counts toward any provider location at all. At small/cold-start
	        -- scale (this self-contained beta env) that rollup chain can go
	        -- indefinitely without producing a single row even though real,
	        -- currently-connected/valid clients exist -- the INNER JOIN then
	        -- discards every one of them, and /network/provider-locations comes
	        -- back completely empty despite real providers being connected.
	        -- LEFT JOIN counts a location from connected+valid alone, which is
	        -- real, already-verified data (see SetConnectionLocation), without
	        -- waiting on the reliability-scoring pipeline to catch up.
	        LEFT JOIN client_connection_reliability_score ON
	        	client_connection_reliability_score.client_id = network_client_location_reliability.client_id AND
				client_connection_reliability_score.lookback_index = 0

	        LEFT JOIN location AS country_location ON
	        	country_location.location_id = network_client_location_reliability.country_location_id

	        WHERE
	            network_client.active = true AND
	            network_client.source_client_id IS NULL AND
	        	network_client_location_reliability.connected = true AND
	        	network_client_location_reliability.valid = true AND
	        	-- this is the number shown to everyone, so count only providers
	        	-- a stranger can actually reach. GetProvideRelationship returns
	        	-- ProvideModePublic for a cross-network pair, so a Public
	        	-- provide key is what makes a provider generally reachable;
	        	-- without one it advertises supply nobody outside its own
	        	-- network can use.
	        	--
	        	-- Note this is deliberately narrower than the candidate pool
	        	-- UpdateClientScores builds. That pool also carries
	        	-- ProvideModeNetwork providers, which are real usable supply
	        	-- for sources inside their own network, and FindProviders2
	        	-- filters them per request against the caller's network. They
	        	-- do not belong in a public count.
	        	--
	        	-- Every other mode is excluded, not just Stream. In particular
	        	-- resolveNonCompanionProvideMode
	        	-- (controller/connect_controller.go) lets a Stream-only
	        	-- destination be resolved as a *companion* stream, but that
	        	-- dead-ends at CreateCompanionTransferEscrow, which requires a
	        	-- pre-existing reverse-direction origin contract -- so a
	        	-- Stream-only destination can never bootstrap a session and is
	        	-- correctly absent from both the count and the pool.
	        	EXISTS (
	        		SELECT 1 FROM provide_key
	        		WHERE
	        			provide_key.client_id = network_client_location_reliability.client_id AND
	        			provide_key.provide_mode = $1
	        	)
	        `,
			ProvideModePublic,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				// declared per iteration on purpose: claimedCountryCode is a
				// pointer, and hoisting these out of the loop would make every
				// retained row alias the last scanned value.
				var row providerCountRow
				server.Raise(result.Scan(
					&row.clientId,
					&row.cityLocationId,
					&row.regionLocationId,
					&row.countryLocationId,
					&row.claimedCountryCode,
					&row.egressIndex,
					&row.egressQuality,
					&row.networkId,
				))
				providerCountRows = append(providerCountRows, row)
				clientIds = append(clientIds, row.clientId)
			}
		})
	})
	countFilter := newProviderCountFilterForClients(ctx, clientIds)
	if err := publishProviderHardExclusions(ctx, clientIds, countFilter, min(ttl, providerHardExclusionsPublicationTtl)); err != nil {
		return fmt.Errorf("publish provider hard exclusions: %w", err)
	}
	// the URL-success rule's country guard over this same population, its
	// margin held against the export's last published guard
	countFilter.onlineSuccessBaseline = newProviderOnlineSuccessBaseline(countFilter, providerCountRowCountryCodes(providerCountRows), providerCountRowNetworkIds(providerCountRows), egressSettings, readProviderOnlineSuccessPreviousBaseline(ctx, "the location counts"))
	// The providers the last score export's country floor admitted
	// (network_client_score_country_floor.go), counted as that export serves
	// them, so a floored country stays listed. Without a readable set the
	// counts count the decisions alone, as before the floor.
	countryFloorClientIds, err := readProviderCountryFloor(ctx, egressSettings.CountryFloorRedisTimeout)
	if err != nil {
		glog.Infof("[nclm]the location counts count no country floor (%s)\n", err)
	}

	server.Tx(ctx, func(tx server.PgTx) {

		// Count the providers exposed as online supply: the common-gate
		// passes the URL-success rule keeps, and the country floor's.
		countProviderRows := func() map[server.Id]int {
			locationClientCounts := map[server.Id]int{}
			for _, row := range providerCountRows {
				// Common gate failures never contribute advertised supply.
				if countFilter.hasHardEgressFailure(row.clientId) {
					continue
				}

				// Ordinary URL errors and missing probes still count online;
				// a provider the URL-success rule excludes does not, unless
				// the country floor admitted it.
				if !countryFloorClientIds[row.clientId] {
					decision := decideProviderEgress(
						countFilter.egressFacts(
							row.clientId,
							row.claimedCountryCode,
							row.egressIndex,
							row.egressQuality,
							egressSettings,
						),
					)
					if !decision.counted {
						continue
					}
				}

				// count each client at most once per distinct location id. A
				// client whose geo lookup resolved neither a city nor a region
				// is stored with city = region = country (see
				// SetConnectionLocation's country fallback), so incrementing
				// all three unconditionally counted that one client three
				// times in its own country. Distinct ids -- a real
				// city-granular client -- still roll up into their region and
				// country exactly as before.
				//
				// This is a live fix on beta, where that fallback exists, and a
				// forward guard against upstream/main, where it does not yet --
				// see distinctIds.
				for _, locationId := range distinctIds(
					&row.cityLocationId,
					&row.regionLocationId,
					&row.countryLocationId,
				) {
					locationClientCounts[locationId] += 1
				}
			}
			return locationClientCounts
		}

		locationClientCounts := countProviderRows()

		server.CreateTempTableInTx(
			ctx,
			tx,
			"temp_location_ids(location_id uuid)",
			slices.Collect(maps.Keys(locationClientCounts))...,
		)

		result, err := tx.Query(
			ctx,
			`
                SELECT
                    location_id,
                    location_type,
                    location_name,
                    city_location_id,
                    region_location_id,
                    country_location_id,
                    country_code
                FROM location
            `,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				clientLocation := &ClientLocation{
					TopCityLocationIdCounts:   map[server.Id]int{},
					TopRegionLocationIdCounts: map[server.Id]int{},
				}
				server.Raise(result.Scan(
					&clientLocation.LocationId,
					&clientLocation.LocationType,
					&clientLocation.Name,
					&clientLocation.CityLocationId,
					&clientLocation.RegionLocationId,
					&clientLocation.CountryLocationId,
					&clientLocation.CountryCode,
				))
				if clientCount, ok := locationClientCounts[clientLocation.LocationId]; ok {
					clientLocation.ClientCount = clientCount
					clientLocations[clientLocation.LocationId] = clientLocation

					if clientLocation.LocationType == LocationTypeCountry {
						initialClientLocations.Locations = append(initialClientLocations.Locations, clientLocation)
					}
				} else {
					removeClientLocations[clientLocation.LocationId] = true
				}
			}
		})

		// The rollup's counted hierarchy can lag current location metadata.
		// Link only counted parents; missing metadata does not invent supply.
		for locationId, clientLocation := range clientLocations {
			switch clientLocation.LocationType {
			case LocationTypeCity:
				if clientLocation.RegionLocationId != nil {
					if regionClientLocation := clientLocations[*clientLocation.RegionLocationId]; regionClientLocation != nil {
						regionClientLocation.TopCityLocationIdCounts[locationId] = clientLocation.ClientCount
					}
				}

				if clientLocation.CountryLocationId != nil {
					if countryClientLocation := clientLocations[*clientLocation.CountryLocationId]; countryClientLocation != nil {
						countryClientLocation.TopCityLocationIdCounts[locationId] = clientLocation.ClientCount
					}
				}
			case LocationTypeRegion:
				if clientLocation.CountryLocationId != nil {
					if countryClientLocation := clientLocations[*clientLocation.CountryLocationId]; countryClientLocation != nil {
						countryClientLocation.TopRegionLocationIdCounts[locationId] = clientLocation.ClientCount
					}
				}
			}
		}
		filterTop := func(locationIdCounts map[server.Id]int, n int) map[server.Id]int {
			locationIds := slices.Collect(maps.Keys(locationIdCounts))
			slices.SortFunc(locationIds, func(a server.Id, b server.Id) int {
				d := locationIdCounts[b] - locationIdCounts[a]
				if d != 0 {
					return d
				}
				return a.Cmp(b)
			})
			filteredLocationIdCounts := map[server.Id]int{}
			for _, locationId := range locationIds[:min(n, len(locationIds))] {
				filteredLocationIdCounts[locationId] = locationIdCounts[locationId]
			}
			return filteredLocationIdCounts
		}
		for _, clientLocation := range clientLocations {
			switch clientLocation.LocationType {
			case LocationTypeRegion:
				clientLocation.TopCityLocationIdCounts = filterTop(clientLocation.TopCityLocationIdCounts, topCitiesPerRegion)
			case LocationTypeCountry:
				clientLocation.TopCityLocationIdCounts = filterTop(clientLocation.TopCityLocationIdCounts, topCitiesPerCountry)
				clientLocation.TopRegionLocationIdCounts = filterTop(clientLocation.TopRegionLocationIdCounts, topRegionsPerCountry)
			}
		}

		// fill in strong privacy flag based on membership in the `StrongPrivacyLaws` group
		// strong privacy is transitive to all sub-locations
		result, err = tx.Query(
			ctx,
			`
                SELECT
                    location_group_member.location_id
                FROM location_group_member

                INNER JOIN location_group ON
                	location_group.location_group_id = location_group_member.location_group_id AND
                	location_group.location_group_name = $1
            `,
			StrongPrivacyLaws,
		)
		strongPrivacyLocations := map[server.Id]bool{}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var locationId server.Id
				server.Raise(result.Scan(&locationId))
				strongPrivacyLocations[locationId] = true
			}
		})
		for _, clientLocation := range clientLocations {
			strongPrivacy := false
			if clientLocation.CountryLocationId != nil {
				if strongPrivacyLocations[*clientLocation.CountryLocationId] {
					strongPrivacy = true
				}
			}
			if clientLocation.RegionLocationId != nil {
				if strongPrivacyLocations[*clientLocation.RegionLocationId] {
					strongPrivacy = true
				}
			}
			if clientLocation.CityLocationId != nil {
				if strongPrivacyLocations[*clientLocation.CityLocationId] {
					strongPrivacy = true
				}
			}
			clientLocation.StrongPrivacy = strongPrivacy
		}

		result, err = tx.Query(
			ctx,
			`
                SELECT
                    location_group_id,
                    location_group_name,
                    promoted
                FROM location_group
                WHERE promoted = true
            `,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				clientLocationGroup := &ClientLocationGroup{}
				server.Raise(result.Scan(
					&clientLocationGroup.LocationGroupId,
					&clientLocationGroup.Name,
					&clientLocationGroup.Promoted,
				))
				initialClientLocations.LocationGroups = append(initialClientLocations.LocationGroups, clientLocationGroup)
			}
		})
	})

	server.Redis(ctx, func(r server.RedisClient) {
		// plain pipeline instead of tx: the sets are independent and the keys
		// hash to different cluster slots, which multi/exec cannot span
		pipe := r.Pipeline()

		for locationId, clientLocation := range clientLocations {
			b := bytes.NewBuffer(nil)
			e := gob.NewEncoder(b)
			e.Encode(clientLocation)
			clientLocationBytes := b.Bytes()

			pipe.Set(ctx, clientLocationKey(locationId), clientLocationBytes, ttl)
			glog.V(2).Infof("[nclm]update client location (%s)\n", locationId)
		}
		for locationId, _ := range removeClientLocations {
			pipe.Del(ctx, clientLocationKey(locationId))
			glog.V(2).Infof("[nclm]remove client location (%s)\n", locationId)
		}

		b := bytes.NewBuffer(nil)
		e := gob.NewEncoder(b)
		e.Encode(initialClientLocations)
		initialClientLocationsBytes := b.Bytes()
		pipe.Set(ctx, initialClientLocationsKey(), initialClientLocationsBytes, ttl)
		glog.V(2).Infof("[nclm]update initial client locations\n")

		_, returnErr = pipe.Exec(ctx)
		if returnErr != nil {
			return
		}
	})

	glog.Infof("[nclm]updated %d client locations, removed %d, and updated initial\n", len(clientLocations), len(removeClientLocations))

	return
}

func loadClientLocations(
	ctx context.Context,
	locationIds map[server.Id]bool,
) (clientLocations map[server.Id]*ClientLocation, returnErr error) {
	defer func() {
		if returnErr != nil {
			clientLocations = nil
		}
	}()
	server.Redis(ctx, func(r server.RedisClient) {
		load := func(locationIds map[server.Id]bool, clientLocations map[server.Id]*ClientLocation) error {
			clientLocationCmds := map[server.Id]*redis.StringCmd{}

			// plain pipeline instead of tx: independent gets across cluster slots
			pipe := r.Pipeline()
			for locationId, _ := range locationIds {
				v := pipe.Get(ctx, clientLocationKey(locationId))
				clientLocationCmds[locationId] = v
			}
			// Missing metadata is legitimate. A failed GET must not turn typed
			// search into a successful partial or empty result.
			if err := execClientScoreReadPipeline(ctx, pipe); err != nil {
				return err
			}

			for locationId, clientLocationCmd := range clientLocationCmds {
				clientLocationBytes, _ := clientLocationCmd.Bytes()
				if len(clientLocationBytes) == 0 {
					continue
				}
				b := bytes.NewBuffer(clientLocationBytes)
				e := gob.NewDecoder(b)
				var clientLocation ClientLocation
				err := e.Decode(&clientLocation)
				if err != nil {
					return err
				}

				clientLocations[locationId] = &clientLocation
			}

			return nil
		}

		clientLocations = map[server.Id]*ClientLocation{}

		returnErr = load(locationIds, clientLocations)
		if returnErr != nil {
			return
		}

		expandedLocationIds := map[server.Id]bool{}

		for _, clientLocation := range clientLocations {
			if clientLocation.CityLocationId != nil {
				_, ok := locationIds[*clientLocation.CityLocationId]
				if !ok {
					expandedLocationIds[*clientLocation.CityLocationId] = true
				}
			}
			if clientLocation.RegionLocationId != nil {
				_, ok := locationIds[*clientLocation.RegionLocationId]
				if !ok {
					expandedLocationIds[*clientLocation.RegionLocationId] = true
				}
			}
			if clientLocation.CountryLocationId != nil {
				_, ok := locationIds[*clientLocation.CountryLocationId]
				if !ok {
					expandedLocationIds[*clientLocation.CountryLocationId] = true
				}
			}

			for locationId, _ := range clientLocation.TopCityLocationIdCounts {
				expandedLocationIds[locationId] = true
			}
			for locationId, _ := range clientLocation.TopRegionLocationIdCounts {
				expandedLocationIds[locationId] = true
			}
		}

		returnErr = load(expandedLocationIds, clientLocations)
		if returnErr != nil {
			return
		}
	})

	return
}

func loadInitialClientLocations(ctx context.Context) (initialClientLocations *InitialClientLocations, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {

		cmd := r.Get(ctx, initialClientLocationsKey())

		initialClientLocationsBytes, err := cmd.Bytes()
		if err != nil && !errors.Is(err, redis.Nil) {
			providerPickerMetrics.readInitial.Inc()
			returnErr = err
			return
		}
		if len(initialClientLocationsBytes) == 0 {
			return
		}
		b := bytes.NewBuffer(initialClientLocationsBytes)
		e := gob.NewDecoder(b)
		var initialClientLocations_ InitialClientLocations
		returnErr = e.Decode(&initialClientLocations_)
		if returnErr != nil {
			providerPickerMetrics.readInitial.Inc()
			return
		}

		initialClientLocations = &initialClientLocations_
	})
	return
}

// One location's public supply, as its latest export's filter
// (ClientFilter) counted it.
type locationSupply struct {
	// the stability of all its public providers, which no list publishes
	stable bool
	// whether the export counted the modern supply; false from an export
	// before the count
	modernCounted bool
	modernCount   int
	modernStable  bool
}

// How every location list publishes the location: whether at all, with which
// provider count, and whether stable. Every list publishes only modern supply,
// for every client, post-quantum on or off (owner, 2026-12-10: "Modern-only
// list"), since every lookup answers only modern providers
// (network_client_location_modern_rule.go): no client is offered a location
// whose lookups answer no provider. A location is listed only when its latest
// export counted a modern provider for it, with its modern providers' count
// and the stability their weight decides; the same supply a lookup of the
// location draws from (ClientScore.Modern). A filter from an export before
// the modern count (2026-11-24) shows no modern supply and lists nothing;
// every export since counts it.
func (self locationSupply) listed() (listed bool, providerCount int, stable bool) {
	if !self.modernCounted || self.modernCount <= 0 {
		return false, 0, false
	}
	return true, self.modernCount, self.modernStable
}

// The stability of all the public providers of each location with any, as
// its latest export's filter counted them, whether modern or not. A missing
// entry means the location has no public providers. No location list reads
// it: they publish modern supply only (locationSupply.listed).
func loadLocationStables(
	ctx context.Context,
	locationIds []server.Id,
	forceMinimum bool,
	rankMode RankMode,
	clientLocationId server.Id,
) (
	locationStables map[server.Id]bool,
	returnErr error,
) {
	locationSupplies, err := loadLocationSupplies(ctx, locationIds, forceMinimum, rankMode, clientLocationId)
	if err != nil {
		return nil, err
	}
	locationStables = map[server.Id]bool{}
	for locationId, supply := range locationSupplies {
		locationStables[locationId] = supply.stable
	}
	return locationStables, nil
}

// The public supply of each location with providers, from the filters the
// score export wrote for the caller's location. A missing entry means the
// location has no providers.
func loadLocationSupplies(
	ctx context.Context,
	locationIds []server.Id,
	// forceMinimum selects which pre-computed key family to read. The writer
	// (UpdateClientScores) populates both, so this only chooses between them.
	// User-facing listing passes false and keeps today's behaviour; an operator
	// census passes true, because a location where every provider fails the
	// minimums gate is otherwise invisible and its providers can never be
	// probed or graduate probation.
	forceMinimum bool,
	rankMode RankMode,
	clientLocationId server.Id,
) (
	locationSupplies map[server.Id]locationSupply,
	returnErr error,
) {
	locationSupplies = map[server.Id]locationSupply{}

	server.Redis(ctx, func(r server.RedisClient) {
		type filterRead struct {
			alias    *redis.StringCmd
			caller   *redis.StringCmd
			baseline *redis.StringCmd
		}
		locationFilterCmds := map[server.Id]filterRead{}

		// plain pipeline instead of tx: independent gets across cluster slots
		pipe := r.Pipeline()
		for _, locationId := range locationIds {
			read := filterRead{
				caller: pipe.Get(ctx, clientScoreLocationFilterKey(forceMinimum, rankMode, locationId, clientLocationId)),
			}
			if clientLocationId != (server.Id{}) {
				read.alias = pipe.Get(ctx, clientScoreLocationAliasKey(forceMinimum, rankMode, locationId, clientLocationId))
				read.baseline = pipe.Get(ctx, clientScoreLocationFilterKey(forceMinimum, rankMode, locationId, server.Id{}))
			}
			locationFilterCmds[locationId] = read
		}
		// Missing keys are legitimate; a failed command is not an empty filter.
		// Exec can report redis.Nil while a later command has a real error.
		if returnErr = execClientScoreReadPipeline(ctx, pipe); returnErr != nil {
			providerPickerMetrics.readFilters.Inc()
			locationSupplies = nil
			return
		}

		for locationId, read := range locationFilterCmds {
			_, filterBytes := selectClientScorePayload(
				clientLocationId,
				clientScoreCommandBytes(read.alias),
				clientScoreCommandBytes(read.caller),
				clientScoreCommandBytes(read.baseline),
			)
			if len(filterBytes) == 0 {
				// there are no providers
				continue
			}
			b := bytes.NewBuffer(filterBytes)
			e := gob.NewDecoder(b)
			var filter ClientFilter
			returnErr = e.Decode(&filter)
			if returnErr != nil {
				providerPickerMetrics.readFilters.Inc()
				locationSupplies = nil
				return
			}
			if 0 < filter.Count {
				locationSupplies[locationId] = locationSupply{
					stable:        MinStableNetReliabilityWeight <= filter.NetReliabilityWeight,
					modernCounted: filter.ModernCounted,
					modernCount:   filter.ModernCount,
					modernStable:  MinStableNetReliabilityWeight <= filter.ModernNetReliabilityWeight,
				}
			}
			// else there are no providers
		}
	})
	return
}

func FindProviderLocations(
	findLocations *FindLocationsArgs,
	session *session.ClientSession,
) (result *FindLocationsResult, returnErr error) {
	surface := "search"
	var searchInputs *providerPickerSearchInputs
	defer func() { providerPickerMetrics.observeFindLocations(surface, result, returnErr, searchInputs) }()
	observation := &providerPickerObservation{metrics: providerPickerMetrics, surface: surface}
	defer observation.finish()
	query := strings.TrimSpace(findLocations.Query)
	if clientId, err := server.ParseId(query); err == nil {
		surface = "direct"
		observation.surface = surface
		observation.enter("format_result")
		device := &LocationDeviceResult{
			ClientId:   clientId,
			DeviceName: fmt.Sprintf("%s", clientId),
		}

		deviceResults := []*LocationDeviceResult{
			device,
		}

		return &FindLocationsResult{
			Locations: []*LocationResult{},
			Groups:    []*LocationGroupResult{},
			Devices:   deviceResults,
		}, nil
	} else {
		// note group search is no longer supported
		observation.enter("caller_location")

		rankMode := RankModeQuality
		if findLocations.RankMode != "" {
			rankMode = findLocations.RankMode
		}

		// the caller ip is used to match against provider excluded lists
		clientIp, _, err := session.ParseClientIpPort()
		if err != nil {
			return nil, err
		}

		ipInfo, err := server.GetIpInfo(clientIp)
		if err != nil {
			return nil, err
		}

		clientLocationId := countryCodeLocationIds()[ipInfo.CountryCode]

		var indexMatches bool
		var matchDistances map[server.Id]int
		var clientLocations map[server.Id]*ClientLocation
		if query == "" {
			observation.enter("initial_cache")
			initialClientLocations, err := loadInitialClientLocations(session.Ctx)
			if err != nil {
				return nil, err
			}
			if initialClientLocations == nil {
				initialClientLocations = &InitialClientLocations{}
			}
			matchDistances = map[server.Id]int{}
			clientLocations = map[server.Id]*ClientLocation{}
			for _, clientLocation := range initialClientLocations.Locations {
				clientLocations[clientLocation.LocationId] = clientLocation
			}
		} else {
			observation.enter("search_index")
			maxSearchDistance := 2
			locationSearchResults := locationSearch().AroundIds(
				session.Ctx,
				query,
				maxSearchDistance,
				search.OptMostLikley(30),
			)

			indexMatches = len(locationSearchResults) > 0
			locationIds := map[server.Id]bool{}
			for locationId, _ := range locationSearchResults {
				locationIds[locationId] = true
			}
			var err error
			observation.enter("location_cache")
			clientLocations, err = loadClientLocations(session.Ctx, locationIds)
			if err != nil {
				return nil, err
			}

			matchDistances = map[server.Id]int{}
			for locationId, _ := range clientLocations {
				if r, ok := locationSearchResults[locationId]; ok {
					matchDistances[locationId] = r.ValueDistance
				} else {
					matchDistances[locationId] = maxSearchDistance + 1
				}
			}
		}

		// An absent entry excludes the location, so read errors must propagate.
		observation.enter("filters")
		locationSupplies, err := loadLocationSupplies(
			session.Ctx,
			slices.Collect(maps.Keys(clientLocations)),
			// user-facing search: only surface locations that meet the bar
			false,
			rankMode,
			clientLocationId,
		)
		if err != nil {
			return nil, err
		}
		if locationSupplies == nil {
			locationSupplies = map[server.Id]locationSupply{}
		}
		observation.enter("format_result")

		locationResults := []*LocationResult{}

		for locationId, clientLocation := range clientLocations {
			supply, ok := locationSupplies[locationId]
			if !ok {
				continue
			}
			// modern supply only, whatever the request asked (locationSupply.listed)
			listed, providerCount, stable := supply.listed()
			if !listed {
				continue
			}
			locationResult := &LocationResult{
				LocationId:        clientLocation.LocationId,
				LocationType:      clientLocation.LocationType,
				Name:              clientLocation.Name,
				CityLocationId:    clientLocation.CityLocationId,
				RegionLocationId:  clientLocation.RegionLocationId,
				CountryLocationId: clientLocation.CountryLocationId,
				CountryCode:       clientLocation.CountryCode,
				ProviderCount:     providerCount,
				StrongPrivacy:     clientLocation.StrongPrivacy,
				Stable:            stable,
				MatchDistance:     matchDistances[locationId],
			}
			locationResults = append(locationResults, locationResult)
		}

		for _, locationResult := range locationResults {
			locationResult.City = clientLocationName(clientLocations, locationResult.CityLocationId)
			locationResult.Region = clientLocationName(clientLocations, locationResult.RegionLocationId)
			locationResult.Country = clientLocationName(clientLocations, locationResult.CountryLocationId)
		}

		result := &FindLocationsResult{
			Locations: locationResults,
			Groups:    []*LocationGroupResult{},
			Devices:   []*LocationDeviceResult{},
		}
		result.SetStats()
		searchInputs = &providerPickerSearchInputs{
			blankQuery:       query == "",
			indexMatches:     indexMatches,
			locationMetadata: len(clientLocations) > 0,
			// A false value is a positive count below the stability threshold.
			// A search whose positive locations have no modern provider, so
			// none is listed, reads positive_filter_no_rendered_rows.
			positiveFilter: len(locationSupplies) > 0,
		}

		return result, nil
	}
}

// since there are no promoted groups, this call can be replaced with `FindProviderLocations` with an empty query
func GetProviderLocations(
	session *session.ClientSession,
) (result *FindLocationsResult, returnErr error) {
	defer func() { providerPickerMetrics.observe("initial", result, returnErr) }()
	observation := &providerPickerObservation{metrics: providerPickerMetrics, surface: "initial"}
	defer observation.finishInitial(session.Ctx, &returnErr)
	observation.enter("caller_location")
	rankMode := RankModeQuality

	// the caller ip is used to match against provider excluded lists
	clientIp, _, err := session.ParseClientIpPort()

	var clientLocationId server.Id
	if err == nil {
		ipInfo, err := server.GetIpInfo(clientIp)
		if err == nil {
			clientLocationId = countryCodeLocationIds()[ipInfo.CountryCode]
		} else {
			glog.V(2).Infof("[GetProviderLocations] could not get ip info for the caller: %s\n", err)
		}
	} else {
		// the parse error echoes the caller's address, so it is not logged
		// (owner 2026-12-01: no logs, full stop)
		glog.V(2).Infof("[GetProviderLocations] could not parse client ip\n")
	}

	observation.enter("initial_cache")
	initialClientLocations, err := loadInitialClientLocations(session.Ctx)
	if err != nil {
		return nil, err
	}
	if initialClientLocations == nil {
		initialClientLocations = &InitialClientLocations{}
	}

	locationIds := []server.Id{}
	for _, clientLocation := range initialClientLocations.Locations {
		locationIds = append(locationIds, clientLocation.LocationId)
	}

	// An unavailable filter cannot be reported as an empty successful picker.
	observation.enter("filters")
	locationSupplies, err := loadLocationSupplies(
		session.Ctx,
		locationIds,
		// user-facing listing: only surface locations that meet the bar
		false,
		rankMode,
		clientLocationId,
	)
	if err != nil {
		return nil, err
	}
	if locationSupplies == nil {
		locationSupplies = map[server.Id]locationSupply{}
	}
	observation.enter("format_result")

	locationResults := []*LocationResult{}
	locationGroupResults := []*LocationGroupResult{}

	for _, clientLocation := range initialClientLocations.Locations {
		supply, ok := locationSupplies[clientLocation.LocationId]
		if !ok {
			continue
		}
		// modern supply only, as every list publishes it (locationSupply.listed)
		listed, providerCount, stable := supply.listed()
		if !listed {
			continue
		}
		locationResult := &LocationResult{
			LocationId:        clientLocation.LocationId,
			LocationType:      clientLocation.LocationType,
			Name:              clientLocation.Name,
			CityLocationId:    clientLocation.CityLocationId,
			RegionLocationId:  clientLocation.RegionLocationId,
			CountryLocationId: clientLocation.CountryLocationId,
			CountryCode:       clientLocation.CountryCode,
			ProviderCount:     providerCount,
			StrongPrivacy:     clientLocation.StrongPrivacy,
			Stable:            stable,
		}
		locationResults = append(locationResults, locationResult)
	}
	for _, clientLocationGroup := range initialClientLocations.LocationGroups {
		locationGroupResult := &LocationGroupResult{
			LocationGroupId: clientLocationGroup.LocationGroupId,
			Name:            clientLocationGroup.Name,
			Promoted:        clientLocationGroup.Promoted,
		}
		locationGroupResults = append(locationGroupResults, locationGroupResult)
	}

	locationsById := map[server.Id]*ClientLocation{}
	for _, cl := range initialClientLocations.Locations {
		locationsById[cl.LocationId] = cl
	}
	for _, locationResult := range locationResults {
		locationResult.City = clientLocationName(locationsById, locationResult.CityLocationId)
		locationResult.Region = clientLocationName(locationsById, locationResult.RegionLocationId)
		locationResult.Country = clientLocationName(locationsById, locationResult.CountryLocationId)
	}

	result = &FindLocationsResult{
		Locations: locationResults,
		Groups:    locationGroupResults,
		Devices:   []*LocationDeviceResult{},
	}
	result.SetStats()

	return result, nil
}

// no longer supported
func FindLocations(
	findLocations *FindLocationsArgs,
	session *session.ClientSession,
) (*FindLocationsResult, error) {
	return &FindLocationsResult{
		Locations: []*LocationResult{},
		Groups:    []*LocationGroupResult{},
		Devices:   []*LocationDeviceResult{},
	}, nil
}

type FindProvidersArgs struct {
	LocationId       *server.Id  `json:"location_id,omitempty"`
	LocationGroupId  *server.Id  `json:"location_group_id,omitempty"`
	Count            int         `json:"count"`
	ExcludeClientIds []server.Id `json:"exclude_location_ids,omitempty"`
}

type FindProvidersResult struct {
	ClientIds []server.Id `json:"client_ids,omitempty"`
}

// no longer supported. See `FindProviders2`
func FindProviders(
	findProviders *FindProvidersArgs,
	session *session.ClientSession,
) (*FindProvidersResult, error) {
	return &FindProvidersResult{
		ClientIds: []server.Id{},
	}, nil
}

type ProviderSpec struct {
	LocationId      *server.Id `json:"location_id,omitempty"`
	LocationGroupId *server.Id `json:"location_group_id,omitempty"`
	ClientId        *server.Id `json:"client_id,omitempty"`
	BestAvailable   bool       `json:"best_available,omitempty"`
}

type RankMode = string

const (
	RankModeQuality RankMode = "quality"
	RankModeSpeed   RankMode = "speed"
	// Every online provider: each provider that passed the common gates and
	// the URL-success rule at export, native Quality and Speed members
	// included (ClientScore.Online).
	// It has no minimums, no subscriber validation and no borrowing, and
	// draws its members uniformly: the ip_family filter still decides which
	// families are eligible, but no family is preferred over another. It
	// reads the exported non-forced union pool, so it has no score keys of
	// its own.
	RankModeOnline RankMode = "online"
)

type FindProviders2Args struct {
	Specs               []*ProviderSpec `json:"specs"`
	Count               int             `json:"count"`
	ForceCount          bool            `json:"force_count"`
	ExcludeClientIds    []server.Id     `json:"exclude_client_ids"`
	ExcludeDestinations [][]server.Id   `json:"exclude_destinations"`
	// The destinations of the exits the asking window holds, followed, within
	// one discovery round, by those the round's earlier requests were answered
	// and the remembered exits the round asks for by client id. The payout
	// diversity rule counts the last hop of each as a window member
	// (provider_payout_diversity.go). Excluded destinations are not window
	// members: connect also excludes the exits it cools off, avoids or has
	// tried. Absent, as from a client before the field, the window holds none
	// the rule can count, and each answer is limited on its own.
	WindowDestinations [][]server.Id `json:"window_destinations,omitempty"`
	// "quality" (the default when empty), "speed" or "online". force_minimum
	// is accepted with "online" and changes nothing: the online bucket has
	// no minimums to force. Unlike a forced quality or speed answer, which
	// keeps only the common gates, a forced online answer therefore leaves out
	// the providers the URL-success rule excludes. A request that excludes the
	// Quality pool (ExcludeQualityPool) is answered for "quality" as for
	// "speed".
	RankMode     RankMode `json:"rank_mode"`
	ForceMinimum bool     `json:"force_minimum"`
	// IpFamily filters providers by proven address family, in the connect
	// vocabulary: "" and "v4-capable" (dualstack first, then v4-only),
	// "v6-capable" (dualstack first, then v6-only), and the exact categories
	// "dualstack", "v4-only", "v6-only". See ipFamilyFacetsForFilter. An
	// online request draws the families a filter names without preference.
	IpFamily string `json:"ip_family"`
	// PostQuantumEncryption keeps only providers with a positive post-quantum
	// signal from the quality probe (FP2-PROTOCOL.md §12.4), in every draw of
	// the request, named providers included: once the post-quantum marker is
	// set, a positive outcome in the eight-hour window; before it, modern
	// evidence of the last seven days that is post-quantum. A provider's own
	// declaration never qualifies it (owner, 2026-11-13). Unset keeps the
	// capability-blind answer.
	PostQuantumEncryption bool `json:"post_quantum_encryption"`
	// RequireModernProvider keeps only modern providers (ClientScore.Modern)
	// in every draw of the request, named providers included (FP2-MODERN.md):
	// the probe's evidence of post-quantum encryption with resizable windows,
	// whatever provide keys the provider holds, and never its own
	// declaration. A client that requires end-to-end encryption sets it, and
	// the platform sets it on every lookup it answers, whatever the client
	// sent (FindProviders2ForLookup). Unset keeps the capability-blind answer,
	// which only a direct call of FindProviders2 still gets.
	RequireModernProvider bool `json:"require_modern_provider"`
	// RequirePostQuantumIdentity answers only providers the platform lists
	// with a post-quantum identity key (`ckeypq_`), named providers included,
	// and says so (FindProviders2Result.PostQuantumIdentityStrict): a client in
	// strict post-quantum mode sets it (connect PQ-IDENTITY.md §3.6). A
	// request that itself sets RequireModernProvider, a post-quantum client,
	// is answered the same way once strict post-quantum identity has started
	// (network_client_post_quantum_identity.go); the modern rule's flag on
	// every other lookup is not such a request.
	RequirePostQuantumIdentity bool `json:"require_post_quantum_identity,omitempty"`
	// Strict answers the requested targets only: the client's opt-out of
	// every widening below. Unset, as every client before the field sends, a
	// city or region target the score export published without an admitted
	// provider, or that holds none that can serve the request, as when
	// ExcludeClientIds removed every one, is answered from its region, then
	// its country, and each provider found there carries its
	// FindProvidersProvider.Match
	// (network_client_location_fallback.go).
	Strict bool `json:"strict"`
	// The capabilities the requesting window wants (FP2-PROTOCOL.md §5.1).
	// Absent or null is legacy mode, today's answer exactly: the hard gate,
	// no overflow and no new fields. Present is selector mode
	// (findProviders2WithSelect).
	Select *FindProviders2Select `json:"select,omitempty"`
	// ExitClass "residential" keeps only providers the residential lock
	// admits (proxy_exit_class_model.go) in every draw of the request, named
	// providers, Speed and Online borrowing included: a residential egress
	// class observed within ResidentialExitSettings.ClassMaxAge, and a
	// connection without an ARIN risk or non-Quality flag. Empty keeps the
	// class-blind answer; any other value is refused with a 400. A
	// residential-locked hosted proxy's device has it set by the platform on
	// every discovery it makes (localclient.Authority.SetExitClass); over http
	// it is a UR Pro feature, answered for the caller of the request's
	// credential (FindProviders2ExitClassRefusal).
	ExitClass string `json:"exit_class,omitempty"`
	// Carrier keeps only the discovered providers on a mobile carrier's
	// network, in every draw of the request, Speed and Online borrowing
	// included: those whose latest carrier facts, no older than
	// ProviderCarrierSettings.MaxAge, are the mobile network of the carrier's
	// autonomous system (provider_carrier_model.go). A carrier the listing
	// does not list for one of the request's targets matches no discovered
	// provider, and a provider named by client id is answered without the
	// filter, so no answer says whether one provider is on a carrier. Empty
	// keeps the carrier-blind answer; an id that is not "as" and an ASN is
	// refused with a 400. Not a UR Pro feature: it reads no credential.
	Carrier string `json:"carrier,omitempty"`
	// Keeps the Quality pool out of the request
	// (network_client_location_quality_pool.go): a quality request, the
	// default, is answered as a speed request, from the Speed pool and then
	// the Online union, and a speed request borrows no Quality native. The
	// platform sets it, never a client, for a lookup whose network is on
	// neither UR Pro nor an Embed plan, over http and for hosted proxies alike
	// (FindProviders2WithQualityPool). Unset keeps the answer as it was.
	ExcludeQualityPool bool `json:"-"`
	// The modern rule, not the request, set RequireModernProvider
	// (findProviders2WithModernRule): the metrics that count what requests
	// ask for, and strict post-quantum identity, read the request's own
	// field. Never on the wire.
	modernRequiredByRule bool
}

// The selectors of a selector-mode request (FP2-PROTOCOL.md §5.1), and the
// answer's echo of them with every default filled (§5.2). A member absent
// from a request, or null, takes its default; the echo carries all six.
type FindProviders2Select struct {
	// "dualstack" (the default) or "ipv4"
	Ip *string `json:"ip"`
	// "dualproto" (the default), "tcp" or "any": both labels in one pool
	Protocol *string `json:"protocol"`
	// the window's target count, for the protocol axis; at least 1. Default:
	// count, or 1 when count is less than 1.
	TargetCount *int `json:"target_count"`
	// the window clients the caller already holds whose protocol label is
	// the requested one (D11.2); default 0
	HeldCount *int `json:"held_count"`
	// the window's IPv6 minimum (D11.1): default 1 when ip is dualstack,
	// and always 0 when ip is ipv4
	DualstackTargetCount *int `json:"dualstack_target_count"`
	// the window clients the caller already holds labelled dualstack;
	// default 0
	HeldDualstackCount *int `json:"held_dualstack_count"`
}

type FindProviders2Result struct {
	Providers []*FindProvidersProvider `json:"providers"`
	// The platform's override of the clients' strict window handover, from
	// the Redis move control's `windowStrictHandover`: false turns it off, true
	// leaves each client's own setting. Only the api's http route sets it
	// (controller window_strict_handover_control.go); FindProviders2 and its
	// in-process callers leave it nil, and nil is absent from the wire.
	WindowStrictHandover *bool `json:"window_strict_handover,omitempty"`
	// Selector mode only: the selectors the server applied, every default
	// filled (FP2-PROTOCOL.md §5.2). A client that finds no echo is talking
	// to a server without selector mode. Absent in legacy mode.
	Select *FindProviders2Select `json:"select,omitempty"`
	// A refused request, answered with HTTP 200 and no providers, as
	// auth-client answers its refusals. Only the api's http route sets it, for
	// `exit_class` from a caller that is not on UR Pro
	// (FindProviders2ExitClassRefusal). Absent otherwise.
	Error *FindProviders2Error `json:"error,omitempty"`
	// The request's carrier, echoed: a client that finds no echo is talking
	// to a server without the filter, which ignored it. Absent without one.
	Carrier string `json:"carrier,omitempty"`
	// The answer holds only providers listed with a post-quantum identity
	// key, under strict post-quantum identity: the request asked, or strict
	// has started for post-quantum requests. A client makes its next window
	// clients strict on it (connect PQ-IDENTITY.md §3.6). Absent otherwise.
	PostQuantumIdentityStrict bool `json:"post_quantum_identity_strict,omitempty"`
}

// A refused find-providers2 request, in auth-client's refusal shape
// (AuthNetworkClientError): the flag a client acts on, and a message.
type FindProviders2Error struct {
	// the request asked for a UR Pro feature and its caller is not on UR Pro
	UpgradeRequired bool   `json:"upgrade_required,omitempty"`
	Message         string `json:"message"`
}

// A provider's capability labels (FP2-PROTOCOL.md §3.1, §4.3), on every
// provider of a selector-mode answer.
type FindProvidersCapabilities struct {
	// "dualstack" or "ipv4"
	Ip string `json:"ip"`
	// "dualproto" or "tcp"
	Protocol string `json:"protocol"`
}

type FindProvidersProvider struct {
	ClientId                   server.Id `json:"client_id"`
	EstimatedBytesPerSecond    ByteCount `json:"estimated_bytes_per_second"`
	HasEstimatedBytesPerSecond bool      `json:"has_estimated_bytes_per_second"`
	Tier                       int       `json:"tier"`
	// IntermediaryIds is reserved for future multi-hop routes (the
	// intermediaries to reach ClientId through, in order). Find-providers
	// never returns multi-hop routes today, so it is never populated and is
	// omitted from the response rather than sent as null.
	IntermediaryIds       []server.Id       `json:"intermediary_ids,omitempty"`
	NetworkOnly           bool              `json:"network_only,omitempty"`
	ReputationFailedNames string            `json:"reputation_failed_names,omitempty"`
	Location              *ProviderLocation `json:"location,omitempty"`
	// IpFamily is the provider's proven category: "dualstack", "v4-only" or
	// "v6-only". Empty for a fixed client-id spec, which bypasses discovery.
	IpFamily string `json:"ip_family,omitempty"`
	// Match is the level the provider was found at when the request's city or
	// region target had no admitted provider: LocationTypeRegion or
	// LocationTypeCountry (network_client_location_fallback.go). Empty, and
	// absent from the wire, for a provider of the requested target itself and
	// for a named provider, so an answer without a fallback is unchanged.
	Match LocationType `json:"match,omitempty"`
	// Selector mode only, on every provider: its labels (FP2-PROTOCOL.md
	// §5.2). Absent in legacy mode.
	Capabilities *FindProvidersCapabilities `json:"capabilities,omitempty"`
	// Selector mode only: 1 for an overflow provider, a tcp provider given
	// to a dualproto request that the requested protocol cannot fill
	// (§6.3), whose tier carries the overflow band's offset (§6.6); absent
	// otherwise.
	OverflowStep int `json:"overflow_step,omitempty"`
}

type LocationCoordinates struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type ProviderLocation struct {
	Country           string               `json:"country,omitempty"`
	CountryCode       string               `json:"country_code,omitempty"`
	Region            string               `json:"region,omitempty"`
	City              string               `json:"city,omitempty"`
	CountryLocationId *server.Id           `json:"country_location_id,omitempty"`
	RegionLocationId  *server.Id           `json:"region_location_id,omitempty"`
	CityLocationId    *server.Id           `json:"city_location_id,omitempty"`
	RegionCoordinates *LocationCoordinates `json:"region_coordinates,omitempty"`
	CityCoordinates   *LocationCoordinates `json:"city_coordinates,omitempty"`
}

type ClientScore struct {
	// A cached URL verdict, and the native membership it gives, is valid only
	// until the earlier of its newest contributing result leaving the
	// eight-hour window and a bounded staleness past the export's read of the
	// window (clientScoreEgressValidUntil). A later export recalculates it
	// before then; a stalled export's natives fall back to Online. Nil without
	// accepted URL outcomes.
	EgressValidUntil             *time.Time
	UrlProbeSuccessWeight        float64
	ClientId                     server.Id
	NetworkId                    server.Id
	Scores                       map[string]int
	ReliabilityWeight            float64
	IndependentReliabilityWeight float64
	Tiers                        map[string]int
	MinRelativeLatencyMillis     int
	MaxBytesPerSecond            ByteCount
	HasLatencyTest               bool
	HasSpeedTest                 bool

	// true when the provider holds a ProvideModeNetwork provide key but no
	// ProvideModePublic one, i.e. it can only settle a contract with a source
	// in its own network. FindProviders2 keeps such a provider only for callers
	// in NetworkId. It is stored negated on purpose: the score cache is gob
	// encoded with a 5h ttl, so entries written before this field existed decode
	// with the zero value, and the zero value has to mean "publicly usable" --
	// the pre-existing behaviour -- or every provider would be treated as
	// network-only until the cache turned over.
	NetworkOnly bool
	// ReputationFailedNames is the current external-probe domain/vendor
	// rejection set. It is intentionally separate from health scoring: a
	// hosted exit can carry traffic correctly while a particular publisher
	// refuses its egress IP. Like the location ids below, this is set only on
	// the top-level score so each lookback does not duplicate the string in
	// every gob cache blob.
	ReputationFailedNames string
	// IpFamilies is the bitmask of families this provider has proven with a
	// connected connection (ClientScoreIpFamilyV4 | ClientScoreIpFamilyV6).
	// Zero is legacy and reads as v4-only, for the same gob reason as
	// NetworkOnly: an entry written before this field existed must keep
	// today's behavior. See IpFamily and network_client_ip_family.go.
	IpFamilies uint8
	// Every common-gate pass the URL-success rule keeps belongs to online,
	// including native quality/speed members. PassesMinimums distinguishes
	// each mode's native membership.
	Online bool
	// Whether the provider qualified as modern at the export's instant
	// (FP2-MODERN.md): measured modern by the probe's evidence
	// (egress_modern_provider.go), and once the post-quantum marker is set,
	// post-quantum positive with resizable windows (FP2-PROTOCOL.md §12.4).
	// A provider with only a Network key, which no probe can reach, needs
	// the same evidence; no provider is modern by its own declaration.
	// Set whatever buckets the provider is in. The zero value, as
	// every entry written before the field decodes, is not modern, so a
	// request that requires modern providers never takes one no export has
	// shown to be modern. Set only on the top-level score, like the location
	// ids.
	Modern bool

	// set only on the top-level score, never on the `LookbackClientScores`
	// copies: each score is gob-serialized into thousands of cache key
	// permutations, and gob transmits zero-valued arrays, so these are
	// pointers (omitted when nil) and stay nil on the nested lookback copies
	CityLocationId    *server.Id
	RegionLocationId  *server.Id
	CountryLocationId *server.Id

	LookbackIndex        int
	LookbackClientScores map[int]*ClientScore

	ScaledWeights  map[string]float32
	PassesMinimums map[string]bool

	// The capabilities the URL evidence took away (FP2-PROTOCOL.md §4.3):
	// ClientScoreCapabilityDowngradeIpv6 and ClientScoreCapabilityDowngradeUdp.
	// Zero, as every entry an older exporter wrote decodes, is no downgrade,
	// for the same gob reason as NetworkOnly. The score in today's facets
	// carries it with the strict decision's buckets, which legacy readers
	// read; the classified copy in a capability facet carries it with the
	// classified decision's (capabilityCopy). Selector-mode FindProviders2
	// skips a downgraded record in today's facets and labels every record by
	// it (CapabilityLabels).
	CapabilityDowngrades uint8
	// The newest post-quantum outcome of the URL probe in the eight-hour
	// window is positive (FP2-PROTOCOL.md §12.4). Strict post-quantum
	// requests read it once client_score_post_quantum_v1_ready is set; the
	// zero value, as every older entry decodes, is not post-quantum.
	PostQuantumPositive bool
	// The positive's own eight-hour deadline, capped by snapshot freshness.
	// Zero from an older export is not current positive authority.
	PostQuantumValidUntil time.Time
	// The positive deadline also capped by the window evidence's lifetime.
	PostQuantumModernValidUntil time.Time

	// Performance-only score for sampling weights. It never changes admission.
	minimumScores map[string]int
	// The export's classified copy of a downgraded provider's score, written
	// only to the capability facets (FP2-PROTOCOL.md §4.4); nil for a
	// provider that is not downgraded. Unexported, so never encoded.
	capabilityCopy *ClientScore
	// Whether the provider passes the reliability minimums, whatever its
	// buckets (rankClientScoreWithCounts); the country floor admits only one
	// that does. Unexported, so never encoded.
	passesReliability bool
	// Whether the country floor admitted this score to Online
	// (network_client_score_country_floor.go), where the URL bar kept it
	// out. Unexported, so never encoded: a reader lends it from Online as it
	// lends every member there.
	countryFloor bool
	// Whether the score is online from its country's reserve
	// (provider_country_reserve.go). Unexported, so never encoded: a reader
	// knows it by its online tier (inCountryReserve).
	countryReserve bool
}

// A target's public supply, as the score export counted it for the location
// list (loadLocationSupplies). Gob: a field an older export did not write
// decodes zero.
type ClientFilter struct {
	Count                int
	NetReliabilityWeight float64
	Index                int
	// Of Count, the providers modern at the export's instant
	// (ClientScore.Modern): the supply every lookup draws from, and the only
	// supply the location lists publish (FP2-MODERN.md).
	ModernCount                int
	ModernNetReliabilityWeight float64
	// Whether the export counted the modern supply. False from an export
	// before the count: the location's modern supply is unknown, and no list
	// publishes it.
	ModernCounted bool
}

// scores are [0, max], where 0 is best
const MaxClientScore = 50
const ClientScoreSampleCount = 200

// The width of a tier in score points: a tier is a score's twentieths, so a
// missing latency or throughput test (two tiers) costs 40.
const ClientScorePerTier = 20

// The tier of a provider past a mode's latency or throughput cutoff: one past
// MaxNativeClientScoreTier, the highest tier a
// score within the cutoffs can reach. FindProviders2 draws a mode's own
// providers from those within its cutoffs, and treats the rest as backfill.
const ClientScoreCutoffTier = (MaxClientScore + ClientScorePerTier - 1) / ClientScorePerTier

// The highest tier a provider within a mode's cutoffs carries.
const MaxNativeClientScoreTier = MaxClientScore / ClientScorePerTier

// choose a filter that has at least this number of providers
// FIXME this scale based on traffic for region
// const MinExportNetReliabilityWeight = float64(400)

// the number of filtered providers to consider a location stable
const MinStableNetReliabilityWeight = float64(4)

// the client score cache keys hash tag on the (caller location, target) pair
// so that the family spreads across cluster slots. tagging only the caller
// location would concentrate all targets for a popular caller location
// (e.g. us) on a single node, which can exceed the node's memory.
// the sample index stays outside the tag.
func clientScoreLocationCountsKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}c_l", fm, rm, callerLocationId, locationId)
}

func clientScoreLocationGroupCountsKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}c_g", fm, rm, callerLocationId, locationGroupId)
}

func clientScoreLocationAliasKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}a_l", fm, rm, callerLocationId, locationId)
}

func clientScoreLocationGroupAliasKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}a_g", fm, rm, callerLocationId, locationGroupId)
}

func clientScoreLocationFilterKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}f_l", fm, rm, callerLocationId, locationId)
}

func clientScoreLocationGroupFilterKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}f_g", fm, rm, callerLocationId, locationGroupId)
}

func clientScoreLocationSampleKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id, index int) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}s_l_%d", fm, rm, callerLocationId, locationId, index)
}

func clientScoreLocationGroupSampleKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id, index int) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}s_g_%d", fm, rm, callerLocationId, locationGroupId, index)
}

// The per-family facets of the score cache (connect/IPV6.md A8). Under the
// same hash tag as the keys above, so a target's whole family stays on one
// cluster slot:
//
//	{cs_<fm>_<rm>_<caller>_<target>}c_l           un-faceted counts (every provider)
//	{cs_<fm>_<rm>_<caller>_<target>}s_l_<i>       un-faceted sample bucket i
//	{cs_<fm>_<rm>_<caller>_<target>}c_l_<facet>   counts of one family category
//	{cs_<fm>_<rm>_<caller>_<target>}s_l_<facet>_<i>  sample bucket i of that category
//
// with `_g` in place of `_l` for a location group, and <facet> one of "d"
// (dualstack), "4" (v4-only), "6" (v6-only). A faceted export writes every
// facet, an empty one included, so loadClientScores can tell a cache written
// without facets (fall back to the un-faceted keys) from a family with no
// providers. The filter (`f_l`) and alias (`a_l`) keys are shared: the
// stability filter counts public providers of every family, and an alias
// covers every key under its tag.
func clientScoreLocationFacetCountsKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id, facet ipFamilyFacet) string {
	return fmt.Sprintf("%s_%s", clientScoreLocationCountsKey(forceMinimum, rankMode, locationId, callerLocationId), facet)
}

func clientScoreLocationGroupFacetCountsKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id, facet ipFamilyFacet) string {
	return fmt.Sprintf("%s_%s", clientScoreLocationGroupCountsKey(forceMinimum, rankMode, locationGroupId, callerLocationId), facet)
}

func clientScoreLocationFacetSampleKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id, facet ipFamilyFacet, index int) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}s_l_%s_%d", fm, rm, callerLocationId, locationId, facet, index)
}

func clientScoreLocationGroupFacetSampleKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id, facet ipFamilyFacet, index int) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}s_g_%s_%d", fm, rm, callerLocationId, locationGroupId, facet, index)
}

// The modern partition of one target payload's family facets
// (network_client_score_modern.go), under the payload's hash tag and written
// for the same callers.
func clientScoreLocationModernKey(forceMinimum bool, rankMode RankMode, locationId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}m_l", fm, rm, callerLocationId, locationId)
}

func clientScoreLocationGroupModernKey(forceMinimum bool, rankMode RankMode, locationGroupId server.Id, callerLocationId server.Id) string {
	fm := 0
	if forceMinimum {
		fm = 1
	}
	rm, _ := utf8.DecodeRuneInString(rankMode)
	return fmt.Sprintf("{cs_%d_%c_%s_%s}m_g", fm, rm, callerLocationId, locationGroupId)
}

func UpdateClientScores(ctx context.Context, ttl time.Duration, parallel int) (returnErr error) {
	if ttl < time.Millisecond {
		return fmt.Errorf("client score export requires positive ttl")
	}
	nativeSourceStartedAt := server.NowUtc()
	aliasesReady, err := clientScoreAliasReady(ctx)
	if err != nil {
		return fmt.Errorf("read client score alias migration state: %w", err)
	}
	writeLegacyUnchanged := !aliasesReady
	ipFamilyReady, err := clientScoreIpFamilyReady(ctx)
	if err != nil {
		return fmt.Errorf("read client score ip family migration state: %w", err)
	}
	writeUnfacetedPayload := !ipFamilyReady
	sourceLoadSpan := updateClientScoresPhaseMetrics.start(updateClientScoresPhaseSourceLoad)
	defer sourceLoadSpan.finish()
	sourceRows := 0

	loadClientScore := func(result server.PgResult, targetIds [3]any) (lookbackClientScore *ClientScore, reputationFailedNames string, egress *clientScoreEgress) {
		var clientId server.Id
		var networkId server.Id
		var netTypeScore int
		var netTypeScoreSpeed int
		var minRelativeLatencyMillis int
		var maxBytesPerSecond ByteCount
		var hasLatencyTest bool
		var hasSpeedTest bool
		var lookbackIndex int
		var reliabilityWeight float64
		var independentReliabilityWeight float64
		var publiclyUsable bool
		var ipv4Proven bool
		var ipv6Proven bool
		egress = &clientScoreEgress{}
		server.Raise(result.Scan(
			targetIds[0],
			targetIds[1],
			targetIds[2],
			&clientId,
			&networkId,
			&netTypeScore,
			&netTypeScoreSpeed,
			&minRelativeLatencyMillis,
			&maxBytesPerSecond,
			&hasLatencyTest,
			&hasSpeedTest,
			&lookbackIndex,
			&reliabilityWeight,
			&independentReliabilityWeight,
			&publiclyUsable,
			&reputationFailedNames,
			&ipv4Proven,
			&ipv6Proven,
			&egress.egressIndex,
			&egress.egressQuality,
			&egress.publishedCountryCode,
		))
		lookbackClientScore = &ClientScore{
			ClientId:                     clientId,
			LookbackIndex:                lookbackIndex,
			NetworkId:                    networkId,
			NetworkOnly:                  !publiclyUsable,
			IpFamilies:                   clientScoreIpFamilies(ipv4Proven, ipv6Proven),
			ReliabilityWeight:            reliabilityWeight,
			IndependentReliabilityWeight: independentReliabilityWeight,
			MinRelativeLatencyMillis:     minRelativeLatencyMillis,
			MaxBytesPerSecond:            maxBytesPerSecond,
			HasLatencyTest:               hasLatencyTest,
			HasSpeedTest:                 hasSpeedTest,
			Scores:                       map[string]int{},
			Tiers:                        map[string]int{},
		}

		rankModeBases, rankModeMinimumBases := clientScoreRankModeBases(netTypeScore, netTypeScoreSpeed, egress.egressIndex)
		setClientScoreRanks(
			lookbackClientScore,
			rankModeBases,
			rankModeMinimumBases,
			minRelativeLatencyMillis,
			maxBytesPerSecond,
			hasLatencyTest,
			hasSpeedTest,
		)

		return
	}

	// Capture both actual source populations before loading their common gates.
	// A client added between the two queries must receive evidence as well.
	egressSettings := egressIndexSettings()
	// one format for every page of the pass (network_client_score_page_codec.go)
	pageFormat := egressSettings.scorePageFormat()
	glog.Infof("[nclm]client score pages are %s\n", pageFormat)
	pendingScores := []clientScoreSourceRow{}
	cohort := map[server.Id]bool{}
	knownLocationGroupIds := []server.Id{}

	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
	        SELECT
	        	network_client_location_reliability.city_location_id,
	        	network_client_location_reliability.region_location_id,
	        	network_client_location_reliability.country_location_id,
	            network_client_location_reliability.client_id,
	            network_client_location_reliability.network_id,
	            network_client_location_reliability.max_net_type_score,
	            network_client_location_reliability.max_net_type_score_speed,
	            network_client_location_reliability.min_relative_latency_ms,
	            network_client_location_reliability.max_bytes_per_second,
	            network_client_location_reliability.has_latency_test,
	            network_client_location_reliability.has_speed_test,
	            -- fix(beta): see the LEFT JOIN comment below
	            COALESCE(client_connection_reliability_score.lookback_index, 0),
	            COALESCE(client_connection_reliability_score.reliability_weight, 1),
	            COALESCE(client_connection_reliability_score.independent_reliability_weight, 1),
	            -- publicly usable: holds a Public provide key, so a caller from
	            -- any network can settle a contract with it. A provider that is
	            -- in the pool without this is Network-only, and FindProviders2
	            -- hands it out to callers in its own network only.
	            EXISTS (
	            	SELECT 1 FROM provide_key
	            	WHERE
	            		provide_key.client_id = network_client_location_reliability.client_id AND
	            		provide_key.provide_mode = $1
	            ),
	            COALESCE(provider_egress_health.reputation_failed_names, ''),
	            network_client_location_reliability.ipv4_proven,
	            network_client_location_reliability.ipv6_proven,
	            -- the egress index (connect/GEOMAP.md §10.4) and the country
	            -- the provider is published under, which the country gate reads
	            network_client_location_reliability.egress_index,
	            network_client_location_reliability.egress_quality,
	            country_location.country_code

	        FROM network_client_location_reliability

	        INNER JOIN network_client ON
	            network_client.client_id = network_client_location_reliability.client_id

	        LEFT JOIN location AS country_location ON
	            country_location.location_id = network_client_location_reliability.country_location_id

	        -- fix(beta): same class of issue as UpdateClientLocations above --
	        -- an INNER JOIN here requires a reliability score to already exist
	        -- before a client counts toward its location's stability filter at
	        -- all, which the reliability-scoring pipeline may never produce at
	        -- this env's small/cold-start scale. LEFT JOIN plus the COALESCE
	        -- defaults above treats an unscored client as neutral (full
	        -- weight, lookback 0) rather than excluding it outright.
	        LEFT JOIN client_connection_reliability_score ON
	        	client_connection_reliability_score.client_id = network_client_location_reliability.client_id
	        LEFT JOIN provider_egress_health ON
	                provider_egress_health.client_id = network_client_location_reliability.client_id AND
	                provider_egress_health.measured_at >= $3
	        WHERE
	            network_client.active = true AND
	            network_client.source_client_id IS NULL AND
	        	network_client_location_reliability.connected = true AND
	        	network_client_location_reliability.valid = true AND
	        	-- the candidate pool, unlike the public count in
	        	-- UpdateClientLocations, carries every provider that can settle
	        	-- a contract with *someone*: Public for any caller, Network for
	        	-- callers in the provider's own network. GetProvideRelationship
	        	-- only ever returns one of those two, so this pair is exactly
	        	-- the set CreateContract can accept. FindProviders2 then decides
	        	-- eligibility per request -- it has to be done there and not
	        	-- here, because the score cache is keyed by (forceMinimum,
	        	-- rankMode, locationId, callerLocationId) and is not
	        	-- network-scoped.
	        	--
	        	-- Restricting this to Public would remove Network-only
	        	-- providers from their own network's discovery, which works
	        	-- today: such a contract escrows from that network's balance.
	        	-- Stream is still excluded:
	        	-- resolveNonCompanionProvideMode can resolve a Stream-only
	        	-- destination as a companion, but that dead-ends at
	        	-- CreateCompanionTransferEscrow, which needs a pre-existing
	        	-- reverse origin contract, so it can never bootstrap a session.
	        	--
	        	-- GetProviderLocations gates on loadLocationStables, populated
	        	-- from here; see exportClientScores for why the ClientFilter it
	        	-- reads stays Public-only.
	        	EXISTS (
	        		SELECT 1 FROM provide_key
	        		WHERE
	        			provide_key.client_id = network_client_location_reliability.client_id AND
	        			provide_key.provide_mode IN ($1, $2)
	        	)
	        `,
			ProvideModePublic,
			ProvideModeNetwork,
			server.NowUtc().Add(-ProviderEgressHealthMaxAge).UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				sourceRows++
				var cityLocationId, regionLocationId, countryLocationId *server.Id
				lookbackClientScore, reputationFailedNames, egress := loadClientScore(result, [3]any{&cityLocationId, &regionLocationId, &countryLocationId})
				pendingScores = append(pendingScores, clientScoreSourceRow{
					score: lookbackClientScore, cityId: cityLocationId, regionId: regionLocationId,
					countryId: countryLocationId, reputationFailedNames: reputationFailedNames, egress: egress,
				})
				cohort[lookbackClientScore.ClientId] = true
			}
		})

		result, err = conn.Query(
			ctx,
			clientScoreLocationGroupSourceSQL,
			ProvideModePublic,
			ProvideModeNetwork,
			server.NowUtc().Add(-ProviderEgressHealthMaxAge).UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				sourceRows++
				var cityGroups, regionGroups, countryGroups []server.Id
				lookbackClientScore, reputationFailedNames, egress := loadClientScore(result, [3]any{&cityGroups, &regionGroups, &countryGroups})
				pendingScores = append(pendingScores, clientScoreSourceRow{
					score: lookbackClientScore, reputationFailedNames: reputationFailedNames, egress: egress,
					locationGroup: true, locationGroupIds: clientScoreDistinctGroupIds(cityGroups, regionGroups, countryGroups),
				})
				cohort[lookbackClientScore.ClientId] = true
			}
		})

		// Every group is an export target, including one whose members have no
		// supply, so FindProviders2 can tell it from a group never written.
		result, err = conn.Query(
			ctx,
			`
			SELECT location_group_id
			FROM location_group
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				sourceRows++
				var locationGroupId server.Id
				server.Raise(result.Scan(&locationGroupId))
				knownLocationGroupIds = append(knownLocationGroupIds, locationGroupId)
			}
		})
	})

	countFilter := newProviderCommonFilterForClients(ctx, slices.Collect(maps.Keys(cohort)))
	// this export decides its own reserve and drops below, and none of what it
	// decides before reads the last one's
	countFilter.countryReserve = nil
	countFilter.countryDrops = nil
	glog.Infof(
		"[nclm]reliability check: %d connected providers held without a completed one (rule applies: %t)\n",
		len(countFilter.reliabilityUnchecked),
		countFilter.reliabilityWitnessRequired,
	)
	// SourceMap in the native census has always covered the full accepted
	// health map, including providers outside this serving cohort. Keep that
	// diagnostic population and its exact evidence window unchanged.
	countFilter.healthCounts, countFilter.healthWindowEnd = getAllProviderEgressHealthCountsSnapshot(ctx)
	// The URL-success rule's country guard over the public cohort, the
	// population of the location counts and the dashboard, from the evidence
	// just loaded, by country and network, its margin held against the guard
	// the last export published, whichever process ran it.
	clientIdOnlineCountryCodes := map[server.Id]string{}
	onlineSuccessBaseline := func() *providerOnlineSuccessBaseline {
		clientIdNetworkIds := map[server.Id]server.Id{}
		for _, row := range pendingScores {
			if !row.score.NetworkOnly {
				clientIdOnlineCountryCodes[row.score.ClientId] = normalizeCountryCode(row.egress.publishedCountryCode)
				clientIdNetworkIds[row.score.ClientId] = row.score.NetworkId
			}
		}
		return newProviderOnlineSuccessBaseline(countFilter, clientIdOnlineCountryCodes, clientIdNetworkIds, egressSettings, readProviderOnlineSuccessPreviousBaseline(ctx, "the score export"))
	}()
	countFilter.onlineSuccessBaseline = onlineSuccessBaseline

	// keyed by lookback index (see ClientLookbacks): 1 = the hour, 2 = 12h.
	// The hour threshold is the gate that decides whether a provider is in the
	// market at all. It sat at 0.99 -- less than one bad block in 60 -- which
	// left no slack for a reconnect that straddles a block boundary (the block
	// carrying only the new-connection sync has no established sync, so it is
	// invalid however tolerant the rule is). 0.95 allows three such blocks an
	// hour. Repeated reconnects still fail it: they are real user impact, and
	// `client_reliability_valid` only forgives ONE per block.
	minIndependentReliabilityWeights := providerReliabilityMinimums()

	// The ARIN canary chooses this publication's serving database before any
	// provider is decided, and publishes the choice before the export so the
	// request-time readers apply it while targets are rewritten
	// (arindb_canary_model.go). Without a readable decision the readers would
	// fall back to each row's latest slot, so a failed write stops the export,
	// and the choice follows the previous one, so a failed read of it does too.
	arindbDecision, err := decideArindbCanaryForPublication(
		ctx,
		nativeSourceStartedAt,
		pendingScores,
		&countFilter,
		egressSettings,
		minIndependentReliabilityWeights,
	)
	if err != nil {
		return err
	}
	if err := writeArindbCanaryDecision(ctx, arindbDecision, ttl); err != nil {
		return fmt.Errorf("publish arindb canary decision: %w", err)
	}

	// The providers their pings drop (provider_country_verdict.go) and the country
	// reserve (provider_country_reserve.go), before a gate takes their providers out
	// of the maps: from here on the filter decides them as every reader of what they
	// publish does.
	countryDrops, countryReserve := newClientScoreCountryDrops(
		pendingScores,
		getProviderCountryDrops(ctx, server.NowUtc()),
		countFilter,
		egressSettings,
	)
	countFilter.countryDrops = countryDrops.clientIds
	pendingScores = countryDrops.targetRows(pendingScores)
	setProviderCountryDropsInForce(ctx, countryDrops.decided, countryDrops.clientIds)
	glog.Infof("[nclm]country verdicts: %s\n", countryDrops.logSummary())
	countFilter.countryReserve = countryReserve.servingClientIds
	pendingScores = countryReserve.targetRows(pendingScores)
	setProviderCountryReserve(ctx, countryReserve, server.NowUtc().Add(ttl))
	glog.Infof("[nclm]country reserve: %s\n", countryReserve.logSummary())

	targetMaps := newClientScoreTargetMaps(pendingScores, knownLocationGroupIds, countFilter.hasHardEgressFailure)
	locationClientScores := targetMaps.locationClientScores
	locationGroupClientScores := targetMaps.locationGroupClientScores
	clientIdEgresses := targetMaps.clientIdEgresses
	hardExcludedClientIds := targetMaps.hardExcludedClientIds
	pendingScores = nil
	cohort = nil

	// The rules of connect/GEOMAP.md §10.3 for every provider of the pool, once
	// each: a client sits in several location and group maps, each with its
	// own ClientScore, and must be decided the same way in all of them.
	clientIdEgressDecisions := map[server.Id]providerEgressDecision{}
	// the providers the URL bar alone keeps out of Online, which the country
	// floor admits from (network_client_score_country_floor.go)
	clientIdBarredFromOnline := map[server.Id]bool{}
	reasonCounts := map[string]int{}
	onlineCount := 0
	// each bucket's members by modern outcome (FP2-MODERN.md, "Observability")
	modernCounts := newProviderModernCounts()
	for clientId, egress := range clientIdEgresses {
		facts := countFilter.egressFacts(
			clientId,
			egress.publishedCountryCode,
			egress.egressIndex,
			egress.egressQuality,
			egressSettings,
		)
		decision := decideProviderEgress(facts)
		countProviderModern(modernCounts, facts, decision)
		clientIdEgressDecisions[clientId] = decision
		if providerEgressBarredFromOnline(facts, decision) {
			clientIdBarredFromOnline[clientId] = true
		}
		if decision.reason != "" {
			reasonCounts[decision.reason] += 1
		}
		if decision.online {
			onlineCount += 1
		}
	}
	glog.Infof(
		"[nclm]egress rules: %d providers decided, %d hard excluded from the pool, out of a bucket by reason %v, %d in the online bucket\n",
		len(clientIdEgressDecisions),
		len(hardExcludedClientIds),
		reasonCounts,
		onlineCount,
	)
	glog.Infof("[nclm]online url-success rule: %s\n", onlineSuccessBaseline.logSummary())
	glog.Infof("[nclm]modern providers: %s\n", providerModernSummary(modernCounts))

	// The capability classification of every decided provider and, for a
	// downgraded one, its classified decision (FP2-PROTOCOL.md §3.3, §3.4).
	// The strict decisions above stay the ones today's facets, the counts
	// and the hard gate read.
	clientIdIpFamilies := targetMaps.clientIdIpFamilies
	clientIdCapabilities := map[server.Id]*clientScoreCapability{}
	capabilityClassCounts := map[providerCapabilityClass]int{}
	downgradedCount := 0
	postQuantumPositiveCount := 0
	for clientId, egress := range clientIdEgresses {
		capability := newClientScoreCapability(clientId, clientIdIpFamilies[clientId], egress, countFilter, egressSettings)
		clientIdCapabilities[clientId] = capability
		capabilityClassCounts[capability.classification.class] += 1
		if capability.classification.downgraded() {
			downgradedCount += 1
		}
		if capability.postQuantumPositive {
			postQuantumPositiveCount += 1
		}
	}
	// The providers on offer and, of them, the ones a native list holds, by the
	// strict decision or the classified one. Their downloads give the share of
	// its weight that each keeps (network_client_score_download.go).
	offerClientIds := []server.Id{}
	nativeClientIds := []server.Id{}
	for clientId, decision := range clientIdEgressDecisions {
		if decision.quality || decision.speed || decision.online {
			offerClientIds = append(offerClientIds, clientId)
		}
		classified := clientIdCapabilities[clientId].decision
		if decision.quality || decision.speed || classified.quality || classified.speed {
			nativeClientIds = append(nativeClientIds, clientId)
		}
	}
	downloads := readClientScoreDownloads(ctx, countFilter.now, offerClientIds, egressSettings)
	countFilter.drawScales = downloads.drawScales(nativeClientIds, egressSettings)
	glog.Infof("[nclm]draw by measured speed: %t, %d of %d native providers keep a part of their weight\n", countFilter.drawScales != nil, len(countFilter.drawScales), len(nativeClientIds))
	// Strict post-quantum readers use the measured signal once the URL
	// probe has measured a whole evidence window, and today's sources until
	// then (§10 step 3): ClientScore.Modern follows the same marker, read
	// before any score is written.
	postQuantumReady, err := GetClientScorePostQuantumReady(ctx)
	if err != nil {
		return fmt.Errorf("read client score post-quantum marker: %w", err)
	}
	glog.Infof(
		"[nclm]capabilities: classes A %d, B %d, C %d, D %d; %d downgraded; %d post-quantum positive; post-quantum marker %t\n",
		capabilityClassCounts[providerCapabilityClassA],
		capabilityClassCounts[providerCapabilityClassB],
		capabilityClassCounts[providerCapabilityClassC],
		capabilityClassCounts[providerCapabilityClassD],
		downgradedCount,
		postQuantumPositiveCount,
		postQuantumReady,
	)

	// set each client score to its lowest lookback, decided the same way in
	// every location and group map it sits in
	migrateClientScore := func(clientScore *ClientScore) {
		rankClientScore(
			clientScore,
			clientIdEgressDecisions[clientScore.ClientId],
			countFilter,
			egressSettings,
			minIndependentReliabilityWeights,
		)
		capability := clientIdCapabilities[clientScore.ClientId]
		// the index flag (FP2-MODERN.md): the decision's, from the probe's
		// evidence for every provider, network-only ones included, and once
		// the post-quantum marker is set, a positive post-quantum signal with
		// resizable windows (FP2-PROTOCOL.md §12.4). No provider is modern by
		// its own declaration (owner, 2026-11-13).
		setModern := func(clientScore *ClientScore) {
			if postQuantumReady {
				clientScore.Modern = capability != nil && capability.postQuantumModern
			}
		}
		setModern(clientScore)
		if capability == nil {
			return
		}
		clientScore.CapabilityDowngrades = capability.classification.downgrades
		capability.setPostQuantum(clientScore)
		if capability.classification.downgraded() {
			// the classified copy, for the capability facets only: the
			// classified decision's buckets and weights, the same
			// performance tiers (§4.3)
			classified := *clientScore
			rankClientScoreWithCounts(
				&classified,
				capability.decision,
				capability.counts,
				capability.hasCounts,
				countFilter,
				egressSettings,
				minIndependentReliabilityWeights,
			)
			// the ranking index of the copy's class (§3.4): its forgiven runs
			// are no failures of the capabilities it keeps
			if egress := clientIdEgresses[clientScore.ClientId]; egress != nil && egress.egressIndex != nil {
				rankClientScoreCapabilityTiers(&classified, capability.counts, countFilter.now, egressSettings)
			}
			setModern(&classified)
			clientScore.capabilityCopy = &classified
		}
	}
	for _, clientScores := range locationClientScores {
		for _, clientScore := range clientScores {
			migrateClientScore(clientScore)
		}
	}
	for _, clientScores := range locationGroupClientScores {
		for _, clientScore := range clientScores {
			migrateClientScore(clientScore)
		}
	}
	// capture the flag's presence reads these decisions (ctf_presence_model.go);
	// off unless ctf.yml turns it on, and never a reason for the export to fail
	publishCtfPresenceProviders(ctx, nativeSourceStartedAt, locationClientScores, clientIdEgresses)
	nativeCensus := newClientScoreNativeCensus(nativeSourceStartedAt, server.NowUtc(), countFilter.healthWindowEnd, countFilter.healthCounts, locationClientScores, locationGroupClientScores)
	nativeCensus.Arindb = arindbDecision.nativeSummary()

	// The country floor (network_client_score_country_floor.go), after the
	// presence and the census read the decisions as the URL bar made them:
	// a country with too few online providers gets its best few below the
	// bar online, in every target its providers sit in.
	countryCodes := map[server.Id]string{}
	for countryCode, countryLocationId := range countryCodeLocationIds() {
		countryCodes[countryLocationId] = countryCode
	}
	countryFloor := applyClientScoreCountryFloor(
		egressSettings.CountryFloorProviders,
		locationClientScores,
		locationGroupClientScores,
		countryCodes,
		clientIdBarredFromOnline,
		clientIdCapabilities,
	)
	glog.Infof("[nclm]country floor: %s\n", countryFloor.logSummary())

	// location id -> network id
	excludeLocationNetworkIds := map[server.Id]map[server.Id]bool{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_id,
				client_location_id
			FROM exclude_network_client_location
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				sourceRows++
				var networkId server.Id
				var clientLocationId server.Id
				server.Raise(result.Scan(
					&networkId,
					&clientLocationId,
				))
				networkIds, ok := excludeLocationNetworkIds[clientLocationId]
				if !ok {
					networkIds = map[server.Id]bool{}
					excludeLocationNetworkIds[clientLocationId] = networkIds
				}
				networkIds[networkId] = true
			}
		})
	})

	clientLocationIds := []server.Id{
		// no client location match
		server.Id{},
	}
	clientLocationIds = append(clientLocationIds, slices.Collect(maps.Values(countryCodeLocationIds()))...)

	targets := targetMaps.targets()
	// published with encoded-empty payloads: every row hard-excluded, or a
	// known group without rows
	emptyTargetCount := 0
	for _, target := range targets {
		if len(target.clientScores) == 0 {
			emptyTargetCount += 1
		}
	}
	// Also published empty: each target the previous export wrote from rows
	// that no row names now, so the providers that left it stop being served
	// before the cache ttl. The manifest of every target this export may leave
	// readable is published before any document.
	previousTargetManifest, err := readClientScoreTargetManifest(ctx)
	if err != nil {
		return fmt.Errorf("read client score target manifest: %w", err)
	}
	manifestTime := server.NowUtc()
	// All payload generations from this export expire with its write-ahead
	// record, even when a batch runs late or the final publication fails.
	ctx = context.WithValue(ctx, clientScoreExportExpiryContextKey{}, manifestTime.Add(ttl))
	departedTargets, targetManifest := targetMaps.departedTargets(previousTargetManifest, manifestTime, ttl)
	targets = append(targets, departedTargets...)
	// the admitted supply these documents hold, the floor's admissions
	// included, published once they all are
	supply := newClientScoreSupply(manifestTime, locationClientScores, departedTargets, countryCodes)
	supply.countryFloor = maps.Clone(countryFloor.countryCounts)
	supply.countryFloorFleet = countryFloor.fleetCounts()
	supply.countryReserve = maps.Clone(countryReserve.countryCounts)
	supply.countryVerdicts = countryDrops.stateCounts()
	supply.pool = &clientScorePool{
		onlineCount:            onlineCount + len(countryFloor.strictClientIds),
		reliabilityFailedCount: countFilter.reliabilityGateFailedCount(),
	}
	if err := writeClientScoreTargetManifest(ctx, targetManifest, ttl); err != nil {
		return fmt.Errorf("publish client score target manifest: %w", err)
	}
	updateClientScoresPhaseMetrics.addWork(updateClientScoresPhaseSourceLoad, sourceRows, 0)
	sourceLoadSpan.finish()

	var wg sync.WaitGroup
	var exportCount atomic.Uint32
	workerLimit := max(1, parallel)
	returnErrs := make(chan error, workerLimit)
	targetExportTotal := 2 * len(clientScorePerformanceTargets) * len(targets)
	targetBlockSize := 0
	if len(targets) != 0 {
		targetBlockSize = (len(targets) + workerLimit - 1) / workerLimit
	}

	for i := 0; i < len(targets); i += targetBlockSize {
		blockTargets := targets[i:min(len(targets), i+targetBlockSize)]

		wg.Add(1)
		go func() {
			defer wg.Done()
			connect.HandleError(func() {
				// the encoded scores of the target this worker visits, so that
				// a score is encoded once for all its pages of the visit
				pieces := newClientScorePagePieces(defaultClientScoreExportSettings())
				defer pieces.reset()
				server.Redis(ctx, func(r server.RedisClient) {
					for _, forceMinimum := range []bool{false, true} {
						for rankMode, _ := range clientScorePerformanceTargets {
							// The sets are independent and hash to different cluster slots, so
							// multi/exec cannot span them. Encode directly into the bounded
							// writer. Partitioning by target, rather than caller, lets one gob
							// payload fan out to every caller whose blocked-network set leaves
							// that target unchanged.
							err := writeClientScoreRedisStream(ctx, r, ttl, func(emit func(clientScoreRedisSet) error) error {
								for _, target := range blockTargets {
									exportIndex := exportCount.Add(1)
									kind := "location"
									if target.locationGroup {
										kind = "location_group"
									}
									keys := newClientScoreTargetKeys(forceMinimum, rankMode, target)
									// Target-oriented export has thousands more progress units than
									// the old caller-oriented loop. Keep production progress useful
									// without turning the root CPU fix into a log-volume regression.
									if exportIndex == 1 || exportIndex%100 == 0 || int(exportIndex) == targetExportTotal {
										glog.Infof(
											"[nclm]export client score target[%d/%d] %s=%s callers=%d\n",
											exportIndex,
											targetExportTotal,
											kind,
											target.id,
											len(clientLocationIds),
										)
									}
									var nativeFanout *clientScoreNativeFanout
									if !forceMinimum {
										nativeFanout = newClientScoreNativeFanout(ctx, r, keys.counts, ttl, nativeCensus, emit)
									}
									if err := emitClientScoreTargetFanout(
										clientLocationIds,
										target.clientScores,
										excludeLocationNetworkIds,
										keys,
										func(clientScores map[server.Id]*ClientScore) clientScoreExportPayload {
											return exportClientScoresWithPieces(forceMinimum, rankMode, clientScores, pageFormat, pieces)
										},
										writeLegacyUnchanged,
										writeUnfacetedPayload,
										emit,
										nativeFanout,
									); err != nil {
										return err
									}
									// the next target's scores are other scores
									pieces.reset()
									glog.V(2).Infof(
										"[nclm]updated client score target %s=%s for %d callers\n",
										kind,
										target.id,
										len(clientLocationIds),
									)
								}
								return nil
							})
							if err != nil {
								select {
								case <-ctx.Done():
									return
								case returnErrs <- err:
									return
								}
							}
						}
					}
				})
			}, func(err error) {
				// A recovered worker panic must prevent publication of the alias
				// migration marker. Keep wg.Done outside HandleError so the error
				// reaches this bounded channel before the waiter can close it.
				select {
				case <-ctx.Done():
				case returnErrs <- fmt.Errorf("client score export worker panic: %w", err):
				}
			})
		}()
	}

	wg.Wait()
	close(returnErrs)

	returnErr = finishClientScoreExport(ctx, returnErrs)

	if returnErr == nil {
		// Merge completion without forgetting an older overlapping export's
		// live targets. Their deadlines, not completion order, bound retention.
		if err := writeClientScoreTargetManifest(ctx, targetMaps.targetManifest(server.NowUtc()), ttl); err != nil {
			// the manifest published before the documents still names the
			// departed targets, so the next export clears them again
			glog.Errorf("[nclm]publish client score target manifest: %s\n", err)
		}
		if writeLegacyUnchanged {
			if err := markClientScoreAliasReady(ctx); err != nil {
				return fmt.Errorf("publish client score alias migration state: %w", err)
			}
			glog.Infof("[nclm]client score alias schema ready; legacy duplicate payloads will expire naturally\n")
		}
		if err := markClientScoreProviderEligibilityReady(ctx); err != nil {
			return fmt.Errorf("publish client score provider eligibility state: %w", err)
		}
		// after every target joined: this export's pages carry the modern
		// flag and partition (FP2-MODERN.md, "Rollout", step 5)
		if err := markClientScoreModernReady(ctx, nativeSourceStartedAt); err != nil {
			return fmt.Errorf("publish client score modern partition state: %w", err)
		}
		if writeUnfacetedPayload {
			if err := markClientScoreIpFamilyReady(ctx); err != nil {
				return fmt.Errorf("publish client score ip family migration state: %w", err)
			}
			glog.Infof("[nclm]client score ip family facets ready; un-faceted payloads will expire naturally\n")
		}
		glog.Infof("[nclm]client score provider eligibility ready; derived and inactive clients excluded\n")
		if err := writeClientScoreNativeCensus(ctx, nativeCensus, ttl); err != nil {
			return fmt.Errorf("publish native client score census: %w", err)
		}
		// The guard this export decided Online by, with its kill switch and
		// floor, for provider status, inspection and the exempt-country
		// gauge. A reader without it exempts every country, so a failure here
		// leaves the export standing.
		if err := publishProviderOnlineSuccessBaseline(ctx, onlineSuccessBaseline, ttl); err != nil {
			glog.Errorf("[nclm]publish online url-success guard: %s\n", err)
		}
		// The country floor's strict admissions, which the location counts
		// count as this export serves them. Counts without them count the
		// decisions alone, so a failure here leaves the export standing.
		if err := publishProviderCountryFloor(ctx, countryFloor.strictClientIds, ttl, egressSettings.CountryFloorRedisTimeout); err != nil {
			glog.Errorf("[nclm]publish country floor: %s\n", err)
		}
		// published by this process alone while it holds the newest
		// measurement (network_client_score_supply.go)
		clientScoreSupplyMetrics.publish(ctx, supply)
		// The named-provider sets of this export (FP2-PROTOCOL.md §4.4,
		// §12.4). A reader without them labels a named provider ipv4 and
		// dualproto, and refuses it to a strict post-quantum request once
		// the marker is set, so a failure here leaves the export standing.
		if err := publishProviderCapabilitySets(ctx, clientIdCapabilities, clientIdIpFamilies, ttl); err != nil {
			glog.Errorf("[nclm]publish provider capability sets: %s\n", err)
		}
		// The providers on offer, which the full test's first stages cover
		// (provider_url_probe_full_test_turns.go). It serves no request, so a
		// failure here leaves the export standing.
		if err := publishProviderFullTestOffer(ctx, offerClientIds, ttl, DefaultProviderFullTestSettings()); err != nil {
			glog.Errorf("[nclm]publish full test offer: %s\n", err)
		}
		// after a complete export: the marker turns strict post-quantum
		// readers to the measured signal once the URL probe has measured a
		// whole evidence window, and back to today's sources when it stops
		// (§10)
		if postQuantumMarked, err := MarkClientScorePostQuantumReady(ctx, ttl); err != nil {
			glog.Errorf("[nclm]mark client score post-quantum ready: %s\n", err)
		} else if postQuantumMarked != postQuantumReady {
			glog.Infof("[nclm]client score post-quantum marker now %t\n", postQuantumMarked)
		}
		// The shares these lists were weighted by, for provider status. Without
		// them it shows a slow provider's whole weight, so a failure here leaves
		// the export standing.
		if err := publishClientScoreDrawScales(ctx, countFilter.drawScales, ttl, egressSettings.CountryFloorRedisTimeout); err != nil {
			glog.Errorf("[nclm]publish draw scales: %s\n", err)
		}
		// what the providers' downloads say of these lists, as metrics
		publishClientScoreDownloads(downloads, countFilter.drawScales, locationClientScores, countryCodes)
		glog.Infof(
			"[nclm]update %d client locations x %d location scores, %d location group scores, %d of them empty, %d departed targets cleared\n",
			len(clientLocationIds),
			len(locationClientScores),
			len(locationGroupClientScores),
			emptyTargetCount,
			len(departedTargets),
		)
		// The providers whose newest URL runs carried nothing
		// (provider_egress_failed_in_a_row.go), as metrics only.
		runProviderFailedInARowCount(ctx, countFilter, clientIdOnlineCountryCodes, egressSettings)
	} else {
		glog.Infof("[nclm]update err = %s\n", returnErr)
	}

	return
}

// loadClientScores draws up to n scores for the requested targets from the
// cache, facet by facet in preference order (connect/IPV6.md A8): every
// sample of the first facet is eligible before any of the second, so a
// v4-capable request that finds enough dualstack providers never reaches the
// v4-only buckets. A target whose facets are absent was written by an
// exporter without facets; its un-faceted buckets are drawn last and their
// legacy scores read as v4-only, so a v6 request finds nothing in them,
// which is the truth about what such a cache proves.
func loadClientScores(
	forceMinimum bool,
	rankMode RankMode,
	ctx context.Context,
	locationIds map[server.Id]bool,
	locationGroupIds map[server.Id]bool,
	clientLocationId server.Id,
	n int,
	facets []ipFamilyFacet,
	observations ...*findProviders2LoadObservation,
) (clientScores map[server.Id]*ClientScore, returnErr error) {
	clientScores, _, returnErr = loadClientScoresWithCursor(forceMinimum, rankMode, ctx, locationIds, locationGroupIds, clientLocationId, n, facets, observations...)
	return
}

func loadClientScoresWithCursor(
	forceMinimum bool,
	rankMode RankMode,
	ctx context.Context,
	locationIds map[server.Id]bool,
	locationGroupIds map[server.Id]bool,
	clientLocationId server.Id,
	n int,
	facets []ipFamilyFacet,
	observations ...*findProviders2LoadObservation,
) (clientScores map[server.Id]*ClientScore, cursor *clientScoreCursor, returnErr error) {
	return loadClientScoresWithPartition(forceMinimum, rankMode, ctx, locationIds, locationGroupIds, clientLocationId, n, facets, clientScorePartitionOff, observations...)
}

// loadClientScoresWithCursor in a partition mode
// (network_client_score_modern.go).
func loadClientScoresWithPartition(
	forceMinimum bool,
	rankMode RankMode,
	ctx context.Context,
	locationIds map[server.Id]bool,
	locationGroupIds map[server.Id]bool,
	clientLocationId server.Id,
	n int,
	facets []ipFamilyFacet,
	partition clientScorePartitionMode,
	observations ...*findProviders2LoadObservation,
) (clientScores map[server.Id]*ClientScore, cursor *clientScoreCursor, returnErr error) {
	return loadClientScoresInFacetOrder(forceMinimum, rankMode, ctx, locationIds, locationGroupIds, clientLocationId, n, facets, true, partition, observations...)
}

// The non-forced union pool of either mode is the whole online bucket: it
// holds the mode's native members and every online provider, and every native
// member of either mode is online. Online reads Quality's, whose key the
// location picker already reads as the native-or-online supply.
const onlineClientScoreSourceRankMode = RankModeQuality

// Loads the online bucket (RankModeOnline) from the non-forced union pool,
// never the native pages, which hold one mode's native members only, nor the
// forced pool, which has no online requirement. The requested facets share
// one draw order, so a preferred family cannot crowd the others out of the
// rows the request reads.
func loadOnlineClientScoresWithCursor(
	ctx context.Context,
	locationIds map[server.Id]bool,
	locationGroupIds map[server.Id]bool,
	clientLocationId server.Id,
	n int,
	facets []ipFamilyFacet,
	partition clientScorePartitionMode,
	observations ...*findProviders2LoadObservation,
) (map[server.Id]*ClientScore, *clientScoreCursor, error) {
	return loadClientScoresInFacetOrder(false, onlineClientScoreSourceRankMode, ctx, locationIds, locationGroupIds, clientLocationId, n, facets, false, partition, observations...)
}

// With facetPriority every page of a preferred facet is drawn before any page
// of the next (see loadClientScores); without it, the pages of every requested
// facet are drawn in one shuffled order. A partitioned mode
// (network_client_score_modern.go) applies that order within each phase: the
// modern pages of every facet first, then, unless modern-only, the others,
// the un-faceted fallback of older exporters last.
func loadClientScoresInFacetOrder(
	forceMinimum bool,
	rankMode RankMode,
	ctx context.Context,
	locationIds map[server.Id]bool,
	locationGroupIds map[server.Id]bool,
	clientLocationId server.Id,
	n int,
	facets []ipFamilyFacet,
	facetPriority bool,
	partition clientScorePartitionMode,
	observations ...*findProviders2LoadObservation,
) (clientScores map[server.Id]*ClientScore, cursor *clientScoreCursor, returnErr error) {
	return loadClientScoresWithOptions(forceMinimum, rankMode, ctx, locationIds, locationGroupIds, clientLocationId, n, facets, facetPriority, partition, clientScoreReadOptions{}, observations...)
}

// loadClientScoresInFacetOrder with read options (clientScoreReadOptions).
func loadClientScoresWithOptions(
	forceMinimum bool,
	rankMode RankMode,
	ctx context.Context,
	locationIds map[server.Id]bool,
	locationGroupIds map[server.Id]bool,
	clientLocationId server.Id,
	n int,
	facets []ipFamilyFacet,
	facetPriority bool,
	partition clientScorePartitionMode,
	options clientScoreReadOptions,
	observations ...*findProviders2LoadObservation,
) (clientScores map[server.Id]*ClientScore, cursor *clientScoreCursor, returnErr error) {
	var observation *findProviders2LoadObservation
	if 0 < len(observations) {
		observation = observations[0]
	}
	server.Redis(ctx, func(r server.RedisClient) {
		// plain pipeline instead of tx: independent gets across cluster slots
		pipe := r.Pipeline()
		locationReads, locationGroupReads := newClientScoreTargetReads(
			forceMinimum,
			rankMode,
			locationIds,
			locationGroupIds,
			clientLocationId,
			facets,
			func(key string) *redis.StringCmd {
				return pipe.Get(ctx, key)
			},
		)
		if err := execClientScoreReadPipeline(ctx, pipe); err != nil {
			clientScoreReadMetrics.counts.Inc()
			returnErr = fmt.Errorf("read client score counts: %w", err)
			return
		}

		facetPageSets, unfacetedPages, targetStates, sourceIncomplete, err := clientScoreTargetPagesWithOptions(
			forceMinimum,
			rankMode,
			clientLocationId,
			facets,
			locationReads,
			locationGroupReads,
			observation,
			options,
		)
		if err != nil {
			returnErr = err
			return
		}
		if partition != clientScorePartitionOff {
			for state, targetCount := range targetStates {
				findProviders2ModernPartitionTargets.WithLabelValues("union", state).Add(float64(targetCount))
			}
		}

		modernGroups := []map[string]clientScorePage{}
		otherGroups := []map[string]clientScorePage{}
		recoveryGroups := []map[string]clientScorePage{}
		for _, facetPageSet := range facetPageSets {
			switch partition {
			case clientScorePartitionModernFirst:
				modernGroups = append(modernGroups, facetPageSet.modern)
				otherGroups = append(otherGroups, facetPageSet.other)
			case clientScorePartitionModernOnly:
				modernGroups = append(modernGroups, facetPageSet.modern)
				recoveryPageKVs := map[string]clientScorePage{}
				for key, page := range facetPageSet.other {
					if page.modernRecovery {
						recoveryPageKVs[key] = page
					}
				}
				recoveryGroups = append(recoveryGroups, recoveryPageKVs)
			default:
				// one class-blind group, without the partition's checksums
				pages := map[string]clientScorePage{}
				for _, classPages := range []map[string]clientScorePage{facetPageSet.modern, facetPageSet.other} {
					for key, page := range classPages {
						page.hasModernChecksum = false
						pages[key] = page
					}
				}
				otherGroups = append(otherGroups, pages)
			}
		}
		// an older exporter's pages, whose scores decode as not modern
		if partition != clientScorePartitionModernOnly {
			otherGroups = append(otherGroups, unfacetedPages)
		} else if observation != nil {
			// left unread: refused by capability without a read
			unreadPages := []map[string]clientScorePage{unfacetedPages}
			for _, facetPageSet := range facetPageSets {
				unreadPages = append(unreadPages, facetPageSet.other)
			}
			for _, pages := range unreadPages {
				for _, page := range pages {
					observation.unreadNonModernRows += page.expectedCount
				}
			}
		}
		if !facetPriority {
			merge := func(groups []map[string]clientScorePage) []map[string]clientScorePage {
				pages := map[string]clientScorePage{}
				for _, group := range groups {
					maps.Copy(pages, group)
				}
				return []map[string]clientScorePage{pages}
			}
			modernGroups = merge(modernGroups)
			otherGroups = merge(otherGroups)
			if len(recoveryGroups) != 0 {
				recoveryGroups = merge(recoveryGroups)
			}
		}
		cursor = newClientScorePhasedCursor(modernGroups, otherGroups, observation)
		if len(recoveryGroups) != 0 {
			cursor.modernRecoveryPages = newClientScorePhasedCursor(nil, recoveryGroups, nil).pages
		}
		cursor.sourceIncomplete = sourceIncomplete
		clientScores, returnErr = cursor.readWithClient(ctx, r, n)
	})

	return
}

// the response location from the score's cached location ids and the
// process-local directory. nil when the ids are unknown (cache blobs written
// before the ids were cached, group-keyed samples) or when the directory has
// not loaded yet or cannot resolve the country.
func resolveProviderLocation(
	directory map[server.Id]*locationDirectoryEntry,
	clientScore *ClientScore,
) *ProviderLocation {
	if clientScore.CountryLocationId == nil {
		return nil
	}
	countryEntry := directory[*clientScore.CountryLocationId]
	if countryEntry == nil {
		return nil
	}

	location := &ProviderLocation{
		Country:           countryEntry.Name,
		CountryCode:       countryEntry.CountryCode,
		CountryLocationId: clientScore.CountryLocationId,
	}
	// A provider located only to its country, or only to its region, is
	// stored with its country's id again in place of the missing region and
	// city (SetConnectionLocation's country fallback: the columns are not
	// null). That id names no region and no city, so the location leaves them
	// out and the apps show just the country: a provider read "United States,
	// United States, United States" (device finding, 2026-12-08). The location
	// counts skip the same repeat (distinctIds). A provider with no region
	// still plots at its country's centroid, as before.
	countryLocationId := *clientScore.CountryLocationId
	regionRepeated := clientScore.RegionLocationId != nil && *clientScore.RegionLocationId == countryLocationId
	cityRepeated := clientScore.CityLocationId != nil && (*clientScore.CityLocationId == countryLocationId ||
		(clientScore.RegionLocationId != nil && *clientScore.CityLocationId == *clientScore.RegionLocationId))
	if regionRepeated {
		if lat, lon, ok := centroidFor(countryEntry.CountryCode, ""); ok {
			location.RegionCoordinates = &LocationCoordinates{
				Lat: lat,
				Lon: lon,
			}
		}
	} else if clientScore.RegionLocationId != nil {
		if regionEntry := directory[*clientScore.RegionLocationId]; regionEntry != nil {
			location.Region = regionEntry.Name
			location.RegionLocationId = clientScore.RegionLocationId
			if lat, lon, ok := centroidFor(countryEntry.CountryCode, regionEntry.Name); ok {
				location.RegionCoordinates = &LocationCoordinates{
					Lat: lat,
					Lon: lon,
				}
			}
		}
	}
	if clientScore.CityLocationId != nil && !cityRepeated {
		if cityEntry := directory[*clientScore.CityLocationId]; cityEntry != nil {
			location.City = cityEntry.Name
			location.CityLocationId = clientScore.CityLocationId
			if cityEntry.Latitude != nil && cityEntry.Longitude != nil {
				location.CityCoordinates = &LocationCoordinates{
					Lat: *cityEntry.Latitude,
					Lon: *cityEntry.Longitude,
				}
			}
		}
	}
	return location
}

// findProvidersProviderFromClientScore is the cache-to-wire boundary. Keep
// discovery metadata assembled in one pure helper so reputation, same-network
// eligibility and the fallback match cannot be silently dropped by one
// response path. match is "" for the request's own targets.
func findProvidersProviderFromClientScore(
	clientScore *ClientScore,
	rankMode RankMode,
	directory map[server.Id]*locationDirectoryEntry,
	match LocationType,
) *FindProvidersProvider {
	return &FindProvidersProvider{
		ClientId:                   clientScore.ClientId,
		Tier:                       clientScore.answerTier(rankMode),
		EstimatedBytesPerSecond:    clientScore.MaxBytesPerSecond,
		HasEstimatedBytesPerSecond: clientScore.HasSpeedTest,
		NetworkOnly:                clientScore.NetworkOnly,
		ReputationFailedNames:      clientScore.ReputationFailedNames,
		Location:                   resolveProviderLocation(directory, clientScore),
		IpFamily:                   string(clientScore.IpFamily()),
		Match:                      match,
	}
}

// Keep the existing candidate budget for ordinary small exclusion sets. A
// broad explicit exclusion history needs room for the requested survivors;
// otherwise excluded rows can fill every sampled page before fallback runs.
// Compensation is request-local and capped at the standard client's 2,400-id
// runtime history. Page rounding stays unchanged; no retry or filter is added.
func findProviders2LoadCount(count int, exclusionCount int) int {
	base := max(10*count, 1000)
	if count <= 0 {
		return base
	}
	spare := base - min(count, base)
	extra := max(0, min(exclusionCount, 2400)-spare)
	return base + min(extra, int(^uint(0)>>1)-base)
}

// How many providers a discovery request draws, in legacy and in selector
// mode: its own count when it forces it or is a need fill
// (findProviders2NeedFill), else at least settings.DiscoveryMinCount, the
// block that brings a client asking for a few at a time back less often.
func findProviders2DiscoveryCount(findProviders2 *FindProviders2Args, settings *EgressIndexSettings) int {
	if findProviders2.ForceCount || findProviders2NeedFill(findProviders2) {
		return findProviders2.Count
	}
	return max(findProviders2.Count, settings.DiscoveryMinCount)
}

// Whether the request is a need fill: a selector-mode request whose count is
// the whole target it sends and that holds none of it, so it asks for exactly
// what its window lacks on the protocol axis. Connect's udp fill is one: a
// window that asks for any protocol and holds no exit that carries udp leads
// its discovery round with a dualproto request for its one missing exit
// (connect ip_remote_multi_client_udp_swap.go), then lists the round's main
// fill with that answer named as its window's. A block for the udp fill took
// one exit of every payout party the window did not hold, and the main fill
// came back empty (provider_payout_diversity.go); answered its own count, it
// leaves the round's parties to the main fill. A request that sends no target
// is not one: the target it defaults to is no window's.
func findProviders2NeedFill(findProviders2 *FindProviders2Args) bool {
	selectArgs := findProviders2.Select
	if selectArgs == nil || selectArgs.TargetCount == nil {
		return false
	}
	if selectArgs.HeldCount != nil && *selectArgs.HeldCount != 0 {
		return false
	}
	return 0 < findProviders2.Count && *selectArgs.TargetCount == findProviders2.Count
}

func FindProviders2(
	findProviders2 *FindProviders2Args,
	session *session.ClientSession,
) (*FindProviders2Result, error) {
	findProviders2 = findProviders2ExcludingCaller(findProviders2, session)
	result, err := findProviders2Answer(findProviders2, session)
	if err != nil {
		return result, err
	}
	// strict post-quantum identity filters every answer, in either mode
	// (network_client_post_quantum_identity.go)
	return applyFindProviders2PostQuantumIdentity(
		session.Ctx,
		findProviders2,
		result,
		func() bool {
			return PostQuantumIdentityStrictStarted(session.Ctx, time.Now())
		},
		ReadClientPostQuantumKeyListed,
	)
}

// The request with the caller's own client excluded, as if it had named it in
// ExcludeClientIds. A client is never its own exit: a window to itself would
// carry the device's traffic back to the device, and the contract it asks for
// names one client as both parties, which the platform refuses
// (controller errContractSelfPair). The apps exclude themselves already; this
// holds for every caller, by name, in discovery and in selector mode. A caller
// without a client in its jwt is answered as before, and the request is
// never changed in place.
func findProviders2ExcludingCaller(findProviders2 *FindProviders2Args, clientSession *session.ClientSession) *FindProviders2Args {
	if findProviders2 == nil || clientSession == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil {
		return findProviders2
	}
	callerClientId := *clientSession.ByJwt.ClientId
	if slices.Contains(findProviders2.ExcludeClientIds, callerClientId) {
		return findProviders2
	}
	excludingCaller := *findProviders2
	excludingCaller.ExcludeClientIds = append(slices.Clone(findProviders2.ExcludeClientIds), callerClientId)
	return &excludingCaller
}

// The network whose exits the payout diversity rule exempts as the caller's
// own, in legacy and in selector mode: the caller the session names, or else
// the caller the route verified for the rule alone
// (WithFindProviders2PayoutCaller). Only the rule reads it. The request
// filter, which answers a network's network-only exits to that network alone,
// and every other part of a find read the session's caller, so a find that
// names no caller is answered what it was before the route verified one.
func findProviders2PayoutCallerNetworkId(clientSession *session.ClientSession) server.Id {
	if clientSession.ByJwt != nil {
		return clientSession.ByJwt.NetworkId
	}
	if networkId, ok := findProviders2PayoutCaller(clientSession.Ctx); ok {
		return networkId
	}
	return server.Id{}
}

// The answer to a request before strict post-quantum identity filters it.
func findProviders2Answer(
	findProviders2 *FindProviders2Args,
	session *session.ClientSession,
) (*FindProviders2Result, error) {
	requestTime := server.NowUtc()
	// a request without the Quality pool asks for speed in place of quality,
	// in either mode and in every metric of the answer
	findProviders2 = findProviders2WithQualityPoolRule(findProviders2)
	recordFindProviders2PostQuantumRequest(findProviders2)
	// an exit class this server cannot enforce is refused before any read, in
	// either mode: it must never widen to every exit. Over http it is a 400
	// that names the accepted value.
	if err := ValidateExitClass(findProviders2.ExitClass); err != nil {
		return nil, fmt.Errorf("400 %w", err)
	}
	// so is a carrier id it cannot read (provider_carrier_model.go)
	carrierAsn, err := parseFindProviders2Carrier(findProviders2.Carrier)
	if err != nil {
		return nil, err
	}
	// a location that was merged away is the one it was merged into, in either
	// mode
	findProviders2 = findProviders2WithKeptLocations(findProviders2)
	// a request that names capabilities is selector mode (FP2-PROTOCOL.md
	// §6.2); every other request is answered below exactly as before
	if findProviders2.Select != nil {
		return findProviders2WithSelect(findProviders2, session)
	}
	observation := newFindProviders2SelectionObservation(findProviders2)
	observation.beginPrivateCapture(session.Ctx)
	defer observation.finish(session.Ctx)
	providers := []*FindProvidersProvider{}
	rankMode := RankModeQuality
	if findProviders2.RankMode != "" {
		rankMode = findProviders2.RankMode
	}
	// the lease shards whose read failed in this request, which its later
	// pages do not read again
	livenessRequest := newProviderLivenessRequest()
	callerCountryCode := ""

	// an unknown filter is refused before any spec is read: a filter this
	// server cannot interpret must not silently widen to "any family"
	facets, err := ipFamilyFacetsForFilter(findProviders2.IpFamily)
	if err != nil {
		return nil, err
	}
	// strict post-quantum requests read the measured signal once the marker
	// is set, and today's sources until then (FP2-PROTOCOL.md §12.4)
	postQuantumReady, err := findProviders2PostQuantumReady(findProviders2, session)
	if err != nil {
		return nil, err
	}

	locationIds := map[server.Id]bool{}
	locationGroupIds := map[server.Id]bool{}

	excludeFinalDestinations := sync.OnceValue(func() map[server.Id]uint8 {
		// Preserve the union's eligibility behavior while retaining the two
		// request fields that actually excluded sampled candidates.
		excludeFinalDestinations := map[server.Id]uint8{}
		for _, clientId := range findProviders2.ExcludeClientIds {
			excludeFinalDestinations[clientId] |= 1
		}
		for _, destination := range findProviders2.ExcludeDestinations {
			excludeFinalDestinations[destination[len(destination)-1]] |= 2
		}
		return excludeFinalDestinations
	})

	// the providers specs name by client id, held until the hard exclusions
	// are read
	specClientIds := []server.Id{}
	for _, spec := range findProviders2.Specs {
		if spec.LocationId != nil {
			locationIds[*spec.LocationId] = true
		}
		if spec.LocationGroupId != nil {
			locationGroupIds[*spec.LocationGroupId] = true
		}
		if spec.ClientId != nil {
			clientId := *(spec.ClientId)
			if excludeFinalDestinations()[clientId] == 0 {
				specClientIds = append(specClientIds, clientId)
			}
		}
		if spec.BestAvailable {
			// the US, until the caller's country is known: its own country
			// may take the US's place (network_client_location_best_available.go)
			usLocationId, ok := countryCodeLocationIds()["us"]
			if ok {
				locationIds[usLocationId] = true
			}
		}
	}
	// the named providers, which the payout rule answers whatever their
	// groups hold unless the request sends its window
	// (provider_payout_diversity.go); a fallback level clears specClientIds
	namedClientIds := map[server.Id]bool{}
	for _, clientId := range specClientIds {
		namedClientIds[clientId] = true
	}
	// the caller the session names, which the request filter reads: a find
	// without one is answered no network's network-only exits
	var callerNetworkId server.Id
	if session.ByJwt != nil {
		callerNetworkId = session.ByJwt.NetworkId
	}
	// at most MaxProvidersPerPayoutGroup exits of a party in the caller's
	// window, kept by every draw of the answer (provider_payout_diversity.go);
	// the rule alone also knows a caller the route verified
	payoutRule := newFindProviders2PayoutRule(session.Ctx, requestEgressIndexSettings(), findProviders2, findProviders2PayoutCallerNetworkId(session), namedClientIds)
	// under strict post-quantum identity every draw takes listed providers
	// only, which the filter of the answer keeps (FindProviders2), so the
	// rule draws from them alone
	postQuantumIdentityDraws := newFindProviders2PostQuantumIdentityDraws(
		session.Ctx,
		findProviders2,
		func() bool {
			return PostQuantumIdentityStrictStarted(session.Ctx, time.Now())
		},
		ReadClientPostQuantumKeyListed,
	)

	// Named providers precede discovery results and still pass the common
	// reliability, ARIN risk and URL security exclusions.
	appendSpecProviders := func(hardExcludedClientIds map[server.Id]bool) {
		seenClientIds := map[server.Id]bool{}
		for _, clientId := range specClientIds {
			if hardExcludedClientIds[clientId] || seenClientIds[clientId] {
				continue
			}
			seenClientIds[clientId] = true
			providers = append(providers, &FindProvidersProvider{
				ClientId: clientId,
			})
			observation.explicitReturned++
		}
	}

	if 0 < len(locationIds) || 0 < len(locationGroupIds) {
		observation.discovery = true
		observation.privateGroupCount = len(locationGroupIds)
		requestSettings := requestEgressIndexSettings()
		// how every source of the request traverses its pages, and whether
		// every band draws its modern candidates first (FP2-MODERN.md)
		partition := findProviders2PartitionMode(requestSettings, findProviders2.RequireModernProvider)
		modernFirst := partition != clientScorePartitionOff
		// a union allowance ended inside a modern phase
		modernPriorityIncomplete := false
		// a min block size to reduce db activity; a legacy request is never a
		// need fill
		count := findProviders2DiscoveryCount(findProviders2, requestSettings)
		observation.requestedCount = count

		// the random process is
		// 1. load (ideally this would be all, but is truncated for performance)
		// 2. sample based on reliability * quality
		// 3. band based on tier and keep the top `count`
		loadCount := findProviders2LoadCount(count, len(excludeFinalDestinations()))

		// the caller ip is used to match against provider excluded lists
		observation.enter("caller_location")
		clientIp, _, err := session.ParseClientIpPort()
		if err != nil {
			return nil, err
		}

		ipInfo, err := server.GetIpInfo(clientIp)
		if err != nil {
			return nil, err
		}
		callerCountryCode = ipInfo.CountryCode

		countryLocations := countryCodeLocationIds()
		clientLocationId := countryLocations[ipInfo.CountryCode]
		var targetDirectory map[server.Id]*locationDirectoryEntry
		if snapshot := currentLocationDirectory.snapshot.Load(); snapshot != nil {
			targetDirectory = snapshot.entries
		}
		observation.targetKind = findProviders2TargetKind(findProviders2, countryLocations, targetDirectory)

		// a best-available spec reads the caller's own country in place of
		// the US, which fills what it leaves
		// (network_client_location_best_available.go)
		bestAvailable := newFindProviders2BestAvailable(findProviders2.Specs, ipInfo.CountryCode, countryLocations, bestAvailableUsCountries)
		// the carrier filter's targets: the specs' locations and groups, and
		// both countries a best-available spec draws from, the caller's and
		// the US the spec named (provider_carrier_model.go)
		carrierTargetLocationIds := maps.Clone(locationIds)
		locationIds = bestAvailable.firstLocationIds(locationIds)
		maps.Copy(carrierTargetLocationIds, locationIds)
		carrierFilter, err := newFindProviders2CarrierFilter(session.Ctx, carrierAsn, carrierTargetLocationIds, locationGroupIds, specClientIds, requestTime)
		if err != nil {
			return nil, err
		}
		// the borrowed providers of the caller's country, for the answer's
		// metrics after a US fill
		homeBorrowedCount := 0

		// The request's own targets first. While every target read was
		// published without an admitted provider, or holds none that can serve
		// the request, a city or region target is answered from its region, then
		// its country (network_client_location_fallback.go). Each level is one more
		// attempt under every filter of the request, and match is its level,
		// "" for the request's own targets. A best-available request's US
		// fill is one more level, after the levels of its own targets.
		var fallback *findProviders2LocationFallback
		match := LocationType("")
		// the providers the online fallback drew, at any level
		onlineFallbackClientIds := map[server.Id]bool{}
		// the discovered providers of the levels the payout rule left short,
		// which a nearer level answered before the request climbed, and how
		// many of them were borrowed
		climbedClientIds := map[server.Id]bool{}
		climbedBorrowedCount := 0
		// how many of the answer's providers a nearer level answered, before
		// the request climbed or a best-available US fill
		earlierAnswered := func() int {
			answered := bestAvailable.homeAnswered(providers)
			for _, provider := range providers {
				if climbedClientIds[provider.ClientId] {
					answered++
				}
			}
			return answered
		}
		for {
			payoutRule.enterLevel()
			observation.enter("load_primary")
			observation.load.privateSource = "primary_legacy"
			loadStartTime := time.Now()
			var clientScores map[server.Id]*ClientScore
			var primaryCursor *clientScoreCursor
			if rankMode == RankModeOnline {
				clientScores, primaryCursor, err = loadOnlineClientScoresWithCursor(
					session.Ctx,
					locationIds,
					locationGroupIds,
					clientLocationId,
					loadCount,
					facets,
					partition,
					&observation.load,
				)
			} else {
				clientScores, primaryCursor, err = loadPreferredClientScoresWithPartition(
					requestSettings.NativeReaderEnabled,
					findProviders2.ForceMinimum,
					rankMode,
					session.Ctx,
					locationIds,
					locationGroupIds,
					clientLocationId,
					loadCount,
					facets,
					partition,
					&observation.load,
				)
			}
			if err != nil {
				// Online, like force_minimum, has no other bucket to fall back to.
				if session.Ctx.Err() != nil || findProviders2.ForceMinimum || rankMode == RankModeOnline {
					return nil, err
				}
				// Native cache availability is not a security decision. Preserve
				// validated pages and try the next same-target bucket; diagnostics
				// keep this unknown source distinct from proven exhaustion.
				observation.backfillUnavailable = true
				if primaryCursor != nil {
					primaryCursor.sourceIncomplete = true
				}
			}
			if clientScores == nil {
				clientScores = map[server.Id]*ClientScore{}
			}
			observation.loaded += len(clientScores)
			loadEndTime := time.Now()
			loadDuration := loadEndTime.Sub(loadStartTime)
			loadMillis := float64(loadDuration) / float64(time.Millisecond)
			findProviders2LoadSeconds.Observe(loadDuration.Seconds())
			// one provider search per call makes this client-driven volume: the
			// histogram is the signal, the slow-case line is V(1) detail
			if 50*time.Millisecond <= loadDuration && glog.V(1) {
				glog.Infof(
					"[nclm]findproviders2 load %.2fms (%d)\n",
					loadMillis,
					len(clientScores),
				)
			}

			// The hard exclusions (connect/GEOMAP.md §10.3), read once for every
			// provider this call could return, and applied here where the result
			// is assembled rather than only where the pool's minimums were: the
			// cached pool already leaves out what its last export saw excluded,
			// but that export can be an hour old, a verdict issued since must hold
			// now, and force_minimum reads the same pool with no minimums at all.
			// Request-only refusals cannot appear in the answer and need no fresh
			// security or subscriber read. Preserve the same predicates below.
			requestFilter := clientScoreRequestFilter{
				callerNetworkId:            callerNetworkId,
				facets:                     facets,
				excludedClientIds:          excludeFinalDestinations(),
				requireModern:              findProviders2.RequireModernProvider,
				requirePostQuantumPositive: postQuantumReady,
				now:                        requestTime,
			}
			drawPools := make(findProviders2DrawPools, 0, 3)
			hardExcludedClientIds := map[server.Id]bool{}
			qualityExcludedClientIds := map[server.Id]bool{}
			// The candidates this request's live read (readQuality) found
			// without a live connection, and those with no current liveness
			// lease (provider_liveness_lease.go). Each leaves every draw of this
			// request, native, borrowed and Online fallback. A named provider is
			// never read for a lease, and one the live read finds offline later
			// stays where its spec put it. Nothing outside the request keeps the
			// verdict.
			offlineClientIds := map[server.Id]bool{}
			// For a request that requires post-quantum encryption, the candidates
			// without the quality probe's positive post-quantum signal
			// (readFindProviders2PostQuantumEncryption), and for one that
			// requires modern providers, the named providers
			// that are not modern (readProviderModernClientIds; the index's
			// candidates are refused by the request filter instead). Each leaves
			// every draw of this request, named providers included. Like offline,
			// nothing outside the request keeps the verdict.
			incapableClientIds := map[server.Id]bool{}
			exclusionReadClientIds := map[server.Id]bool{}
			qualityReadClientIds := map[server.Id]bool{}
			// the candidates the request's exit class refused, among
			// incapableClientIds: a union read counts no row of theirs toward
			// its row allowance (clientScoreCursor.allowanceReadCount)
			exitClassRefusedClientIds := map[server.Id]bool{}
			// counts the rows of a cursor's last read, before filterPool, that
			// the exit class refused
			noteExitClassRefused := func(cursor *clientScoreCursor, scores map[server.Id]*ClientScore) {
				refused := 0
				for clientId := range scores {
					if exitClassRefusedClientIds[clientId] {
						refused += 1
					}
				}
				cursor.noteExitClassRefused(refused)
			}
			var nativeClientScores map[server.Id]*ClientScore
			var clientIds, borrowedClientIds []server.Id
			// each borrowed provider's modern flag, and those the Online fallback
			// lent, for the answered-modern counts
			borrowedModernClientIds := map[server.Id]bool{}
			onlineBorrowedClientIds := map[server.Id]bool{}
			// The one instant filterPool judges every pool's URL evidence at, and
			// with it what the draws below know of each candidate: nil while
			// rank_measured_first is off or for force_minimum
			// (network_client_selection_evidence.go). The evidence rank and the
			// neutral URL weight cannot disagree about an expiry.
			filterTime := requestTime
			evidence := findProviders2Evidence(requestSettings, findProviders2.ForceMinimum, filterTime)
			// Draws up to n of the candidates by their weight in `mode` and bands
			// the draw by their tier in `mode`, each facet in the request's
			// preference order (selectClientScoresByWeight).
			selectProviders := func(candidateClientScores map[server.Id]*ClientScore, mode RankMode, n int) []server.Id {
				return selectClientScoresModernFirst(candidateClientScores, n, modernFirst, func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					return selectClientScoresByWeight(candidateClientScores, mode, facets, n, evidence)
				})
			}

			validation := &providerQualityValidation{parent: session.Ctx}
			defer validation.close()
			pruneSelected := func() {
				// A later bucket can expose common risk for an earlier selection.
				// Revoke it before quota/refill counts or final answers use it.
				// A drawn provider found offline since is revoked the same way;
				// a named one is not drawn, and stays.
				offlineSelections := map[server.Id]bool{}
				rejectedSelection := func(clientId server.Id) bool {
					if offlineClientIds[clientId] {
						offlineSelections[clientId] = true
					} else if !hardExcludedClientIds[clientId] && !incapableClientIds[clientId] {
						return false
					}
					delete(clientScores, clientId)
					delete(nativeClientScores, clientId)
					return true
				}
				clientIds = slices.DeleteFunc(clientIds, rejectedSelection)
				borrowedClientIds = slices.DeleteFunc(borrowedClientIds, rejectedSelection)
				providers = slices.DeleteFunc(providers, func(provider *FindProvidersProvider) bool {
					return hardExcludedClientIds[provider.ClientId] || offlineSelections[provider.ClientId] || incapableClientIds[provider.ClientId]
				})
				// the discovered providers of a best-available request's
				// caller's country, and of a level the request climbed from,
				// are no named ones either
				observation.explicitReturned = len(providers) - len(clientIds) - len(borrowedClientIds) - earlierAnswered()
			}
			readQuality := func(ids []server.Id, strict bool) error {
				if len(ids) == 0 {
					return nil
				}
				observation.enter("hard_exclusions")
				excluded, risky, offline, err := validation.read(ids)
				if err != nil {
					if session.Ctx.Err() != nil || strict {
						return err
					}
					observation.backfillUnavailable = true
					return nil
				}
				maps.Copy(qualityExcludedClientIds, excluded)
				maps.Copy(qualityExcludedClientIds, offline)
				maps.Copy(offlineClientIds, offline)
				maps.Copy(hardExcludedClientIds, risky)
				for _, id := range ids {
					qualityReadClientIds[id] = true
				}
				pruneSelected()
				return nil
			}

			// Common refusals apply to every bucket. Subscriber refusals apply only
			// to native Quality, including Quality borrowed by a Speed request,
			// except that a candidate read without a live connection leaves every
			// draw of the request (offlineClientIds).
			readExclusions := func(scores map[server.Id]*ClientScore, mode RankMode, native bool, namedClientIds []server.Id) error {
				observation.enter("hard_exclusions")
				candidateClientIds := requestFilter.unchecked(scores, exclusionReadClientIds)
				for _, clientId := range namedClientIds {
					if !exclusionReadClientIds[clientId] {
						candidateClientIds = append(candidateClientIds, clientId)
					}
				}
				// Read first for a request that requires post-quantum
				// encryption, so the reads below are only of providers with a
				// positive signal. A candidate without one is read once and
				// leaves every draw.
				if findProviders2.PostQuantumEncryption {
					capableClientIds, err := readFindProviders2PostQuantumEncryption(session, postQuantumReady, scores, candidateClientIds, requestTime)
					if err != nil {
						return err
					}
					candidateClientIds = slices.DeleteFunc(candidateClientIds, func(clientId server.Id) bool {
						if capableClientIds[clientId] {
							return false
						}
						incapableClientIds[clientId] = true
						exclusionReadClientIds[clientId] = true
						return true
					})
				}
				// A residential-locked request's candidates the lock does not
				// admit leave every draw the same way, read once
				// (proxy_exit_class_model.go).
				exitClassRefused := map[server.Id]bool{}
				candidateClientIds, err := dropFindProviders2ExitClassRefusals(session.Ctx, findProviders2.ExitClass, candidateClientIds, exitClassRefused, exclusionReadClientIds, requestTime)
				if err != nil {
					return err
				}
				maps.Copy(incapableClientIds, exitClassRefused)
				maps.Copy(exitClassRefusedClientIds, exitClassRefused)
				// So do a carrier-filtered request's discovered candidates on
				// another network; a named provider is never filtered
				// (provider_carrier_model.go).
				candidateClientIds = carrierFilter.drop(candidateClientIds, incapableClientIds, exclusionReadClientIds)
				excluded, err := getProviderHardExclusions(session.Ctx, candidateClientIds)
				if err != nil {
					return err
				}
				maps.Copy(hardExcludedClientIds, excluded)
				// A candidate without a current liveness lease leaves every draw
				// of the request like one the live read finds offline. The lease
				// read fails open (provider_liveness_lease_read.go), and judges
				// at its own instant, which needs nothing of the request's but
				// the shards its earlier pages failed to read. A named provider
				// keeps its place whatever its lease: a redial that names its
				// exit gets one try, and a wrong offline verdict there changes
				// the user's IP.
				namedClientIdSet := map[server.Id]bool{}
				for _, clientId := range namedClientIds {
					namedClientIdSet[clientId] = true
				}
				leaseClientIds := make([]server.Id, 0, len(candidateClientIds))
				for _, clientId := range candidateClientIds {
					if !hardExcludedClientIds[clientId] && !namedClientIdSet[clientId] {
						leaseClientIds = append(leaseClientIds, clientId)
					}
				}
				offline, err := readFindProviders2Liveness(session.Ctx, livenessRequest, leaseClientIds, server.NowUtc(), rankMode)
				if err != nil {
					return err
				}
				maps.Copy(offlineClientIds, offline)
				for _, clientId := range candidateClientIds {
					exclusionReadClientIds[clientId] = true
				}
				qualityClientIds := []server.Id{}
				if rankMode == RankModeQuality {
					for _, id := range namedClientIds {
						if !hardExcludedClientIds[id] && !incapableClientIds[id] && !qualityReadClientIds[id] {
							qualityClientIds = append(qualityClientIds, id)
						}
					}
				}
				if err := readQuality(qualityClientIds, true); err != nil {
					return err
				}
				// A later Quality page may expose common risk for an earlier
				// Speed selection. Check that overlap before filterPool removes it.
				if mode == RankModeQuality && native {
					prior := []server.Id{}
					// the request's one instant, as filterPool reads it
					now := filterTime
					for _, provider := range providers {
						id := provider.ClientId
						if score := scores[id]; score != nil && !qualityReadClientIds[id] &&
							!hardExcludedClientIds[id] && score.PassesMinimums[mode] &&
							score.urlEvidenceCurrent(now) {
							prior = append(prior, id)
						}
					}
					if err := readQuality(prior, findProviders2.ForceMinimum); err != nil {
						return err
					}
				}

				pruneSelected()
				return nil
			}
			// a named provider that is not modern is refused before any other
			// named read, as in the named-only path
			if findProviders2.RequireModernProvider && 0 < len(specClientIds) {
				observation.enter("hard_exclusions")
				modernClientIds, err := readFindProviders2NamedModern(session, postQuantumReady, specClientIds, filterTime)
				if err != nil {
					return nil, err
				}
				for _, clientId := range specClientIds {
					if !modernClientIds[clientId] {
						incapableClientIds[clientId] = true
						exclusionReadClientIds[clientId] = true
					}
				}
			}
			if err := readExclusions(clientScores, rankMode, true, specClientIds); err != nil {
				return nil, err
			}
			noteExitClassRefused(primaryCursor, clientScores)
			namedExcludedClientIds := maps.Clone(hardExcludedClientIds)
			if rankMode == RankModeQuality {
				maps.Copy(namedExcludedClientIds, qualityExcludedClientIds)
			}
			maps.Copy(namedExcludedClientIds, incapableClientIds)
			appendSpecProviders(namedExcludedClientIds)

			// drop providers this caller cannot contract with.
			//
			// UpdateClientScores puts both Public and Network-only providers in the
			// pool. A Network-only provider can only settle a contract with a
			// source in its own network (GetProvideRelationship ->
			// ProvideModeNetwork -> escrow from that network's balance); it is real, usable
			// supply for those users and has always been discoverable to them, so
			// it stays. For anyone else CreateContract would reject with
			// NoPermission, so it goes.
			//
			// This must happen here, after loadClientScores, and must never be
			// baked into the cached set: the client score redis entries are keyed
			// by (forceMinimum, rankMode, locationId, callerLocationId) with no
			// network component, so a single cached set is shared by callers from
			// every network.
			//
			// A session with no jwt yields the zero network id, which matches no
			// provider -- fail closed rather than leak.

			// Applies the request's eligibility to one mode's loaded pool, then the
			// request's weights in that mode. It runs on the requested mode's pool
			// and, when that comes up short, on the other mode's, so a borrowed
			// provider passes exactly what a native one does. A score's maps are
			// its decoded page's, shared with every other reader
			// (decodeClientScorePage), so a change replaces the map with a
			// changed clone.
			filterPool := func(clientScores map[server.Id]*ClientScore, mode RankMode, hardExcludedClientIds map[server.Id]bool) {
				observation.enter("filter")
				observation.noteDestinations(clientScores, requestFilter.excludedClientIds)
				now := filterTime
				for _, clientScore := range clientScores {
					// the evidence rank reads the same expiry at the same instant
					// (clientScoreEvidence)
					if !clientScore.urlEvidenceCurrent(now) {
						// Older native cache records may not also set Online. Their
						// prior native admission also admitted online fallback. Expiry
						// removes only native evidence; request filters still run below.
						if clientScore.PassesMinimums[RankModeQuality] || clientScore.PassesMinimums[RankModeSpeed] {
							clientScore.Online = true
						}
						clientScore.PassesMinimums = nil
						clientScore.UrlProbeSuccessWeight = 1
					}
				}
				if mode == RankModeOnline {
					for clientId, clientScore := range clientScores {
						// A native member is an online member, whatever its
						// record says. The union pool holds nothing else; keep
						// that true of the answer even for a record that is not.
						if clientScore.PassesMinimums[RankModeQuality] || clientScore.PassesMinimums[RankModeSpeed] {
							clientScore.Online = true
						}
						if !clientScore.Online {
							delete(clientScores, clientId)
							continue
						}
						// Every online member is equally likely.
						scaledWeights := maps.Clone(clientScore.ScaledWeights)
						if scaledWeights == nil {
							scaledWeights = map[string]float32{}
						}
						scaledWeights[mode] = 1.0
						clientScore.ScaledWeights = scaledWeights
					}
				}
				before := len(clientScores)
				for clientId := range hardExcludedClientIds {
					delete(clientScores, clientId)
				}
				// read without a live connection: out of every pool of this request
				for clientId := range offlineClientIds {
					delete(clientScores, clientId)
				}
				// without a positive post-quantum signal under a post-quantum
				// request, or a named provider that is not modern under a
				// modern one: out of every pool too, counted as a capability
				// refusal
				capabilityDropped := 0
				for clientId := range incapableClientIds {
					if _, ok := clientScores[clientId]; ok {
						delete(clientScores, clientId)
						capabilityDropped += 1
					}
				}
				for clientId := range qualityExcludedClientIds {
					if clientScore := clientScores[clientId]; clientScore != nil {
						if findProviders2.ForceMinimum && rankMode == RankModeQuality {
							delete(clientScores, clientId)
						} else if clientScore.PassesMinimums[RankModeQuality] {
							// A stale Quality label cannot survive live revalidation.
							// Its prior admission still supplies common-gated Online.
							clientScore.Online = true
							clientScore.PassesMinimums = maps.Clone(clientScore.PassesMinimums)
							delete(clientScore.PassesMinimums, RankModeQuality)
						}
					}
				}
				for _, provider := range providers {
					delete(clientScores, provider.ClientId)
				}
				observation.dropped[0] += before - len(clientScores) - capabilityDropped
				observation.dropped[4] += capabilityDropped
				// a cache written without facets fell back to its un-faceted
				// buckets, whose scores carry no proven family and read as v4-only
				requestFilter.apply(clientScores, observation)
				observation.passedRequestFilters = observation.passedRequestFilters || len(clientScores) > 0
				if findProviders2.ForceMinimum {
					for _, clientScore := range clientScores {
						clientScore.ScaledWeights = maps.Clone(clientScore.ScaledWeights)
						clientScore.ScaledWeights[mode] = 1.0
					}
				}
				// the final hop is excluded
				// intermediaries have score reduced
				intermediaryScale := float32(0.5)
				for _, destination := range findProviders2.ExcludeDestinations {
					for _, clientId := range destination[:len(destination)-1] {
						if clientScore, ok := clientScores[clientId]; ok {
							clientScore.ScaledWeights = maps.Clone(clientScore.ScaledWeights)
							clientScore.ScaledWeights[mode] *= intermediaryScale
						}
					}
				}
			}
			filterPool(clientScores, rankMode, hardExcludedClientIds)
			if primaryCursor != nil && primaryCursor.nativeOnly {
				retainNativeClientScores(clientScores, rankMode)
			}

			// Read only the weighted native candidates needed after request filters.
			// Unchecked Quality members remain available for refill but never count
			// toward its native quota or enter a native response.
			validateQualityPool := func(scores, priorScores map[server.Id]*ClientScore, mode RankMode, native bool) error {
				if mode != RankModeQuality || (!native && !findProviders2.ForceMinimum) {
					return nil
				}

				// With modern-first priority the modern candidates are validated
				// first, against the band's need: validations of the others could
				// otherwise meet it and leave modern candidates unvalidated, and an
				// unvalidated Quality native is never drawn.
				modernPasses := []bool{false}
				if modernFirst {
					modernPasses = []bool{true, false}
				}
				for _, modernPass := range modernPasses {
					for {
						pending := map[server.Id]*ClientScore{}
						validated := 0
						for id, score := range scores {
							if hardExcludedClientIds[id] || qualityExcludedClientIds[id] {
								if hardExcludedClientIds[id] || offlineClientIds[id] || findProviders2.ForceMinimum {
									delete(scores, id)
								} else {
									score.Online = true
									score.PassesMinimums = maps.Clone(score.PassesMinimums)
									delete(score.PassesMinimums, mode)
								}
								continue
							}
							if priorScores[id] != nil || (!findProviders2.ForceMinimum && !score.PassesMinimums[mode]) {
								continue
							}
							if modernPass && !score.Modern {
								continue
							}
							if qualityReadClientIds[id] {
								validated++
							} else {
								pending[id] = score
							}
						}
						needed := count - len(priorScores) - validated
						if needed <= 0 || len(pending) == 0 || validation.unavailable != nil {
							break
						}
						ids := selectProviders(pending, mode, providerQualityValidationDraw(needed, findProviders2.ForceMinimum))
						if err := readQuality(ids, findProviders2.ForceMinimum); err != nil {
							return err
						}
					}
				}
				return nil
			}

			// Native quota counts only native members after every request filter.
			// Materialized native pages use bounded batches until quota or true
			// exhaustion; online and pre-schema union reads keep their finite row
			// allowance. Reaching that legacy limit is unknown, not exhaustion;
			// degraded fallback still preserves availability and reports the gap.
			refillPool := func(scores, priorScores map[server.Id]*ClientScore, mode RankMode, cursor *clientScoreCursor, knownHardExclusions map[server.Id]bool, backfill, native bool) error {
				if count <= 0 {
					return nil
				}
				if err := validateQualityPool(scores, priorScores, mode, native); err != nil {
					return err
				}
				// the band's survivors not answered before, only the modern ones
				// for modernOnly
				uniqueCount := func(modernOnly bool) int {
					uniqueCount := 0
					for clientId, score := range scores {
						if mode == RankModeQuality && (native || findProviders2.ForceMinimum) && !qualityReadClientIds[clientId] {
							continue
						}
						if !findProviders2.ForceMinimum && ((native && !score.PassesMinimums[mode]) || (!native && !score.Online)) {
							continue
						}
						if modernOnly && !score.Modern {
							continue
						}
						if priorScores[clientId] == nil {
							uniqueCount++
						}
					}
					return uniqueCount
				}
				unknown := cursor == nil || cursor.sourceIncomplete || 0 < cursor.missingPages
				for cursor.hasMore() {
					if mode == RankModeQuality && native && validation.unavailable != nil {
						unknown = true
						break
					}
					// In a partitioned traversal's modern phase only modern
					// survivors meet the band's need, so a non-modern row read
					// there never ends the phase (FP2-MODERN.md, "Quota").
					modernPhase := modernFirst && cursor.inModernPhase()
					if count <= len(priorScores)+uniqueCount(modernPhase) {
						break
					}
					var additionalRows int
					if native && cursor.nativeOnly {
						additionalRows = loadCount
					} else {
						// each phase of a union read has an allowance of its own,
						// of the rows the request's exit class admits
						phaseReadCount := cursor.allowanceReadCount(modernFirst, modernPhase)
						discardedRows := max(0, phaseReadCount-uniqueCount(modernPhase))
						limit := findProviders2RefillLoadCount(count, len(excludeFinalDestinations()), discardedRows)
						additionalRows = limit - phaseReadCount
					}
					if additionalRows <= 0 {
						if modernPhase && cursor.hasOtherPhase() {
							// The allowance ended inside the modern phase: the band
							// keeps its modern survivors and fills from the other
							// phase, so availability does not wait on priority.
							cursor.skipModernPhase()
							modernPriorityIncomplete = true
							continue
						}
						if native {
							unknown = true
						}
						break
					}
					if backfill {
						observation.enter("load_backfill")
					} else {
						observation.enter("load_primary")
					}
					extraScores, err := cursor.read(session.Ctx, additionalRows)
					if err != nil {
						if session.Ctx.Err() != nil || (!native && !backfill) {
							return err
						}
						unknown = true
					}
					readFailed := err != nil
					unknown = unknown || cursor.sourceIncomplete || 0 < cursor.missingPages
					observation.loaded += len(extraScores)
					if err := readExclusions(extraScores, mode, native, nil); err != nil {
						return err
					}
					noteExitClassRefused(cursor, extraScores)
					filterPool(extraScores, mode, knownHardExclusions)
					if native && cursor.nativeOnly {
						retainNativeClientScores(extraScores, mode)
					}
					for clientId, clientScore := range extraScores {
						if scores[clientId] == nil {
							scores[clientId] = clientScore
						}
					}
					if err := validateQualityPool(scores, priorScores, mode, native); err != nil {
						return err
					}
					if readFailed {
						break
					}
				}
				unknown = unknown || (mode == RankModeQuality && native && validation.unavailable != nil)
				if unknown {
					observation.backfillUnavailable = true
				}
				if native {
					outcome := "exhausted"
					if unknown {
						outcome = "unavailable"
					} else if count <= len(priorScores)+uniqueCount(false) {
						outcome = "quota"
					}
					observation.nativeSource(mode, backfill, outcome)
				}
				return nil
			}
			// The online bucket is no mode's native membership; it refills on
			// online members like the online fallback.
			if err := refillPool(clientScores, nil, rankMode, primaryCursor, hardExcludedClientIds, false, !findProviders2.ForceMinimum && rankMode != RankModeOnline); err != nil {
				return nil, err
			}
			observation.primaryClientScores = clientScores
			observation.enter("select")

			// Takes up to n of the online bucket in its order
			// (connect/GEOMAP.md §10.3): reliability weight times URL weight,
			// highest first, then the speed-mode performance adjustment, each
			// facet in the request's preference order; with rank_measured_first,
			// a draw weighted by that key within each evidence rank
			// (selectOnlineClientScores).
			selectOnline := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
				return selectClientScoresModernFirst(candidateClientScores, n, modernFirst, func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					return selectOnlineClientScores(candidateClientScores, facets, n, evidence, mathrand.Float64)
				})
			}

			// Draws up to n members of the online bucket, every one equally likely
			// apart from the intermediaries filterPool down-weights, in one draw
			// across the requested facets and with no tier banding; with
			// modern-first priority, one such draw per class, modern first.
			selectOnlineUniformly := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
				return selectClientScoresModernFirst(candidateClientScores, n, modernFirst, func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
					clientIds := slices.Collect(maps.Keys(candidateClientScores))
					mathrand.Shuffle(len(clientIds), func(i int, j int) {
						clientIds[i], clientIds[j] = clientIds[j], clientIds[i]
					})
					n = max(0, min(n, len(clientIds)))
					connect.WeightedSelectFunc(clientIds, n, func(clientId server.Id) float32 {
						return candidateClientScores[clientId].ScaledWeights[RankModeOnline]
					})
					return clientIds[:n]
				})
			}

			// Native membership comes only from the shared gate decision. The
			// performance tier orders members within this bucket.
			nativeClientScores = map[server.Id]*ClientScore{}
			for clientId, clientScore := range clientScores {
				if (findProviders2.ForceMinimum || clientScore.PassesMinimums[rankMode] || (rankMode == RankModeOnline && clientScore.Online)) &&
					(rankMode != RankModeQuality || qualityReadClientIds[clientId]) {
					nativeClientScores[clientId] = clientScore
				}
			}
			drawPools.record(nativeClientScores, count, rankMode)
			// every draw for the answer keeps the payout rule
			// (provider_payout_diversity.go)
			clientIds = payoutRule.draw(providers, nativeClientScores, count, postQuantumIdentityDraws.listedOnly(func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
				if rankMode == RankModeOnline {
					return selectOnlineUniformly(candidateClientScores, n)
				}
				return selectProviders(candidateClientScores, rankMode, n)
			}))

			observation.enter("directory")
			directory := locationDirectory()
			observation.targetKind = findProviders2TargetKind(findProviders2, countryLocations, directory)
			observation.targetCountry = findProviders2TargetCountry(findProviders2, countryLocations, directory)
			observation.enter("select")

			// a best-available US fill ranks after every provider of the
			// caller's country, borrowed ones and demerits included
			fillTierOffset := bestAvailable.tierOffset(requestSettings.BackfillTierOffset)

			// output in order of `clientIds`
			for _, clientId := range clientIds {
				clientScore := clientScores[clientId]
				provider := findProvidersProviderFromClientScore(clientScore, rankMode, directory, match)
				provider.Tier += fillTierOffset
				providers = append(providers, provider)
			}

			// Fill the requested bucket, then the other native bucket, then the
			// online union. Every borrowed page passes the same request filters;
			// tier offsets preserve its lower client-visible priority. A
			// force_minimum request borrows nothing; when its forced pool answered
			// nothing, the online fallback answers instead. A request that
			// excludes the Quality pool skips the Quality natives: Speed, then
			// the online union.
			if otherRankMode, ok := backfillRankMode(rankMode); ok {
				remainingCount := func() int {
					return count - len(clientIds) - len(borrowedClientIds)
				}
				borrow := func(clientScore *ClientScore, mode RankMode, tier int, online bool) {
					provider := findProvidersProviderFromClientScore(clientScore, mode, directory, match)
					provider.Tier = tier + fillTierOffset
					providers = append(providers, provider)
					borrowedClientIds = append(borrowedClientIds, clientScore.ClientId)
					borrowedModernClientIds[clientScore.ClientId] = clientScore.Modern
					if online {
						onlineBorrowedClientIds[clientScore.ClientId] = true
					}
				}
				backfillTierOffset := requestSettings.BackfillTierOffset

				// The online fallback (owner decision 2026-12-06): a force_minimum
				// request whose forced pool answered nothing, the one answer that
				// read no online member, is answered as an Online request draws:
				// the online members of the non-forced union pages, the Online
				// bucket's source first, every member equally likely, in the
				// Online band at twice the offset. Both modes' pages are read, as
				// the Online union reads them, since each is a sample of the
				// target. Every hard exclusion, liveness, capability refusal and
				// request filter holds as in the Online union. A request without
				// force_minimum whose natives and borrowed natives answered nothing
				// already reads these members, in the Online union below, and is
				// unchanged.
				onlineFallback := func() error {
					answeredClientScores := map[server.Id]*ClientScore{}
					for _, clientId := range clientIds {
						answeredClientScores[clientId] = &ClientScore{ClientId: clientId}
					}
					for _, clientId := range borrowedClientIds {
						answeredClientScores[clientId] = &ClientScore{ClientId: clientId}
					}
					onlineClientScores := map[server.Id]*ClientScore{}
					sourceRankModes := []RankMode{onlineClientScoreSourceRankMode}
					if sourceOtherRankMode, ok := backfillRankMode(onlineClientScoreSourceRankMode); ok {
						sourceRankModes = append(sourceRankModes, sourceOtherRankMode)
					}
					for _, sourceRankMode := range sourceRankModes {
						observation.enter("load_backfill")
						observation.load.privateSource = "online_legacy"
						// as an Online request reads its pool (loadOnlineClientScoresWithCursor)
						pool, cursor, err := loadClientScoresInFacetOrder(false, sourceRankMode, session.Ctx, locationIds, locationGroupIds, clientLocationId, loadCount, facets, false, partition, &observation.load)
						if err != nil {
							if session.Ctx.Err() != nil {
								return err
							}
							observation.backfillUnavailable = true
							if cursor != nil {
								cursor.sourceIncomplete = true
							}
						}
						if pool == nil {
							pool = map[server.Id]*ClientScore{}
						}
						observation.loaded += len(pool)
						if err := readExclusions(pool, RankModeOnline, false, nil); err != nil {
							return err
						}
						noteExitClassRefused(cursor, pool)
						filterPool(pool, RankModeOnline, hardExcludedClientIds)
						priorScores := maps.Clone(answeredClientScores)
						maps.Copy(priorScores, onlineClientScores)
						if err := refillPool(pool, priorScores, RankModeOnline, cursor, hardExcludedClientIds, true, false); err != nil {
							return err
						}
						for clientId, clientScore := range pool {
							if clientScore.Online && answeredClientScores[clientId] == nil && onlineClientScores[clientId] == nil && !offlineClientIds[clientId] {
								onlineClientScores[clientId] = clientScore
							}
						}
					}
					observation.enter("select")
					drawPools.record(onlineClientScores, remainingCount(), RankModeOnline)
					for _, clientId := range payoutRule.draw(providers, onlineClientScores, remainingCount(), postQuantumIdentityDraws.listedOnly(selectOnlineUniformly)) {
						clientScore := onlineClientScores[clientId]
						findProviders2OnlineFallbackEvidence.WithLabelValues(rankMode, clientScoreEvidence(clientScore, filterTime).String()).Inc()
						borrow(clientScore, RankModeSpeed, 2*backfillTierOffset+clientScore.Tiers[RankModeOnline], true)
						onlineFallbackClientIds[clientScore.ClientId] = true
					}
					return nil
				}

				if findProviders2.ForceMinimum {
					// force_minimum borrows from no other bucket, and falls back to
					// online only when its forced pool answered nothing. A
					// best-available request's caller's country leaves that to the
					// US fill, as it leaves the Online union.
					if 0 < remainingCount() && len(clientIds) == 0 && !bestAvailable.homeLevel() {
						if err := onlineFallback(); err != nil {
							return nil, err
						}
					}
				} else if 0 < remainingCount() {
					// 1. the other bucket's natives, unless they are the Quality pool
					// the request excludes (findProviders2BorrowsNatives): a speed
					// request without it goes from its own natives to the Online
					// union.
					otherClientScores := map[server.Id]*ClientScore{}
					var otherCursor *clientScoreCursor
					pastCutoffClientScores := map[server.Id]*ClientScore{}
					if findProviders2BorrowsNatives(findProviders2, otherRankMode) {
						observation.enter("load_backfill")
						observation.load.privateSource = "alternate_legacy"
						var err error
						otherClientScores, otherCursor, err = loadPreferredClientScoresWithPartition(
							requestSettings.NativeReaderEnabled,
							false,
							otherRankMode,
							session.Ctx,
							locationIds,
							locationGroupIds,
							clientLocationId,
							loadCount,
							facets,
							partition,
							&observation.load,
						)
						if err != nil {
							if session.Ctx.Err() != nil {
								return nil, err
							}
							observation.backfillUnavailable = true
							if otherCursor != nil {
								otherCursor.sourceIncomplete = true
							}
						}
						if otherClientScores == nil {
							otherClientScores = map[server.Id]*ClientScore{}
						}
						observation.loaded += len(otherClientScores)
						if err := readExclusions(otherClientScores, otherRankMode, true, nil); err != nil {
							return nil, err
						}
						noteExitClassRefused(otherCursor, otherClientScores)
						filterPool(otherClientScores, otherRankMode, hardExcludedClientIds)
						if otherCursor != nil && otherCursor.nativeOnly {
							retainNativeClientScores(otherClientScores, otherRankMode)
						}
						if err := refillPool(otherClientScores, nativeClientScores, otherRankMode, otherCursor, hardExcludedClientIds, true, true); err != nil {
							return nil, err
						}
						observation.backfillClientScores = otherClientScores
						observation.enter("select")

						// Quality borrows only the Speed natives within its own
						// latency and throughput cutoffs, their Quality tier below
						// ClientScoreCutoffTier. Those past the cutoffs are online
						// members, as every native is, and wait for the Online
						// fallback.
						borrowableClientScores := map[server.Id]*ClientScore{}
						for clientId, clientScore := range otherClientScores {
							if !clientScore.PassesMinimums[otherRankMode] ||
								(otherRankMode == RankModeQuality && !qualityReadClientIds[clientId]) {
								continue
							}
							if _, native := nativeClientScores[clientId]; native {
								continue
							}
							if rankMode == RankModeQuality && ClientScoreCutoffTier <= clientScore.Tiers[RankModeQuality] {
								pastCutoffClientScores[clientId] = clientScore
								continue
							}
							borrowableClientScores[clientId] = clientScore
						}
						drawPools.record(borrowableClientScores, remainingCount(), otherRankMode)
						selectOther := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
							return selectProviders(candidateClientScores, otherRankMode, n)
						}
						for _, clientId := range payoutRule.draw(providers, borrowableClientScores, remainingCount(), postQuantumIdentityDraws.listedOnly(selectOther)) {
							clientScore := otherClientScores[clientId]
							borrow(clientScore, otherRankMode, clientScore.Tiers[otherRankMode]+backfillTierOffset, false)
						}
					}

					// Healthy native sources are exhausted before online fallback.
					// An unavailable source instead uses degraded fallback, keeping
					// its explicit unknown diagnosis without blocking connectivity.
					// A best-available request's caller's country lends no Online
					// provider: the US fill draws the rest first.
					if 0 < remainingCount() && !bestAvailable.homeLevel() {
						answeredClientScores := map[server.Id]*ClientScore{}
						for _, clientId := range clientIds {
							answeredClientScores[clientId] = clientScores[clientId]
						}
						for _, clientId := range borrowedClientIds {
							answeredClientScores[clientId] = otherClientScores[clientId]
						}
						onlineClientScores := map[server.Id]*ClientScore{}
						for _, source := range []struct {
							mode   RankMode
							scores map[server.Id]*ClientScore
							cursor *clientScoreCursor
						}{
							{mode: rankMode, scores: clientScores, cursor: primaryCursor},
							{mode: otherRankMode, scores: otherClientScores, cursor: otherCursor},
						} {
							pool, cursor := source.scores, source.cursor
							if cursor == nil || cursor.nativeOnly {
								observation.enter("load_backfill")
								observation.load.privateSource = "online_legacy"
								var err error
								pool, cursor, err = loadClientScoresWithPartition(false, source.mode, session.Ctx, locationIds, locationGroupIds, clientLocationId, loadCount, facets, partition, &observation.load)
								if err != nil {
									if session.Ctx.Err() != nil {
										return nil, err
									}
									observation.backfillUnavailable = true
									if cursor != nil {
										cursor.sourceIncomplete = true
									}
								}
								if pool == nil {
									pool = map[server.Id]*ClientScore{}
								}
								observation.loaded += len(pool)
								if err := readExclusions(pool, source.mode, false, nil); err != nil {
									return nil, err
								}
								noteExitClassRefused(cursor, pool)
								filterPool(pool, source.mode, hardExcludedClientIds)
							}
							priorScores := maps.Clone(answeredClientScores)
							maps.Copy(priorScores, onlineClientScores)
							if err := refillPool(pool, priorScores, source.mode, cursor, hardExcludedClientIds, true, false); err != nil {
								return nil, err
							}
							for clientId, clientScore := range pool {
								if clientScore.Online && answeredClientScores[clientId] == nil && onlineClientScores[clientId] == nil && !offlineClientIds[clientId] {
									onlineClientScores[clientId] = clientScore
								}
							}
						}
						// The Speed natives held back past Quality's cutoffs stay
						// candidates even where the pages read above lack them.
						for clientId, clientScore := range pastCutoffClientScores {
							if answeredClientScores[clientId] == nil && onlineClientScores[clientId] == nil && !offlineClientIds[clientId] {
								onlineClientScores[clientId] = clientScore
							}
						}
						drawPools.record(onlineClientScores, remainingCount(), RankModeOnline)
						for _, clientId := range payoutRule.draw(providers, onlineClientScores, remainingCount(), postQuantumIdentityDraws.listedOnly(selectOnline)) {
							clientScore := onlineClientScores[clientId]
							findProviders2OnlineFallbackEvidence.WithLabelValues(rankMode, clientScoreEvidence(clientScore, filterTime).String()).Inc()
							borrow(clientScore, RankModeSpeed, 2*backfillTierOffset+clientScore.Tiers[RankModeOnline], true)
						}
					}
				}
			}

			// Climbs a level while every target read was published without an
			// admitted provider, or holds none that can serve the request.
			// The named providers were read and answered with the request's own
			// targets, so a level reads none.
			if !findProviders2.Strict && requestSettings.LocationFallback && 0 < count {
				if cause := observation.climbCause(len(providers)); cause != "" {
					if fallback == nil {
						fallback = newFindProviders2LocationFallback(locationIds, directory, cause)
					}
					if level, ok := fallback.nextLevel(); ok {
						locationIds, locationGroupIds, match = level.locationIds, map[server.Id]bool{}, level.match
						observation.fallbackLevel = match
						if cause == findProviders2LocationFallbackExcluded {
							observation.climbedPastExcluded = true
						}
						specClientIds = nil
						continue
					}
				}
			}

			// each provider the level answered, by band and modern flag
			recordAnsweredModern := func() {
				for _, clientId := range clientIds {
					recordFindProviders2AnsweredModern(rankMode, "native", clientScores[clientId] != nil && clientScores[clientId].Modern)
				}
				for _, clientId := range borrowedClientIds {
					band := "borrowed"
					if onlineBorrowedClientIds[clientId] {
						band = "online"
					}
					recordFindProviders2AnsweredModern(rankMode, band, borrowedModernClientIds[clientId])
				}
			}

			// Climbs a level for the exits the payout rule kept out of a level
			// it left short (provider_payout_diversity.go). The level's answer
			// stays, and the next level draws only that many more, past every
			// provider answered so far; a level short for want of supply alone
			// stays as it was. The level's answer is counted before its scores
			// are left behind.
			if !findProviders2.Strict && requestSettings.LocationFallback && 0 < count {
				if shortfall := payoutRule.levelShortfall(count - len(clientIds) - len(borrowedClientIds)); 0 < shortfall {
					if fallback == nil {
						fallback = newFindProviders2LocationFallback(locationIds, directory, findProviders2LocationFallbackShort)
					}
					if level, ok := fallback.nextLevel(); ok {
						recordAnsweredModern()
						for _, clientId := range clientIds {
							climbedClientIds[clientId] = true
						}
						for _, clientId := range borrowedClientIds {
							climbedClientIds[clientId] = true
						}
						climbedBorrowedCount += len(borrowedClientIds)
						count = shortfall
						locationIds, locationGroupIds, match = level.locationIds, map[server.Id]bool{}, level.match
						observation.fallbackLevel = match
						specClientIds = nil
						continue
					}
				}
			}

			// Best available's US fill: the caller's own country answered
			// fewer discovered providers than count, so the US draws only the
			// rest, as one more level that keeps every provider this one
			// answered and redraws none of them. The level's answer is counted
			// before its scores are left behind.
			if bestAvailable.homeFirst() {
				if fillLocationIds, ok := bestAvailable.fill(append(slices.Clone(clientIds), borrowedClientIds...), count); ok {
					if fallback != nil {
						fallback.record(observation.targetKind, match, 0 < len(clientIds)+len(borrowedClientIds))
						fallback = nil
					}
					recordAnsweredModern()
					homeBorrowedCount = len(borrowedClientIds)
					count -= len(clientIds) + len(borrowedClientIds)
					locationIds, locationGroupIds, match = fillLocationIds, map[server.Id]bool{}, ""
					specClientIds = nil
					continue
				}
			}
			// what every level answered after the payout rule, which kept each
			// draw as it drew
			earlierAnsweredCount := earlierAnswered()
			if fallback != nil {
				fallback.record(observation.targetKind, match, 0 < earlierAnsweredCount+len(clientIds)+len(borrowedClientIds))
			}

			// the answer's metrics, once for the attempt that answered, with
			// the caller's country a best-available US fill followed and the
			// levels the payout rule left short
			if _, ok := backfillRankMode(rankMode); (ok || rankMode == RankModeOnline) && !findProviders2.ForceMinimum {
				// The online bucket holds every online provider: it borrows none.
				findProviders2BackfillProviders.WithLabelValues(rankMode).Observe(float64(homeBorrowedCount + climbedBorrowedCount + len(borrowedClientIds)))
				findProviders2AnsweredProviders.WithLabelValues(rankMode).Add(float64(earlierAnsweredCount + len(clientIds) + len(borrowedClientIds)))
			}
			chosenClientIds := append(slices.Clone(clientIds), borrowedClientIds...)
			if len(providers) == 0 {
				observation.drawable = drawPools.hasSurvivor(hardExcludedClientIds, offlineClientIds, incapableClientIds, qualityExcludedClientIds)
			}
			for _, provider := range providers {
				if onlineFallbackClientIds[provider.ClientId] {
					observation.onlineFallback = true
				}
			}
			observation.discoveryReturned = earlierAnsweredCount + len(chosenClientIds)
			recordAnsweredModern()
			bestAvailable.record(providers)
			if modernPriorityIncomplete {
				findProviders2ModernPriorityIncomplete.WithLabelValues(findProviders2MetricRankMode(rankMode)).Inc()
			}

			// export one anonymized stats sample tracing this call's pool and
			// selection. Best-effort and gated on stats being enabled, so it is
			// inert unless a process opts in (see recordFindProviders2Sample).
			if s := stats.Default(); s.Enabled() {
				recordFindProviders2Sample(
					s,
					findProviders2,
					rankMode,
					count,
					float64(loadDuration.Nanoseconds())/1e6,
					clientScores,
					chosenClientIds,
				)
			}
			break
		}
	} else {
		observation.enter("hard_exclusions")
		hardExcludedClientIds, err := getProviderRequestExclusions(session.Ctx, specClientIds, rankMode)
		if err != nil {
			return nil, err
		}
		// a named provider that is not modern is not answered to a request
		// that requires modern providers, as in discovery (FP2-MODERN.md)
		if findProviders2.RequireModernProvider {
			modernClientIds, err := readFindProviders2NamedModern(session, postQuantumReady, specClientIds, requestTime)
			if err != nil {
				return nil, err
			}
			for _, clientId := range specClientIds {
				if !modernClientIds[clientId] {
					hardExcludedClientIds[clientId] = true
				}
			}
		}
		// a named provider without a positive post-quantum signal is not
		// answered to a request that requires it, as in discovery
		if findProviders2.PostQuantumEncryption {
			capableClientIds, err := readFindProviders2PostQuantumEncryption(session, postQuantumReady, nil, specClientIds, requestTime)
			if err != nil {
				return nil, err
			}
			for _, clientId := range specClientIds {
				if !capableClientIds[clientId] {
					hardExcludedClientIds[clientId] = true
				}
			}
		}
		// a named provider the residential lock does not admit is not
		// answered to a residential-locked request, as in discovery: a pinned
		// exit that is no longer residential gets no route
		if _, err := dropFindProviders2ExitClassRefusals(session.Ctx, findProviders2.ExitClass, slices.Clone(specClientIds), hardExcludedClientIds, nil, requestTime); err != nil {
			return nil, err
		}
		appendSpecProviders(hardExcludedClientIds)
	}

	// the payout rule over the finished answer, for any provider no draw
	// answered; the draws already kept it (provider_payout_diversity.go)
	providers = payoutRule.limit(providers)

	// record provider "search interest": each provider that appeared in this
	// result gets one match count, accumulated in redis (never pg on this hot
	// path) and rolled up by RollupSearchProviderStats. Best-effort.
	if 0 < len(providers) {
		observation.enter("record_matches")
		providerClientIds := make([]server.Id, 0, len(providers))
		for _, provider := range providers {
			providerClientIds = append(providerClientIds, provider.ClientId)
		}
		now := server.NowUtc()
		RecordProviderSearchMatches(session.Ctx, providerClientIds, now)
		// each provider's per-minute appearances, counted in process; the
		// owner in the context writes them in the background
		recordProviderAppearances(session.Ctx, providerClientIds, now)
	}

	result := &FindProviders2Result{
		Providers: providers,
		// applied to every discovered provider (provider_carrier_model.go)
		Carrier: findProviders2.Carrier,
	}
	recordFindProviders2Outcome(findProviders2, callerCountryCode, len(result.Providers))
	observation.complete(len(result.Providers))
	if len(result.Providers) == 0 {
		recordFindProviders2EmptyOutcome(findProviders2, callerCountryCode, observation.answeredTargetKind(), observation.targetCountry, observation.reason)
	}
	return result, nil
}

type CreateProviderSpecArgs struct {
	Query string `json:"query"`
}

type CreateProviderSpecResult struct {
	Specs []*ProviderSpec `json:"specs"`
}

func CreateProviderSpec(
	createProviderSpec *CreateProviderSpecArgs,
	session *session.ClientSession,
) (*CreateProviderSpecResult, error) {
	// TODO: parse the free-text query into location/group provider specs.
	// Until that resolver exists, return an empty (spec-conformant) result
	// rather than erroring, so the route behaves per the spec shape.
	return &CreateProviderSpecResult{
		Specs: []*ProviderSpec{},
	}, nil
}
