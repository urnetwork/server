package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server"
)

// This deliberately exchanges serializable reservation admission for bounded
// Redis coordination. Durable contract usage/debits retain their existing
// authority. Redis loss and a stale concurrent debit may over-admit; an
// old unmarked reservation may under-admit until its 24-hour lease expires.
// New request markers support bounded SQL-fenced recovery before lease expiry.
// Neither case puts creators behind a shared PostgreSQL financial row lock.
//
// A request reserves before its contract transaction begins, so the
// transaction holds no pooler server across a Redis round trip. Its tokens
// carry a pending marker, which recovery never reads, until the transaction
// that publishes them has joined; the request then hands them to the SQL-fenced
// recovery marker, acknowledges them, or releases them itself. A transaction
// publishes only within redisPendingPublicationTimeout of the attempt's first
// reservation request, and recovery takes over the pending marker of a request
// that died only after redisPendingRecoveryAge, measured by Redis. A live
// request's tokens therefore never reach recovery before its publication window
// closes. The window spans pooler waits for later grant pages and BEGIN; the
// margin between the two bounds absorbs a step of the Redis clock, or a
// failover to a replica whose clock leads, against the request's clock.
const redisContractReservationLease = 24 * time.Hour
const redisContractAdmissionTimeout = time.Second
const redisPendingPublicationTimeout = 60 * time.Second
const redisPendingRecoveryAge = 10 * time.Minute

var errRedisReservationInsufficient = errors.New("Insufficient balance")
var errRedisReservationNotPending = errors.New("Redis reservation request already owns a reservation that is not pending; reconcile its original contract")
var ErrRedisPendingReservationExpired = errors.New("Redis reservation outlived its pending publication window")
var ErrRedisPendingReservationReleased = errors.New("Redis reservation was released by its own request before publication")
var errRedisPendingReservationMissing = errors.New("Redis reservation must precede its contract transaction")

var redisContractReservationResults = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_redis_contract_reservation_total",
	Help: "Redis reservation operations by finite outcome; includes token replays and is not committed contract throughput.",
}, []string{"operation", "result"})

var redisGrantSelectionLimitsMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_redis_contract_selection_limit",
	Help: "Declared per-request grant selection limit; immutable process config, not remaining financial balance.",
}, []string{"resource"})

var redisGrantSelectionFraction = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "urnetwork_redis_contract_selection_fraction",
	Help:    "Fraction of the request-owned grant selection capacity consumed, including held requests.",
	Buckets: []float64{0.1, 0.25, 0.5, 0.75, 0.8, 0.9, 1},
}, []string{"resource"})

var redisPendingPublicationRefusals = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_redis_contract_publication_refusals_total",
	Help: "Creation transactions that refused to publish their pending Redis reservation, by reason: window_expired when the request fence came after the publication window, released when the request's own release came first.",
}, []string{"reason"})

func init() {
	for _, reason := range []string{"window_expired", "released"} {
		redisPendingPublicationRefusals.WithLabelValues(reason)
	}
	prometheus.MustRegister(redisContractReservationResults, redisGrantSelectionLimitsMetric, redisGrantSelectionFraction, redisPendingPublicationRefusals)
}

type redisAdmissionContextKey struct{}

// The immutable request id follows transaction retries. State snapshots are
// safe if an internal caller retries that same context concurrently. PG fences
// publication, and cleanup runs after its own transaction owner has joined.
type redisContractAdmission struct {
	contractId           server.Id
	stateLock            sync.Mutex
	attemptedBalanceIds  []server.Id
	attemptedBalanceKVs  map[server.Id]bool
	compensationAttempts map[server.Id]uint64
	publicationStarted   bool
	// the insufficient-balance rerun after this request's recovery page made
	// progress
	rerunAfterRecovery bool
	// the payer a proof refused this request for, reserving nothing
	// (subscription_redis_exhaustion.go); nil when no proof refused it
	provenExhaustedPayerId *server.Id

	// Serializes an attempt starting a pending reservation with this
	// request's own releases and enrollments of its pending tokens, which
	// advance the epoch first. Concurrent attempts of one request share its
	// tokens: an attempt that started before an epoch advance never publishes,
	// and one that starts after it finds the tokens already gone.
	pendingLock    sync.Mutex
	pendingWriters int
	pendingEpoch   atomic.Uint64
}

func (self *redisContractAdmission) noteBalance(balanceId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.compensationAttempts == nil {
		self.compensationAttempts = make(map[server.Id]uint64, len(self.attemptedBalanceIds))
		// Preexisting discovery state has unknown reservation ownership.
		for _, id := range self.attemptedBalanceIds {
			self.compensationAttempts[id] = 1
		}
	}
	// Register before Redis: a panic, timeout, or lost reply may have allocated
	// a token. Only this attempt's conclusive zero reply can discharge it.
	self.compensationAttempts[balanceId]++
	if self.attemptedBalanceKVs == nil {
		self.attemptedBalanceKVs = make(map[server.Id]bool, len(self.attemptedBalanceIds))
		for _, id := range self.attemptedBalanceIds {
			self.attemptedBalanceKVs[id] = true
		}
	}
	if !self.attemptedBalanceKVs[balanceId] {
		self.attemptedBalanceKVs[balanceId] = true
		self.attemptedBalanceIds = append(self.attemptedBalanceIds, balanceId)
	}
}

func (self *redisContractAdmission) noteZeroReservation(balanceId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.compensationAttempts[balanceId] > 0 {
		self.compensationAttempts[balanceId]--
	}
	// Keep discovery state: a full grant can contain another abandoned token
	// that retained recovery must discover before retrying insufficient credit.
}

func (self *redisContractAdmission) notePublication() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.publicationStarted = true
}

func (self *redisContractAdmission) noteRecoveryRerun() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rerunAfterRecovery = true
}

// Whether this attempt is the rerun after the request's recovery page released
// bytes, which its census can find without first proving exhaustion.
func (self *redisContractAdmission) recoveryRerun() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.rerunAfterRecovery
}

func (self *redisContractAdmission) noteProvenExhaustion(payerNetworkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.provenExhaustedPayerId = &payerNetworkId
}

// The payer a proof refused this request for, if one did.
func (self *redisContractAdmission) provenExhaustion() (server.Id, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.provenExhaustedPayerId == nil {
		return server.Id{}, false
	}
	return *self.provenExhaustedPayerId, true
}

func redisAdmissionFromContext(ctx context.Context) *redisContractAdmission {
	admission, _ := ctx.Value(redisAdmissionContextKey{}).(*redisContractAdmission)
	return admission
}

func withRedisContractAdmission(ctx context.Context) context.Context {
	if redisAdmissionFromContext(ctx) != nil {
		return ctx
	}
	// A database serialization retry keeps the same Redis request identity.
	// Admission is unconditional after the compatibility rollout. No shared
	// policy read or process-local financial permit precedes this path.
	return context.WithValue(ctx, redisAdmissionContextKey{}, &redisContractAdmission{contractId: server.NewId()})
}

// The sixth key holds pending markers. Releases that predate it accept five
// keys and never read or remove a pending marker; recovery removes a stale one.
func redisContractReservationKeys(balanceId server.Id) []string {
	base := fmt.Sprintf("{escrow_%s}", balanceId)
	return []string{base + "approx_reserved", base + "approx_contracts", base + "approx_expiry", netEscrowKey(balanceId), base + "approx_recovery_v2", base + "approx_pending_v3"}
}

// An edge lease's and a flush's keys (DESIGN-DETAILS 13.2.2): the six, then the balance's floor, the
// lowest credit any caller showed within its ttl, which the script reads and lowers only for a caller
// that names it (quota_lease_reservation.go). api's contract admission keeps six keys and its own fresh
// reading of the balance.
func redisLeaseReservationKeys(balanceId server.Id) []string {
	return append(redisContractReservationKeys(balanceId), fmt.Sprintf("{escrow_%s}approx_floor", balanceId))
}

// All keys occupy one Redis cluster slot. Monetary arithmetic uses decimal
// strings and Redis's signed integer operations, never Lua's floating point.
// Each operation expires at most 32 abandoned reservations; no history scan or
// database census occurs in admission. Successful release removes its token,
// so replay cannot release another contract after eviction/reconciliation.
//
// reserve-pending and reserve-pending-full mark a new token pending, and a
// retry of the same request may take over only a token that is still pending,
// restarting its pending age. release-pending releases a token only while it
// is pending. Every release and acknowledgement also removes a pending marker;
// the recovery page moves pending markers to the recovery marker.
//
// reserve-pending-share is reserve-pending for a relayed sidecar contract
// (DESIGN.md 20.6, relayed_contract_model.go): it reserves at most
// max(ARGV[6], (this balance's availability + ARGV[7]) / 8), ARGV[4] at most,
// where ARGV[6] is the smallest contract and ARGV[7] the rest of the network's
// availability, and answers {amount, share}, so grants shrink as the
// network's balance nears zero.
//
// Edge leases (DESIGN-DETAILS 13.2.2; quota_lease_reservation.go) pass a
// seventh key, the balance's floor {escrow_<balance_id>}approx_floor: the
// lowest credit any caller showed within its ttl. Callers that pass six keys
// behave as before, bit for bit. With seven keys a reserving operation grants
// against the lower of ARGV[3] and the floor, and lowers the floor to ARGV[3]
// when that is lower or the floor is absent, with the ttl ARGV[6] (ARGV[8] for
// reserve-pending-share): a floor is lowered, never raised, and its ttl is set
// only when it is. Three operations serve leases and the flushes:
//
//	extend          ARGV[2] a token, ARGV[5] its lease: sets the token's expiry
//	                afresh and answers its amount, 0 when it is gone
//	carve           ARGV[2] the destination svc/<usage_id>, ARGV[4] the sum,
//	                ARGV[5] the destination's lease, ARGV[6] the sources'
//	                lease, then triples (source token, amount, expect): {1, the
//	                destination's amount} when the destination exists, else,
//	                when every source holds exactly its expect, each shrinks by
//	                its amount and the destination is written with the sum,
//	                {1, sum}; else {0, 0}, moving nothing. The total is unchanged.
//	release-debited release, and with seven keys the floor rule on ARGV[3],
//	                the balance the debit left, with the ttl ARGV[6]
//
// Every lease operation lies below the local rawTotal= line, where
// redisGrantProbeScript cuts its shared prelude, and compares amounts as the
// script's decimal strings, never through tonumber.
const redisContractReservationScript = `
local function valid(s)
 return s and string.match(s, '^%d+$') and (s == '0' or string.sub(s,1,1) ~= '0') and
  (#s < 19 or (#s == 19 and s <= '9223372036854775807'))
end
local function less(a,b) return #a < #b or (#a == #b and a < b) end
local function sub(a,b)
 if less(a,b) then return '0' end
 local out = {}; local carry=0
 for i=0,#a-1 do
  local x=tonumber(string.sub(a,#a-i,#a-i))-carry
  local j=#b-i; local y=0; if j>0 then y=tonumber(string.sub(b,j,j)) end
  if x<y then x=x+10; carry=1 else carry=0 end
  table.insert(out,1,tostring(x-y))
 end
 local s=string.gsub(table.concat(out),'^0+',''); if s=='' then return '0' end; return s
end
local function add(a,b)
 local out = {}; local carry=0
 for i=0,math.max(#a,#b)-1 do
  local j=#a-i; local x=0; if j>0 then x=tonumber(string.sub(a,j,j)) end
  local k=#b-i; local y=0; if k>0 then y=tonumber(string.sub(b,k,k)) end
  local d=x+y+carry
  if d>9 then d=d-10; carry=1 else carry=0 end
  table.insert(out,1,tostring(d))
 end
 if carry==1 then table.insert(out,1,'1') end
 local s=string.gsub(table.concat(out),'^0+',''); if s=='' then return '0' end; return s
end
local function div8(a)
 local out = {}; local rest=0
 for i=1,#a do
  local x=rest*10+tonumber(string.sub(a,i,i))
  table.insert(out,tostring(math.floor(x/8))); rest=x%8
 end
 local s=string.gsub(table.concat(out),'^0+',''); if s=='' then return '0' end; return s
end
local rawTotal=redis.call('GET',KEYS[1])
local total=rawTotal or '0'
local legacy=redis.call('GET',KEYS[4]) or '0'
for _,entry in ipairs({{2,'hash'},{3,'zset'},{5,'zset'},{6,'zset'}}) do
 local kind=redis.call('TYPE',KEYS[entry[1]]).ok
 if kind~='none' and kind~=entry[2] then return redis.error_reply('invalid reservation key type') end
end
if not valid(total) or not valid(legacy) or not valid(ARGV[3]) or not valid(ARGV[4]) then
 return redis.error_reply('invalid reservation counter')
end
-- the floor a seven-key caller keeps: read here, lowered by the operations below
local floored=#KEYS>=7
local floor=false
if floored then
 local kind=redis.call('TYPE',KEYS[7]).ok
 if kind~='none' and kind~='string' then return redis.error_reply('invalid reservation key type') end
 floor=redis.call('GET',KEYS[7])
 if floor and not valid(floor) then return redis.error_reply('invalid reservation floor') end
end
local function lowerFloor(credit,ttlArgument)
 local ttl=tonumber(ttlArgument)
 if not ttl or ttl<1 or ttl>86400000 then return false end
 if not floor or less(credit,floor) then
  floor=credit; redis.call('SET',KEYS[7],floor,'PX',ttl)
 end
 return true
end
local carved=false
local sharing=ARGV[1]=='reserve-pending-share'
if sharing and (not valid(ARGV[6]) or not valid(ARGV[7])) then
 return redis.error_reply('invalid reservation counter')
end
local share='0'
local lease=tonumber(ARGV[5])
if not lease or lease<1 or lease>86400000 then return redis.error_reply('invalid reservation lease') end
-- Partial key eviction starts a new approximate generation too. Old releases
-- then find no token and cannot subtract a newly admitted neighbor's bytes.
if not rawTotal or (total~='0' and (redis.call('EXISTS',KEYS[2])==0 or redis.call('EXISTS',KEYS[3])==0)) then
 redis.call('DEL',KEYS[2],KEYS[3],KEYS[5],KEYS[6]);total='0'
end
local now=redis.call('TIME'); local milliseconds=tonumber(now[1])*1000+math.floor(tonumber(now[2])/1000)
local expired=redis.call('ZRANGEBYSCORE',KEYS[3],'-inf',milliseconds,'LIMIT',0,32)
for _,token in ipairs(expired) do
 local amount=redis.call('HGET',KEYS[2],token)
 if amount then
  if not valid(amount) then return redis.error_reply('invalid reservation token') end
  total=sub(total,amount); redis.call('HDEL',KEYS[2],token)
 end
 redis.call('ZREM',KEYS[3],token); redis.call('ZREM',KEYS[5],token); redis.call('ZREM',KEYS[6],token)
end
local existing=redis.call('HGET',KEYS[2],ARGV[2])
if existing and not valid(existing) then return redis.error_reply('invalid reservation token') end
local pending=redis.call('ZSCORE',KEYS[6],ARGV[2])
local amount='0'
if ARGV[1]=='release-owned' and existing and not pending and not redis.call('ZSCORE',KEYS[5],ARGV[2]) then
 return redis.error_reply('missing owned reservation marker')
end
if (ARGV[1]=='release-pending' or ARGV[1]=='reserve-pending' or ARGV[1]=='reserve-pending-full' or sharing) and existing and not pending then
 return redis.error_reply('reservation is not pending')
end
if (ARGV[1]=='release-owned' or ARGV[1]=='published') and existing and ARGV[4]~='0' and existing~=ARGV[4] then
 return redis.error_reply('reservation recovery amount changed')
end
if ARGV[1]=='release' or ARGV[1]=='release-owned' or ARGV[1]=='release-pending' or ARGV[1]=='release-debited' then
 if ARGV[1]=='release-debited' and floored and not lowerFloor(ARGV[3],ARGV[6]) then
  return redis.error_reply('invalid reservation floor')
 end
 if existing then
  if ARGV[1]=='release-owned' or ARGV[1]=='release-pending' then amount=existing end
  total=sub(total,existing); redis.call('HDEL',KEYS[2],ARGV[2]); redis.call('ZREM',KEYS[3],ARGV[2])
 end
 redis.call('ZREM',KEYS[5],ARGV[2]); redis.call('ZREM',KEYS[6],ARGV[2])
elseif ARGV[1]=='extend' then
 if existing then
  redis.call('ZADD',KEYS[3],milliseconds+lease,ARGV[2]); amount=existing
 end
elseif ARGV[1]=='carve' then
 local sourceLease=tonumber(ARGV[6])
 if not sourceLease or sourceLease<1 or sourceLease>86400000 then return redis.error_reply('invalid reservation lease') end
 if #ARGV<9 or (#ARGV-6)%3~=0 or ARGV[4]=='0' then return redis.error_reply('invalid reservation carve') end
 local sum='0'; local moves=true; local named={}
 for i=7,#ARGV,3 do
  local token=ARGV[i]; local part=ARGV[i+1]; local expect=ARGV[i+2]
  if token==ARGV[2] or named[token] or not valid(part) or not valid(expect) or part=='0' or less(expect,part) then
   return redis.error_reply('invalid reservation carve')
  end
  named[token]=true
  sum=add(sum,part)
  local held=redis.call('HGET',KEYS[2],token)
  if held and not valid(held) then return redis.error_reply('invalid reservation token') end
  if held and (redis.call('ZSCORE',KEYS[5],token) or redis.call('ZSCORE',KEYS[6],token)) then
   return redis.error_reply('invalid reservation carve')
  end
  if held~=expect then moves=false end
 end
 if sum~=ARGV[4] then return redis.error_reply('invalid reservation carve') end
 if existing then
  -- an earlier try ran
  carved={1,existing}
 elseif moves then
  for i=7,#ARGV,3 do
   local token=ARGV[i]; local rest=sub(ARGV[i+2],ARGV[i+1])
   if rest=='0' then
    redis.call('HDEL',KEYS[2],token); redis.call('ZREM',KEYS[3],token)
   else
    redis.call('HSET',KEYS[2],token,rest); redis.call('ZADD',KEYS[3],milliseconds+sourceLease,token)
   end
  end
  redis.call('HSET',KEYS[2],ARGV[2],sum); redis.call('ZADD',KEYS[3],milliseconds+lease,ARGV[2])
  carved={1,sum}
 else
  carved={0,'0'}
 end
elseif ARGV[1]=='settle' then
 -- Never resurrect a token after the durable batch already released it.
 -- A missing/expired Redis generation retains its documented approximation.
 if existing then
  if less(existing,ARGV[4]) then return redis.error_reply('settled consumption exceeds reservation') end
  total=sub(total,sub(existing,ARGV[4])); amount=ARGV[4]
  redis.call('HSET',KEYS[2],ARGV[2],amount)
 end
elseif ARGV[1]=='reserve' or ARGV[1]=='reserve-owned' or ARGV[1]=='reserve-owned-full' or
 ARGV[1]=='reserve-pending' or ARGV[1]=='reserve-pending-full' or sharing or ARGV[1]=='restore' then
 local owned=ARGV[1]=='reserve-owned' or ARGV[1]=='reserve-owned-full'
 local marked=ARGV[1]=='reserve-pending' or ARGV[1]=='reserve-pending-full' or sharing
 local floorTtl=ARGV[6]
 if sharing then floorTtl=ARGV[8] end
 if floored and ARGV[1]~='restore' and not lowerFloor(ARGV[3],floorTtl) then
  return redis.error_reply('invalid reservation floor')
 end
 if existing then
  if owned and not redis.call('ZSCORE',KEYS[5],ARGV[2]) then
   return redis.error_reply('missing owned reservation marker')
  end
  if less(ARGV[4],existing) then return redis.error_reply('reservation retry changed amount') end
  amount=existing; share=existing
  -- the retry's publication window starts now
  if marked then redis.call('ZADD',KEYS[6],milliseconds,ARGV[2]) end
 else
  local available=sub(sub(ARGV[3],legacy),total)
  if ARGV[1]=='restore' then available=sub('9223372036854775807',total) end
  if floored and ARGV[1]~='restore' then available=sub(sub(floor,legacy),total) end
  amount=ARGV[4]
  if sharing then
   share=div8(add(available,ARGV[7]))
   if less(share,ARGV[6]) then share=ARGV[6] end
   if less(amount,share) then share=amount end
   amount=share
  end
  if less(available,amount) then
   if ARGV[1]=='restore' then return redis.error_reply('reservation recovery overflow') end
   amount=available
   if ARGV[1]=='reserve-owned-full' or ARGV[1]=='reserve-pending-full' then amount='0' end
  end
  if amount~='0' then
   -- The total remains <= the supplied signed-int64 credit, so INCRBY is exact.
   redis.call('SET',KEYS[1],total)
   redis.call('INCRBY',KEYS[1],amount); total=redis.call('GET',KEYS[1])
   redis.call('HSET',KEYS[2],ARGV[2],amount)
   redis.call('ZADD',KEYS[3],milliseconds+lease,ARGV[2])
   if owned then redis.call('ZADD',KEYS[5],milliseconds,ARGV[2]) end
   if marked then redis.call('ZADD',KEYS[6],milliseconds,ARGV[2]) end
  end
 end
 if ARGV[1]=='restore' then redis.call('ZREM',KEYS[5],ARGV[2]); redis.call('ZREM',KEYS[6],ARGV[2]) end
elseif ARGV[1]=='published' then
 redis.call('ZREM',KEYS[5],ARGV[2]); redis.call('ZREM',KEYS[6],ARGV[2])
else return redis.error_reply('invalid reservation operation') end
-- Recovery may restore an older token with only a short lease remaining.
-- Never let that operation shorten the shared keys beneath younger tokens.
redis.call('SET',KEYS[1],total,'PX',90000000)
redis.call('PEXPIRE',KEYS[2],90000000)
redis.call('PEXPIRE',KEYS[3],90000000)
redis.call('PEXPIRE',KEYS[5],90000000)
redis.call('PEXPIRE',KEYS[6],90000000)
if sharing then return {amount,share} end
if carved then return carved end
return amount
`

// Sent by its digest (server.RedisScript): the text is 5.8 KB. A node
// without it gets the text.
var redisContractReservationRedisScript = server.NewRedisScript("contract_reservation", redisContractReservationScript)

// A call outside a PostgreSQL transaction passes
// server.OptRedisKeepLateReplies, so that a reply after its deadline does not
// cost the connection; one inside a transaction keeps its deadline on the
// socket.
func redisContractReservation(ctx context.Context, operation string, balanceId, contractId server.Id,
	credit, requested ByteCount, lease time.Duration, options ...any) (ByteCount, error) {
	bounded, cancel := context.WithTimeout(ctx, redisContractAdmissionTimeout)
	defer cancel()
	var amount ByteCount
	// No preflight PING: neither go-redis nor the deadline pool replays the
	// script, so a PING of an arbitrary node decides nothing about it. It cost
	// each reservation, release and recovery a round trip and a pool turn on
	// that node, and a slow node failed the call there.
	err := server.RedisWithDeadline(bounded, func(r server.RedisClient) error {
		value, err := redisContractReservationRedisScript.Run(bounded, r, redisContractReservationKeys(balanceId),
			operation, contractId.String(), strconv.FormatInt(credit, 10), strconv.FormatInt(requested, 10), lease.Milliseconds()).Text()
		var reply redis.Error
		if errors.As(err, &reply) && reply.Error() == "reservation is not pending" {
			return errRedisReservationNotPending
		}
		if err != nil {
			return err
		}
		amount, err = strconv.ParseInt(value, 10, 64)
		if err != nil || amount < 0 || amount > requested {
			return fmt.Errorf("invalid reservation response")
		}
		return nil
	}, append([]any{server.OptRedisNoPreflight()}, options...)...)
	result := "accepted"
	if err != nil {
		result = "error"
	} else if (operation == "reserve" || operation == "reserve-owned" || operation == "reserve-owned-full" ||
		operation == "reserve-pending" || operation == "reserve-pending-full") && amount == 0 {
		result = "refused"
	}
	redisContractReservationResults.WithLabelValues(operation, result).Inc()
	return amount, err
}

func releaseRedisContractReservations(ctx context.Context, contractId server.Id, ids []server.Id) {
	for _, id := range ids {
		_, err := redisContractReservation(ctx, "release", id, contractId, 0, 0, redisContractReservationLease)
		server.Raise(err)
	}
}

// One attempt's pending reservation, made before its contract transaction
// begins (reserveRedisTransferEscrowBeforeTx) and published by it
// (createRedisTransferEscrowInTx).
type redisPendingReservation struct {
	admission      *redisContractAdmission
	payerNetworkId server.Id
	requested      ByteCount
	selected       []*TransferEscrowBalance
	// taken immediately before the attempt's first reservation request
	startTime time.Time
	epoch     uint64
}

type redisPendingReservationContextKey struct{}

func redisPendingReservationFromContext(ctx context.Context) *redisPendingReservation {
	reservation, _ := ctx.Value(redisPendingReservationContextKey{}).(*redisPendingReservation)
	return reservation
}

// Starts one attempt's pending reservation. The returned function ends the
// attempt once its transaction has joined, or when it reserved nothing.
func (self *redisContractAdmission) startPendingReservation(payerNetworkId server.Id, requested ByteCount) (*redisPendingReservation, func()) {
	self.pendingLock.Lock()
	defer self.pendingLock.Unlock()
	self.pendingWriters++
	reservation := &redisPendingReservation{
		admission:      self,
		payerNetworkId: payerNetworkId,
		requested:      requested,
		epoch:          self.pendingEpoch.Load(),
	}
	var finish sync.Once
	return reservation, func() {
		finish.Do(func() {
			self.pendingLock.Lock()
			defer self.pendingLock.Unlock()
			self.pendingWriters--
		})
	}
}

// Runs fn as this request's own release or enrollment of its pending tokens,
// with no attempt able to start meanwhile. inFlight reports an attempt that
// started earlier and has not joined its transaction; the epoch advance
// keeps it from publishing unless it already holds the request fence.
func (self *redisContractAdmission) retirePending(fn func(inFlight bool) error) error {
	self.pendingLock.Lock()
	defer self.pendingLock.Unlock()
	self.pendingEpoch.Add(1)
	return fn(0 < self.pendingWriters)
}

// Opens the publication window immediately before the attempt's first
// reservation request. Grant reads before it reserve nothing, so their pooler
// waits do not count. Every token of the attempt is reserved, or taken over,
// after this time. A nil reservation, outside a creation, records nothing.
func (self *redisPendingReservation) noteReservationRequest() {
	if self != nil && self.startTime.IsZero() {
		self.startTime = time.Now()
	}
}

// Called with the request fence held, before anything is written. A live
// request's pending tokens reach recovery no sooner than
// redisPendingRecoveryAge after its reservation, measured by Redis; this
// attempt's window closes well before.
func (self *redisPendingReservation) requirePublishable() error {
	if self.startTime.IsZero() {
		return errRedisPendingReservationMissing
	}
	if self.admission.pendingEpoch.Load() != self.epoch {
		redisPendingPublicationRefusals.WithLabelValues("released").Inc()
		return ErrRedisPendingReservationReleased
	}
	if redisPendingPublicationTimeout <= time.Since(self.startTime) {
		redisPendingPublicationRefusals.WithLabelValues("window_expired").Inc()
		return ErrRedisPendingReservationExpired
	}
	return nil
}

// The drain and data-cap refusals precede any reservation, as they precede
// the legacy ledger read. Both decide from in-memory snapshots; a pooled
// connection is taken only for a snapshot refresh or a payer that may be
// drained or capped.
func redisAdmissionRefusal(ctx context.Context, payerNetworkId, payerClientId server.Id, requested ByteCount) (refusal error) {
	now := server.NowUtc()
	if !testBalanceDrainGates.current().mayDrain(payerNetworkId) && !clientDataCapActive.mayCap(payerNetworkId, now) {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		refusal = testBalanceDrainEscrowError(testBalanceDrainActive(ctx, conn, payerNetworkId, now), requested)
		if refusal == nil {
			refusal = clientDataCapEscrowError(ctx, conn, payerNetworkId, payerClientId, requested, now)
		}
	})
	return
}

// Reserves a positive Redis-admitted request before its contract transaction
// begins and returns the context its transaction publishes the reservation
// from, with the function that ends the attempt once that transaction has
// joined. Grant discovery runs autocommit reads on pooled connections, so no
// transaction is open across a Redis round trip. Other requests return the
// context unchanged.
func reserveRedisTransferEscrowBeforeTx(ctx context.Context, sourceNetworkId, sourceId, destinationNetworkId, destinationId, payerNetworkId server.Id,
	requested ByteCount) (context.Context, func(), error) {
	admission := redisAdmissionFromContext(ctx)
	if admission == nil || requested <= 0 {
		return ctx, func() {}, nil
	}
	defer server.EnterContractCreationStage(ctx, server.ContractStageGrantSelection)()
	payerClientId := sourceId
	if sourceNetworkId != payerNetworkId {
		payerClientId = destinationId
	}
	if err := redisAdmissionRefusal(ctx, payerNetworkId, payerClientId, requested); err != nil {
		return ctx, func() {}, err
	}
	reservation, finish := admission.startPendingReservation(payerNetworkId, requested)
	// A selection that fails or panics, as a grant read can, ends the attempt
	// here; one handed to its transaction ends after that transaction joins.
	handedOff := false
	defer func() {
		if !handedOff {
			finish()
		}
	}()
	selected, err := selectRedisTransferBalances(ctx, admission, reservation, payerNetworkId, payerClientId, requested)
	if err != nil {
		return ctx, func() {}, err
	}
	reservation.selected = selected
	handedOff = true
	return context.WithValue(ctx, redisPendingReservationContextKey{}, reservation), finish, nil
}

// Whether the admitted contract id already has its contract, bound to the id's
// day (contract_id_day_bound.go).
var redisAdmissionPublishedSql = boundContractIdEqualities(`SELECT EXISTS(SELECT 1 FROM transfer_contract WHERE contract_id=$1)`, "contract_id=$1", 1)

// Publishes the attempt's pending reservation. Only SQL runs here: the
// reservation preceded BEGIN, and its acknowledgement follows commit.
func createRedisTransferEscrowInTx(ctx context.Context, tx server.PgTx, admission *redisContractAdmission,
	sourceNetworkId, sourceId, destinationNetworkId, destinationId, payerNetworkId server.Id,
	requested ByteCount, companionId *server.Id) (*TransferEscrow, []func() any, error) {
	reservation := redisPendingReservationFromContext(ctx)
	if reservation == nil || reservation.admission != admission || reservation.payerNetworkId != payerNetworkId || reservation.requested != requested {
		return nil, nil, errRedisPendingReservationMissing
	}
	// Recovery of this exact request's tokens holds this transaction-scoped
	// fence. No shared payer/balance lock is added.
	server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, redisContractAdmissionLock(admission.contractId)))
	if err := reservation.requirePublishable(); err != nil {
		return nil, nil, err
	}
	// Only an attempt of this request writes its contract id, and it notes the
	// publication first, under this same fence. Without a note there is no
	// contract to find, so a first attempt sends no read. The read would land on
	// the newest page of the contract id index, which every insert of the day
	// writes. The contract's primary key still refuses a second insert.
	if admission.publicationHasStarted() {
		var published bool
		server.Raise(tx.QueryRow(ctx, renderContractIdDays(redisAdmissionPublishedSql, admission.contractId), admission.contractId).Scan(&published))
		if published {
			// This attempt's pending tokens are not the published contract's,
			// whose tokens are no longer pending. Retained recovery decides
			// them against the contract.
			return nil, nil, errors.New("Redis reservation request already has SQL custody; reconcile its original contract")
		}
	}
	deadline, err := validateProberShardPayerInTx(ctx, tx, sourceNetworkId, destinationNetworkId, payerNetworkId)
	if err != nil {
		return nil, nil, err
	}
	selected := slices.Clone(reservation.selected)
	if err := lockActiveContractClientsInTx(ctx, tx, sourceNetworkId, sourceId, destinationNetworkId, destinationId); err != nil {
		return nil, nil, err
	}
	if err := validateProberShardAdmissionDeadlineInTx(ctx, tx, deadline); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	selectedIds := make([]server.Id, 0, len(selected))
	var granted ByteCount
	for _, balance := range selected {
		if balance.BalanceByteCount <= 0 || balance.BalanceByteCount > requested-granted {
			return nil, nil, errors.New("selected Redis reservation exceeds requested authority")
		}
		granted += balance.BalanceByteCount
		selectedIds = append(selectedIds, balance.BalanceId)
	}
	if amount, ok := grantTransferEscrowByteCount(requested, granted); !ok || amount != granted {
		return nil, nil, errors.New("selected Redis reservation does not cover the shrink floor")
	}
	grantDeadline := deadline
	if companionId != nil {
		// The origin's own refusal precedes the final shard deadline check.
		grantDeadline = nil
	}
	if err := redisGrantSelectedCurrent(ctx, tx, selectedIds, grantDeadline); err != nil {
		return nil, nil, err
	}
	companionOriginIsSource, err := validateCompanionContractExpirationInTx(ctx, tx, companionId, deadline)
	if err != nil {
		return nil, nil, err
	}
	// Per-contract rows only. The compatibility triggers omit marked rows from
	// legacy revision maintenance, and no shared snapshot is read or published.
	slices.SortFunc(selected, func(a, b *TransferEscrowBalance) int { return a.BalanceId.Cmp(b.BalanceId) })
	// read before the transaction began (contract_stream_binding.go)
	streamId := bindContractStreamAtInsert(ctx, admission.contractId)
	// From this point the transaction owner decides commit/rollback. A failed
	// round trip is not proof of absence, so compensation must not release a
	// possibly committed contract. Existing reconciliation/lease recovery owns it.
	admission.notePublication()
	var expirationTime time.Time
	var completedAt *time.Time
	var extenders *contractExtenderEndpoints
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		for _, b := range selected {
			batch.Queue(`INSERT INTO transfer_escrow(contract_id,balance_id,balance_byte_count,redis_reserved) VALUES($1,$2,$3,true)`, admission.contractId, b.BalanceId, b.BalanceByteCount)
		}
		batch.Queue(`WITH creation_clock AS MATERIALIZED (
                SELECT clock_timestamp() AT TIME ZONE 'UTC' AS create_time
            )
            INSERT INTO transfer_contract(contract_id,source_network_id,source_id,destination_network_id,destination_id,transfer_byte_count,companion_contract_id,payer_network_id,usage_origin_is_source,create_time,priority,expiration_time,stream_id)
            SELECT $1,$2,$3,$4,$5,$6,$7,$8,COALESCE($12::boolean,$7::uuid IS NULL),create_time,$9,date_trunc('milliseconds', create_time) + $10 * INTERVAL '1 millisecond',$11
            FROM creation_clock RETURNING expiration_time`,
			admission.contractId, sourceNetworkId, sourceId, destinationNetworkId, destinationId, granted, companionId, payerNetworkId, retiredContractPriority,
			DefaultContractExpiration.Milliseconds(), streamId,
			// a companion serves the endpoint its origin contract serves, and a
			// normalized same-network companion keeps its destination as its
			// usage origin (subscription_network_escrow.go)
			contractUsageOriginInsertArg(ctx, sourceNetworkId, destinationNetworkId, companionId, companionOriginIsSource),
		).QueryRow(func(row pgx.Row) error { return row.Scan(&expirationTime) })
		extenders, completedAt = queueContractExtenderPublication(batch, admission.contractId, sourceId, destinationId, deadline)
	})
	requireContractPublicationDeadline(deadline, completedAt)
	extenders.insertInTx(ctx, tx, admission.contractId)
	server.AddTxCommitCount(tx, &contractOpenedCounter, 1)
	providerWorkRetainReservationInTx(ctx, tx, admission.contractId)
	contractHoleEventInTx(ctx, tx, admission.contractId, sourceId, destinationId, "create", expirationTime)
	return &TransferEscrow{ContractId: admission.contractId, CompanionContractId: companionId, ExpirationTime: expirationTime, TransferByteCount: granted, Balances: selected}, nil, nil
}

// reserveRedisTransferEscrowBalances reserves up to `requested` bytes from
// `balances` in order, through `reserve`, which atomically reserves at most
// `remaining` bytes of one balance's unreserved credit and returns the amount
// reserved (the Redis reservation script clamps to what concurrent contracts
// left available, so two creators never reserve the same bytes).
//
// The granted contract size is the reserved total when it covers the request,
// or shrinks to fit the reserved total when that is at least the shrink floor
// (see grantTransferEscrowByteCount). Below the floor every reservation this
// request made is released through `release` and the request is refused with
// "Insufficient balance". The selected escrow balances sum to the granted size.
func reserveRedisTransferEscrowBalances(
	balances []*escrowTransferBalance,
	requested ByteCount,
	reserve func(balance *escrowTransferBalance, remaining ByteCount) (ByteCount, error),
	release func(balanceId server.Id),
) (selected []*TransferEscrowBalance, granted ByteCount, err error) {
	selected = []*TransferEscrowBalance{}
	remaining := requested
	for _, balance := range balances {
		if balance.balanceByteCount <= 0 {
			continue
		}
		amount, err := reserve(balance, remaining)
		if err != nil {
			return nil, 0, err
		}
		if amount == 0 {
			continue
		}
		selected = append(selected, &TransferEscrowBalance{BalanceId: balance.balanceId, BalanceByteCount: amount})
		remaining -= amount
		if remaining == 0 {
			break
		}
	}
	reserved := requested - remaining
	granted, ok := grantTransferEscrowByteCount(requested, reserved)
	if !ok {
		// This is a known pre-write refusal, unlike an ambiguous commit. Release
		// only this request's tokens.
		for _, b := range selected {
			release(b.BalanceId)
		}
		return nil, 0, fmt.Errorf("Insufficient balance (%d).", reserved)
	}
	return selected, granted, nil
}

// ReconcileRedisContractReservation repairs one known contract, without shared
// financial locks or a whole-history scan. A close racing this read can briefly
// resurrect admission debt; its original 24-hour horizon is never extended.
// Replays are idempotent while the reservation token exists. This is exception
// recovery, not a financial authority or part of the healthy create hot path.
func ReconcileRedisContractReservation(ctx context.Context, contractId server.Id) {
	type reservation struct {
		id              server.Id
		amount          ByteCount
		terminal        bool
		ageMilliseconds float64
		pending         *ByteCount
	}
	var reservations []reservation
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT escrow.balance_id,escrow.balance_byte_count,contract.outcome IS NOT NULL,
            GREATEST(0,EXTRACT(epoch FROM (clock_timestamp() AT TIME ZONE 'UTC'-contract.create_time))*1000)::double precision,
            (SELECT debit_byte_count FROM transfer_debit_journal WHERE contract_id=contract.contract_id AND balance_id=escrow.balance_id AND NOT applied)
            FROM transfer_contract AS contract
            CROSS JOIN LATERAL (SELECT balance_id,balance_byte_count,redis_reserved FROM transfer_escrow
                WHERE contract_id=contract.contract_id OFFSET 0) AS escrow
            WHERE contract.contract_id=$1 AND escrow.redis_reserved AND escrow.balance_byte_count>0`, contractId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var value reservation
				server.Raise(rows.Scan(&value.id, &value.amount, &value.terminal, &value.ageMilliseconds, &value.pending))
				reservations = append(reservations, value)
			}
		})
	})
	for _, value := range reservations {
		remaining := redisContractReservationLease - time.Duration(value.ageMilliseconds)*time.Millisecond
		operation := "restore"
		if value.terminal {
			operation = "release"
			if value.pending != nil {
				operation = "settle"
				value.amount = *value.pending
			}
			remaining = redisContractReservationLease
		} else if remaining < time.Millisecond {
			operation = "release"
			remaining = redisContractReservationLease
		}
		_, err := redisContractReservation(ctx, operation, value.id, contractId, value.amount, value.amount, remaining)
		server.Raise(err)
	}
}

func readRedisContractReservations(ctx context.Context, ids []server.Id) map[server.Id]ByteCount {
	result := make(map[server.Id]ByteCount, len(ids))
	if len(ids) == 0 {
		return result
	}
	server.RedisDoOnce(ctx, func(r server.RedisClient) {
		commands := map[server.Id]*redis.StringCmd{}
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, id := range ids {
				commands[id] = pipe.Get(ctx, redisContractReservationKeys(id)[0])
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) {
			server.Raise(err)
		}
		for id, command := range commands {
			amount, err := command.Int64()
			if errors.Is(err, redis.Nil) {
				amount = 0
			} else {
				server.Raise(err)
			}
			if amount < 0 {
				server.Raise(fmt.Errorf("negative Redis reservation"))
			}
			result[id] = amount
		}
	})
	return result
}
