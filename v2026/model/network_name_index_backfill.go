package model

// Bringing the network name search up to each network's current name, for the
// networks the search was left behind on (`bringyourctl network
// reindex-names`).
//
// The near-duplicate name rule (networkNameNearAnotherNetwork) sees only the
// names in the network name search. Until renames replaced the network's
// entry (IndexNetworkNameInTx), a rename left the entry on the network's
// earlier name, and a network with no entry, such as a seedphrase sign-up (the
// sign-up does not index the name it draws), still had none after it claimed a
// name of its own. Network create indexed the request's text then, so a name
// sent with spaces was indexed with them while the network stored dashes. The
// rule misses the current name of each such network, so another network could
// take a name one character from it. A run indexes each one under its current
// name with the database write of the rename's IndexNetworkNameInTx
// (writeNetworkNameIndexInTx), which also writes the search's update log, so
// every process's in-memory index takes the entry on its next poll.
//
// # Which networks a run indexes
//
// Each network of the scope is in one class (NetworkNameIndexClass):
//   - current: its entries are the ones IndexNetworkNameInTx writes for its
//     name (search.SearchValuesUpToDate): nothing to write;
//   - stale: it has entries, and they are not those: indexed;
//   - missing: it has no entry and none of the classes below applies: indexed;
//   - guest: it has no entry, and its admin user is a guest, as the retired
//     guest sign-up, lag.dev's guests and the sim-latency fleet make them, or
//     it has no admin user: no path indexes these, and a run leaves them as
//     they are;
//   - drawn: it has no entry, its admin user is a seedphrase account, and its
//     name has the form of a name the seedphrase sign-up draws
//     (drawnNetworkNamePattern): the sign-up does not index the drawn name, and
//     a run leaves it as it is;
//   - prober: it has no entry and is a prober's machine network, named for its
//     own id (proberNetworkNamePrefix, prober_shard_model.go): left as it is.
//
// # The census and the digest
//
// A census walks the scope, the network ids after `After` (the zero id
// precedes every network id) through `Through`, in ranges of at most ScanSize
// networks, each read by short statements in one transaction, with a pause
// after each range. A range's statement classes each network in SQL
// (networkNameIndexClassSql) and counts the classes it settles. It leaves to Go
// (networkNameIndexClassOf, the rule) the networks with entries that are not
// exactly the stored name, and those with no entry and no class left as it is;
// it reads those with their entries. The digest binds the scope, the class
// rule and the networks to index, with their class and the name each is
// indexed under, in id order; not the other classes' counts, which change as
// lag.dev's guests come and go, and of which a run writes nothing. A dry run
// prints it, and an apply runs the census again and refuses to write unless
// its digest is the one it was given: a network to index that was renamed or
// removed since, say, changes it.
//
// Ids are minted in time order (server.NewId), so a scope through an id ends
// at that id's time. The scope a dry run takes when it is not given one ends
// SettleMargin before the database's now: network create adds a new network's
// entry after its commit, so the newest networks may still be adding theirs.
//
// # The write
//
// An apply indexes the census's networks in batches of at most BatchSize, in
// id order. Each batch is one read committed transaction on a direct session,
// not through the pooler, under the settings' lock, statement and idle
// timeouts: it locks the batch's network rows
// (FOR SHARE: a rename or a removal of one waits for the batch, and one that
// came first is seen), reads them and their entries again, and indexes each one
// still stale or missing under the name it has now (writeNetworkNameIndexInTx).
// A pause follows each batch. A failed batch (a lock or statement timeout) is
// tried again after the pause, up to MaxBatchAttempts attempts; then the run
// stops and reports the last network id it committed. A network indexed
// already is current and is not written again, so a run is idempotent: a
// stopped run resumes with a new dry run after the reported id, and a run over
// a scope done already writes nothing.
//
// A run never prints, logs or returns a network's name, only ids and counts.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/search"
)

const networkNameIndexBackfillDigestVersion = "urnetwork network reindex-names v1"

var ErrNetworkNameIndexBackfillDigestMismatch = errors.New("network reindex-names: --expect does not match the digest of the networks as they are now; nothing was changed; run the dry run again")

// The class of a network's entry in the network name search. See the file
// comment.
type NetworkNameIndexClass string

const (
	NetworkNameIndexClassCurrent NetworkNameIndexClass = "current"
	NetworkNameIndexClassStale   NetworkNameIndexClass = "stale"
	NetworkNameIndexClassMissing NetworkNameIndexClass = "missing"
	NetworkNameIndexClassGuest   NetworkNameIndexClass = "guest"
	NetworkNameIndexClassDrawn   NetworkNameIndexClass = "drawn"
	NetworkNameIndexClassProber  NetworkNameIndexClass = "prober"
)

// Every class, in the order a census reports them.
func NetworkNameIndexClasses() []NetworkNameIndexClass {
	return []NetworkNameIndexClass{
		NetworkNameIndexClassCurrent,
		NetworkNameIndexClassStale,
		NetworkNameIndexClassMissing,
		NetworkNameIndexClassGuest,
		NetworkNameIndexClassDrawn,
		NetworkNameIndexClassProber,
	}
}

// Whether a run indexes a network of the class.
func (self NetworkNameIndexClass) Indexed() bool {
	return self == NetworkNameIndexClassStale || self == NetworkNameIndexClassMissing
}

// The form of the names the seedphrase sign-up draws (generateRandomNetworkName):
// two words of the BIP-39 English list, of 3 to 8 letters, and a number below
// 100. The SQL class (networkNameIndexClassSql) and the Go class
// (networkNameIndexClassOf) match it alike.
const drawnNetworkNamePatternText = `^[a-z]{3,8}-[a-z]{3,8}-(0|[1-9][0-9]?)$`

var drawnNetworkNamePattern = regexp.MustCompile(drawnNetworkNamePatternText)

// A prober's machine network is named for its own id: this prefix and the
// network id (prober_shard_model.go).
const proberNetworkNamePrefix = "probe-"

// The class of each network of a census range, in SQL, where it can settle it:
// 'check' leaves the network to networkNameIndexClassOf. A network with no
// entry gets the class of networkNameIndexClassOf. A network whose only entry
// is the stored name itself, a name of lowercase letters, digits and dashes,
// which search normalization leaves as it is, is current. $1 is the realm, $2
// the drawn name pattern, $3 the guest auth type and $4 the seedphrase auth
// type.
const networkNameIndexClassSql = `
	CASE
		WHEN NOT EXISTS (
			SELECT 1 FROM search_value
			WHERE
				search_value.realm = $1 AND
				search_value.value_id = network.network_id
		) THEN
			CASE
				WHEN network_user.user_id IS NULL OR network_user.auth_type = $3 THEN 'guest'
				WHEN network_user.auth_type = $4 AND network.network_name ~ $2 THEN 'drawn'
				WHEN network.network_name = '` + proberNetworkNamePrefix + `' || network.network_id::text THEN 'prober'
				ELSE 'check'
			END
		WHEN
			network.network_name ~ '^[a-z0-9-]*$' AND
			EXISTS (
				SELECT 1 FROM search_value
				WHERE
					search_value.realm = $1 AND
					search_value.value_id = network.network_id AND
					search_value.value_variant = 0 AND
					search_value.alias = 0 AND
					search_value.value = network.network_name
			) AND
			NOT EXISTS (
				SELECT 1 FROM search_value
				WHERE
					search_value.realm = $1 AND
					search_value.value_id = network.network_id AND
					(search_value.value_variant <> 0 OR search_value.alias <> 0)
			)
		THEN 'current'
		ELSE 'check'
	END
`

// The class of a network (see the file comment), from its name, its admin
// user (hasAdmin, and its auth type) and its stored entries in the network
// name search, as value variant -> alias -> value. The rule: the census's SQL
// agrees with it on the networks it settles.
func networkNameIndexClassOf(
	networkId server.Id,
	networkName string,
	hasAdmin bool,
	adminAuthType string,
	storedVariantAliasValues map[int]map[int]string,
) NetworkNameIndexClass {
	if len(storedVariantAliasValues) == 0 {
		switch {
		case !hasAdmin || adminAuthType == string(AuthTypeGuest):
			return NetworkNameIndexClassGuest
		case adminAuthType == string(AuthTypeSeedphrase) && drawnNetworkNamePattern.MatchString(networkName):
			return NetworkNameIndexClassDrawn
		case networkName == proberNetworkNamePrefix+networkId.String():
			return NetworkNameIndexClassProber
		default:
			return NetworkNameIndexClassMissing
		}
	}
	// the rows IndexNetworkNameInTx writes for the name: the network id,
	// variant 0
	if search.SearchValuesUpToDate(newNetworkNameSearchDb(), storedVariantAliasValues, map[int]string{0: networkName}) {
		return NetworkNameIndexClassCurrent
	}
	return NetworkNameIndexClassStale
}

// Tunables of a run's census and write.
type NetworkNameIndexBackfillSettings struct {
	// Networks a census range reads at most. Must be positive.
	ScanSize int
	// The wait after each census range. Non-positive does not wait.
	ScanPause time.Duration
	// Networks a write batch indexes at most. Each network's entry is a few
	// statements, so a small batch keeps each transaction, and the time it
	// holds its networks' rows, short. Must be positive.
	BatchSize int
	// The wait after each write batch, so a run never holds the primary's IO
	// or WAL for long. Non-positive does not wait.
	BatchPause time.Duration
	// The bound on each statement (`statement_timeout`). Non-positive leaves
	// the session's.
	StatementTimeout time.Duration
	// The bound on each lock wait (`lock_timeout`), so a batch never waits
	// behind a rename, a removal or any other writer for long.
	LockTimeout time.Duration
	// The bound on each wait of a transaction for its client between
	// statements (`idle_in_transaction_session_timeout`): a client that
	// stalls, as one behind a tunnel can, never holds a batch's transaction,
	// its row locks and its transaction id open for long. Non-positive leaves
	// the session's.
	IdleInTransactionTimeout time.Duration
	// Attempts of one write batch before the run stops. Less than one is one.
	MaxBatchAttempts int
	// Networks an apply indexes at most; the run then stops, and a new dry run
	// after the last one goes on. Non-positive indexes every one.
	MaxNetworks int
	// How long before the database's now the scope a dry run takes when it is
	// not given one ends.
	SettleMargin time.Duration
}

// Census ranges of 50,000 networks with a 200 ms pause, each read in a second
// or two on the primary, and write batches of 10 networks with a 2 s pause, at
// most 5 networks indexed a second. A batch holds its networks' rows for its
// round trips, a few each network, so a client far from the primary keeps it
// small.
func DefaultNetworkNameIndexBackfillSettings() *NetworkNameIndexBackfillSettings {
	return &NetworkNameIndexBackfillSettings{
		ScanSize:                 50000,
		ScanPause:                200 * time.Millisecond,
		BatchSize:                10,
		BatchPause:               2 * time.Second,
		StatementTimeout:         10 * time.Second,
		LockTimeout:              2 * time.Second,
		IdleInTransactionTimeout: 30 * time.Second,
		MaxBatchAttempts:         5,
		SettleMargin:             10 * time.Minute,
	}
}

// What a run would index in its scope, and the digest that binds it.
type NetworkNameIndexBackfillCensus struct {
	// the scope: the network ids after After (nil: from the first) through
	// Through
	After   *server.Id
	Through server.Id
	// networks read, by class
	ClassCounts map[NetworkNameIndexClass]int
	// the networks to index, in id order, and the class of each
	NetworkIds []server.Id
	Classes    []NetworkNameIndexClass
	// the rows indexing them writes: one search_value row and one update log
	// record a network, and one search_projection row for each distinct
	// character of its name as the search normalizes it
	ValueRowCount      int
	ProjectionRowCount int
	UpdateRowCount     int
	// binds the scope, the class rule and the networks to index
	Digest string
}

// Reported after each census range and each committed write batch.
type NetworkNameIndexBackfillProgress struct {
	// "census" or "index"
	Stage string
	// the last network id the census read through, or the last the write
	// committed
	NetworkId server.Id
	// census: the networks read so far, and the networks to index so far;
	// index: the networks indexed so far, and the census's networks to index
	Count int
	Total int
}

// What an apply did, as far as it went.
type NetworkNameIndexBackfillResult struct {
	Census *NetworkNameIndexBackfillCensus
	// networks the write indexed; one the census counted that is current now
	// (renamed since) or is gone is not written
	IndexedCount int
	// the last network id of the last batch the write committed; nil before
	// the first
	LastNetworkId *server.Id
	// whether the run stopped at MaxNetworks with networks of the census left
	StoppedAtMax bool
}

// The newest network id of the scope a dry run takes when it is not given one:
// the newest network created SettleMargin or longer before the database's
// now. False when there is none.
func NetworkNameIndexBackfillDefaultThrough(ctx context.Context, settings *NetworkNameIndexBackfillSettings) (through server.Id, found bool, err error) {
	err = runNetworkNameIndexBackfillTx(ctx, settings, func(tx server.PgTx) {
		found = false
		var now time.Time
		server.Raise(tx.QueryRow(ctx, `SELECT now()`).Scan(&now))
		// the smallest id of the millisecond (server.NewId mints ids in time
		// order, as contract ids are)
		bound := server.ContractIdFloor(now.Add(-settings.SettleMargin))
		result, err := tx.Query(
			ctx,
			`
				SELECT network_id FROM network
				WHERE network_id < $1
				ORDER BY network_id DESC
				LIMIT 1
			`,
			bound,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&through))
				found = true
			}
		})
	}, server.TxReadCommitted)
	return
}

// A network of a census range that SQL left to networkNameIndexClassOf.
type networkNameIndexCandidate struct {
	networkId     server.Id
	networkName   string
	hasAdmin      bool
	adminAuthType string
}

// Counts the networks of the scope by class, and lists and digests the ones to
// index. Reads only; see the file comment.
func CensusNetworkNameIndex(
	ctx context.Context,
	after *server.Id,
	through server.Id,
	settings *NetworkNameIndexBackfillSettings,
	progress func(NetworkNameIndexBackfillProgress),
) (*NetworkNameIndexBackfillCensus, error) {
	if settings.ScanSize <= 0 {
		return nil, fmt.Errorf("network reindex-names: the scan size must be positive, not %d", settings.ScanSize)
	}
	census := &NetworkNameIndexBackfillCensus{
		After:       after,
		Through:     through,
		ClassCounts: map[NetworkNameIndexClass]int{},
	}
	for _, class := range NetworkNameIndexClasses() {
		census.ClassCounts[class] = 0
	}
	networksHash := sha256.New()
	readCount := 0

	realm := newNetworkNameSearchDb().Realm()
	// the zero id precedes every network id
	cursor := server.Id{}
	if after != nil {
		cursor = *after
	}
	for cursor.Less(through) {
		rangeEnd := through
		rangeCounts := map[NetworkNameIndexClass]int{}
		candidates := []*networkNameIndexCandidate{}
		storedValues := map[server.Id]map[int]map[int]string{}
		err := runNetworkNameIndexBackfillTx(ctx, settings, func(tx server.PgTx) {
			// a rerun starts over
			rangeEnd = through
			rangeCounts = map[NetworkNameIndexClass]int{}
			candidates = candidates[:0]
			storedValues = map[server.Id]map[int]map[int]string{}

			result, err := tx.Query(
				ctx,
				`
					SELECT network_id FROM network
					WHERE $1 < network_id AND network_id <= $2
					ORDER BY network_id
					OFFSET $3 LIMIT 1
				`,
				cursor,
				through,
				settings.ScanSize-1,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&rangeEnd))
				}
			})

			// the count of each class SQL settles, and the networks it
			// leaves to Go (network_id not null)
			result, err = tx.Query(
				ctx,
				`
					WITH scanned AS MATERIALIZED (
						SELECT
							network.network_id,
							network.network_name,
							network_user.user_id IS NOT NULL AS has_admin,
							COALESCE(network_user.auth_type, '') AS admin_auth_type,
							`+networkNameIndexClassSql+` AS class
						FROM network
						LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
						WHERE $5 < network.network_id AND network.network_id <= $6
					)
					SELECT class, count(*), NULL::uuid, NULL::text, false, ''
					FROM scanned
					WHERE class <> 'check'
					GROUP BY class
					UNION ALL
					SELECT class, 1, network_id, network_name, has_admin, admin_auth_type
					FROM scanned
					WHERE class = 'check'
					ORDER BY 3 NULLS FIRST
				`,
				realm,
				drawnNetworkNamePatternText,
				string(AuthTypeGuest),
				string(AuthTypeSeedphrase),
				cursor,
				rangeEnd,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var class string
					var count int
					var networkId *server.Id
					var networkName *string
					var hasAdmin bool
					var adminAuthType string
					server.Raise(result.Scan(
						&class,
						&count,
						&networkId,
						&networkName,
						&hasAdmin,
						&adminAuthType,
					))
					if networkId == nil {
						rangeCounts[NetworkNameIndexClass(class)] += count
						continue
					}
					candidates = append(candidates, &networkNameIndexCandidate{
						networkId:     *networkId,
						networkName:   *networkName,
						hasAdmin:      hasAdmin,
						adminAuthType: adminAuthType,
					})
				}
			})

			if 0 < len(candidates) {
				networkIds := []server.Id{}
				for _, candidate := range candidates {
					networkIds = append(networkIds, candidate.networkId)
				}
				storedValues = networkNameIndexStoredValuesInTx(ctx, tx, networkIds)
			}
		}, server.TxReadCommitted)
		if err != nil {
			return census, err
		}

		for class, count := range rangeCounts {
			census.ClassCounts[class] += count
			readCount += count
		}
		// in id order
		for _, candidate := range candidates {
			readCount += 1
			class := networkNameIndexClassOf(
				candidate.networkId,
				candidate.networkName,
				candidate.hasAdmin,
				candidate.adminAuthType,
				storedValues[candidate.networkId],
			)
			census.ClassCounts[class] += 1
			if !class.Indexed() {
				continue
			}
			census.NetworkIds = append(census.NetworkIds, candidate.networkId)
			census.Classes = append(census.Classes, class)
			census.ValueRowCount += 1
			census.UpdateRowCount += 1
			census.ProjectionRowCount += networkNameIndexProjectionRowCount(candidate.networkName)
			io.WriteString(networksHash, networkNameIndexDigestLine(candidate.networkId, class, candidate.networkName))
		}

		cursor = rangeEnd
		if progress != nil {
			progress(NetworkNameIndexBackfillProgress{
				Stage:     "census",
				NetworkId: cursor,
				Count:     readCount,
				Total:     len(census.NetworkIds),
			})
		}
		if err := networkNameIndexBackfillPause(ctx, settings.ScanPause); err != nil {
			return census, err
		}
	}
	census.Digest = networkNameIndexBackfillDigest(census, hex.EncodeToString(networksHash.Sum(nil)))
	return census, nil
}

// Takes the census again and, when its digest is expect, indexes its networks.
// See the file comment.
func ApplyNetworkNameIndexBackfill(
	ctx context.Context,
	after *server.Id,
	through server.Id,
	expect string,
	settings *NetworkNameIndexBackfillSettings,
	progress func(NetworkNameIndexBackfillProgress),
) (*NetworkNameIndexBackfillResult, error) {
	if settings.BatchSize <= 0 {
		return nil, fmt.Errorf("network reindex-names: the batch size must be positive, not %d", settings.BatchSize)
	}
	census, err := CensusNetworkNameIndex(ctx, after, through, settings, progress)
	result := &NetworkNameIndexBackfillResult{
		Census: census,
	}
	if err != nil {
		return result, err
	}
	if census.Digest != expect {
		return result, ErrNetworkNameIndexBackfillDigestMismatch
	}

	networkIds := census.NetworkIds
	if 0 < settings.MaxNetworks && settings.MaxNetworks < len(networkIds) {
		networkIds = networkIds[:settings.MaxNetworks]
		result.StoppedAtMax = true
	}

	maxBatchAttempts := max(1, settings.MaxBatchAttempts)
	for start := 0; start < len(networkIds); start += settings.BatchSize {
		batchNetworkIds := networkIds[start:min(start+settings.BatchSize, len(networkIds))]
		indexedCount := 0
		for attempt := 1; ; attempt += 1 {
			err := runNetworkNameIndexBackfillTx(ctx, settings, func(tx server.PgTx) {
				// a rerun starts over
				indexedCount = 0

				// the batch's networks, locked: a rename or a removal of one
				// waits for this transaction, and one that came first is seen
				candidates := []*networkNameIndexCandidate{}
				result, err := tx.Query(
					ctx,
					`
						SELECT
							network.network_id,
							network.network_name,
							network_user.user_id IS NOT NULL,
							COALESCE(network_user.auth_type, '')
						FROM network
						LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
						WHERE network.network_id = ANY($1::uuid[])
						ORDER BY network.network_id
						FOR SHARE OF network
					`,
					batchNetworkIds,
				)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						candidate := &networkNameIndexCandidate{}
						server.Raise(result.Scan(
							&candidate.networkId,
							&candidate.networkName,
							&candidate.hasAdmin,
							&candidate.adminAuthType,
						))
						candidates = append(candidates, candidate)
					}
				})
				storedValues := networkNameIndexStoredValuesInTx(ctx, tx, batchNetworkIds)
				for _, candidate := range candidates {
					class := networkNameIndexClassOf(
						candidate.networkId,
						candidate.networkName,
						candidate.hasAdmin,
						candidate.adminAuthType,
						storedValues[candidate.networkId],
					)
					if !class.Indexed() {
						continue
					}
					writeNetworkNameIndexInTx(ctx, tx, candidate.networkId, candidate.networkName)
					indexedCount += 1
				}
			}, server.TxReadCommitted)
			if err == nil {
				break
			}
			if maxBatchAttempts <= attempt {
				return result, fmt.Errorf("network reindex-names: stopped after %d attempts of the batch after %s: %w", attempt, networkNameIndexBackfillIdString(result.LastNetworkId), err)
			}
			if err := networkNameIndexBackfillPause(ctx, settings.BatchPause); err != nil {
				return result, err
			}
		}
		result.IndexedCount += indexedCount
		lastNetworkId := batchNetworkIds[len(batchNetworkIds)-1]
		result.LastNetworkId = &lastNetworkId
		if progress != nil {
			progress(NetworkNameIndexBackfillProgress{
				Stage:     "index",
				NetworkId: lastNetworkId,
				Count:     result.IndexedCount,
				Total:     len(census.NetworkIds),
			})
		}
		if err := networkNameIndexBackfillPause(ctx, settings.BatchPause); err != nil {
			return result, err
		}
	}
	return result, nil
}

// Writes the network's entry in the network name search under the name, in the
// caller's transaction: the database write of the rename's
// IndexNetworkNameInTx, which writes through the network name search's
// database index (newNetworkNameSearchDb) with the name normalized, variant 0:
// the entry, its projection rows and its update log record, the record every
// process's in-memory index polls. It leaves out IndexNetworkNameInTx's post
// for this process's own in-memory index, whose first use loads every entry of
// the realm: an operator process has no use for it, and from a client far from
// the primary that load is a stream of the whole realm through the tunnel.
func writeNetworkNameIndexInTx(ctx context.Context, tx server.PgTx, networkId server.Id, networkName string) {
	newNetworkNameSearchDb().AddInTx(ctx, networkName, networkId, 0, tx)
}

// The stored entries of the networks in the network name search, as network id
// -> value variant -> alias -> value.
func networkNameIndexStoredValuesInTx(ctx context.Context, tx server.PgTx, networkIds []server.Id) map[server.Id]map[int]map[int]string {
	storedValues := map[server.Id]map[int]map[int]string{}
	result, err := tx.Query(
		ctx,
		`
			SELECT value_id, value_variant, alias, value
			FROM search_value
			WHERE realm = $1 AND value_id = ANY($2::uuid[])
		`,
		newNetworkNameSearchDb().Realm(),
		networkIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var valueId server.Id
			var valueVariant int
			var alias int
			var value string
			server.Raise(result.Scan(&valueId, &valueVariant, &alias, &value))
			variantAliasValues, ok := storedValues[valueId]
			if !ok {
				variantAliasValues = map[int]map[int]string{}
				storedValues[valueId] = variantAliasValues
			}
			aliasValues, ok := variantAliasValues[valueVariant]
			if !ok {
				aliasValues = map[int]string{}
				variantAliasValues[valueVariant] = aliasValues
			}
			aliasValues[alias] = value
		}
	})
	return storedValues
}

// The search_projection rows the entry of the name has: one for each distinct
// character of the name as the search normalizes it (its only alias is the
// whole name).
func networkNameIndexProjectionRowCount(networkName string) int {
	runes := map[rune]bool{}
	for _, r := range search.NormalizeForSearch(networkName) {
		runes[r] = true
	}
	return len(runes)
}

// One network to index, as the digest binds it: its id, its class and the
// hash of the name it is indexed under, as the search normalizes it.
func networkNameIndexDigestLine(networkId server.Id, class NetworkNameIndexClass, networkName string) string {
	nameHash := sha256.Sum256([]byte(search.NormalizeForSearch(networkName)))
	return networkId.String() + " " + string(class) + " " + hex.EncodeToString(nameHash[:]) + "\n"
}

// Binds the scope, the class rule and the networks to index (their hash and
// count).
func networkNameIndexBackfillDigest(census *NetworkNameIndexBackfillCensus, networksHash string) string {
	lines := []string{
		networkNameIndexBackfillDigestVersion,
		"realm " + newNetworkNameSearchDb().Realm(),
		"drawn " + drawnNetworkNamePatternText,
		"prober " + proberNetworkNamePrefix,
		"after " + networkNameIndexBackfillIdString(census.After),
		"through " + census.Through.String(),
		"index " + strconv.Itoa(len(census.NetworkIds)),
		"networks " + networksHash,
	}
	digest := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(digest[:])
}

// Runs callback in one transaction under the settings' bounds, on the
// maintenance pool's direct sessions (server.MaintenanceTx: pg_maintenance.yml,
// not through PgBouncer), and returns what it raised as an error. A batch's
// transaction waits on its client's round trips, a few each network, which from
// an operator far from the primary would hold a pooler connection for seconds
// at a time. The error is the database's own text (a PgError's message and
// code, never its detail), so it holds no row value.
func runNetworkNameIndexBackfillTx(
	ctx context.Context,
	settings *NetworkNameIndexBackfillSettings,
	callback func(server.PgTx),
	options ...any,
) (returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok {
				returnErr = err
			} else {
				returnErr = fmt.Errorf("%v", r)
			}
		}
	}()
	options = append(options, server.TxLockTimeout(settings.LockTimeout))
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		if 0 < settings.StatementTimeout {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", max(int64(1), settings.StatementTimeout.Milliseconds()))))
		}
		if 0 < settings.IdleInTransactionTimeout {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf("SET LOCAL idle_in_transaction_session_timeout = %d", max(int64(1), settings.IdleInTransactionTimeout.Milliseconds()))))
		}
		callback(tx)
	}, options...)
	return nil
}

// Waits the pause; an error when the context ends first.
func networkNameIndexBackfillPause(ctx context.Context, pause time.Duration) error {
	if pause <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pause):
		return nil
	}
}

// The id, or "start" for none.
func networkNameIndexBackfillIdString(networkId *server.Id) string {
	if networkId == nil {
		return "start"
	}
	return networkId.String()
}
