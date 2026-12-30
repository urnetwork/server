// One Redis read answers a tagged credential's state check (owner decision,
// 2026-10-26: Redis becomes the authority; REVOKE-FINAL.md §14). SQL and the
// session operation journal remain the durable record that a missing
// projection falls back to, so losing Redis data can only cost a query.
//
// A record is a hash keyed by the credential's network and one of the
// settings' ShardCount shards of its lineage: the root client of a client
// credential, or the session of a network credential. Every client of a
// lineage therefore lives in one hash, a check is one HMGET on one slot, and a
// network with many lineages spreads over many slots. Network-wide events
// write every shard of the network, a bounded fan-out with no index to lose.
//
// Fields:
//   - n:user, the network's admin user id, and n:cred, the user's
//     credential_change_time in Unix microseconds. Both come from a SQL
//     fallback; n:cred only ever rises. n:del marks a deleted network. A
//     projection writes n:user only where the record holds none; the one
//     change of a network's admin user, a personal network's conversion into
//     a team in place (owner decision 854), writes it before its change
//     commits (MoveNetworkRecordsUser). A credential naming another user than
//     n:user is a miss, which the SQL state query answers: there a credential
//     minted before such a conversion is its first Owner's membership's.
//   - c:<client>, "a <device> <source client>" for an active client, and
//     "a <device> <source client> t" for one of a team's tagged lineages,
//     whose credentials name the team's owner of record and take no rotation
//     (by_jwt.go's ownerOfRecordTaggedEligible, QD-1194). The mark is the
//     client's, never the credential's: a check still asks the credential's
//     own claims for the exception, and a binary that reads three parts alone
//     takes a marked field for a miss, which its SQL fallback answers.
//   - r:<root>, "a" for an active root client.
//   - s:<session>, "a" for a session the network has not revoked.
//
// The record keeps no membership: a team member's credential, which carries
// member_id, stays on the SQL state query, which reads network_member
// (TEAM-M6-02). sockets reads no record: it takes service tokens and the rev/
// objects (QD-1029).
//
// A positive projection is written only after the SQL fallback found the
// credential valid, or by the mint that signs the credential, from what its
// transaction checked or wrote (projectMintedRevocationRecordInTx), in both
// cases from a read at most the settings' Freshness old, and it expires after
// PositiveTtl. A revocation writes the tombstone "x" before its SQL change
// commits, and no projection overwrites a tombstone while it lives
// (TombstoneTtl). After the tombstone expires, the absent field sends the next
// check to SQL, which already refuses. A missing field is never read as "no
// revocation".
package session

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// What the revocation record tunes. ShardCount lays out every network's keys,
// so it is a format value that every process reading or writing a record must
// share: changing it moves every lineage to another key.
type RevocationRecordSettings struct {
	// The shards a network's record spreads over: 64. Must be positive and the
	// same in every reader and writer.
	ShardCount int
	// How long a positive projection lives before SQL is read again: 1 h.
	PositiveTtl time.Duration
	// How much of PositiveTtl a projection gives up at random, so the fields of
	// one burst of fallbacks do not lapse together: 6 min, a tenth. Non-positive
	// gives every projection the whole PositiveTtl.
	PositiveTtlJitter time.Duration
	// How long a tombstone lives: 10 min. It outlives every in-flight fallback,
	// whose projection the freshness bound refuses after a minute.
	TombstoneTtl time.Duration
	// How long a record key lives, extended by every write and never shortened:
	// 25 h, longer than every field's own lifetime.
	KeyTtl time.Duration
	// The oldest SQL read a projection may be built from, by Redis time: 1 min.
	Freshness time.Duration
	// The fields one tombstone script call writes: 512. Non-positive writes one
	// field a call.
	FieldBatchCount int
	// How long a mint's projection waits for Redis, after the mint commits:
	// 100 ms. Far longer than a healthy write takes; one that runs out leaves
	// the credential's first check to the fallback.
	MintProjectionBudget time.Duration
}

// The record's layout and lifetimes, a fresh value each call.
func DefaultRevocationRecordSettings() *RevocationRecordSettings {
	return &RevocationRecordSettings{
		ShardCount:           64,
		PositiveTtl:          time.Hour,
		PositiveTtlJitter:    6 * time.Minute,
		TombstoneTtl:         10 * time.Minute,
		KeyTtl:               25 * time.Hour,
		Freshness:            time.Minute,
		FieldBatchCount:      512,
		MintProjectionBudget: 100 * time.Millisecond,
	}
}

const (
	revocationFieldUser       = "n:user"
	revocationFieldCredential = "n:cred"
	revocationFieldDeleted    = "n:del"
	revocationTombstone       = "x"
	revocationActive          = "a"
	revocationAbsent          = "-"
	// a client field's last part: a team's tagged lineage (see the header)
	revocationOwnerOfRecordTagged = "t"
)

// The kinds of a network-wide write.
const (
	revocationNetworkWriteDeleted    = "del"
	revocationNetworkWriteCredential = "cred"
	// the network's admin user moved (MoveNetworkRecordsUser)
	revocationNetworkWriteUser = "user"
)

func revocationClientField(clientId server.Id) string   { return "c:" + clientId.String() }
func revocationRootField(rootId server.Id) string       { return "r:" + rootId.String() }
func revocationSessionField(sessionId server.Id) string { return "s:" + sessionId.String() }

func revocationRecordShard(settings *RevocationRecordSettings, lineageId server.Id) int {
	hash := fnv.New32a()
	hash.Write(lineageId[:])
	return int(hash.Sum32() % uint32(settings.ShardCount))
}

func revocationRecordShardKey(networkId server.Id, shard int) string {
	return fmt.Sprintf("{rv_%s_%d}", networkId, shard)
}

func revocationRecordKey(settings *RevocationRecordSettings, networkId server.Id, lineageId server.Id) string {
	return revocationRecordShardKey(networkId, revocationRecordShard(settings, lineageId))
}

// Every shard key of a network, for network-wide writes.
func revocationRecordNetworkKeys(settings *RevocationRecordSettings, networkId server.Id) []string {
	keys := make([]string, settings.ShardCount)
	for shard := range settings.ShardCount {
		keys[shard] = revocationRecordShardKey(networkId, shard)
	}
	return keys
}

// Readers trust the record only once vault auth.yml enables it, after every
// writer is deployed. Writers always write, so the record is complete from the
// first enabled read.
var revocationRecordOverride atomic.Pointer[bool]
var vaultRevocationRecordEnabled = sync.OnceValue(func() bool {
	return loadAuthSettingBool("revocation_record_enabled")
})

func RevocationRecordEnabled() bool {
	if value := revocationRecordOverride.Load(); value != nil {
		return *value
	}
	return vaultRevocationRecordEnabled()
}

// Testing_SetRevocationRecordEnabled forces the read path for tests. The
// returned pop restores the previous override.
func Testing_SetRevocationRecordEnabled(value bool) func() {
	previous := revocationRecordOverride.Swap(&value)
	return func() { revocationRecordOverride.Store(previous) }
}

// The lineage a tagged credential's record is keyed by. A client credential
// needs its root claim; a network credential needs its session. Untagged
// credentials keep the SQL state query.
func revocationRecordLineage(byJwt *ByJwt) (server.Id, bool) {
	if byJwt.ClientId != nil {
		if byJwt.RootClientId == nil {
			return server.Id{}, false
		}
		return *byJwt.RootClientId, true
	}
	if byJwt.SessionId != nil {
		return *byJwt.SessionId, true
	}
	return server.Id{}, false
}

// A credential that descends from an API key ends with the key, which only the
// SQL state query reads. The record keeps no key state, so such a credential,
// one logged in with a key's auth code, stays on the query. A team member's
// credential stays there too.
func usesRevocationRecord(byJwt *ByJwt) bool {
	// nor does it keep membership: a team member's credential (TEAM-M6-02)
	// stays on the query, which reads network_member
	if !RevocationRecordEnabled() || byJwt.ApiKeyId != nil || byJwt.MemberId != nil {
		return false
	}
	_, ok := revocationRecordLineage(byJwt)
	return ok
}

type revocationVerdict uint8

const (
	// the record cannot answer; SQL does
	revocationMiss revocationVerdict = iota
	revocationValid
	revocationNoActiveRow
	revocationRotated
	revocationSessionRevoked
	revocationNetworkDeleted
)

// The fields one check reads, in a fixed order: n:user, n:cred, the network's
// deletion mark, then the credential's client, root and session.
type revocationRecordQuery struct {
	key          string
	clientField  string
	rootField    string
	sessionField string
	parentClient *server.Id
	fields       []string
	clientIndex  int
	rootIndex    int
	sessionIndex int
}

const (
	revocationQueryUserIndex       = 0
	revocationQueryCredentialIndex = 1
	revocationQueryDeletedIndex    = 2
)

func newRevocationRecordQuery(settings *RevocationRecordSettings, byJwt *ByJwt, lineage server.Id, parentClientId *server.Id) *revocationRecordQuery {
	query := &revocationRecordQuery{
		key:          revocationRecordKey(settings, byJwt.NetworkId, lineage),
		parentClient: parentClientId,
		fields:       []string{revocationFieldUser, revocationFieldCredential, revocationFieldDeleted},
		clientIndex:  -1,
		rootIndex:    -1,
		sessionIndex: -1,
	}
	if byJwt.ClientId != nil {
		query.clientIndex = len(query.fields)
		query.clientField = revocationClientField(*byJwt.ClientId)
		query.fields = append(query.fields, query.clientField)
		// the session branch never reads the root (REVOKE-FINAL.md §1)
		if byJwt.SessionId == nil && *byJwt.RootClientId != *byJwt.ClientId {
			query.rootIndex = len(query.fields)
			query.rootField = revocationRootField(*byJwt.RootClientId)
			query.fields = append(query.fields, query.rootField)
		}
	}
	if byJwt.SessionId != nil {
		query.sessionIndex = len(query.fields)
		query.sessionField = revocationSessionField(*byJwt.SessionId)
		query.fields = append(query.fields, query.sessionField)
	}
	return query
}

// Decides a credential from one HMGET reply, with the SQL path's precedence:
// a revoked session first, then a missing or mismatched row, then rotation.
func (self *revocationRecordQuery) verdict(byJwt *ByJwt, values []any) (revocationVerdict, time.Time) {
	value := func(index int) (string, bool) {
		if index < 0 || len(values) <= index || values[index] == nil {
			return "", false
		}
		text, ok := values[index].(string)
		return text, ok
	}
	if session, ok := value(self.sessionIndex); ok && session == revocationTombstone {
		return revocationSessionRevoked, time.Time{}
	}
	if _, ok := value(revocationQueryDeletedIndex); ok {
		return revocationNetworkDeleted, time.Time{}
	}
	user, userOk := value(revocationQueryUserIndex)
	credential, credentialOk := value(revocationQueryCredentialIndex)
	if !userOk || !credentialOk {
		return revocationMiss, time.Time{}
	}
	if user != byJwt.UserId.String() {
		// another user than the network's admin: a credential minted before
		// its network converted into a team in place names the earlier owner,
		// whose membership SQL takes it as (by_jwt.go's
		// convertedOwnerMemberSql), and SQL refuses any other
		return revocationMiss, time.Time{}
	}
	credentialMicros, err := strconv.ParseInt(credential, 10, 64)
	if err != nil {
		return revocationMiss, time.Time{}
	}
	// the client's mark of a team's tagged lineage, which the credential's own
	// claims must take too (ownerOfRecordTaggedEligible)
	ownerOfRecordTagged := false
	if 0 <= self.clientIndex {
		client, ok := value(self.clientIndex)
		if !ok {
			return revocationMiss, time.Time{}
		}
		if client == revocationTombstone {
			return revocationNoActiveRow, time.Time{}
		}
		parts := strings.Fields(client)
		if len(parts) == 4 && parts[3] == revocationOwnerOfRecordTagged {
			ownerOfRecordTagged = true
			parts = parts[:3]
		}
		if len(parts) != 3 || parts[0] != revocationActive {
			return revocationMiss, time.Time{}
		}
		if byJwt.DeviceId != nil && parts[1] != byJwt.DeviceId.String() {
			return revocationNoActiveRow, time.Time{}
		}
		if self.parentClient != nil && parts[2] != self.parentClient.String() {
			return revocationNoActiveRow, time.Time{}
		}
	}
	if 0 <= self.sessionIndex {
		session, ok := value(self.sessionIndex)
		if !ok || session != revocationActive {
			return revocationMiss, time.Time{}
		}
	} else if 0 <= self.rootIndex {
		root, ok := value(self.rootIndex)
		if !ok {
			return revocationMiss, time.Time{}
		}
		if root == revocationTombstone {
			return revocationNoActiveRow, time.Time{}
		}
		if root != revocationActive {
			return revocationMiss, time.Time{}
		}
	}
	if ownerOfRecordTagged && ownerOfRecordTaggedEligible(byJwt) {
		// the SQL query's exception, as its fallback projected it
		return revocationValid, time.Time{}
	}
	credentialChangeTime := time.UnixMicro(credentialMicros).UTC()
	if byJwt.CreateTime.Before(credentialChangeTime) {
		return revocationRotated, credentialChangeTime
	}
	return revocationValid, time.Time{}
}

var revocationRecordCheckCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "jwt", Name: "state_record_checks_total",
	Help: "Tagged-credential state checks read from the Redis revocation record, by trusted caller and operation, credential shape and outcome: valid or refused by the record, a miss the SQL fallback answered, or unavailable.",
}, []string{"caller", "operation", "credential", "outcome"})

var revocationRecordWriteCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "session", Name: "revocation_record_writes_total",
	Help: "Redis revocation record writes by kind: client, session, credential and network revocations, and projections built from a SQL fallback; outcome success, failure, or stale for a projection refused by the freshness bound.",
}, []string{"kind", "outcome"})

func init() {
	prometheus.MustRegister(revocationRecordCheckCounter, revocationRecordWriteCounter)
}

func observeRevocationRecordCheck(ctx context.Context, byJwt *ByJwt, outcome string) {
	labels := stateQuerySourceLabels[stateQuerySourceFromContext(ctx)]
	credential := "account"
	if byJwt.ClientId != nil {
		credential = "client"
	}
	revocationRecordCheckCounter.WithLabelValues(labels[0], labels[1], credential, outcome).Inc()
}

func observeRevocationRecordWrite(kind string, err error) {
	outcome := "success"
	if err != nil {
		outcome = "failure"
	}
	revocationRecordWriteCounter.WithLabelValues(kind, outcome).Inc()
}

// The one read of a check; a test stands in for an unavailable store.
var readRevocationRecord = func(ctx context.Context, key string, fields []string) (values []any, err error) {
	err = server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		values, err = r.HMGet(ctx, key, fields...).Result()
		return err
	})
	return
}

// A test fails every revocation write with this error, to prove a revocation
// that cannot reach the record does not commit.
var revocationRecordWriteFailure atomic.Pointer[error]

// Testing_FailRevocationRecordWrites fails every revocation record write with
// err until the returned function runs.
func Testing_FailRevocationRecordWrites(err error) func() {
	previous := revocationRecordWriteFailure.Swap(&err)
	return func() { revocationRecordWriteFailure.Store(previous) }
}

func injectedRevocationRecordWriteFailure() error {
	if failure := revocationRecordWriteFailure.Load(); failure != nil {
		return *failure
	}
	return nil
}

// Answers a tagged credential's state check from its record, or through the
// SQL fallback when the record cannot answer. When Redis does not answer the
// read within its check budget (revocationCheckBudget: two seconds on the
// hosted path, else RevocationCheckBudget), the credential is accepted
// unchecked (decision 3, revocation_check.go): SQL is not asked instead, so an
// outage of Redis does not move every tagged check onto PgBouncer. A
// credential this process was answered a refusal for within
// RevocationRefusalMemoryTtl is refused again instead
// (revocation_refusal_memory.go). The record is never read inside a
// transaction (ValidateByJwtStateInTx asks SQL).
func validateByJwtStateRecord(ctx context.Context, byJwt *ByJwt, parentClientId *server.Id) error {
	if err := refuseRememberedByJwtState(ctx, byJwt, parentClientId); err != nil {
		return err
	}
	settings := DefaultRevocationRecordSettings()
	lineage, _ := revocationRecordLineage(byJwt)
	query := newRevocationRecordQuery(settings, byJwt, lineage, parentClientId)
	readCtx, cancelRead := context.WithTimeout(ctx, revocationCheckBudget(ctx))
	values, err := readRevocationRecord(readCtx, query.key, query.fields)
	cancelRead()
	key := newRevocationRefusalKey(byJwt, parentClientId)
	if err != nil {
		observeRevocationRecordCheck(ctx, byJwt, "record_unavailable")
		if err := rememberedRevocationRefusal(ctx, byJwt, parentClientId); err != nil {
			return err
		}
		return acceptUncheckedRevocation(ctx, byJwt, key)
	}
	// Redis answered: the credential's run of unanswered checks ends
	// (revocation_unchecked_cap.go)
	revocationUncheckedRuns.answered(key)
	verdict, credentialChangeTime := query.verdict(byJwt, values)
	switch verdict {
	case revocationValid:
		observeRevocationRecordCheck(ctx, byJwt, "record_valid")
		return nil
	case revocationSessionRevoked:
		observeRevocationRecordCheck(ctx, byJwt, "record_refused")
		rememberAnsweredRevocationRefusal(byJwt, parentClientId, ErrSessionRevoked)
		return ErrSessionRevoked
	case revocationNoActiveRow:
		// Not in the remembered refusals, which answer before any read: a
		// tombstone outlives a deactivation that failed to commit by minutes,
		// and a remembered refusal would hold it for the refusal ttl. The
		// record answers again for one read. The answered refusals serve it
		// only to a read Redis leaves unanswered, and no longer than the
		// tombstone's own lifetime.
		observeRevocationRecordCheck(ctx, byJwt, "record_refused")
		err := rejectNoActiveRow(byJwt)
		rememberAnsweredRevocationRefusal(byJwt, parentClientId, err)
		return err
	case revocationRotated, revocationNetworkDeleted:
		return confirmNetworkRevocation(ctx, settings, byJwt, lineage, parentClientId, verdict, credentialChangeTime)
	}
	observeRevocationRecordCheck(ctx, byJwt, "record_miss")
	return validateByJwtStateRecordFallback(ctx, settings, byJwt, lineage, parentClientId)
}

// A network-wide revocation, a credential cutoff (n:cred) or a deletion
// (n:del), is written to every shard before its change commits. A change that
// then fails to commit leaves a spurious one, which no projection lowers: an
// n:cred lasts as long as the network's records are used, signing out every
// earlier credential without a password change, and an n:del lasts 25 hours
// (S2 N4). The SQL state query, which the change commits to, confirms the
// refusal: a refusal SQL does not confirm was never committed, and is
// overruled. Such refusals are rare (resets and deletions), so confirming
// them costs little. When SQL cannot answer, the record's refusal stands, as
// before.
func confirmNetworkRevocation(ctx context.Context, settings *RevocationRecordSettings, byJwt *ByJwt, lineage server.Id, parentClientId *server.Id, verdict revocationVerdict, credentialChangeTime time.Time) error {
	err := func() (returnErr error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				failure, ok := recovered.(error)
				if !ok || !authDependencyUnavailable(failure) {
					panic(recovered)
				}
				returnErr = errors.Join(ErrAuthUnavailable, failure)
			}
		}()
		return validateByJwtStateRecordFallback(ctx, settings, byJwt, lineage, parentClientId)
	}()
	if err == nil {
		observeRevocationRecordCheck(ctx, byJwt, "record_overruled")
		return nil
	}
	observeRevocationRecordCheck(ctx, byJwt, "record_refused")
	if !authDependencyUnavailable(err) {
		return err
	}
	if verdict == revocationRotated {
		return rejectRotated(byJwt, credentialChangeTime)
	}
	return rejectNoActiveRow(byJwt)
}

// What a valid fallback read, for the projection.
type revocationRecordFacts struct {
	credentialChangeTime time.Time
	clientActive         bool
	deviceId             *server.Id
	sourceClientId       *server.Id
	rootMatches          bool
	// the client is of a team's tagged lineage, as the state query's exception
	// reads it (ownerOfRecordTaggedEligible)
	ownerOfRecordTagged bool
	// the root's own state was not read: the projection leaves r:<root>
	// alone (a mint's projection, projectMintedRevocationRecordInTx)
	rootUnread bool
}

// The SQL state query decides; the record learns from a valid answer. A
// session credential first passes its network revocation marker and the
// session operation journal, which outlives the marker through every
// affected credential's horizon, so lost Redis state cannot revive it.
//
// A marker Redis does not answer within the check budget is skipped
// (decision 3): the journal and the state query still decide, the acceptance
// is counted, and nothing is projected, since the projection would say the
// session is not revoked. The marker is read before the state query takes its
// connection, so the hosted path's longer budget holds none.
func validateByJwtStateRecordFallback(ctx context.Context, settings *RevocationRecordSettings, byJwt *ByJwt, lineage server.Id, parentClientId *server.Id) (returnErr error) {
	observed := server.NowUtc()
	markerUnchecked := false
	if byJwt.SessionId != nil {
		unchecked, err := checkSessionWithinBudget(ctx, byJwt, revocationCheckBudget(ctx))
		if err != nil {
			return err
		}
		markerUnchecked = unchecked
	}
	key, rememberable := newStateRefusalKey(byJwt, parentClientId)
	source := stateQuerySourceFromContext(ctx)
	noActiveRow := false
	var facts *revocationRecordFacts
	server.Db(ctx, func(conn server.PgConn) {
		if byJwt.SessionId != nil {
			if returnErr = sessionJournalFence(ctx, conn, byJwt.NetworkId, *byJwt.SessionId, &byJwt.CreateTime); returnErr != nil {
				return
			}
		}
		noActiveRow, returnErr = validateByJwtStateQuery(ctx, conn, byJwt, parentClientId)
		if returnErr != nil {
			if rememberable && noActiveRow && stateRefusalClassified(*byJwt.ClientId) {
				row, level, provide := classifyStateRefusal(ctx, conn, *byJwt.ClientId)
				labels := stateQuerySourceLabels[source]
				stateRefusalClassCounter.WithLabelValues(labels[0], labels[1], row, level, provide).Inc()
			}
			return
		}
		facts = readRevocationRecordFacts(ctx, conn, byJwt, lineage)
	})
	if rememberable && noActiveRow {
		stateRefusals.remember(key, time.Now())
		stateRefusalCounters[source][stateRefusalStored].Inc()
	}
	if returnErr != nil {
		// SQL answered: a refusal here is definitive, the session journal's
		// and the state query's, including a rotation or deletion that
		// confirmNetworkRevocation asked it to confirm
		rememberAnsweredRevocationRefusal(byJwt, parentClientId, returnErr)
		return
	}
	if markerUnchecked {
		noteUncheckedAcceptance(ctx, byJwt, revocationCheckPathFromContext(ctx))
		return nil
	}
	if facts == nil {
		return nil
	}
	// The answer is already valid; a projection that cannot be written only
	// leaves the next check to SQL.
	projectRevocationRecord(ctx, settings, byJwt, lineage, observed, facts)
	return nil
}

// Reads what the projection stores, after the state query found the
// credential valid. A client that is no longer active, or a root claim that
// is not the client's actual root, is not projected: deactivation tombstones
// only the actual root's shard. A client of a team's tagged lineage, whose
// credential the state query took by its exception, is projected with its
// mark (ownerOfRecordTaggedEligible).
func readRevocationRecordFacts(ctx context.Context, conn server.PgCanQuery, byJwt *ByJwt, lineage server.Id) *revocationRecordFacts {
	facts := queryRevocationRecordFacts(ctx, conn, byJwt)
	if facts == nil {
		return nil
	}
	if byJwt.ClientId != nil && facts.clientActive {
		root, err := ResolveClientRootInTx(ctx, conn, byJwt.NetworkId, *byJwt.ClientId)
		facts.rootMatches = err == nil && root == lineage
	}
	return facts
}

// The network's credential cutoff and the client's row, in one read: what a
// projection stores, apart from the client's root.
func queryRevocationRecordFacts(ctx context.Context, conn server.PgCanQuery, byJwt *ByJwt) *revocationRecordFacts {
	facts := &revocationRecordFacts{}
	var clientId *server.Id
	if byJwt.ClientId != nil {
		clientId = byJwt.ClientId
	}
	result, err := conn.Query(ctx, `
		SELECT
			network_user.credential_change_time,
			network_client.client_id IS NOT NULL,
			network_client.device_id,
			network_client.source_client_id,
			network_client.client_id IS NOT NULL AND $4::boolean AND `+ownerOfRecordTaggedRootSql("$2", "$5")+`
		FROM network_user
		INNER JOIN network ON
			network.admin_user_id = network_user.user_id AND
			network.network_id = $2
		LEFT JOIN network_client ON
			network_client.client_id = $3 AND
			network_client.network_id = network.network_id AND
			network_client.active
		WHERE network_user.user_id = $1
	`, byJwt.UserId, byJwt.NetworkId, clientId, ownerOfRecordTaggedEligible(byJwt), byJwt.RootClientId)
	found := false
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&facts.credentialChangeTime, &facts.clientActive, &facts.deviceId, &facts.sourceClientId, &facts.ownerOfRecordTagged))
			found = true
		}
	})
	if !found {
		return nil
	}
	return facts
}

// A mint projects the credential it signs into the credential's revocation
// record, so the first check of the credential, at connect, a proxy or the
// api, reads the record instead of missing it and asking SQL. On 2026-12-08
// every credential minted on a new session missed its first check: connect's
// misses went from about 250 to 1,440 a second, each a session journal read,
// the state query, this read and the root's (postmortem
// 2026-12-08-sessions-switch-on).
//
// The facts are what the mint's transaction has just checked or written: the
// network's credential cutoff and the client's row (one read, which sees a
// row this transaction inserted), the client's root, which the transaction
// resolved (AssociateSessionClientInTx), and the session, which the mint
// registered, and so found unrevoked. The root's own field is not projected:
// the transaction did not read the root's state. The projection runs after the
// transaction commits and has released its connection (server.AddTxPostCommit),
// so a rolled back mint projects nothing and no connection waits on Redis. It
// never overwrites a tombstone, and the script refuses a read older than the
// freshness bound, as for a fallback's projection: a revocation that commits
// after this read wrote its tombstone first. A projection that cannot be
// written leaves the first check to the fallback, as before.
func projectMintedRevocationRecordInTx(ctx context.Context, tx server.PgTx, credential *ByJwt) {
	if !RevocationRecordEnabled() {
		return
	}
	settings := DefaultRevocationRecordSettings()
	lineage, ok := revocationRecordLineage(credential)
	if !ok {
		return
	}
	if credential.ClientId != nil && !credential.mintRootResolved {
		return
	}
	observed := server.NowUtc()
	facts := queryRevocationRecordFacts(ctx, tx, credential)
	if facts == nil {
		return
	}
	facts.rootMatches = credential.ClientId != nil && lineage == *credential.RootClientId
	facts.rootUnread = true
	// the claims as signed: a later change of the credential is not this mint's
	projected := credential.clone()
	project := func() any {
		projectCtx, cancelProject := context.WithTimeout(context.WithoutCancel(ctx), settings.MintProjectionBudget)
		defer cancelProject()
		projectRevocationRecord(projectCtx, settings, projected, lineage, observed, facts)
		return nil
	}
	if !server.AddTxPostCommit(tx, "session.mint_projection", project) {
		// a transaction the server does not own runs no posts
		project()
	}
}

// ARGV: the read's time and the freshness bound in ms; n:user's value; n:cred's
// value in microseconds, which only rises; the positive ttl and the key ttl in
// ms; then field and value pairs, each written with the positive ttl unless it
// holds a tombstone.
const revocationRecordProjectLua = `
local t=redis.call('TIME')
local now=tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000)
if now-tonumber(ARGV[1])>tonumber(ARGV[2]) then return 'stale' end
if redis.call('HEXISTS',KEYS[1],'n:del')==1 then return 'deleted' end
if redis.call('HEXISTS',KEYS[1],'n:user')==0 then redis.call('HSET',KEYS[1],'n:user',ARGV[3]) end
local credential=tonumber(redis.call('HGET',KEYS[1],'n:cred')) or -1
if tonumber(ARGV[4])>credential then redis.call('HSET',KEYS[1],'n:cred',ARGV[4]) end
for i=7,#ARGV,2 do
 if redis.call('HGET',KEYS[1],ARGV[i])~='x' then
  redis.call('HSET',KEYS[1],ARGV[i],ARGV[i+1])
  redis.call('HPEXPIRE',KEYS[1],tonumber(ARGV[5]),'FIELDS',1,ARGV[i])
 end
end
local ttl=redis.call('PTTL',KEYS[1])
if ttl<tonumber(ARGV[6]) then redis.call('PEXPIRE',KEYS[1],tonumber(ARGV[6])) end
return 'ok'
`

func revocationIdOrAbsent(id *server.Id) string {
	if id == nil {
		return revocationAbsent
	}
	return id.String()
}

// Projects a valid fallback answer into the credential's record.
func projectRevocationRecord(ctx context.Context, settings *RevocationRecordSettings, byJwt *ByJwt, lineage server.Id, observed time.Time, facts *revocationRecordFacts) {
	positiveTtl := settings.PositiveTtl
	if 0 < settings.PositiveTtlJitter {
		positiveTtl -= time.Duration(rand.Int64N(int64(settings.PositiveTtlJitter)))
	}
	args := []any{
		observed.UnixMilli(),
		settings.Freshness.Milliseconds(),
		byJwt.UserId.String(),
		facts.credentialChangeTime.UnixMicro(),
		positiveTtl.Milliseconds(),
		settings.KeyTtl.Milliseconds(),
	}
	if byJwt.ClientId != nil && facts.clientActive && facts.rootMatches {
		clientValue := fmt.Sprintf("%s %s %s", revocationActive, revocationIdOrAbsent(facts.deviceId), revocationIdOrAbsent(facts.sourceClientId))
		if facts.ownerOfRecordTagged {
			clientValue += " " + revocationOwnerOfRecordTagged
		}
		args = append(args, revocationClientField(*byJwt.ClientId), clientValue)
		if byJwt.SessionId == nil && lineage != *byJwt.ClientId && !facts.rootUnread {
			// the state query found this root active in the network
			args = append(args, revocationRootField(lineage), revocationActive)
		}
	}
	if byJwt.SessionId != nil {
		args = append(args, revocationSessionField(*byJwt.SessionId), revocationActive)
	}
	var outcome string
	err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		var err error
		outcome, err = r.Eval(ctx, revocationRecordProjectLua, []string{revocationRecordKey(settings, byJwt.NetworkId, lineage)}, args...).Text()
		return err
	})
	if err == nil && outcome == "stale" {
		revocationRecordWriteCounter.WithLabelValues("projection", "stale").Inc()
		return
	}
	observeRevocationRecordWrite("projection", err)
}

const revocationRecordTombstoneLua = `
for i=3,#ARGV do redis.call('HSET',KEYS[1],ARGV[i],'x') end
if #ARGV>=3 then redis.call('HPEXPIRE',KEYS[1],tonumber(ARGV[1]),'FIELDS',#ARGV-2,unpack(ARGV,3)) end
local ttl=redis.call('PTTL',KEYS[1])
if ttl<tonumber(ARGV[2]) then redis.call('PEXPIRE',KEYS[1],tonumber(ARGV[2])) end
return #ARGV-2
`

// ARGV: the write's kind, del, user or cred; for cred the cutoff in
// microseconds, which only rises, and for user the network's new admin user
// id, which replaces n:user; the key ttl in ms.
const revocationRecordNetworkLua = `
if ARGV[1]=='del' then
 redis.call('HSET',KEYS[1],'n:del','1')
elseif ARGV[1]=='user' then
 redis.call('HSET',KEYS[1],'n:user',ARGV[2])
else
 local credential=tonumber(redis.call('HGET',KEYS[1],'n:cred')) or -1
 if tonumber(ARGV[2])>credential then redis.call('HSET',KEYS[1],'n:cred',ARGV[2]) end
end
local ttl=redis.call('PTTL',KEYS[1])
if ttl<tonumber(ARGV[3]) then redis.call('PEXPIRE',KEYS[1],tonumber(ARGV[3])) end
return 1
`

// A record call the store did not answer, under the store's name: the route
// whose change it stops is answered 503 with a retry hint (router.ServeHTTP).
// The caller's own stop stays as it is.
func revocationRecordStoreError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	return errors.Join(ErrSessionStoreUnavailable, err)
}

// Runs script on each key's fields in calls of at most the settings'
// FieldBatchCount fields, prefixed by args, in one pipeline, every call before
// any result is trusted. One failure fails the whole write.
func writeRevocationFieldBatches(ctx context.Context, settings *RevocationRecordSettings, script string, args []any, keyFields map[string][]string) error {
	if len(keyFields) == 0 {
		return nil
	}
	if err := injectedRevocationRecordWriteFailure(); err != nil {
		return err
	}
	batchCount := max(settings.FieldBatchCount, 1)
	return server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		commands, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for key, fields := range keyFields {
				for start := 0; start < len(fields); start += batchCount {
					end := min(len(fields), start+batchCount)
					callArgs := append([]any{}, args...)
					for _, field := range fields[start:end] {
						callArgs = append(callArgs, field)
					}
					pipe.Eval(ctx, script, []string{key}, callArgs...)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, command := range commands {
			if err := command.Err(); err != nil {
				return err
			}
		}
		return nil
	})
}

// Writes tombstones for the given fields of each key, every call before any
// result is trusted. One failure fails the whole write.
func writeRevocationTombstones(ctx context.Context, settings *RevocationRecordSettings, keyFields map[string][]string) (returnErr error) {
	defer func() { returnErr = revocationRecordStoreError(ctx, returnErr) }()
	args := []any{settings.TombstoneTtl.Milliseconds(), settings.KeyTtl.Milliseconds()}
	return writeRevocationFieldBatches(ctx, settings, revocationRecordTombstoneLua, args, keyFields)
}

// Writes kind to every shard of each network: del marks the network deleted,
// cred raises its credential cutoff to value.
func writeRevocationNetworkFields(ctx context.Context, settings *RevocationRecordSettings, networkIds []server.Id, kind string, value string) error {
	if len(networkIds) == 0 {
		return nil
	}
	if err := injectedRevocationRecordWriteFailure(); err != nil {
		return err
	}
	return server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		commands, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, networkId := range networkIds {
				for _, key := range revocationRecordNetworkKeys(settings, networkId) {
					pipe.Eval(ctx, revocationRecordNetworkLua, []string{key}, kind, value, settings.KeyTtl.Milliseconds())
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, command := range commands {
			if err := command.Err(); err != nil {
				return err
			}
		}
		return nil
	})
}

// The actual root of each client, by one bounded recursive read. A client
// whose chain does not reach a top-level row has no root, and so no credential
// whose record could project it.
func resolveClientRootsInTx(ctx context.Context, conn server.PgCanQuery, clientIds []server.Id) (map[server.Id]server.Id, error) {
	roots := map[server.Id]server.Id{}
	if len(clientIds) == 0 {
		return roots, nil
	}
	rows, err := conn.Query(ctx, `
		WITH RECURSIVE chain AS (
			SELECT client_id AS origin_id, client_id, source_client_id, 1 AS depth
			FROM network_client
			WHERE client_id = ANY($1)
			UNION ALL
			SELECT chain.origin_id, parent.client_id, parent.source_client_id, chain.depth + 1
			FROM chain
			INNER JOIN network_client parent ON parent.client_id = chain.source_client_id
			WHERE chain.depth < $2
		)
		SELECT origin_id, client_id FROM chain WHERE source_client_id IS NULL
	`, clientIds, ClientAncestryDepthLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var originId, rootId server.Id
		if err := rows.Scan(&originId, &rootId); err != nil {
			return nil, err
		}
		roots[originId] = rootId
	}
	return roots, rows.Err()
}

func addClientTombstones(settings *RevocationRecordSettings, keyFields map[string][]string, networkId server.Id, clientId server.Id, rootId server.Id) {
	key := revocationRecordKey(settings, networkId, rootId)
	keyFields[key] = append(keyFields[key], revocationClientField(clientId))
	if clientId == rootId {
		keyFields[key] = append(keyFields[key], revocationRootField(rootId))
	}
}

// A client whose ancestor chain no longer reaches a top-level row, because an
// ancestor's row was deleted first (the stale-child reap deletes a parent in
// an earlier batch than its child), resolves no root. A projection made while
// the chain was whole sits in the shard of the root it had, which is no
// longer known, and kept accepting the client for up to an hour (S2 N5). Its
// tombstone goes into every shard of its network.
func addUnrootedClientTombstones(settings *RevocationRecordSettings, keyFields map[string][]string, networkId server.Id, clientId server.Id) {
	for _, key := range revocationRecordNetworkKeys(settings, networkId) {
		keyFields[key] = append(keyFields[key], revocationClientField(clientId))
	}
}

// Tombstones clients the caller is deactivating in tx, before it commits. The
// caller holds the clients' row locks. A failure must fail the transaction: a
// committed deactivation without its tombstone could leave a projection
// accepting the client.
func RevokeClientRecordsInTx(ctx context.Context, tx server.PgCanQuery, networkId server.Id, clientIds []server.Id) error {
	clientNetworkIds := make(map[server.Id]server.Id, len(clientIds))
	for _, clientId := range clientIds {
		clientNetworkIds[clientId] = networkId
	}
	return RevokeNetworkClientRecordsInTx(ctx, tx, clientNetworkIds)
}

// RevokeClientRecordsInTx for clients of many networks, by client id: one root
// read and one pipelined write for the whole batch.
func RevokeNetworkClientRecordsInTx(ctx context.Context, tx server.PgCanQuery, clientNetworkIds map[server.Id]server.Id) (returnErr error) {
	if len(clientNetworkIds) == 0 {
		return nil
	}
	defer func() { observeRevocationRecordWrite("client", returnErr) }()
	settings := DefaultRevocationRecordSettings()
	clientIds := make([]server.Id, 0, len(clientNetworkIds))
	for clientId := range clientNetworkIds {
		clientIds = append(clientIds, clientId)
	}
	roots, err := resolveClientRootsInTx(ctx, tx, clientIds)
	if err != nil {
		return err
	}
	keyFields := map[string][]string{}
	for clientId, networkId := range clientNetworkIds {
		if rootId, ok := roots[clientId]; ok {
			addClientTombstones(settings, keyFields, networkId, clientId, rootId)
		} else {
			addUnrootedClientTombstones(settings, keyFields, networkId, clientId)
		}
	}
	return writeRevocationTombstones(ctx, settings, keyFields)
}

// A client row the caller deleted in tx, with the parent it had.
type RetiredClient struct {
	ClientId       server.Id
	NetworkId      server.Id
	SourceClientId *server.Id
}

// Tombstones clients the caller deleted in tx, before it commits. Their rows
// are gone from tx's view, so each root is found from the first ancestor not
// deleted in the same batch, or is the client itself.
func RevokeRetiredClientRecordsInTx(ctx context.Context, tx server.PgCanQuery, retired []RetiredClient) (returnErr error) {
	if len(retired) == 0 {
		return nil
	}
	defer func() { observeRevocationRecordWrite("client", returnErr) }()
	settings := DefaultRevocationRecordSettings()
	sources := map[server.Id]*server.Id{}
	for _, client := range retired {
		sources[client.ClientId] = client.SourceClientId
	}
	// the nearest ancestor that still has a row, or nil for a deleted top level
	surviving := map[server.Id]*server.Id{}
	lookups := []server.Id{}
	for _, client := range retired {
		current := client.ClientId
		var survivor *server.Id
		for depth := 0; depth < ClientAncestryDepthLimit; depth++ {
			source, deleted := sources[current]
			if !deleted {
				id := current
				survivor = &id
				break
			}
			if source == nil {
				break
			}
			current = *source
		}
		surviving[client.ClientId] = survivor
		if survivor != nil {
			lookups = append(lookups, *survivor)
		}
	}
	roots, err := resolveClientRootsInTx(ctx, tx, lookups)
	if err != nil {
		return err
	}
	keyFields := map[string][]string{}
	for _, client := range retired {
		survivor := surviving[client.ClientId]
		if survivor == nil {
			// a deleted top-level row and its deleted descendants
			rootId := client.ClientId
			for depth := 0; depth < ClientAncestryDepthLimit; depth++ {
				source := sources[rootId]
				if source == nil {
					break
				}
				rootId = *source
			}
			addClientTombstones(settings, keyFields, client.NetworkId, client.ClientId, rootId)
			continue
		}
		if rootId, ok := roots[*survivor]; ok {
			addClientTombstones(settings, keyFields, client.NetworkId, client.ClientId, rootId)
		} else {
			addUnrootedClientTombstones(settings, keyFields, client.NetworkId, client.ClientId)
		}
	}
	return writeRevocationTombstones(ctx, settings, keyFields)
}

// Tombstones revoked sessions in every shard of the network, before the
// revocation is reported. A session's credentials can name any root, and a
// network credential's record is keyed by the session itself.
func RevokeSessionRecords(ctx context.Context, networkId server.Id, sessionIds []server.Id) (returnErr error) {
	if len(sessionIds) == 0 {
		return nil
	}
	defer func() { observeRevocationRecordWrite("session", returnErr) }()
	settings := DefaultRevocationRecordSettings()
	fields := make([]string, 0, len(sessionIds))
	for _, sessionId := range sessionIds {
		fields = append(fields, revocationSessionField(sessionId))
	}
	keyFields := map[string][]string{}
	for _, key := range revocationRecordNetworkKeys(settings, networkId) {
		keyFields[key] = fields
	}
	return writeRevocationTombstones(ctx, settings, keyFields)
}

// The session tombstones a revocation operation's targets need before it is
// enforced (F4, approved 2026-11-18).
//
// A single revoke and a revoke of the other sessions tombstone every target
// in every shard: a session's client credentials read s:<session> in their
// own root's shard, where their fallback projected it positive, and an
// explicit re-auth leaves a client's earlier tokens carrying the session after
// the client is bound to another, so no smaller set of shards is known to
// cover them.
//
// A password reset (or sign-out-all) and a network deletion write none. The
// transaction that journaled them already wrote, to every shard of the
// network, the credential cutoff (n:cred) or the deletion mark (n:del), and
// those refuse every target: each credential of a session carries the lineage
// time its session was created with, and a reset retires only sessions
// created before its cutoff. One field per shard does what a field per
// target per shard did.
func revokeOperationSessionRecords(ctx context.Context, networkId server.Id, action string, sessionIds []server.Id) error {
	if action == "reset" || action == "delete" {
		return nil
	}
	return RevokeSessionRecords(ctx, networkId, sessionIds)
}

// Raises the credential cutoff of every network the user administers, in tx,
// before the credential change commits. Credentials created before the cutoff
// are refused by every record of those networks.
func RotateCredentialRecordsInTx(ctx context.Context, tx server.PgCanQuery, userId server.Id, cutoff time.Time) (returnErr error) {
	defer func() { observeRevocationRecordWrite("credential", returnErr) }()
	rows, err := tx.Query(ctx, `SELECT network_id FROM network WHERE admin_user_id = $1`, userId)
	if err != nil {
		return err
	}
	networkIds := []server.Id{}
	for rows.Next() {
		var networkId server.Id
		if err := rows.Scan(&networkId); err != nil {
			rows.Close()
			return err
		}
		networkIds = append(networkIds, networkId)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return revocationRecordStoreError(ctx, writeRevocationNetworkFields(ctx, DefaultRevocationRecordSettings(), networkIds, revocationNetworkWriteCredential, strconv.FormatInt(cutoff.UnixMicro(), 10)))
}

// Names userId the network's admin user in every record of the network,
// before the change that moves admin_user_id commits: a personal network's
// conversion into a team in place, whose owner of record takes it (§7.5;
// owner decision 854). A projection writes n:user only where a record holds
// none, so without this every record kept naming the earlier owner and took
// that owner's credentials as the network's, where SQL now takes them as the
// first Owner's membership. A credential of the earlier owner then reads a
// miss, which SQL answers (the file header). A change that fails to commit
// leaves records naming a user SQL does not, whose every check then misses
// to SQL: slower, never wrong.
func MoveNetworkRecordsUser(ctx context.Context, networkId server.Id, userId server.Id) (returnErr error) {
	defer func() { observeRevocationRecordWrite("network", returnErr) }()
	return revocationRecordStoreError(ctx, writeRevocationNetworkFields(ctx, DefaultRevocationRecordSettings(), []server.Id{networkId}, revocationNetworkWriteUser, userId.String()))
}

// Asks the master of every record of the network for an answer, the ones
// RetireNetworkRecords writes to: for a change that acts outside the database
// before its transaction. A later write can still fail.
func CheckNetworkRecordStore(ctx context.Context, networkId server.Id) error {
	return revocationRecordStoreError(ctx, server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, key := range revocationRecordNetworkKeys(DefaultRevocationRecordSettings(), networkId) {
				pipe.Exists(ctx, key)
			}
			return nil
		})
		return err
	}))
}

// Marks every record of a network deleted, before the deletion commits.
func RetireNetworkRecords(ctx context.Context, networkId server.Id) (returnErr error) {
	defer func() { observeRevocationRecordWrite("network", returnErr) }()
	return revocationRecordStoreError(ctx, writeRevocationNetworkFields(ctx, DefaultRevocationRecordSettings(), []server.Id{networkId}, revocationNetworkWriteDeleted, "1"))
}

// Testing_RevocationRecordField reads one field of a record key, for tests
// outside the package that check what a revocation wrote.
func Testing_RevocationRecordField(ctx context.Context, key string, field string) (value string, ok bool, returnErr error) {
	returnErr = server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		var err error
		value, err = r.HGet(ctx, key, field).Result()
		if errors.Is(err, server.RedisNil) {
			return nil
		}
		ok = err == nil
		return err
	})
	return
}

// Testing_RevocationRecordKey is the record key of a lineage: a client
// credential's root, or a network credential's session.
func Testing_RevocationRecordKey(networkId server.Id, lineageId server.Id) string {
	return revocationRecordKey(DefaultRevocationRecordSettings(), networkId, lineageId)
}

// Testing_RevocationRecordShardKeys is every record key of a network.
func Testing_RevocationRecordShardKeys(networkId server.Id) []string {
	return revocationRecordNetworkKeys(DefaultRevocationRecordSettings(), networkId)
}

func Testing_RevocationClientField(clientId server.Id) string { return revocationClientField(clientId) }
func Testing_RevocationRootField(rootId server.Id) string     { return revocationRootField(rootId) }
func Testing_RevocationSessionField(sessionId server.Id) string {
	return revocationSessionField(sessionId)
}

const (
	Testing_RevocationCredentialField = revocationFieldCredential
	Testing_RevocationDeletedField    = revocationFieldDeleted
	Testing_RevocationTombstone       = revocationTombstone
)
