// Provider intent outages: a provider that had passed comes back after an
// outage of its own as soon as its network checks pass again, once in
// providerIntentOutageInterval.
//
// The 12 hour score counts time away as unreliable, so a provider that had passed
// fails the reliability floor after an outage of some hours, and without the rule
// stays over its network's client limit until the outage has left the window. The
// rule leaves such an outage out of the window, as the limit's own holds are left
// out (ProviderIntentLimitHold). The floor stays: the time before the outage and
// after it still has to reach it. The rule changes only who is exempt from the
// client limit. Which providers clients are offered goes by the score itself.
//
// Had passed: the client's last judgment before it went away was a pass. Its
// record is qualified, or pending with PassedBefore in the trial that follows an
// outage. A failed client, one on a normal slot and one in its first trial had
// not, so the rule never lets one of them in.
//
// Outage: a span of at most providerIntentOutageMaxDuration without a live
// intent connection. It starts when the client was last seen, the end of its
// presence less the presence timeout, and ends with its next intent connection.
// A restart is shorter than the presence timeout and is none. A connection
// without intent does not end it.
//
// Use: an outage is only noted (ProviderIntentState.Outages) until a judgment
// fails with it and passes without it. That judgment uses the rule. The use is
// dated by the end of the earliest outage that was taken out of that judgment's
// window (ProviderIntentState.OutageExcuseTime), not by the oldest one noted.
// Every later outage that begins within providerIntentOutageDay of that time
// belongs to the same use, however long it lasts itself up to the longest outage.
// Each gap over the presence timeout in that day is one, and only shorter gaps
// count against the client. A new use needs an outage that ends at least
// providerIntentOutageInterval after the last use: the outage's own end decides,
// not the clock of the check, so two checks agree on one outage. For the same
// reason a use never covers an outage that ended before it: one that was refused
// stays refused after a new use begins.
//
// A pass needs a passing network check since the end of the latest outage, and
// time to judge. A qualified client without either goes into a trial that began
// at its return, in which it is exempt and its probes have priority.
//
// Where it is kept: the outages and the use are in the client's record. Two
// zsets beside it outlive the record: when a client that had passed was last
// seen (providerIntentAwayKey), written where the apply script drops an ended
// presence, and when the rule was last used (providerIntentOutageExcuseKey). A
// release without the rule ignores both and drops the record's fields on its
// next write, which returns that client to the plain floor. A use stays used.
package model

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// The longest outage a provider comes back from by the rule. After a longer one
// its pass is too old to stand for it.
const providerIntentOutageMaxDuration = 3 * 24 * time.Hour

// The outages that begin within this long of a use belong to it: a power supply
// or an uplink that fails once often fails again the same day.
const providerIntentOutageDay = 24 * time.Hour

// One use of the rule per client in this long, so going away on purpose gains at
// most one such day in it.
const providerIntentOutageInterval = 7 * 24 * time.Hour

// The most outages a record keeps; the oldest go first. Dropping one only counts
// its time against the client again.
const providerIntentOutageMaxCount = 32

// The fewest usable blocks outside the holds and the outages that the floor is
// judged on by the rule. A trial after a return lasts an hour, and the published
// score is up to about half an hour behind it.
const providerIntentOutageJudgedBlockMinimum = 15

// How long a use is remembered: an outage that ended before the interval was
// over can still be judged while a window reaches it.
const providerIntentOutageExcuseRetention = providerIntentOutageInterval + 24*time.Hour

// How long the network's record, record expiry, presence and away keys live past
// their last write. A network whose clients are all away writes nothing, and has
// to be found after the longest outage. The entries keep their own expiries, by
// which alone they count.
const providerIntentStateKeyTtl = providerIntentOutageMaxDuration + 24*time.Hour

// How the json of a record tells PassedBefore, for passed_before. Quotes in a
// client's own strings are escaped in the json, so none of them can spell it.
const providerIntentPassedBeforeMarker = `"passed_before":true`

// A span without a live intent connection of a client that had passed. Times are
// UTC.
type ProviderIntentOutage struct {
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
}

// zset: client id bytes of the clients that had passed and whose presence ended,
// scored by the end of that presence in unix milli. An entry goes with the
// client's next presence, so it counts only while there is none.
func providerIntentAwayKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}pi_away", networkId)
}

// zset: client id bytes of the clients that used the rule, scored by the use
// (ProviderIntentState.OutageExcuseTime) in unix milli
func providerIntentOutageExcuseKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}pi_outage_excuse", networkId)
}

// The library with which providerIntentApplyLua notes who went away.
//
// passed_before tells whether the client's last judgment was a pass, by its
// record: qualified, or pending with the marker. note_away runs before a script
// drops the member's presence. A presence that has not ended yet, as when only
// the record expired, is no departure and notes nothing.
const providerIntentAwayLua = `
local function passed_before(record)
	local token = string.match(record, '^(%S+)')
	return token == 'qualified'
		or token == 'pending' and string.find(record, '` + providerIntentPassedBeforeMarker + `', 1, true) ~= nil
end

local function note_away(pi_key, present_key, away_key, member, now_ms, key_ttl_seconds)
	local present = redis.call('ZSCORE', present_key, member)
	if present == false or now_ms < tonumber(present) then
		return
	end
	local record = redis.call('HGET', pi_key, member)
	if record ~= false and passed_before(record) then
		redis.call('ZADD', away_key, present, member)
		redis.call('EXPIRE', away_key, key_ttl_seconds)
	end
end
`

// Whether the client's last judgment was a pass, as passed_before reads it from
// the record.
func (self *ProviderIntentState) passedBefore() bool {
	switch self.Status {
	case ProviderIntentStatusQualified:
		return true
	case ProviderIntentStatusPending:
		return self.PassedBefore
	default:
		return false
	}
}

// Drops the outages that ended before the retention of the holds, which outlasts
// the reliability window, and keeps the newest providerIntentOutageMaxCount.
// Returns nil for none. Never changes the given slice; states share it.
func pruneProviderIntentOutages(outages []ProviderIntentOutage, now time.Time) []ProviderIntentOutage {
	retainTime := now.Add(-providerIntentLimitHoldRetention)
	var retained []ProviderIntentOutage
	for _, outage := range outages {
		if retainTime.Before(outage.EndTime) {
			retained = append(retained, outage)
		}
	}
	if providerIntentOutageMaxCount < len(retained) {
		retained = slices.Clone(retained[len(retained)-providerIntentOutageMaxCount:])
	}
	return retained
}

// The outages the rule may leave out of a judgment over the reliability blocks
// [minBlockNumber, maxBlockNumber), and the use they belong to: the client's
// current one, or a new one dated by the earliest of them. None when no outage
// covers a block of the window, or when the rule is used up for those that do.
func (self *ProviderIntentState) excusableOutages(minBlockNumber int64, maxBlockNumber int64) (outages []ProviderIntentOutage, excuseTime time.Time) {
	excuseTime = self.OutageExcuseTime
	for _, outage := range self.Outages {
		if providerIntentLimitHeldBlockCount([]ProviderIntentLimitHold{ProviderIntentLimitHold(outage)}, minBlockNumber, maxBlockNumber) == 0 {
			continue
		}
		if !providerIntentOutageAllowed(outage, excuseTime) {
			continue
		}
		if excuseTime.IsZero() || !outage.EndTime.Before(excuseTime.Add(providerIntentOutageInterval)) {
			// a new use
			excuseTime = outage.EndTime
		}
		outages = append(outages, outage)
	}
	if len(outages) == 0 {
		return nil, time.Time{}
	}
	return outages, excuseTime
}

// Whether an outage belongs to the use at `excuseTime` (zero for none), or may
// begin a new one.
func providerIntentOutageAllowed(outage ProviderIntentOutage, excuseTime time.Time) bool {
	return excuseTime.IsZero() ||
		!outage.EndTime.Before(excuseTime) && outage.StartTime.Before(excuseTime.Add(providerIntentOutageDay)) ||
		!outage.EndTime.Before(excuseTime.Add(providerIntentOutageInterval))
}

// The holds and the outages as one list in order and disjoint, for
// providerIntentLimitHeldBlockCount's rule of what a span covers. They overlap
// when a client that the limit held off went away.
func joinProviderIntentSpans(holds []ProviderIntentLimitHold, outages []ProviderIntentOutage) []ProviderIntentLimitHold {
	spans := slices.Clone(holds)
	for _, outage := range outages {
		spans = append(spans, ProviderIntentLimitHold(outage))
	}
	slices.SortFunc(spans, func(a ProviderIntentLimitHold, b ProviderIntentLimitHold) int {
		return a.StartTime.Compare(b.StartTime)
	})
	var joined []ProviderIntentLimitHold
	for _, span := range spans {
		if last := len(joined) - 1; 0 <= last && !joined[last].EndTime.Before(span.StartTime) {
			if joined[last].EndTime.Before(span.EndTime) {
				joined[last].EndTime = span.EndTime
			}
			continue
		}
		joined = append(joined, span)
	}
	return joined
}

// Judges the floor again without the outages. It counts the usable blocks
// (ascending) that no hold and no outage covers whole, block by block: a block
// that a platform event took out is not usable already, and taking a span's whole
// length off would take it out twice. With fewer than
// providerIntentOutageJudgedBlockMinimum of them there is nothing to judge yet,
// which by the rule is no pass.
func (self *providerIntentEvidence) judgeWithoutOutages(
	holds []ProviderIntentLimitHold,
	outages []ProviderIntentOutage,
	excuseTime time.Time,
	usableBlockNumbers []int64,
) {
	spans := joinProviderIntentSpans(holds, outages)
	judgedBlockCount := 0
	for _, blockNumber := range usableBlockNumbers {
		if providerIntentLimitHeldBlockCount(spans, blockNumber, blockNumber+1) == 0 {
			judgedBlockCount += 1
		}
	}
	if judgedBlockCount < providerIntentOutageJudgedBlockMinimum {
		self.OutageUnjudged = true
		return
	}
	// a block can be valid and covered by a span, as in the last minute before
	// an outage; it cannot raise the weight past whole
	weight := min(1, self.ReliabilityValidBlockCount/float64(judgedBlockCount))
	if self.ReliabilityMinimum <= weight {
		self.OutageExcused = true
		self.OutageExcuseTime = excuseTime
	}
}

// Judges a client whose floor failed by the rule, when it noted an outage the
// rule covers. The network checks since the end of the latest outage are a
// question of their own to the database: the window of a re-check begins hours
// before it and can hold a pass from before the outage. A trial is judged on
// those checks alone.
func (self *ProviderIntentState) judgeOutages(ctx context.Context, clientId server.Id, evidence *providerIntentEvidence, now time.Time) {
	outages, excuseTime := self.excusableOutages(evidence.ReliabilityMinBlockNumber, evidence.ReliabilityMaxBlockNumber)
	if len(outages) == 0 {
		return
	}
	evidence.judgeWithoutOutages(
		self.LimitHolds,
		outages,
		excuseTime,
		getReliabilityUsableBlocks(ctx, evidence.ReliabilityMinBlockNumber, evidence.ReliabilityMaxBlockNumber),
	)
	if !evidence.OutageExcused && !evidence.OutageUnjudged {
		return
	}
	evidence.OutageReturnTime = self.Outages[len(self.Outages)-1].EndTime
	returnEvidence := getProviderIntentEvidence(ctx, clientId, evidence.OutageReturnTime, now)
	evidence.OutageReturnProbePassed = returnEvidence.ProbePassed
	if self.Status == ProviderIntentStatusPending {
		evidence.ProbeAttemptCount = returnEvidence.ProbeAttemptCount
		evidence.ProbePassed = returnEvidence.ProbePassed
		evidence.ProbeDnsFailureOnly = returnEvidence.ProbeDnsFailureOnly
	}
}

// The last use of the rule after a pass on this evidence: the one this judgment
// made or belongs to, else the state's.
func (self *providerIntentEvidence) outageExcuseTime(state *ProviderIntentState) time.Time {
	if self.OutageExcused {
		return self.OutageExcuseTime
	}
	return state.OutageExcuseTime
}

// Whether a qualified client that passes the floor only by the rule goes into a
// trial first: no network check passed since its return, or there is no time to
// judge yet.
func (self *providerIntentEvidence) needsReturnTrial() bool {
	return self.PublicProvider &&
		(self.OutageUnjudged || self.OutageExcused && !self.OutageReturnProbePassed)
}

// The trial of a qualified client that came back at `returnTime`: it began at the
// return, or, when its hour is over already, begins now. Its first check runs at
// once, for the probe priority.
func (self *ProviderIntentState) returnTrial(returnTime time.Time, now time.Time) *ProviderIntentState {
	attemptTime := returnTime
	if !now.Before(returnTime.Add(providerIntentGraceTimeout)) {
		attemptTime = now
	}
	next := *self
	next.Status = ProviderIntentStatusPending
	next.PassedBefore = true
	next.AttemptTime = attemptTime
	next.GraceEndTime = attemptTime.Add(providerIntentGraceTimeout)
	next.CheckTime = now
	next.RecheckTime = time.Time{}
	return &next
}

// What redis holds of a client when a connection or a check looks at it.
type providerIntentStored struct {
	// the client's record while its expiry is ahead, which the apply script
	// compares with, else empty
	record string
	// the record's state, nil without one that is still in force
	state *ProviderIntentState
	// the state of a record that is only kept for its outages
	// (ProviderIntentState.ExpireTime)
	lapsed *ProviderIntentState
	// whether the last judgment the record tells was a pass, also of a record
	// that expired and that no script has dropped yet
	passedBefore bool
	// the end of the client's presence, ahead while it is there; zero for none
	presentTime time.Time
	// the end of the presence of a client that had passed, from
	// providerIntentAwayKey; zero for none
	awayTime time.Time
	// the last use of the rule; zero for none
	excuseTime time.Time
}

// Reads the client's record with what tells of an outage, in one round trip. The
// states it returns carry the later of the two uses known.
func readProviderIntentStored(ctx context.Context, networkId server.Id, clientId server.Id, now time.Time) *providerIntentStored {
	stored := &providerIntentStored{}
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		*stored = providerIntentStored{}
		pipe := r.Pipeline()
		recordCmd := pipe.HGet(ctx, providerIntentKey(networkId), member)
		expireCmd := pipe.ZScore(ctx, providerIntentExpireKey(networkId), member)
		presentCmd := pipe.ZScore(ctx, providerIntentPresentKey(networkId), member)
		awayCmd := pipe.ZScore(ctx, providerIntentAwayKey(networkId), member)
		excuseCmd := pipe.ZScore(ctx, providerIntentOutageExcuseKey(networkId), member)
		if _, err := pipe.Exec(ctx); err != nil && err != server.RedisNil {
			panic(err)
		}
		timeOf := func(cmd *redis.FloatCmd) time.Time {
			scoreMs, err := cmd.Result()
			if err == server.RedisNil {
				return time.Time{}
			}
			if err != nil {
				panic(err)
			}
			return time.UnixMilli(int64(scoreMs)).UTC()
		}
		stored.presentTime = timeOf(presentCmd)
		stored.awayTime = timeOf(awayCmd)
		stored.excuseTime = timeOf(excuseCmd)
		record, err := recordCmd.Result()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		// an unreadable record is replaced by the next write
		state, _ := parseProviderIntentRecord(record)
		stored.passedBefore = state != nil && state.passedBefore()
		if expireTime := timeOf(expireCmd); expireTime.IsZero() || !now.Before(expireTime) {
			return
		}
		stored.record = record
		if state == nil {
			return
		}
		if state.OutageExcuseTime.Before(stored.excuseTime) {
			state.OutageExcuseTime = stored.excuseTime
		} else {
			stored.excuseTime = state.OutageExcuseTime
		}
		if state.lapsed(now) {
			stored.lapsed = state
		} else {
			stored.state = state
		}
	})
	return stored
}

// The outage that an intent connection at `now` ends, or nil: the client had
// passed, is not there, and was last seen at most
// providerIntentOutageMaxDuration ago. Without its presence, which another
// client's write may have dropped, the away entry tells.
func (self *providerIntentStored) outage(presenceTimeout time.Duration, now time.Time) *ProviderIntentOutage {
	endTime := self.awayTime
	if !self.presentTime.IsZero() {
		if !self.passedBefore {
			return nil
		}
		endTime = self.presentTime
	}
	if endTime.IsZero() || now.Before(endTime) {
		return nil
	}
	startTime := endTime.Add(-presenceTimeout)
	if providerIntentOutageMaxDuration < now.Sub(startTime) {
		return nil
	}
	return &ProviderIntentOutage{StartTime: startTime, EndTime: now}
}

// Adds to the state a connection starts with what redis tells of the client's
// outages: those of a lapsed record, the last use, and the outage that the
// connection ends. In a trial that follows an outage, another one that belongs
// to the same use or may begin one gives the client its hour again, but never
// past providerIntentOutageDay from the trial's start, so nobody stays in a trial
// by going away before each end of it.
func (self *providerIntentStored) returnState(next *ProviderIntentState, presenceTimeout time.Duration, now time.Time) *ProviderIntentState {
	outage := self.outage(presenceTimeout, now)
	if next.Status.Failed() {
		outage = nil
	}
	if outage == nil && self.lapsed == nil && self.excuseTime.Equal(next.OutageExcuseTime) {
		return next
	}
	returned := *next
	if returned.OutageExcuseTime.Before(self.excuseTime) {
		returned.OutageExcuseTime = self.excuseTime
	}
	if self.lapsed != nil {
		returned.LimitHolds = self.lapsed.LimitHolds
		returned.Outages = self.lapsed.Outages
	}
	if outage == nil {
		return &returned
	}
	returned.Outages = pruneProviderIntentOutages(append(slices.Clone(returned.Outages), *outage), now)
	returned.PassedBefore = true
	if returned.Status == ProviderIntentStatusPending && providerIntentOutageAllowed(*outage, returned.OutageExcuseTime) {
		graceEndTime := now.Add(providerIntentGraceTimeout)
		if lastTime := returned.AttemptTime.Add(providerIntentOutageDay); lastTime.Before(graceEndTime) {
			graceEndTime = lastTime
		}
		if returned.GraceEndTime.Before(graceEndTime) {
			returned.GraceEndTime = graceEndTime
			returned.CheckTime = now
		}
	}
	return &returned
}

// Whether the record is only kept for its outages.
func (self *ProviderIntentState) lapsed(now time.Time) bool {
	return !self.ExpireTime.IsZero() && !now.Before(self.ExpireTime)
}

// Until when the record is stored: until it expires (expireTime), or longer while
// a reliability window can still reach an outage it noted, since a second outage
// can outlast the record.
func (self *ProviderIntentState) keepTime(now time.Time, settings *ProviderIntentSettings) time.Time {
	keepTime := self.expireTime(now, settings)
	for _, outage := range self.Outages {
		if retainTime := outage.EndTime.Add(providerIntentLimitHoldRetention); keepTime.Before(retainTime) {
			keepTime = retainTime
		}
	}
	return keepTime
}

// The state as a write at `now` stores it: without the outages no window reaches
// and a use that is over, and with ExpireTime when it is stored longer than it is
// in force.
func (self *ProviderIntentState) storeOutages(now time.Time, settings *ProviderIntentSettings) {
	self.Outages = pruneProviderIntentOutages(self.Outages, now)
	if !self.OutageExcuseTime.IsZero() && !now.Before(self.OutageExcuseTime.Add(providerIntentOutageExcuseRetention)) {
		self.OutageExcuseTime = time.Time{}
	}
	self.ExpireTime = time.Time{}
	if expireTime := self.expireTime(now, settings); expireTime.Before(self.keepTime(now, settings)) {
		self.ExpireTime = expireTime
	}
}

// The usable blocks of [minBlockNumber, maxBlockNumber), ascending: drained and
// not taken out by a platform event, the denominator of the score's weight.
func getReliabilityUsableBlocks(ctx context.Context, minBlockNumber int64, maxBlockNumber int64) (usableBlockNumbers []int64) {
	server.Db(ctx, func(conn server.PgConn) {
		usableBlockNumbers = reliabilityUsableBlocks(
			readReliabilityCoveredBlocks(ctx, conn, minBlockNumber, maxBlockNumber),
			readReliabilityExcusedBlocks(ctx, conn, minBlockNumber, maxBlockNumber, DefaultClientReliabilitySettings()).blockNumbers(),
		)
	})
	return
}
